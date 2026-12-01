select plan(6);

select is(o.clean_email('  A@B.CoM '), 'a@b.com');
select is(o.clean_email(e'\r\n\t  A@B.CoM \t\r\n'), 'a@b.com');
select is(o.clean_email('<THIS@th.at>'), 'this@th.at');
select is(o.clean_email(e'a\x07\x1b@b\u007f\u009b.com'), 'a@b.com', 'strips C0, DEL, C1 controls');
select is(o.clean_email(e'a\u0085@b\u2028.\u2029com'), 'a@b.com', 'strips Unicode line breaks');
select is(o.clean_email(e'a\u202e@b\u2066.com\u2069'), 'a@b.com', 'strips bidi overrides');
