select plan(32);

insert into people (id, name) values (1, e' \r \n \t  Clean  \n  Me \r \t');
select is(name, 'Clean Me', 'trig_name_clean insert') from people where id = 1;

update people set name = e' \t Mr.\nClean ' where id = 1;
select is(name, 'Mr. Clean', 'trig_name_clean update') from people where id = 1;

insert into ats (person_id, email) values (1, e' \r \n \t  <AA@AA.cOM> \r \t');
select is(email, 'aa@aa.com', 'trig_email_clean insert') from ats where person_id = 1;

update ats set email = e' \t \n <aAa@aAA.NET> ' where person_id = 1;
select is(email, 'aaa@aaa.net', 'trig_email_clean update') from ats where person_id = 1;

insert into urls (person_id, url) values (1, e' \r \n aa.com \t'); 
select is(url, 'https://aa.com', 'trig_url_clean insert') from urls where person_id = 1;

update urls set url = e' \r \n aa.net \t' where person_id = 1; 
select is(url, 'https://aa.net', 'trig_url_clean update') from urls where person_id = 1;

insert into now_pages (id, person_id, long) values (1, 1, e' <https://www.aa.com/now"\u200b\u202e>\r\n ');
select is(long, 'https://www.aa.com/now', 'trig_now_pages_clean insert long'),
	is(short, 'aa.com/now', 'trig_now_pages_clean insert short')
from now_pages where id = 1;

update now_pages set long = e'HTTPS://www.bb.net/now\x07\u00a0<script>' where id = 1;
select is(long, 'https://www.bb.net/nowscript', 'trig_now_pages_clean update long'),
	is(short, 'bb.net/nowscript', 'trig_now_pages_clean update short')
from now_pages where id = 1;

select throws_ok(
	$$insert into now_pages (id, person_id, long) values (2, 1, 'javascript:alert(1.2)')$$,
	'23514', null, 'now_pages.long rejects invalid host'
);

select throws_ok(
	$$update now_pages set short = 'bb.net/<script>' where id = 1$$,
	'23514', null, 'now_pages.short rejects bad chars'
);

insert into utags (person_id, tag) values (1, e'\r\n\t " A@B.CoM " \t\r\n'); 
select is(tag, 'abcom', 'trig_utag_clean insert') from utags where person_id = 1;

update utags set tag = e'沈思问 €10 EUR' where person_id = 1; 
select is(tag, 'eur', 'trig_utag_clean update') from utags where person_id = 1;

insert into temps (temp, new_name, new_email) values ('aaaaaaaaaaaaaaaa', e' Bob\r\nBcc: x ', e' <BOB@X.COM>\r\n ');
select is(new_name, 'Bob Bcc: x', 'trig_temps_clean name insert'),
	is(new_email, 'bob@x.com', 'trig_temps_clean email insert')
from temps where temp = 'aaaaaaaaaaaaaaaa';

update temps set new_name = e'Alice\x07\x1b\nSmith', new_email = e'Alice\x1b@X.COM' where temp = 'aaaaaaaaaaaaaaaa';
select is(new_name, 'Alice Smith', 'trig_temps_clean name update'),
	is(new_email, 'alice@x.com', 'trig_temps_clean email update')
from temps where temp = 'aaaaaaaaaaaaaaaa';

insert into emails (id, category, their_email, their_name, subject, message_id)
values (1, 'test', e' <USER@EX.COM>\r\n ', e' Bob\r\nReply-To: evil ', e' Hi\r\nBcc: evil ', e' <Msg\r\nID@Ex.COM> ');
select is(their_email, 'user@ex.com', 'trig_emails_clean email insert'),
	is(their_name, 'Bob Reply-To: evil', 'trig_emails_clean name insert'),
	is(subject, 'Hi Bcc: evil', 'trig_emails_clean subject insert'),
	is(message_id, 'MsgID@Ex.COM', 'trig_emails_clean msgid insert')
from emails where id = 1;

update emails set their_email = e'U\x07@EX.COM', their_name = e'A\u202eB\u2028C', subject = e'S\x1b\tT', message_id = e'<M\x07@EX.COM>' where id = 1;
select is(their_email, 'u@ex.com', 'trig_emails_clean email update'),
	is(their_name, 'AB C', 'trig_emails_clean name update'),
	is(subject, 'S T', 'trig_emails_clean subject update'),
	is(message_id, 'M@EX.COM', 'trig_emails_clean msgid update')
from emails where id = 1;

insert into lists (id) values (1);
insert into listpeople (list_id, id, email, subject, body)
values (1, e' <1.1\r\n@SIVE.RS> ', e' <AAA@AAA.NET>\r\n ', e' Hi\r\nBcc: evil ', 'body');
select is(id, '1.1@SIVE.RS', 'trig_listpeople_clean id insert'),
	is(email, 'aaa@aaa.net', 'trig_listpeople_clean email insert'),
	is(subject, 'Hi Bcc: evil', 'trig_listpeople_clean subject insert')
from listpeople where list_id = 1;

update listpeople set id = e'<2.2\x07@SIVE.RS>', email = e'AAA\x1b@AAA.NET', subject = e'Sub\u2028Line\x07' where list_id = 1;
select is(id, '2.2@SIVE.RS', 'trig_listpeople_clean id update'),
	is(email, 'aaa@aaa.net', 'trig_listpeople_clean email update'),
	is(subject, 'Sub Line', 'trig_listpeople_clean subject update')
from listpeople where list_id = 1;

