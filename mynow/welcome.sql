create function mynow.welcome(kk char(32), _tempcode char(16),
	out head text, out body text) as $$
declare
	pid integer;
	data jsonb;
begin
	-- reverse auth: if valid login cookie, go logged-in home, not here
	pid = mynow.auth($1);
	if pid is not null then
		head = e'303\r\nLocation: /';
		return;
	end if;
	-- tempcode was emailed. must belong to someone with a now_page
	select to_jsonb(r) into data
	from (
		select t.person_id, t.name, t.email, t.temp
		from o.temp_get_only($2) t
		where exists (
			select 1 from now_pages
			where now_pages.person_id = t.person_id
		)
	) r;
	if data is null then
		body = o.template('mynow-wrap', 'mynow-authform', jsonb_build_object('message', 'Let’s email you a new login link'));
	else
		body = o.template('mynow-wrap', 'mynow-welcome', data);
	end if;
end;
$$ language plpgsql;

