-- inside-out:
-- 1. strip HTML tags
-- 2. delete stray angle brackets, non-whitespace control characters, and bidi overrides
-- 3. replace all whitespace and Unicode line separators with a single space
-- 4. trim leading and trailing spaces
create function o.clean_name(_name text, out name text) as $$
	select btrim(
		regexp_replace(
			regexp_replace(
				regexp_replace($1, '</?[^>]+?>', '', 'g'),
				'[<>\u0001-\u0008\u000e-\u001f\u007f-\u0084\u0086-\u009f\u202a-\u202e\u2066-\u2069]', '', 'g'
			),
			'[\s\u0085\u2028\u2029]+', ' ', 'g'
		)
	);
$$ language sql immutable strict parallel safe;
