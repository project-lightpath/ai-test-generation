DROP INDEX execution_attempts_due_idx;
CREATE INDEX execution_attempts_due_idx
    ON execution_attempts (next_action_at, lease_expires_at)
    WHERE status IN ('prepared', 'submission_unknown', 'submitted', 'running', 'outcome_unknown', 'cancel_requested', 'completed');
