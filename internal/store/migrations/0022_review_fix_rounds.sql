-- Fix rounds: a round has its own token ceiling, counted from the claim's tokens
-- when it began (fix_tokens_from); a round that ended without a push (fix_abandoned_at) starts
-- again only when the owner puts `changes-requested` back after it.
alter table claims add column fix_tokens_from bigint;
alter table claims add column fix_abandoned_at timestamptz;
