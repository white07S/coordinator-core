-- Removing a provider file invalidates its readings without losing the measurement history.
alter table usage_readings add column cleared boolean not null default false;
