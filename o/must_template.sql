-- Mustache subset: {{var}} {{{unescaped}}} {{#section}} {{^inverted}} {{/close}} with dotted.names and {{.}}
-- template is split into tags once, then run against data, so data is never re-parsed as template
create function o.must_template(template text, data jsonb) returns text as $$
declare
	chunks text[];	-- template split at every {{ so each chunk after the first might start with a tag
	t text;	-- inside of that tag
	rest text;	-- chunk's text after that tag
	tag text[];	-- inside of each tag: key, {key, #key, ^key, /key
	lit text[];	-- literal text after each tag. lit[0] is before the first tag
	ntag int = 0;
	jmp int[];	-- section tag's matching closer/opener. null = unclosed
	opener int[];	-- stack of unclosed section openers
	nopen int = 0;
	stack jsonb[];	-- context stack
	iter jsonb[];	-- array being looped by the section at this stack depth
	idx int[];	-- and its next index
	depth int = 1;
	pc int = 1;
	sigil text;
	val jsonb;
	out text[];
begin
	if template is null or strpos(template, '{{') = 0 then
		return template;
	end if;

	chunks = string_to_array(template, '{{');
	lit[0] = chunks[1];
	chunks[1] = e'\n' || chunks[1];	-- so that a tag on the first line also follows a newline
	for c in 2..cardinality(chunks) loop
		t = split_part(chunks[c], '}}', 1);
		sigil = left(t, 1);
		if chunks[c] !~ '^(\{[a-z0-9_.]+\}|[#^/]?[a-z0-9_.]+)\}\}'
		or (sigil = '/' and substr(t, 2) is distinct from substr(tag[opener[nopen]], 2)) then
			lit[ntag] = lit[ntag] || '{{' || chunks[c];	-- not a tag, or not closing the open section: leave as-is
			continue;
		end if;
		rest = right(chunks[c], -length(t) - 2 - (sigil = '{')::int);
		if sigil in ('#', '^', '/') then
			-- section tag alone on its line: remove the line's whitespace and newline
			if chunks[c - 1] ~ '\n[ \t]*$'
			and (rest ~ '^[ \t]*\r?\n' or (c = cardinality(chunks) and rest ~ '^[ \t]*$')) then
				lit[ntag] = rtrim(lit[ntag], e' \t');
				rest = regexp_replace(rest, '^[ \t]*\r?\n?', '');
			end if;
			-- match openers with closers
			if sigil = '/' then
				jmp[ntag + 1] = opener[nopen];
				jmp[opener[nopen]] = ntag + 1;
				nopen = nopen - 1;
			else
				nopen = nopen + 1;
				opener[nopen] = ntag + 1;
			end if;
		end if;
		ntag = ntag + 1;
		tag[ntag] = t;
		lit[ntag] = rest;
	end loop;

	stack = array[data];
	if jsonb_typeof(data) = 'array' then	-- is a context stack already
		stack = array(select jsonb_array_elements(data));
		depth = cardinality(stack);
	end if;
	out = array[lit[0]];
	while pc <= ntag loop
		sigil = left(tag[pc], 1);
		if sigil = '/' then
			val = iter[depth] -> idx[depth];
			if val is null then
				depth = depth - 1;
			else	-- next array item: back to the opener
				stack[depth] = val;
				idx[depth] = idx[depth] + 1;
				pc = jmp[pc];
			end if;
		elsif sigil in ('#', '^') and jmp[pc] is null then
			out = out || ('{{' || tag[pc] || '}}');	-- unclosed: leave as-is
		else
			-- find key's value, from top of context stack down. {{.}} is the empty path: the context itself
			val = null;
			for i in reverse depth..1 loop
				val = stack[i] #> string_to_array(trim(tag[pc], '#^{.'), '.');
				exit when val is not null;
			end loop;
			if sigil not in ('#', '^') then
				if jsonb_typeof(val) in ('string', 'number', 'boolean') then
					out = out || case when sigil = '{' then val #>> '{}' else o.escape_html(val #>> '{}') end;
				end if;
			elsif (sigil = '#') = (coalesce(val, 'null') in ('null', 'false', '[]')) then
				pc = jmp[pc];	-- falsey {{#}} or truthy {{^}}: skip to the closer
			else
				depth = depth + 1;
				iter[depth] = null;
				if sigil = '^' or (jsonb_typeof(val) = 'array' and tag[pc] = any(tag[pc + 1 : jmp[pc] - 1])) then
					-- inverted, or array with the same section nested inside: just a test, so same context
					stack[depth] = stack[depth - 1];
				elsif jsonb_typeof(val) = 'array' then
					iter[depth] = val;
					idx[depth] = 1;
					stack[depth] = val -> 0;
				else
					stack[depth] = val;
				end if;
			end if;
		end if;
		out = out || lit[pc];
		pc = pc + 1;
	end loop;
	return array_to_string(out, '');
end;
$$ language plpgsql immutable parallel safe;
