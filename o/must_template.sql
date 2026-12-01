-- Mustache parser (single-pass left-to-right; rendered output is never re-scanned)
create function o.must_template(template text, data jsonb) returns text as $$
declare
	-- output accumulator and cursor in template
	out text = '';
	pos int = 1;
	tag_pattern constant text = '\{\{\{[a-z0-9_.]+\}\}\}|\{\{[#^][a-z0-9_.-]+\}\}|\{\{[a-z0-9_.]+\}\}';

	-- current tag
	tag_pos int;
	tag_end int;
	tag text;
	key text;
	inverted boolean;
	before_literal text;

	-- section matching
	open_hash text;
	open_caret text;
	close_tag text;
	text_after_opener text;
	nesting_level int;
	cursor_position int;
	matching_close_position int;
	remaining_text text;
	p_hash int;
	p_caret int;
	next_open_offset int;
	next_close_offset int;
	section_content text;
	after_closer_start int;
	after_closer text;

	-- trimming of standalone section tags
	opener_is_standalone boolean;
	closer_is_standalone boolean;
	final_line_before_opener text;
	final_line_of_content text;

	-- context resolution
	val jsonb;
	istrue boolean;
	rendered text;
	this1 jsonb;
begin
	if template is null then
		return null;
	end if;

	-- data jsonb now always an array (wraps object into [])
	if jsonb_typeof(data) != 'array' then
		data = jsonb_build_array(data);
	end if;

	loop
		tag_pos = regexp_instr(template, tag_pattern, pos, 1, 0);
		if tag_pos = 0 then
			out = out || substr(template, pos);
			exit;
		end if;
		tag_end = regexp_instr(template, tag_pattern, tag_pos, 1, 1);
		tag = substr(template, tag_pos, tag_end - tag_pos);
		before_literal = substr(template, pos, tag_pos - pos);

		-- unescaped: {{{name}}}
		if substr(tag, 1, 3) = '{{{' then
			key = substr(tag, 4, length(tag) - 6);
			out = out || before_literal || o.mustkey(data, key);
			pos = tag_end;
			continue;
		end if;

		-- escaped: {{name}}
		if substr(tag, 3, 1) not in ('#', '^') then
			key = substr(tag, 3, length(tag) - 4);
			out = out || before_literal || o.escape_html(o.mustkey(data, key));
			pos = tag_end;
			continue;
		end if;

		-- section: {{#name}}...{{/name}} or {{^name}}...{{/name}}
		inverted = (substr(tag, 3, 1) = '^');
		key = substr(tag, 4, length(tag) - 5);
		open_hash  = '{{#' || key || '}}';
		open_caret = '{{^' || key || '}}';
		close_tag  = '{{/' || key || '}}';
		text_after_opener = substr(template, tag_end);

		-- find matching closer, minding nested same-key sections
		nesting_level = 1;
		cursor_position = 1;
		matching_close_position = 0;
		loop
			remaining_text = substr(text_after_opener, cursor_position);
			p_hash  = strpos(remaining_text, open_hash);
			p_caret = strpos(remaining_text, open_caret);
			if p_hash > 0 and p_caret > 0 then
				next_open_offset = least(p_hash, p_caret);
			else
				next_open_offset = greatest(p_hash, p_caret);
			end if;
			next_close_offset = strpos(remaining_text, close_tag);

			if next_close_offset = 0 then
				matching_close_position = 0;
				exit;
			end if;

			if next_open_offset > 0 and next_open_offset < next_close_offset then
				nesting_level = nesting_level + 1;
				cursor_position = cursor_position + next_open_offset + length(tag) - 1;
			else
				nesting_level = nesting_level - 1;
				if nesting_level = 0 then
					matching_close_position = cursor_position + next_close_offset - 1;
					exit;
				else
					cursor_position = cursor_position + next_close_offset + length(close_tag) - 1;
				end if;
			end if;
		end loop;

		-- unmatched opener: emit literally and keep scanning
		if matching_close_position = 0 then
			out = out || before_literal || tag;
			pos = tag_end;
			continue;
		end if;

		section_content = substr(text_after_opener, 1, matching_close_position - 1);
		after_closer_start = tag_end + matching_close_position - 1 + length(close_tag);
		after_closer = substr(template, after_closer_start);

		-- check if opener and closer tags are standalone, for whitespace trimming
		final_line_before_opener = regexp_replace(substr(template, 1, tag_pos - 1), '.*[\n\r]', '');
		opener_is_standalone = (final_line_before_opener ~ '^[ \t]*$') and (section_content ~ '^[ \t]*\r?\n');
		final_line_of_content = regexp_replace(section_content, '.*[\n\r]', '');
		closer_is_standalone = (final_line_of_content ~ '^[ \t]*$') and (after_closer ~ '^[ \t]*(\r?\n|$)');

		if opener_is_standalone then
			before_literal = regexp_replace(before_literal, '[ \t]*$', '');
			section_content = regexp_replace(section_content, '^[ \t]*\r?\n', '');
		end if;
		if closer_is_standalone then
			section_content = regexp_replace(section_content, '[ \t]*$', '');
			pos = after_closer_start + coalesce(length((regexp_match(after_closer, '^[ \t]*(?:\r?\n)?'))[1]), 0);
		else
			pos = after_closer_start;
		end if;

		-- given key, get value from data json stack
		val = o.mustkeyj(data, key);

		-- is val Mustache-truthy? (not one of these falseys)
		istrue = not (
			(val is null)
			or (jsonb_typeof(val) = 'null')
			or (jsonb_typeof(val) = 'boolean' and not (val::text::boolean))
			or (jsonb_typeof(val) = 'array' and jsonb_array_length(val) = 0)
		);

		-- render if val is true (or if section is inverted, then if val is false)
		if (istrue and not inverted) or (inverted and not istrue) then
			rendered = '';
			if inverted then
				-- inverted sections render once with current data stack unchanged
				rendered = o.must_template(section_content, data);
			elsif coalesce(jsonb_typeof(val), '') = 'array' then
				-- if array, content has nested section with same key? ({{#items}}{{#items}}{{/items}}{{/items}})
				if strpos(section_content, open_hash) > 0 then
					-- render once without iterating here. let inner recursive call handle iteration
					rendered = o.must_template(section_content, data);
				else
					-- iterate & for each element, push onto data stack and render content
					for this1 in select value from jsonb_array_elements(val) loop
						rendered = rendered || o.must_template(
							section_content,
							data || jsonb_build_array(this1)
						);
					end loop;
				end if;
			elsif val is not null then -- must be object, scalar, or true
				-- push onto data stack and render once
				rendered = o.must_template(
					section_content,
					data || jsonb_build_array(val)
				);
			end if;
			out = out || before_literal || rendered;
		else
			out = out || before_literal;
		end if;
	end loop;

	return out;
end;
$$ language plpgsql immutable;
