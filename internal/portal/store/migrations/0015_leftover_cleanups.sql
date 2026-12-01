-- Deleting replicas a plan no longer replicates, with their disks'
-- snapshots (docs/design/removed-guests.md, section 5). Same columns as
-- failovers.
CREATE TABLE leftover_cleanups (
    id         TEXT PRIMARY KEY,
    plan_id    TEXT NOT NULL REFERENCES plans (id) ON DELETE CASCADE,
    active     INTEGER NOT NULL,        -- Whether the cleanup still needs the runner.
    data       BLOB NOT NULL,           -- Protobuf-encoded ezdr.portal.v1.DataCleanup.
    next_step  INTEGER NOT NULL DEFAULT 0,
    started_at INTEGER NOT NULL
);
CREATE INDEX leftover_cleanups_plan ON leftover_cleanups (plan_id, started_at);
