insert into mentions (message) select 'filler' from generate_series(1, 9999);
insert into tweets (id, message) values (1, 'tweet');

select plan(6);

select is(saved, true, 'admit the last mention') from ding.ap_mention_save(1, 'actor', 'original', 'note');
select is(saved, false, 'reject a new mention at capacity') from ding.ap_mention_save(null, 'actor', 'extra', 'other');
select is(saved, true, 'accept replay at capacity') from ding.ap_mention_save(null, 'actor', 'replayed', 'note');
select is(message, 'original', 'preserve original content'), is(refs_id, 1, 'preserve reply target') from mentions where apub = 'note';
select is(count(*)::integer, 10000, 'stay at capacity') from mentions;
