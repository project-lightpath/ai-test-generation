CREATE TABLE execution_authorization_audit (
    audit_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    principal_kind TEXT NOT NULL,
    principal_id TEXT NOT NULL,
    principal_version TEXT NOT NULL,
    principal_digest TEXT NOT NULL,
    principal_role TEXT NOT NULL,
    authorization_ref TEXT NOT NULL,
    permission TEXT NOT NULL,
    resource TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    request_digest TEXT NOT NULL,
    authorized_at TIMESTAMPTZ NOT NULL
);
