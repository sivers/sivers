insert into people (id, name) values (1, 'Person A');
insert into now_pages (person_id, long) values (1, 'https://a.com/now');
insert into temps(temp, person_id) values ('abcdefghijklmnop', 1);
insert into logins (cookie, person_id, created_at) values ('abcdefghijklmnopqrstuvwxyz012345', 1, current_date - 10);

insert into people (id, name) values (2, 'No Now Page');
insert into temps(temp, person_id) values ('bbbbbbbbbbbbbbbb', 2);

insert into people (id, name) values (3, 'Expired Temp');
insert into now_pages (person_id, long) values (3, 'https://c.com/now');
insert into temps(temp, person_id, expires) values ('cccccccccccccccc', 3, now() - interval '1 hour');

select plan(17);

select is(head, e'303\r\nLocation: /f'),
	is(body, null, 'wrong tempcode')
from mynow.login('XXXdefghijklXXXX', 1);

select is(head, e'303\r\nLocation: /f'),
	is(body, null, 'right tempcode wrong person_id')
from mynow.login('abcdefghijklmnop', 2);

select is(head, e'303\r\nLocation: /f'),
	is(body, null, 'no now_page rejected')
from mynow.login('bbbbbbbbbbbbbbbb', 2);

select is(count(*)::integer, 1, 'other app temp not deleted') from temps where person_id = 2;
select is(count(*)::integer, 0, 'no login created for non-now person') from logins where person_id = 2;

select is(head, e'303\r\nLocation: /f'),
	is(body, null, 'expired temp rejected')
from mynow.login('cccccccccccccccc', 3);

select ok(head ~ e'^303\\r\\nSet-Cookie: ok=[0-9A-Za-z]{32}; Path=/; Secure; HttpOnly; SameSite=Strict; Max-Age=604800\\r\\nLocation: /$', 'sets rotated cookie'),
	isnt(head, e'303\r\nSet-Cookie: ok=abcdefghijklmnopqrstuvwxyz012345; Path=/; Secure; HttpOnly; SameSite=Strict; Max-Age=604800\r\nLocation: /', 'cookie rotated'),
	is(body, null)
from mynow.login('abcdefghijklmnop', 1);

select isnt(cookie, 'abcdefghijklmnopqrstuvwxyz012345', 'db cookie rotated'),
	is(created_at, current_date, 'created_at refreshed')
from logins where person_id = 1;

select is(head, e'303\r\nLocation: /f'),
	is(body, null, 'only works once')
from mynow.login('abcdefghijklmnop', 1);

