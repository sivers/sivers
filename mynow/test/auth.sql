insert into people (id, name) values (1, 'Yes Now Page');
insert into logins (person_id, cookie) values (1, 'abcdefghijklmnopqrstuvwxyzABCDEF');
insert into now_pages (person_id, long) values (1, 'https://yes.com/now');

insert into people (id, name) values (2, 'No Now Page');
insert into logins (person_id, cookie) values (2, 'qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq');

insert into people (id, name) values (3, 'Boundary 7d');
insert into logins (person_id, cookie, created_at) values (3, 'cccccccccccccccccccccccccccccccc', current_date - 7);
insert into now_pages (person_id, long) values (3, 'https://seven.com/now');

insert into people (id, name) values (4, 'Expired 8d');
insert into logins (person_id, cookie, created_at) values (4, 'dddddddddddddddddddddddddddddddd', current_date - 8);
insert into now_pages (person_id, long) values (4, 'https://eight.com/now');

select plan(7);

select is(mynow.auth(null), null, 'no cookie');
select is(mynow.auth('abcdefghijklmnopqrstuvwxyzABCDE'), null, '31 letter not OK');
select is(mynow.auth('abcdefghijklmnopqrstuvwxyzABCDEFG'), null, '33 letter not OK');
select is(mynow.auth('abcdefghijklmnopqrstuvwxyzABCDEF'), 1, 'yes has now page');
select is(mynow.auth('qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq'), null, 'no now page, no auth');
select is(mynow.auth('cccccccccccccccccccccccccccccccc'), 3, '7 days old still valid');
select is(mynow.auth('dddddddddddddddddddddddddddddddd'), null, '8 days old expired');

