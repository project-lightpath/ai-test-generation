package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

func (s *Store) GetExecutionStage(ctx context.Context, request provider.SubmitRequest) (provider.ExecutionStageRecord, error) {
	if err := request.ValidateForDispatch(); err != nil {
		return provider.ExecutionStageRecord{}, err
	}
	var record provider.ExecutionStageRecord
	var raw []byte
	var token, taskDigest, providerJobID string
	var stateVersion int64
	err := s.db.QueryRowContext(ctx, `
		SELECT submission_token, task_spec_digest, provider_job_id, state_version, state_bytes
		FROM execution_attempt_provider_stages WHERE attempt_id = $1`, request.AttemptID).
		Scan(&token, &taskDigest, &providerJobID, &stateVersion, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return provider.ExecutionStageRecord{}, provider.ErrStageNotFound
	}
	if err != nil {
		return provider.ExecutionStageRecord{}, fmt.Errorf("load durable Kubernetes execution stage: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return provider.ExecutionStageRecord{}, fmt.Errorf("decode durable Kubernetes execution stage: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return provider.ExecutionStageRecord{}, errors.New("durable Kubernetes execution stage contains trailing data")
	}
	if record.Version != stateVersion || record.AttemptID != request.AttemptID || record.SubmissionToken != token ||
		record.TaskSpecDigest != taskDigest || record.ProviderJob.ID != providerJobID || record.SubmissionToken != request.SubmissionToken ||
		record.TaskSpecDigest != request.TaskSpecDigest {
		return provider.ExecutionStageRecord{}, provider.ErrStageConflict
	}
	if err := record.ValidateFor(request); err != nil {
		return provider.ExecutionStageRecord{}, fmt.Errorf("%w: validate durable Kubernetes execution stage", provider.ErrStageConflict)
	}
	return record, nil
}

func (s *Store) CreateExecutionStage(ctx context.Context, request provider.SubmitRequest, record provider.ExecutionStageRecord) error {
	if err := request.ValidateForDispatch(); err != nil {
		return err
	}
	record.Version = 1
	if err := record.ValidateFor(request); err != nil {
		return err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode initial Kubernetes execution stage: %w", err)
	}
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO execution_attempt_provider_stages(attempt_id, submission_token, task_spec_digest, provider_job_id, state_version, state_bytes, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 1, $5, $6, $6) ON CONFLICT (attempt_id) DO NOTHING`,
		record.AttemptID, record.SubmissionToken, record.TaskSpecDigest, record.ProviderJob.ID, raw, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("persist initial Kubernetes execution stage: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 1 {
		return err
	}
	current, err := s.GetExecutionStage(ctx, request)
	if err != nil {
		return err
	}
	if reflect.DeepEqual(current, record) {
		return nil
	}
	return provider.ErrStageConflict
}

func (s *Store) UpdateExecutionStage(ctx context.Context, request provider.SubmitRequest, expectedVersion int64, record provider.ExecutionStageRecord) error {
	if err := request.ValidateForDispatch(); err != nil {
		return err
	}
	if expectedVersion < 1 || record.Version != expectedVersion+1 {
		return provider.ErrStageConflict
	}
	if err := record.ValidateFor(request); err != nil {
		return err
	}
	current, err := s.GetExecutionStage(ctx, request)
	if err != nil {
		return err
	}
	if current.Version != expectedVersion {
		if reflect.DeepEqual(current, record) {
			return nil
		}
		return provider.ErrStageConflict
	}
	if !current.CanAdvanceTo(record) {
		return provider.ErrStageConflict
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode Kubernetes execution stage update: %w", err)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE execution_attempt_provider_stages SET state_version = $5, state_bytes = $6, updated_at = $7
		WHERE attempt_id = $1 AND submission_token = $2 AND task_spec_digest = $3 AND provider_job_id = $4 AND state_version = $8`,
		record.AttemptID, record.SubmissionToken, record.TaskSpecDigest, record.ProviderJob.ID,
		record.Version, raw, time.Now().UTC(), expectedVersion)
	if err != nil {
		return fmt.Errorf("update Kubernetes execution stage: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 1 {
		return nil
	}
	current, err = s.GetExecutionStage(ctx, request)
	if errors.Is(err, provider.ErrStageNotFound) {
		return provider.ErrStageNotFound
	}
	if err != nil {
		return err
	}
	if reflect.DeepEqual(current, record) {
		return nil
	}
	return provider.ErrStageConflict
}
