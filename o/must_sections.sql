-- kept for backwards compatibility; o.must_template handles all sections in a single pass
create function o.must_sections(template text, data jsonb, inverted boolean) returns text as $$
	select o.must_template($1, $2);
$$ language sql immutable parallel safe;
