select plan(3);

select is(o.escape_html('<a "thing">me & you</a>'), '&lt;a &quot;thing&quot;&gt;me &amp; you&lt;/a&gt;');
select is(o.escape_html('it''s {a} {{b}}'), 'it&#39;s &#123;a&#125; &#123;&#123;b&#125;&#125;');
select is(o.escape_html(null), null);
