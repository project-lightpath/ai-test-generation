ALTER TABLE development_test_generation_runs
    ADD COLUMN review_expires_at TIMESTAMPTZ;

UPDATE development_test_generation_runs
SET review_expires_at = (convert_from(state_bytes, 'UTF8')::jsonb -> 'checkpoint' ->> 'expires_at')::timestamptz
WHERE status = 'waiting_review';

ALTER TABLE development_test_generation_runs
    ADD CONSTRAINT development_test_generation_runs_review_expiry_check
        CHECK ((status = 'waiting_review') = (review_expires_at IS NOT NULL));

CREATE INDEX development_test_generation_runs_review_expiry_idx
    ON development_test_generation_runs(review_expires_at, created_at, run_id)
    WHERE status = 'waiting_review';
