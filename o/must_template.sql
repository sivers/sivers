-- Mustache parser: tokenize once, execute iteratively with in-place context stack
create function o.must_template(template text, data jsonb) returns text as $$
declare
	var_chars constant text = 'abcdefghijklmnopqrstuvwxyz0123456789_.';
	sec_chars constant text = 'abcdefghijklmnopqrstuvwxyz0123456789_.-';

	-- compiled token stream
	-- op: 'L' literal, 'V' {{var}}, 'U' {{{var}}}, '#' section, 'G' array-guard section, '^' inverted, '/' close
	op char(1)[];
	arg text[];
	jmp int[];
	ntok int = 0;

	-- tokenizer state
	chunks text[];
	nchunks int;
	c int;
	chunk text;
	rest text;
	trimmed text;
	spaces int;
	close_pos int;
	sigil char(1);
	key text;
	bol boolean = true;
	indent int = 0;
	rtrim_len int;

	-- parse stack for matching section openers and standalone whitespace trimming
	p_tok int[];
	p_ltrim int[];
	p_rtrim int[];
	pdepth int = 0;
	j int;
	k int;
	oi int;
	ti int;

	-- execution state
	stack jsonb[];
	depth int = 0;
	f_start int[];
	f_pushed boolean[];
	f_arr jsonb[];
	f_idx int[];
	f_len int[];
	fdepth int = 0;
	out_parts text[];
	nout int = 0;
	pc int = 1;
	cur_op char(1);
	path text[];
	val jsonb;
	vtype text;
	istrue boolean;
begin
	if template is null or strpos(template, '{{') = 0 then
		return template;
	end if;

	-- Pass 1: tokenize template, match section pairs, trim standalone section lines
	chunks = string_to_array(template, '{{');
	nchunks = array_length(chunks, 1);

	for c in 1..nchunks loop
		if c = 1 then
			rest = chunks[1];
		else
			chunk = chunks[c];
			rest = null;

			-- handle runs of 4+ braces like {{{{a}}}} by emitting excess '{' literally
			if ltrim(chunk, '{') = '' and c < nchunks then
				ntok = ntok + 1;
				op[ntok] = 'L';
				arg[ntok] = repeat('{', 1 + length(chunk));
				bol = false;
				indent = 0;
				chunks[c + 1] = '{' || chunks[c + 1];
				continue;
			end if;
			if left(chunk, 2) = '{{' then
				trimmed = ltrim(chunk, '{');
				ntok = ntok + 1;
				op[ntok] = 'L';
				arg[ntok] = repeat('{', length(chunk) - length(trimmed) - 1);
				bol = false;
				indent = 0;
				chunk = '{' || trimmed;
			end if;

			-- unescaped: {{{key}}}
			if left(chunk, 1) = '{' then
				close_pos = strpos(chunk, '}}}');
				if close_pos > 2 then
					key = substr(chunk, 2, close_pos - 2);
					if translate(key, var_chars, '') = '' then
						ntok = ntok + 1;
						op[ntok] = 'U';
						arg[ntok] = key;
						rest = substr(chunk, close_pos + 3);
						bol = false;
						indent = 0;
					end if;
				end if;
				-- fallback for {{{key}} (3 open, 2 close): emit leading '{' and retry as {{...}}
				if rest is null then
					ntok = ntok + 1;
					op[ntok] = 'L';
					arg[ntok] = '{';
					bol = false;
					indent = 0;
					chunk = substr(chunk, 2);
				end if;
			end if;

			-- double-brace tags: {{#key}}, {{^key}}, {{/key}}, {{key}}
			if rest is null then
				close_pos = strpos(chunk, '}}');
				if close_pos > 1 then
					sigil = left(chunk, 1);
					if sigil in ('#', '^') and close_pos > 2 then
						key = substr(chunk, 2, close_pos - 2);
						if translate(key, sec_chars, '') = '' then
							rest = substr(chunk, close_pos + 2);
							rtrim_len = 0;
							if bol then
								trimmed = ltrim(rest, e' \t');
								spaces = length(rest) - length(trimmed);
								if left(trimmed, 1) = e'\n' then
									rtrim_len = spaces + 1;
								elsif left(trimmed, 2) = e'\r\n' then
									rtrim_len = spaces + 2;
								end if;
							end if;
							ntok = ntok + 1;
							op[ntok] = sigil;
							arg[ntok] = key;
							-- array acting as both truthy guard and inner loop: {{#k}}...{{#k}}...{{/k}}...{{/k}}
							if sigil = '#' then
								for j in 1..pdepth loop
									if op[p_tok[j]] = '#' and arg[p_tok[j]] = key then
										op[p_tok[j]] = 'G';
									end if;
								end loop;
							end if;
							pdepth = pdepth + 1;
							p_tok[pdepth] = ntok;
							p_ltrim[pdepth] = case when bol and rtrim_len > 0 then indent else -1 end;
							p_rtrim[pdepth] = rtrim_len;
							bol = false;
							indent = 0;
						end if;
					elsif sigil = '/' and close_pos > 2 then
						key = substr(chunk, 2, close_pos - 2);
						j = pdepth;
						while j >= 1 and arg[p_tok[j]] != key loop
							j = j - 1;
						end loop;
						if j >= 1 then
							-- any unclosed inner openers above j become literal text
							for k in j + 1 .. pdepth loop
								ti = p_tok[k];
								arg[ti] = '{{' || (case when op[ti] = '^' then '^' else '#' end) || arg[ti] || '}}';
								op[ti] = 'L';
							end loop;
							pdepth = j - 1;
							oi = p_tok[j];
							ntok = ntok + 1;
							op[ntok] = '/';
							jmp[oi] = ntok;

							-- trim standalone opener
							if p_ltrim[j] >= 0 then
								if p_ltrim[j] > 0 and oi > 1 and op[oi - 1] = 'L' then
									arg[oi - 1] = substr(arg[oi - 1], 1, length(arg[oi - 1]) - p_ltrim[j]);
								end if;
								if oi + 1 < ntok and op[oi + 1] = 'L' then
									arg[oi + 1] = substr(arg[oi + 1], p_rtrim[j] + 1);
								end if;
							end if;

							-- trim standalone closer
							rest = substr(chunk, close_pos + 2);
							rtrim_len = -1;
							if bol then
								trimmed = ltrim(rest, e' \t');
								spaces = length(rest) - length(trimmed);
								if left(trimmed, 1) = e'\n' then
									rtrim_len = spaces + 1;
								elsif left(trimmed, 2) = e'\r\n' then
									rtrim_len = spaces + 2;
								elsif trimmed = '' and c = nchunks then
									rtrim_len = spaces;
								end if;
							end if;
							if rtrim_len >= 0 then
								if indent > 0 and ntok > 1 and op[ntok - 1] = 'L' then
									arg[ntok - 1] = substr(arg[ntok - 1], 1, length(arg[ntok - 1]) - indent);
								end if;
								rest = substr(rest, rtrim_len + 1);
								bol = true;
							else
								bol = false;
							end if;
							indent = 0;
						end if;
					else
						key = substr(chunk, 1, close_pos - 1);
						if translate(key, var_chars, '') = '' then
							ntok = ntok + 1;
							op[ntok] = 'V';
							arg[ntok] = key;
							rest = substr(chunk, close_pos + 2);
							bol = false;
							indent = 0;
						end if;
					end if;
				end if;
			end if;

			-- not a recognized tag: emit '{{' || chunk as literal
			if rest is null then
				rest = '{{' || chunk;
			end if;
		end if;

		if rest != '' then
			ntok = ntok + 1;
			op[ntok] = 'L';
			arg[ntok] = rest;
			trimmed = rtrim(rest, e' \t');
			spaces = length(rest) - length(trimmed);
			if trimmed = '' then
				if bol then
					indent = indent + spaces;
				end if;
			elsif right(trimmed, 1) in (e'\n', e'\r') then
				bol = true;
				indent = spaces;
			else
				bol = false;
				indent = 0;
			end if;
		end if;
	end loop;

	-- unmatched openers still on stack become literal text
	for k in 1..pdepth loop
		ti = p_tok[k];
		arg[ti] = '{{' || (case when op[ti] = '^' then '^' else '#' end) || arg[ti] || '}}';
		op[ti] = 'L';
	end loop;

	-- Pass 2: execute compiled token stream against in-place context stack
	if jsonb_typeof(data) = 'array' then
		for val in select value from jsonb_array_elements(data) loop
			depth = depth + 1;
			stack[depth] = val;
		end loop;
	elsif data is not null then
		depth = 1;
		stack[1] = data;
	end if;

	while pc <= ntok loop
		cur_op = op[pc];
		if cur_op = 'L' then
			if arg[pc] != '' then
				nout = nout + 1;
				out_parts[nout] = arg[pc];
			end if;
			pc = pc + 1;
		elsif cur_op = '/' then
			if f_arr[fdepth] is not null and f_idx[fdepth] + 1 < f_len[fdepth] then
				f_idx[fdepth] = f_idx[fdepth] + 1;
				stack[depth] = f_arr[fdepth] -> f_idx[fdepth];
				pc = f_start[fdepth];
			else
				if f_pushed[fdepth] then
					stack[depth] = null;
					depth = depth - 1;
				end if;
				f_arr[fdepth] = null;
				fdepth = fdepth - 1;
				pc = pc + 1;
			end if;
		else
			-- resolve arg[pc] from context stack (top to bottom)
			key = arg[pc];
			val = null;
			if key = '.' then
				if depth > 0 then
					val = stack[depth];
				end if;
			elsif strpos(key, '.') = 0 then
				for k in reverse depth..1 loop
					val = stack[k] -> key;
					exit when val is not null;
				end loop;
			else
				path = string_to_array(key, '.');
				for k in reverse depth..1 loop
					if jsonb_typeof(stack[k]) = 'object' then
						val = stack[k] #> path;
						exit when val is not null;
					end if;
				end loop;
			end if;

			if cur_op = 'V' or cur_op = 'U' then
				if val is not null then
					vtype = jsonb_typeof(val);
					if vtype = 'string' then
						nout = nout + 1;
						out_parts[nout] = case when cur_op = 'V' then o.escape_html(val #>> '{}') else val #>> '{}' end;
					elsif vtype in ('number', 'boolean') then
						nout = nout + 1;
						out_parts[nout] = val #>> '{}';
					end if;
				end if;
				pc = pc + 1;
			else
				-- section opener: '#', 'G', or '^'
				istrue = val is not null and val not in ('null'::jsonb, 'false'::jsonb, '[]'::jsonb);
				if istrue != (cur_op = '^') then
					fdepth = fdepth + 1;
					f_start[fdepth] = pc + 1;
					vtype = jsonb_typeof(val);
					if cur_op = '^' or (cur_op = 'G' and vtype = 'array') then
						f_pushed[fdepth] = false;
						f_arr[fdepth] = null;
					elsif vtype = 'array' then
						f_pushed[fdepth] = true;
						f_arr[fdepth] = val;
						f_idx[fdepth] = 0;
						f_len[fdepth] = jsonb_array_length(val);
						depth = depth + 1;
						stack[depth] = val -> 0;
					else
						f_pushed[fdepth] = true;
						f_arr[fdepth] = null;
						depth = depth + 1;
						stack[depth] = val;
					end if;
					pc = pc + 1;
				else
					pc = jmp[pc] + 1;
				end if;
			end if;
		end if;
	end loop;

	return coalesce(array_to_string(out_parts, ''), '');
end;
$$ language plpgsql immutable parallel safe;
