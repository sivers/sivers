-- delete '<', '>', whitespace, control characters, and bidi overrides; empty becomes null
create function o.clean_msgid(_msgid text, out msgid text) as $$
	select nullif(regexp_replace($1, '[<>\s\u0001-\u001f\u007f-\u009f\u2028\u2029\u202a-\u202e\u2066-\u2069]', '', 'g'), '');
$$ language sql immutable strict parallel safe;
