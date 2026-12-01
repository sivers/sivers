select plan(11);

select is(o.clean_url(e'\r\n\t  sivers \t\r.\n com '), 'https://sivers.com');
select is(o.clean_url('book.com'), 'https://book.com');
select is(o.clean_url('http://scripting.com.'), 'http://scripting.com');
select is(o.clean_url('HTTPS://Example.COM/Now'), 'https://Example.COM/Now', 'normalizes scheme case');
select is(o.clean_url('HTTP://Example.COM/Now'), 'http://Example.COM/Now', 'normalizes http scheme case');
select is(o.clean_url('<https://example.com/now>'), 'https://example.com/now', 'strips angle brackets');
select is(o.clean_url('https://example.com/now" onclick="alert(1)'), 'https://example.com/nowonclick=alert(1)', 'strips quotes and spaces');
select is(o.clean_url('https://example.com/{{x}}|a^b`c\d'), 'https://example.com/xabcd', 'strips braces, pipe, caret, backtick, backslash');
select is(o.clean_url(e'https://a\x07\x1b.com/\u007f\u009bnow\u00a0'), 'https://a.com/now', 'strips C0, DEL, C1 controls and NBSP');
select is(o.clean_url(e'https://a.com/\u200b\u202e\u2028\u2029\u2066now\u2069\ufeffé'), 'https://a.com/now', 'strips zero-width, line breaks, bidi, non-ASCII');
select is(o.clean_url('https://example.com:8080/a_b~c/What+I''m@doing?x=1&y[]=2,3;4!$&()*%20#now'), 'https://example.com:8080/a_b~c/What+I''m@doing?x=1&y[]=2,3;4!$&()*%20#now', 'preserves all RFC 3986 URL characters');

