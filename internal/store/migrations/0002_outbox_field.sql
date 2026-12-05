-- Field writes converge (DESIGN §1): a row that sets a mirrored field (a label group, a board
-- field) names it, so that a newer row for the same field of the same issue supersedes it.
alter table outbox add column field text;
create index outbox_field on outbox (order_key, field, id) where field is not null;

select secure_tables();
