-- The head's check runs as read when its review was queued, quoted in the posted review.
alter table reviews add column check_runs jsonb;
