-- The urgent issue a paused claim made way for (in the claim's repository). The paused claim's
-- files are never held against that issue; against any other, until its session is gone.
alter table claims add column paused_for integer;
