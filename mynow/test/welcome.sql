insert into templates(code, template) values ('mynow-wrap', '<html>{{{core}}}</html>');
insert into templates(code, template) values ('mynow-authform', '{{message}} form');
insert into templates(code, template) values ('mynow-welcome', '{{name}} form t={{temp}} p={{person_id}}');

insert into people (id, name) values (1, 'Person A');
insert into now_pages (person_id, long) values (1, 'https://a.com/now');
insert into temps(temp, person_id) values ('abcdefghijklmnop', 1);
insert into logins (cookie, person_id) values ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 1);

insert into people (id, name) values (2, 'No Now Page');
insert into temps(temp, person_id) values ('bbbbbbbbbbbbbbbb', 2);

insert into temps(temp, new_name, new_email) values ('cccccccccccccccc', 'New Person', 'new@example.com');

insert into people (id, name) values (3, 'Expired Temp');
insert into now_pages (person_id, long) values (3, 'https://c.com/now');
insert into temps(temp, person_id, expires) values ('dddddddddddddddd', 3, now() - interval '1 hour');

select plan(13);

select is(head, e'303\r\nLocation: /'),
	is(body, null, 'has cookie already')
from mynow.welcome('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'abcdefghijklmnop');

select is(head, null, 'bad tempcode'),
	is(body, '<html>Let’s email you a new login link form</html>')
from mynow.welcome(null, 'nnnnnnnnnnnnnnnn');

select is(head, null, 'no now_page rejected'),
	is(body, '<html>Let’s email you a new login link form</html>')
from mynow.welcome(null, 'bbbbbbbbbbbbbbbb');

select is(head, null, 'new_email temp rejected'),
	is(body, '<html>Let’s email you a new login link form</html>')
from mynow.welcome(null, 'cccccccccccccccc');

select is(count(*)::integer, 3, 'did not create people row') from people;

select is(head, null, 'expired temp rejected'),
	is(body, '<html>Let’s email you a new login link form</html>')
from mynow.welcome(null, 'dddddddddddddddd');

select is(head, null, 'good'),
	is(body, '<html>Person A form t=abcdefghijklmnop p=1</html>')
from mynow.welcome(null, 'abcdefghijklmnop');

