select plan(6);

select is(o.clean_subject('  Hello   World  '), 'Hello   World', 'trims ends, keeps internal spaces');
select is(o.clean_subject(e'Re: Hi\r\nBcc: evil@x.com\t\v\f'), 'Re: Hi Bcc: evil@x.com', 'replaces tabs and newlines with space');
select is(o.clean_subject('Re: <div> tag'), 'Re: <div> tag', 'preserves angle brackets');
select is(o.clean_subject(e'A\x07\x1bB\u007f\u009bC'), 'ABC', 'strips C0, DEL, C1 controls');
select is(o.clean_subject(e'A\u0085B\u2028C\u2029D'), 'A B C D', 'replaces Unicode line breaks with space');
select is(o.clean_subject(e'A\u202eB\u2066C\u2069D'), 'ABCD', 'strips bidi overrides');
