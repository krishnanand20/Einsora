-- Fallback placement (ADR-0010, ADR-0037): a workload can run on another class, or another machine,
-- each time it's admitted. Every timeline event now records the attempt and placement the workload
-- had then, and usage is accounted per attempt, so an hour split between two placements is two
-- records, each for what actually ran (rule 10). Events from before have no attempt (NULL), and
-- records from before are attempt 0: metering reads both as attempt 0, so nothing is counted twice.

-- +goose Up
ALTER TABLE workload_events ADD COLUMN attempt bigint CHECK (attempt >= 0),
    ADD COLUMN placed_class text, ADD COLUMN machine_id uuid;
ALTER TABLE usage_records ADD COLUMN attempt bigint NOT NULL DEFAULT 0 CHECK (attempt >= 0);
ALTER TABLE usage_records DROP CONSTRAINT usage_records_pkey, ADD PRIMARY KEY (workload_id, period_start, attempt);

-- +goose Down
-- Fails if an hour was split between attempts: the old key allows one record per workload-hour.
ALTER TABLE usage_records DROP CONSTRAINT usage_records_pkey, ADD PRIMARY KEY (workload_id, period_start);
ALTER TABLE usage_records DROP COLUMN attempt;
ALTER TABLE workload_events DROP COLUMN machine_id, DROP COLUMN placed_class, DROP COLUMN attempt;
