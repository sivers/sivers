insert into people (id, name) values (1, 'Has Photo');
insert into now_pages (person_id, long) values (1, 'https://one.com/now');
insert into now_profiles (id, public_id, photo) values (1, 'PUBi', true);
insert into logins (cookie, person_id) values ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 1);

insert into people (id, name) values (2, 'No Photo');
insert into now_pages (person_id, long) values (2, 'https://two.com/now');
insert into now_profiles (id, public_id, photo) values (2, 'PUBx', false);
insert into logins (cookie, person_id) values ('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 2);

insert into people (id, name) values (3, 'No Now Page');
insert into now_profiles (id, public_id, photo) values (3, 'PUBn', false);
insert into logins (cookie, person_id) values ('cccccccccccccccccccccccccccccccc', 3);

insert into people (id, name) values (4, 'Expired');
insert into now_pages (person_id, long) values (4, 'https://four.com/now');
insert into now_profiles (id, public_id, photo) values (4, 'PUBe', false);
insert into logins (cookie, person_id, created_at) values ('dddddddddddddddddddddddddddddddd', 4, current_date - 8);

select plan(10);

select is(code, null, 'no cookie') from mynow.photoset(null);
select is(code, null, 'bad cookie') from mynow.photoset('dddXdddXdddXdddXdddXdddXdddXdddd');
select is(code, null, 'no now_page denied') from mynow.photoset('cccccccccccccccccccccccccccccccc');
select is(photo, false, 'no now_page unchanged') from now_profiles where id = 3;
select is(code, null, 'expired login denied') from mynow.photoset('dddddddddddddddddddddddddddddddd');
select is(photo, false, 'expired login unchanged') from now_profiles where id = 4;
select is(code, 'PUBi', 'ok') from mynow.photoset('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');
select ok(photo, 'same') from now_profiles where id = 1;
select is(code, 'PUBx', 'ok2') from mynow.photoset('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb');
select ok(photo, 'updated') from now_profiles where id = 2;

