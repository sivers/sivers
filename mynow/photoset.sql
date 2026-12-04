-- Router tells PostgreSQL it has the photo uploaded for this cookie
-- PG updates photo=yes for this cookie's profile,
-- and returns public_id code so Router knows how to name the file
create function mynow.photoset(kk char(32), out code char(4)) as $$
declare
	pid integer;
begin
	pid = mynow.auth($1);
	if pid is not null then
		update now_profiles
		set photo = true
		where id = pid
		returning public_id into code;
	end if;
end;
$$ language plpgsql;
