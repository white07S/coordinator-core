-- One row per measurement: two leaders for a moment could otherwise both insert the same
-- reading. The recorder inserts with `on conflict do nothing`.
delete from usage_readings a using usage_readings b
 where a.provider = b.provider and a.window_name = b.window_name and a.measured_at = b.measured_at and a.id > b.id;
create unique index usage_readings_once on usage_readings (provider, window_name, measured_at);
