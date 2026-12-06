-- +goose Up
-- Every outbox entry is inserted, claimed, published and deleted within
-- minutes, so the table is small but churns: each entry leaves dead row
-- versions and dead entries in the pending index behind, and FetchPending
-- reads past those on every claim until vacuum removes them.
--
-- The default triggers vacuum after 20% of the table is dead
-- (autovacuum_vacuum_scale_factor 0.2): rare on a large table, and
-- meaningless on one whose size swings with the backlog. A fixed count of
-- a thousand dead rows (a few hundred entries: claim, publish and delete
-- each leave one) vacuums the table whatever its size, and analyze keeps
-- the planner's picture of the pending set as current. Without a cost
-- delay a run on this small table ends in one go instead of sleeping
-- between pages while the dead entries pile up. The same holds after an
-- outage backlog: the vacuum that follows its drain runs unthrottled too,
-- with the I/O that takes from other queries on the database.
ALTER TABLE outbox_entries SET (
    autovacuum_vacuum_scale_factor = 0,
    autovacuum_vacuum_threshold = 1000,
    autovacuum_analyze_scale_factor = 0,
    autovacuum_analyze_threshold = 1000,
    autovacuum_vacuum_cost_delay = 0
);

-- +goose Down
ALTER TABLE outbox_entries RESET (
    autovacuum_vacuum_scale_factor,
    autovacuum_vacuum_threshold,
    autovacuum_analyze_scale_factor,
    autovacuum_analyze_threshold,
    autovacuum_vacuum_cost_delay
);
