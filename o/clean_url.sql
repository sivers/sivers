-- keep only RFC 3986 valid ASCII URL characters (strips whitespace, controls,
-- bidi overrides, non-ASCII, quotes, angle brackets, braces, etc.)
create function o.clean_url(_url text, out url text) as $$
begin
	-- remove all characters not valid in a URL (RFC 3986)
	url = regexp_replace($1, '[^A-Za-z0-9._~:/?#\[\]@!$&''()*+,;=%-]', '', 'g');
	-- lowercase http:// or https:// scheme, or add https:// if missing
	if url ~* '^http://' then
		url = 'http://' || substr(url, 8);
	elsif url ~* '^https://' then
		url = 'https://' || substr(url, 9);
	else
		url = 'https://' || url;
	end if;
	-- strip trailing "." often found in email body
	-- ("My website is sivers.com. Check it out.")
	if right(url, 1) = '.' then
		url = left(url, length(url) - 1);
	end if;
end
$$ language plpgsql immutable strict parallel safe;

