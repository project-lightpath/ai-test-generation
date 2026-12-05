package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/admission"
)

func (s *Store) GetAdmission(ctx context.Context, key string) (admission.Result, bool, error) {
	if s == nil || s.db == nil {
		return admission.Result{}, false, fmt.Errorf("canonical admission store is unavailable")
	}
	var payload []byte
	err := s.db.QueryRowContext(ctx, `SELECT admission_json FROM atg_canonical_admissions WHERE idempotency_key = $1`, key).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return admission.Result{}, false, nil
	}
	if err != nil {
		return admission.Result{}, false, fmt.Errorf("load canonical admission: %w", err)
	}
	var result admission.Result
	if err := json.Unmarshal(payload, &result); err != nil {
		return admission.Result{}, false, fmt.Errorf("decode canonical admission: %w", err)
	}
	return result, true, nil
}

func (s *Store) RecordAdmission(ctx context.Context, key, digest string, requestJSON []byte, result admission.Result, terminal *admission.Terminal, event admission.Event) (admission.Result, bool, error) {
	if s == nil || s.db == nil {
		return admission.Result{}, false, fmt.Errorf("canonical admission store is unavailable")
	}
	if !json.Valid(requestJSON) {
		return admission.Result{}, false, fmt.Errorf("normalized admission request is invalid JSON")
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return admission.Result{}, false, fmt.Errorf("encode admission result: %w", err)
	}
	var terminalJSON []byte
	if terminal != nil {
		terminalJSON, err = json.Marshal(terminal)
		if err != nil {
			return admission.Result{}, false, fmt.Errorf("encode admission terminal: %w", err)
		}
	}
	eventJSON, err := json.Marshal(event)
	if err != nil {
		return admission.Result{}, false, fmt.Errorf("encode admission event: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return admission.Result{}, false, fmt.Errorf("begin admission transaction: %w", err)
	}
	defer tx.Rollback()
	inserted, err := tx.ExecContext(ctx, `
		INSERT INTO atg_canonical_admissions(idempotency_key, request_digest, request_id, run_id, request_json, admission_json, terminal_json, event_json)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6::jsonb, NULLIF($7, '')::jsonb, $8::jsonb)
		ON CONFLICT DO NOTHING`, key, digest, result.RequestID, result.RunID, string(requestJSON), string(resultJSON), string(terminalJSON), string(eventJSON))
	if err != nil {
		return admission.Result{}, false, fmt.Errorf("persist canonical admission: %w", err)
	}
	count, err := inserted.RowsAffected()
	if err != nil {
		return admission.Result{}, false, fmt.Errorf("inspect canonical admission insert: %w", err)
	}
	if count == 0 {
		var priorDigest string
		var priorJSON []byte
		err := tx.QueryRowContext(ctx, `SELECT request_digest, admission_json FROM atg_canonical_admissions WHERE idempotency_key = $1`, key).Scan(&priorDigest, &priorJSON)
		if errors.Is(err, sql.ErrNoRows) {
			var existingID string
			err = tx.QueryRowContext(ctx, `SELECT request_id FROM atg_canonical_admissions WHERE request_id = $1 OR run_id = $2 LIMIT 1`, result.RequestID, result.RunID).Scan(&existingID)
			if err == nil {
				if err := tx.Commit(); err != nil {
					return admission.Result{}, false, fmt.Errorf("finish canonical admission identity conflict: %w", err)
				}
				return admission.Result{}, false, admission.ErrIdempotencyConflict
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return admission.Result{}, false, fmt.Errorf("load conflicting canonical admission identity: %w", err)
			}
			return admission.Result{}, false, fmt.Errorf("canonical admission conflict could not be resolved")
		}
		if err != nil {
			return admission.Result{}, false, fmt.Errorf("load conflicting canonical admission: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return admission.Result{}, false, fmt.Errorf("finish canonical admission replay: %w", err)
		}
		if priorDigest != digest {
			return admission.Result{}, false, admission.ErrIdempotencyConflict
		}
		var prior admission.Result
		if err := json.Unmarshal(priorJSON, &prior); err != nil {
			return admission.Result{}, false, fmt.Errorf("decode replayed canonical admission: %w", err)
		}
		return prior, false, nil
	}
	if err := tx.Commit(); err != nil {
		return admission.Result{}, false, fmt.Errorf("commit canonical admission: %w", err)
	}
	return result, true, nil
}
