-- for Mustache key to get value from JSON stack
create function o.mustkeyj(data jsonb, key text) returns jsonb as $$
declare
	stack_size int = coalesce(jsonb_array_length(data), 0);
	i int;
	frame jsonb;
	path text[];
	val jsonb;
begin
	if stack_size = 0 then
		return null;
	end if;
	-- key="." returns top-of-stack
	if key = '.' then
		return data -> (stack_size - 1);
	end if;
	if strpos(key, '.') = 0 then
		for i in reverse stack_size - 1 .. 0 loop
			val = (data -> i) -> key;
			if val is not null then
				return val;
			end if;
		end loop;
	else
		path = string_to_array(key, '.');
		for i in reverse stack_size - 1 .. 0 loop
			frame = data -> i;
			if jsonb_typeof(frame) = 'object' then
				val = frame #> path;
				if val is not null then
					return val;
				end if;
			end if;
		end loop;
	end if;
	return null;
end;
$$ language plpgsql immutable parallel safe;

create function o.mustkey(data jsonb, key text) returns text as $$
declare
	j jsonb = o.mustkeyj($1, $2);
begin
	if j is not null and jsonb_typeof(j) in ('string', 'number', 'boolean') then
		return j #>> '{}'; -- unquote strings and convert numbers/booleans to text
	end if;
	return '';
end;
$$ language plpgsql immutable parallel safe;
