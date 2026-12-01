-- inside-out: (last two for Mustache security)
-- & → &amp;
-- ' → &#39;
-- " → &quot;
-- < → &lt;
-- > → &gt;
-- { → &#123;
-- } → &#125;
create function o.escape_html(text) returns text as $$
	select replace(replace(replace(replace(replace(replace(replace($1, '&', '&amp;'), '''', '&#39;'), '"', '&quot;'), '<', '&lt;'), '>', '&gt;'), '{', '&#123;'), '}', '&#125;');
$$ language sql immutable strict parallel safe;

