create function stork.invoice_paid(_invoiceid integer,
	out head text, out body text) as $$
begin
	perform st0re.invoice_id_paid($1, 'internal-paid');
	head = e'303\r\nLocation: /invoice/' || $1;
end;
$$ language plpgsql;

