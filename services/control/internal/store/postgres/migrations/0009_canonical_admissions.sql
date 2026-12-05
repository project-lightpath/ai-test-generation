CREATE TABLE atg_canonical_admissions (
    idempotency_key TEXT PRIMARY KEY CHECK (idempotency_key ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    request_digest TEXT NOT NULL CHECK (request_digest ~ '^sha256:[A-Fa-f0-9]{64}$'),
    request_id TEXT NOT NULL UNIQUE CHECK (request_id ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    run_id TEXT NOT NULL UNIQUE CHECK (run_id ~ '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$'),
    request_json JSONB NOT NULL,
    admission_json JSONB NOT NULL,
    terminal_json JSONB,
    event_json JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CHECK ((admission_json ->> 'status' = 'blocked') = (terminal_json IS NOT NULL)),
    CHECK (request_json ->> 'contract' = 'atg.request'),
    CHECK (request_json ->> 'version' = '1.0'),
    CHECK (request_json ->> 'request_id' = request_id),
    CHECK (request_json ->> 'run_id' = run_id),
    CHECK (request_json ->> 'tenant_id' = admission_json -> 'identities' -> 'tenant' ->> 'id'),
    CHECK (request_json ->> 'authorization_ref' = admission_json -> 'identities' -> 'authorization' ->> 'id'),
    CHECK (admission_json ->> 'request_digest' = request_digest),
    CHECK (admission_json ->> 'contract' = 'atg.run_admission'),
    CHECK (admission_json ->> 'version' = '1.0'),
    CHECK (terminal_json IS NULL OR (
        terminal_json ->> 'contract' = 'atg.run_terminal' AND
        terminal_json ->> 'version' = '1.0' AND
        terminal_json ->> 'request_id' = request_id AND
        terminal_json ->> 'run_id' = run_id AND
        terminal_json ->> 'admission_id' = admission_json ->> 'admission_id' AND
        terminal_json ->> 'request_digest' = request_digest AND
        terminal_json ->> 'status' = admission_json ->> 'status'
    )),
    CHECK (event_json ->> 'run_id' = run_id),
    CHECK (event_json ->> 'expected_revision' = '0'),
    CHECK ((admission_json ->> 'status' = 'blocked') = (event_json ->> 'event_type' = 'admission_blocked'))
);
