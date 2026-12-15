package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

var evidenceDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// MavenEvidence returns a checkpoint only for the original attempt and Job.
// A zero reference means a bound attempt has not recorded evidence yet.
func (s *Store) MavenEvidence(ctx context.Context, request provider.SubmitRequest, mavenJobUID string) (artifact.Ref, error) {
	if err := request.ValidateForDispatch(); err != nil {
		return artifact.Ref{}, err
	}
	if request.KnownJob.ID == "" || mavenJobUID == "" {
		return artifact.Ref{}, provider.ErrInvalidSubmission
	}
	if err := s.validateMavenEvidenceStage(ctx, request, mavenJobUID); err != nil {
		return artifact.Ref{}, err
	}
	var data []byte
	var recordedJobUID sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT maven_evidence_reference, maven_evidence_job_uid FROM execution_attempts
		WHERE attempt_id=$1 AND task_id=$2 AND submission_token=$3 AND task_spec_digest=$4 AND provider_job_id=$5`,
		request.AttemptID, request.TaskID, request.SubmissionToken, request.TaskSpecDigest, request.KnownJob.ID).Scan(&data, &recordedJobUID)
	if errors.Is(err, sql.ErrNoRows) {
		return artifact.Ref{}, provider.ErrAttemptConflict
	}
	if err != nil {
		return artifact.Ref{}, err
	}
	if data == nil {
		if recordedJobUID.Valid {
			return artifact.Ref{}, provider.ErrAttemptConflict
		}
		return artifact.Ref{}, nil
	}
	if !recordedJobUID.Valid || recordedJobUID.String != mavenJobUID {
		return artifact.Ref{}, provider.ErrAttemptConflict
	}
	var ref artifact.Ref
	if err := json.Unmarshal(data, &ref); err != nil || !evidenceDigest.MatchString(ref.Digest) || ref.SizeBytes <= 0 {
		return artifact.Ref{}, artifact.ErrCorrupt
	}
	return ref, nil
}

// RecordMavenEvidence commits the checkpoint without advancing task state.
// The first write requires a completed attempt; identical replays remain valid.
func (s *Store) RecordMavenEvidence(ctx context.Context, request provider.SubmitRequest, mavenJobUID string, ref artifact.Ref) error {
	if err := request.ValidateForDispatch(); err != nil {
		return err
	}
	if request.KnownJob.ID == "" || mavenJobUID == "" || !evidenceDigest.MatchString(ref.Digest) || ref.SizeBytes <= 0 {
		return provider.ErrInvalidSubmission
	}
	if err := s.validateMavenEvidenceStage(ctx, request, mavenJobUID); err != nil {
		return err
	}
	data, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE execution_attempts SET maven_evidence_reference=$6, maven_evidence_job_uid=$7
		WHERE attempt_id=$1 AND task_id=$2 AND submission_token=$3 AND task_spec_digest=$4 AND provider_job_id=$5
		AND status='completed' AND maven_evidence_reference IS NULL AND maven_evidence_job_uid IS NULL`,
		request.AttemptID, request.TaskID, request.SubmissionToken, request.TaskSpecDigest, request.KnownJob.ID, data, mavenJobUID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 1 {
		return err
	}
	prior, err := s.MavenEvidence(ctx, request, mavenJobUID)
	if err != nil || prior == ref {
		return err
	}
	if prior == (artifact.Ref{}) {
		return execution.ErrResultNotReady
	}
	return execution.ErrResultConflict
}

func (s *Store) validateMavenEvidenceStage(ctx context.Context, request provider.SubmitRequest, mavenJobUID string) error {
	stage, err := s.GetExecutionStage(ctx, request)
	if err != nil {
		if errors.Is(err, provider.ErrStageNotFound) {
			return provider.ErrAttemptConflict
		}
		if errors.Is(err, provider.ErrStageConflict) {
			return provider.ErrAttemptConflict
		}
		return err
	}
	if stage.ProviderJob != request.KnownJob || stage.State != "completed" || stage.MavenJob.ID != mavenJobUID {
		return provider.ErrAttemptConflict
	}
	return nil
}
