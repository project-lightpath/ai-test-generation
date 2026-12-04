CREATE TABLE execution_quality_decisions (
    quality_id TEXT PRIMARY KEY,
    pair_id TEXT NOT NULL REFERENCES execution_pairs(pair_id),
    run_id TEXT NOT NULL,
    evaluated_revision BIGINT NOT NULL CHECK (evaluated_revision >= 1),
    decision_revision BIGINT NOT NULL CHECK (decision_revision >= 1),
    base_task_revision BIGINT NOT NULL CHECK (base_task_revision >= 1),
    candidate_task_revision BIGINT NOT NULL CHECK (candidate_task_revision >= 1),
    input_digest TEXT NOT NULL,
    result_digest TEXT NOT NULL,
    result_bytes BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE (pair_id, input_digest),
    UNIQUE (pair_id, decision_revision)
);

CREATE TABLE execution_quality_idempotency (
    pair_id TEXT NOT NULL REFERENCES execution_pairs(pair_id),
    idempotency_key TEXT NOT NULL,
    input_digest TEXT NOT NULL,
    quality_id TEXT NOT NULL REFERENCES execution_quality_decisions(quality_id),
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pair_id, idempotency_key)
);

CREATE TABLE execution_quality_events (
    event_id TEXT PRIMARY KEY,
    pair_id TEXT NOT NULL REFERENCES execution_pairs(pair_id),
    evaluated_run_revision BIGINT NOT NULL CHECK (evaluated_run_revision >= 1),
    decision_revision BIGINT NOT NULL CHECK (decision_revision >= 1),
    event_type TEXT NOT NULL CHECK (event_type = 'quality_evaluated'),
    payload_digest TEXT NOT NULL,
    payload_bytes BYTEA NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL,
    UNIQUE (pair_id, decision_revision)
);
