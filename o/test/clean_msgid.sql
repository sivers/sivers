select plan(6);

select is(o.clean_msgid('<AbC.123@Example.COM>'), 'AbC.123@Example.COM', 'strips angle brackets, keeps case');
select is(o.clean_msgid(e'  id@x.com\r\nBcc: evil@x.com\t '), 'id@x.comBcc:evil@x.com', 'strips whitespace and newlines');
select is(o.clean_msgid(e'a\x07\x1b@b\u007f\u009b.com'), 'a@b.com', 'strips C0, DEL, C1 controls');
select is(o.clean_msgid(e'a\u0085@b\u2028.\u2029com'), 'a@b.com', 'strips Unicode line breaks');
select is(o.clean_msgid(e'a\u202e@b\u2066.com\u2069'), 'a@b.com', 'strips bidi overrides');
select is(o.clean_msgid(' <>  '), null, 'empty becomes null');
