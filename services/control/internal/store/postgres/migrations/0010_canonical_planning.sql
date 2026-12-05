CREATE TABLE atg_plan_lifecycles (
    tenant_id TEXT NOT NULL CHECK (tenant_id ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    run_id TEXT NOT NULL UNIQUE REFERENCES atg_canonical_admissions(run_id),
    revision BIGINT NOT NULL CHECK (revision >= 1),
    current_plan_id TEXT,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, run_id),
    CHECK (updated_at >= created_at)
);

CREATE TABLE atg_canonical_plans (
    tenant_id TEXT NOT NULL,
    plan_id TEXT NOT NULL CHECK (plan_id ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    run_id TEXT NOT NULL,
    plan_revision BIGINT NOT NULL CHECK (plan_revision >= 1),
    status TEXT NOT NULL CHECK (status IN ('draft', 'approved', 'rejected', 'superseded')),
    lifecycle_revision BIGINT NOT NULL CHECK (lifecycle_revision >= 1),
    plan_artifact_digest TEXT NOT NULL CHECK (plan_artifact_digest ~ '^sha256:[A-Fa-f0-9]{64}$'),
    idempotency_key TEXT NOT NULL CHECK (idempotency_key ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    request_digest TEXT NOT NULL CHECK (request_digest ~ '^sha256:[A-Fa-f0-9]{64}$'),
    record_json JSONB NOT NULL,
    plan_artifact_bytes BYTEA NOT NULL CHECK (octet_length(plan_artifact_bytes) <= 131072),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, plan_id),
    UNIQUE (run_id, plan_revision),
    UNIQUE (tenant_id, idempotency_key),
    FOREIGN KEY (tenant_id, run_id) REFERENCES atg_plan_lifecycles(tenant_id, run_id),
    CHECK (updated_at >= created_at),
    CHECK (record_json ->> 'tenant_id' = tenant_id),
    CHECK (record_json -> 'plan' ->> 'plan_id' = plan_id),
    CHECK (record_json -> 'plan' ->> 'run_id' = run_id),
    CHECK (record_json -> 'plan' ->> 'plan_revision' = plan_revision::TEXT),
    CHECK (record_json -> 'plan' ->> 'status' = status),
    CHECK (record_json -> 'plan' ->> 'provenance_ref' = record_json -> 'provenance' ->> 'provenance_id'),
    CHECK (record_json -> 'provenance' ->> 'run_id' = run_id),
    CHECK (record_json -> 'plan_artifact' ->> 'digest' = plan_artifact_digest),
    CHECK (record_json -> 'checkpoint' ->> 'run_id' = run_id),
    CHECK (record_json -> 'checkpoint' -> 'reviewed_artifact' ->> 'digest' = plan_artifact_digest)
);

CREATE TABLE atg_canonical_feedback (
    tenant_id TEXT NOT NULL CHECK (tenant_id ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    feedback_id TEXT NOT NULL CHECK (feedback_id ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    run_id TEXT NOT NULL,
    plan_id TEXT NOT NULL,
    feedback_digest TEXT NOT NULL CHECK (feedback_digest ~ '^sha256:[A-Fa-f0-9]{64}$'),
    successor_plan_id TEXT NOT NULL,
    feedback_json JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, feedback_id),
    FOREIGN KEY (tenant_id, plan_id) REFERENCES atg_canonical_plans(tenant_id, plan_id),
    FOREIGN KEY (tenant_id, successor_plan_id) REFERENCES atg_canonical_plans(tenant_id, plan_id),
    CHECK (feedback_json ->> 'feedback_id' = feedback_id),
    CHECK (feedback_json ->> 'run_id' = run_id),
    CHECK (feedback_json ->> 'plan_id' = plan_id),
    CHECK (feedback_json ->> 'resolution' = 'applied')
);

CREATE TABLE atg_plan_events (
    run_id TEXT NOT NULL REFERENCES atg_plan_lifecycles(run_id),
    event_id TEXT NOT NULL CHECK (event_id ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    expected_revision BIGINT NOT NULL CHECK (expected_revision >= 0),
    revision BIGINT NOT NULL CHECK (revision = expected_revision + 1),
    event_type TEXT NOT NULL CHECK (event_type IN ('admit', 'plan_submitted', 'checkpoint_created', 'decision_recorded', 'return_to_plan')),
    payload_digest TEXT NOT NULL CHECK (payload_digest ~ '^sha256:[A-Fa-f0-9]{64}$'),
    payload_bytes BYTEA NOT NULL CHECK (octet_length(payload_bytes) <= 65536),
    occurred_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (run_id, event_id),
    UNIQUE (run_id, revision)
);

CREATE INDEX atg_canonical_plans_run_revision_idx
    ON atg_canonical_plans (tenant_id, run_id, plan_revision DESC);
