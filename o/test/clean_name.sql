select plan(7);

select is(o.clean_name('  A      B '), 'A B');
select is(o.clean_name(e'\r\n\t  A \t\r\n B '), 'A B');
select is(o.clean_name(' A <script><alert>"gotcha"</alert></script> B '), 'A "gotcha" B');
select is(o.clean_name(e'A\x07\x1bB\u007f\u009bC'), 'ABC', 'strips C0, DEL, C1 controls');
select is(o.clean_name(e'A\u0085B\u2028C\u2029D'), 'A B C D', 'replaces Unicode line breaks with space');
select is(o.clean_name(e'A\u202eB\u2066C\u2069D'), 'ABCD', 'strips bidi overrides');
select is(o.clean_name(' A <img src=x onerror=alert(1)'), 'A img src=x onerror=alert(1)', 'strips stray angle brackets');
