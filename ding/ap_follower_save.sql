create function ding.ap_follower_save(_actor text, _inbox text, out saved boolean) as $$
begin
	-- Serialize the capacity check with other writers, but not with tweet delivery reads.
	lock table followers in share row exclusive mode;
	update followers set inbox = $2 where actor = $1;
	if not found then
		insert into followers (actor, inbox)
		select $1, $2 where (select count(*) from followers) < 10000;
	end if;
	saved = found;
end;
$$ language plpgsql;
