-- create random 32 char in logins table, for use in giving client cookie
create function o.login(_pid integer, out cookie char(32)) as $$
	insert into logins (person_id)
	values ($1)
	on conflict (person_id) do update
	set cookie = default,
		created_at = default
	returning logins.cookie;
$$ language sql;
