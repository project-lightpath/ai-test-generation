CREATE TABLE execution_attempt_provider_stages (
    attempt_id TEXT PRIMARY KEY REFERENCES execution_attempts(attempt_id) ON DELETE CASCADE,
    submission_token TEXT NOT NULL,
    task_spec_digest TEXT NOT NULL,
    provider_job_id TEXT NOT NULL,
    state_version BIGINT NOT NULL CHECK (state_version >= 1),
    state_bytes BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX execution_attempt_provider_stages_job_idx
    ON execution_attempt_provider_stages (provider_job_id);
