package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
)

var (
	ErrSubmissionAckLost     = errors.New("provider accepted submission but acknowledgement was lost")
	ErrAttemptConflict       = errors.New("submission token is bound to a different attempt specification")
	ErrAttemptNotFound       = errors.New("provider attempt not found")
	ErrObservationConflict   = errors.New("provider observation sequence is bound to different content")
	ErrInvalidSubmission     = errors.New("invalid provider submission request")
	submissionIDPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)
	submissionDigestPattern  = regexp.MustCompile(`^sha256:[A-Fa-f0-9]{64}$`)
	submissionVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

type Status string

const MaxDispatchEnvelopeBytes = 16 << 10

// PreparedHandoff is the preparation worker's output, not execution evidence.
type PreparedHandoff struct {
	Status             string `json:"status"`
	AttemptID          string `json:"attempt_id"`
	TaskSpecDigest     string `json:"task_spec_digest"`
	Workspace          string `json:"workspace"`
	MaterializedDigest string `json:"materialized_digest"`
}

// InputReceipt is evidence of input verification only, not test execution.
type InputReceipt struct {
	Status         string `json:"status"`
	TaskID         string `json:"task_id"`
	AttemptID      string `json:"attempt_id"`
	TaskSpecDigest string `json:"task_spec_digest"`
	ProfileDigest  string `json:"profile_digest"`
}

func (r SubmitRequest) ExpectedInputReceipt() InputReceipt {
	return InputReceipt{"inputs_verified", r.TaskID, r.AttemptID, r.TaskSpecDigest, r.ProfileDigest}
}

const (
	StatusPending         Status = "pending"
	StatusRunning         Status = "running"
	StatusCompleted       Status = "completed"
	StatusFailed          Status = "failed"
	StatusCancelRequested Status = "cancel_requested"
	StatusCancelled       Status = "cancelled"
	StatusNotFound        Status = "not_found"
	StatusOutcomeUnknown  Status = "outcome_unknown"
)

type SubmitRequest struct {
	// These fields bind one attempt to the immutable task and approved profile;
	// artifact references carry inputs without embedding payloads. No commands,
	// credentials, or result evidence are carried here.
	SubmissionToken  string             `json:"submission_token"`
	TaskID           string             `json:"task_id"`
	AttemptID        string             `json:"attempt_id"`
	TaskSpecDigest   string             `json:"task_spec_digest"`
	ProfileID        string             `json:"profile_id"`
	ProfileVersion   string             `json:"profile_version"`
	ProfileDigest    string             `json:"profile_digest"`
	TaskSpecArtifact artifact.Reference `json:"task_spec_artifact,omitempty"`
	ProfileArtifact  artifact.Reference `json:"profile_artifact,omitempty"`
	// KnownJob is persisted reconciliation context, not immutable task identity.
	// It may be absent while recovering an ambiguous initial submission.
	KnownJob JobRef `json:"known_job,omitempty"`
}

// SameAttempt excludes reconciliation context from immutable request identity.
// Artifact references remain part of identity so a retry cannot silently switch
// the worker's task or profile inputs.
func (r SubmitRequest) SameAttempt(other SubmitRequest) bool {
	r.KnownJob, other.KnownJob = JobRef{}, JobRef{}
	return r == other
}

// Validate checks immutable identity and any supplied artifact references. Use
// ValidateForDispatch before provider operations; observations can validate the
// attempt identity without rebuilding storage configuration.
func (r SubmitRequest) Validate() error {
	if !submissionIDPattern.MatchString(r.SubmissionToken) || !submissionIDPattern.MatchString(r.TaskID) ||
		!submissionIDPattern.MatchString(r.AttemptID) || !submissionIDPattern.MatchString(r.ProfileID) ||
		!submissionVersionPattern.MatchString(r.ProfileVersion) || !submissionDigestPattern.MatchString(r.TaskSpecDigest) ||
		!submissionDigestPattern.MatchString(r.ProfileDigest) {
		return fmt.Errorf("%w: attempt, task, profile, token, or digest identity is invalid", ErrInvalidSubmission)
	}
	if r.TaskSpecArtifact != (artifact.Reference{}) || r.ProfileArtifact != (artifact.Reference{}) {
		if err := r.TaskSpecArtifact.Validate(); err != nil || r.TaskSpecArtifact.MediaType != "application/json" || r.TaskSpecArtifact.Digest != r.TaskSpecDigest || r.TaskSpecArtifact.SizeBytes <= 0 {
			return fmt.Errorf("%w: task specification artifact reference is invalid", ErrInvalidSubmission)
		}
		if err := r.ProfileArtifact.Validate(); err != nil || r.ProfileArtifact.MediaType != "application/vnd.atg.execution-profile+json" || r.ProfileArtifact.Digest != r.ProfileDigest {
			return fmt.Errorf("%w: profile artifact reference is invalid", ErrInvalidSubmission)
		}
	}
	return nil
}

func (r SubmitRequest) ValidateForDispatch() error {
	if r.TaskSpecArtifact == (artifact.Reference{}) || r.ProfileArtifact == (artifact.Reference{}) {
		return fmt.Errorf("%w: task and profile artifact references are required for dispatch", ErrInvalidSubmission)
	}
	return r.Validate()
}

type JobRef struct {
	ID string `json:"id"`
}

type Identity struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
}

type SubmissionError struct {
	Category       string
	OutcomeUnknown bool
	Err            error
}

const (
	MaxTaskResults      = 100
	MaxTaskResultName   = 256
	MaxTaskResultValue  = 4096
	MaxTaskResultsBytes = 512 * 1024
)

// TaskResult is a bounded provider-produced result value. It remains
// untrusted data until a phase-specific completion adapter validates it.
type TaskResult struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func ValidateTaskResults(results []TaskResult) error {
	if len(results) > MaxTaskResults {
		return fmt.Errorf("provider task result count exceeds limit")
	}
	seen := make(map[string]struct{}, len(results))
	totalBytes := 0
	for _, result := range results {
		if result.Name == "" || strings.TrimSpace(result.Name) != result.Name || len(result.Name) > MaxTaskResultName || !utf8.ValidString(result.Name) ||
			len(result.Value) > MaxTaskResultValue || !utf8.ValidString(result.Value) {
			return fmt.Errorf("provider task result is invalid or exceeds size limit")
		}
		if _, exists := seen[result.Name]; exists {
			return fmt.Errorf("provider task result name is duplicated")
		}
		seen[result.Name] = struct{}{}
		totalBytes += len(result.Name) + len(result.Value)
		if totalBytes > MaxTaskResultsBytes {
			return fmt.Errorf("provider task results exceed total size limit")
		}
	}
	return nil
}

func (e *SubmissionError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Category
}

func (e *SubmissionError) Unwrap() error {
	return e.Err
}

type Observation struct {
	SubmissionToken string       `json:"submission_token"`
	TaskID          string       `json:"task_id"`
	AttemptID       string       `json:"attempt_id"`
	TaskSpecDigest  string       `json:"task_spec_digest"`
	ProfileID       string       `json:"profile_id"`
	ProfileVersion  string       `json:"profile_version"`
	ProfileDigest   string       `json:"profile_digest"`
	Job             JobRef       `json:"job"`
	TaskResults     []TaskResult `json:"task_results,omitempty"`
	Sequence        uint64       `json:"sequence"`
	// ProviderRevision is an opaque native version; Sequence is controller-fenced.
	ProviderRevision     string    `json:"provider_revision,omitempty"`
	Status               Status    `json:"status"`
	FailureCategory      string    `json:"failure_category,omitempty"`
	TerminationConfirmed bool      `json:"termination_confirmed"`
	ObservedAt           time.Time `json:"observed_at"`
}

func (o Observation) ValidateFor(request SubmitRequest) error {
	if err := request.Validate(); err != nil {
		return err
	}
	if o.SubmissionToken != request.SubmissionToken || o.TaskID != request.TaskID || o.AttemptID != request.AttemptID ||
		o.TaskSpecDigest != request.TaskSpecDigest || o.ProfileID != request.ProfileID ||
		o.ProfileVersion != request.ProfileVersion || o.ProfileDigest != request.ProfileDigest ||
		request.KnownJob.ID != "" && o.Job != request.KnownJob {
		return ErrObservationConflict
	}
	if err := ValidateTaskResults(o.TaskResults); err != nil {
		return fmt.Errorf("provider task results: %w", err)
	}
	return nil
}

type Provider interface {
	// Submit must be idempotent for a submission token and task specification.
	// A token reused with different task/specification identity must fail. This
	// permits safe same-attempt redelivery; it does not authorize a new attempt.
	Submit(context.Context, SubmitRequest) (JobRef, error)
	// Observe reconciles the full attempt identity. NotFound alone does not
	// authorize a new token or prove that an accepted external job never ran.
	Observe(context.Context, SubmitRequest) (Observation, error)
	// KnownJob must be checked before cancellation or deletion side effects.
	Cancel(context.Context, SubmitRequest) (Observation, error)
	Cleanup(context.Context, SubmitRequest) error
}
