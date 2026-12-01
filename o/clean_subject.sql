-- inside-out:
-- 1. delete non-whitespace control characters and bidi overrides
-- 2. replace tabs, newlines, and Unicode line separators with a single space
-- 3. trim leading and trailing spaces
create function o.clean_subject(_subject text, out subject text) as $$
	select btrim(
		regexp_replace(
			regexp_replace($1, '[\u0001-\u0008\u000e-\u001f\u007f-\u0084\u0086-\u009f\u202a-\u202e\u2066-\u2069]', '', 'g'),
			'[\t\n\v\f\r\u0085\u2028\u2029]+', ' ', 'g'
		)
	);
$$ language sql immutable strict parallel safe;
