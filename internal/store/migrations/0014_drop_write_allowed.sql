-- The write scope is now a condition embedded in each query (store.WriteAllowedSQL): as a function
-- it ran once per row, each JIT-compiled on a database never analyzed, which stalled claim_next.
drop function write_allowed(text, int);
