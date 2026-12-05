-- NULL means no successful branch observation yet; an empty SHA means a missing branch.
alter table claims add column branch_tip_sha text;
