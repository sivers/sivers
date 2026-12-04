insert into people (id, name) values (1, 'Person A');
insert into ats (email, person_id) values ('a@a.com', 1);
insert into temps(temp, person_id) values ('abcdefghijklmnop', 1);
insert into logins (cookie, person_id) values ('abcdefghijklmnopqrstuvwxyz012345', 1);

insert into people (id, name) values (2, 'Expired');
insert into temps(temp, person_id, expires) values ('expiredtempcode1', 2, now() - interval '1 second');

select plan(11);

select is(2, count(*)::integer) from temps;

select is(person_id, null, 'expired temp rejected'),
	is(cookie, null)
from o.temp_use('expiredtempcode1', 2);

select is(person_id, 1),
	is(length(cookie), 32),
	isnt(cookie, 'abcdefghijklmnopqrstuvwxyz012345', 'cookie rotated')
from o.temp_use('abcdefghijklmnop', 1);

select is(1, count(*)::integer) from temps;

select is(person_id, null, 'only works once'),
	is(cookie, null)
from o.temp_use('abcdefghijklmnop', 1);

select is(person_id, null, 'wrong tempcode'),
	is(cookie, null)
from o.temp_use('XbXdXfXhXjXlXnXZ', 9);

