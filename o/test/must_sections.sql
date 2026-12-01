select plan(6);

-- this is really tested inside must_template.sql

select is(o.must_sections('{{#person}}{{name}}{{/person}}', '[{"person":{"name":"Derek"}}]'::jsonb, false), 'Derek');
select is(o.must_sections('{{^person}}no people{{/person}}', '[]'::jsonb, true), 'no people');

select is(
	o.must_sections('{{#a}}{{{x}}}{{/a}}', '[{"a":true,"x":"{{#a}}{{{x}}}{{/a}}"}]'::jsonb, false),
	'{{#a}}{{{x}}}{{/a}}',
	'self-referential section tag in unescaped output does not loop');

select is(
	o.must_sections('{{#a}}{{{x}}}{{/a}} {{#b}}ok{{/b}}', '[{"a":true,"x":"{{#b}}INJECTED{{/b}}","b":true}]'::jsonb, false),
	'{{#b}}INJECTED{{/b}} ok',
	'rendered output not re-scanned; following section still rendered');

select is(
	o.must_sections('{{^a}}{{{x}}}{{/a}} {{^b}}ok{{/b}}', '[{"x":"{{^a}}{{{x}}}{{/a}}"}]'::jsonb, true),
	'{{^a}}{{{x}}}{{/a}} ok',
	'inverted section output not re-scanned; following inverted section still rendered');

select is(
	o.must_sections('{{#unclosed}} {{#b}}ok{{/b}}', '[{"b":true}]'::jsonb, false),
	'{{#unclosed}} ok',
	'unmatched opener skipped without breaking later sections');
