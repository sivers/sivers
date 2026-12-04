create function me.comment_post(_formdata jsonb,
	out head text, out body text) as $$
declare
	_email text;
	_comment text;
	_uri text;
	pid integer;
	pname text;
begin
	-- clean email: lowercase and no whitespace
	_email = o.clean_email($1->>'email');
	-- clean comment: remove \r and all tags, then stray angle brackets,
	-- control chars, zero-width, and bidi overrides (same classes as o.clean_name)
	_comment = btrim(regexp_replace(
		regexp_replace(replace($1->>'comment', e'\r', ''), '</?[^>]+?>', '', 'g'),
		'[<>\u0001-\u0008\u000e-\u001f\u007f-\u0084\u0086-\u009f\u200b-\u200f\u202a-\u202e\u2066-\u2069]', '', 'g'));
	if _comment is null or length(_comment) = 0 then
		head = e'303\r\nLocation: /thanks';
		return;
	end if;

	-- If form submitted URI not in my URIs, stop now
	_uri = $1->>'uri';
	perform 1 from articles where uri = _uri;
	if not found then
		head = e'303\r\nLocation: /thanks';
		return;
	end if;

	-- Email address known?
	select person_id into pid from ats where email = _email;
	if pid is null then
		-- NO! UNKNOWN. Show email and comment, telling to contact me
		body = o.template('me-wrap', 'me-commentno', jsonb_build_object(
			'uri', _uri,
			'email', _email,
			'comment', _comment
		));
	else
		-- YES! KNOWN - but IS COMMENT A DUPE?
		perform 1 from comments
		where person_id = pid
		and uri = _uri
		and comment = _comment;
		if found then -- it's a dupe! redirect to that URL
			head = (e'303\r\nLocation: /' || _uri);
			return;
		else -- not a dupe! finally OK TO POST
			-- log
			update ats set used = now() where email = _email;
			perform o.iplog(pid, ($1->>'ip')::inet);

			-- "greeting" = usually their first name
			select greeting into pname from people where id = pid;

			-- new comment sends notify, so ding rewrites the article page
			insert into comments (person_id, uri, name, email, comment)
			values (pid, _uri, pname, _email, _comment);

			-- show thanks. link to article, articles, contact, home.
			body = o.template('me-wrap', 'me-commentpost', jsonb_build_object('uri', _uri, 'name', pname));
		end if;
	end if;
end;
$$ language plpgsql;

