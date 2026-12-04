insert into followers (actor) select 'actor' || n from generate_series(1, 9999) n;

select plan(5);

select is(saved, true, 'admit the last follower') from ding.ap_follower_save('last', 'old');
select is(saved, false, 'reject a new follower at capacity') from ding.ap_follower_save('extra', 'other');
select is(saved, true, 'refresh an existing follower at capacity') from ding.ap_follower_save('last', 'new');
select is(inbox, 'new', 'store the new inbox') from followers where actor = 'last';
select is(count(*)::integer, 10000, 'stay at capacity') from followers;
