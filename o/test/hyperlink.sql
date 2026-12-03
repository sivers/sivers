select plan(3);

select is(o.hyperlink(
	'Look: https://example.com/ I like it! And this too: https://another.com/'),
	'Look: <a href="https://example.com/">example.com/</a> I like it! And this too: <a href="https://another.com/">another.com/</a>'
);

select is(o.hyperlink(
	'Look: example.com/ I like it! And this too: another.com'),
	'Look: <a href="https://example.com/">example.com/</a> I like it! And this too: <a href="https://another.com">another.com</a>'
);

select is(o.hyperlink(
	'Look: <https://example.com/> & <img src=x onerror=alert(1)'),
	'Look: &lt;<a href="https://example.com/">example.com/</a>&gt; &amp; &lt;img src=x onerror=alert(1)'
);
