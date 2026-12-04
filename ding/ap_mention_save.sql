create function ding.ap_mention_save(_refs_id integer, _userid text, _message text, _apub text, out saved boolean) as $$
begin
	lock table mentions in share row exclusive mode;
	if exists (select 1 from mentions where apub = $4) then
		saved = true;
	else
		insert into mentions (refs_id, userid, message, apub)
		select $1, $2, $3, $4 where (select count(*) from mentions) < 10000;
		saved = found;
	end if;
end;
$$ language plpgsql;
