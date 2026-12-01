create function stork.invoice_update(_id integer, _nu json,
	out head text, out body text) as $$
begin
	-- short list of columns that must NOT be updated:
	perform o.update_black('invoices', $1, $2, '{id,created,shipcost,total,code}',
	-- long list of columns that should be null instead of '' empty
	'{add2,paydate,shipdate,payinfo,shipinfo,shipname,addr1,addr2,city,state,postcode,country,phone,gift_note}');
	head = e'303\r\nLocation: /invoice/' || $1;
end;
$$ language plpgsql;
