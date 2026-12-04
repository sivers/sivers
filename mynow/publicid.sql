-- given a cookie return their profile's public_id (for URL)
-- or none if not found, of course
create function mynow.publicid(kk char(32)) returns char(4) as $$
	select now_profiles.public_id
	from now_profiles
	where now_profiles.id = mynow.auth($1);
$$ language sql stable;

