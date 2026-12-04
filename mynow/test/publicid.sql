insert into people (id, name) values (1, 'al');
insert into now_pages (person_id, long) values (1, 'https://al.com/now');
insert into logins (cookie, person_id) values ('abcdefghijklmnopqrstuvwxyz012345', 1);
insert into now_profiles (id, public_id) values (1, 'PUBa');

insert into people (id, name) values (2, 'no now page');
insert into logins (cookie, person_id) values ('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 2);
insert into now_profiles (id, public_id) values (2, 'PUBb');

insert into people (id, name) values (3, 'expired login');
insert into now_pages (person_id, long) values (3, 'https://exp.com/now');
insert into logins (cookie, person_id, created_at) values ('cccccccccccccccccccccccccccccccc', 3, current_date - 8);
insert into now_profiles (id, public_id) values (3, 'PUBc');

select plan(5);

select is(mynow.publicid(null), null, 'no cookie');
select is(mynow.publicid('dddXdddXdddXdddXdddXdddXdddXdddd'), null, 'bad cookie');
select is(mynow.publicid('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'), null, 'no now_page denied');
select is(mynow.publicid('cccccccccccccccccccccccccccccccc'), null, 'expired login denied');
select is(mynow.publicid('abcdefghijklmnopqrstuvwxyz012345'), 'PUBa', 'valid');
