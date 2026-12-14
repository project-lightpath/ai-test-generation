package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

var (
	ErrStageNotFound = errors.New("execution provider stage not found")
	ErrStageConflict = errors.New("execution provider stage conflicts with stored state")
)

type ExecutionStageRecord struct {
	Version         int64            `json:"version"`
	AttemptID       string           `json:"attempt_id"`
	SubmissionToken string           `json:"submission_token"`
	TaskSpecDigest  string           `json:"task_spec_digest"`
	ProviderJob     JobRef           `json:"provider_job"`
	State           string           `json:"state"`
	WorkspaceClaim  string           `json:"workspace_claim"`
	ResultsClaim    string           `json:"results_claim"`
	PreparationJob  JobRef           `json:"preparation_job,omitempty"`
	MavenJob        JobRef           `json:"maven_job,omitempty"`
	PreparedHandoff *PreparedHandoff `json:"prepared_handoff,omitempty"`
}

func (s ExecutionStageRecord) ValidateFor(request SubmitRequest) error {
	if err := request.ValidateForDispatch(); err != nil {
		return err
	}
	if s.Version < 1 || s.AttemptID != request.AttemptID || s.SubmissionToken != request.SubmissionToken ||
		s.TaskSpecDigest != request.TaskSpecDigest || s.ProviderJob.ID == "" || s.State == "" ||
		request.KnownJob.ID != "" && request.KnownJob != s.ProviderJob ||
		len(validation.IsDNS1123Subdomain(s.WorkspaceClaim)) != 0 || len(validation.IsDNS1123Subdomain(s.ResultsClaim)) != 0 ||
		s.WorkspaceClaim == s.ResultsClaim {
		return fmt.Errorf("%w: execution stage identity or claims are invalid", ErrInvalidSubmission)
	}
	if s.PreparationJob.ID != "" && strings.TrimSpace(s.PreparationJob.ID) != s.PreparationJob.ID {
		return fmt.Errorf("%w: preparation Job identity is invalid", ErrInvalidSubmission)
	}
	if s.MavenJob.ID != "" && strings.TrimSpace(s.MavenJob.ID) != s.MavenJob.ID {
		return fmt.Errorf("%w: Maven Job identity is invalid", ErrInvalidSubmission)
	}
	if s.PreparedHandoff != nil && (s.PreparedHandoff.Status != "workspace_prepared" ||
		s.PreparedHandoff.AttemptID != request.AttemptID || s.PreparedHandoff.TaskSpecDigest != request.TaskSpecDigest ||
		s.PreparedHandoff.Workspace == "" || s.PreparedHandoff.MaterializedDigest == "") {
		return fmt.Errorf("%w: prepared workspace handoff is invalid", ErrInvalidSubmission)
	}
	switch s.State {
	case "preparing":
		if s.PreparedHandoff != nil || s.MavenJob.ID != "" {
			return fmt.Errorf("%w: preparation stage contains later-stage state", ErrInvalidSubmission)
		}
	case "prepared":
		if s.PreparationJob.ID == "" || s.PreparedHandoff == nil || s.MavenJob.ID != "" {
			return fmt.Errorf("%w: prepared stage lacks preparation identity or handoff", ErrInvalidSubmission)
		}
	case "executing":
		if s.PreparationJob.ID == "" || s.MavenJob.ID == "" || s.PreparedHandoff == nil {
			return fmt.Errorf("%w: execution stage lacks Job identities or prepared handoff", ErrInvalidSubmission)
		}
	case "completed":
		if s.PreparationJob.ID == "" || s.MavenJob.ID == "" || s.PreparedHandoff == nil {
			return fmt.Errorf("%w: completed stage lacks Job identities or prepared handoff", ErrInvalidSubmission)
		}
	case "cancel_requested", "cancelled", "failed", "outcome_unknown":
	default:
		return fmt.Errorf("%w: unsupported execution stage %q", ErrInvalidSubmission, s.State)
	}
	return nil
}

func (s ExecutionStageRecord) CanAdvanceTo(next ExecutionStageRecord) bool {
	if next.Version != s.Version+1 || next.AttemptID != s.AttemptID || next.SubmissionToken != s.SubmissionToken ||
		next.TaskSpecDigest != s.TaskSpecDigest || next.ProviderJob != s.ProviderJob ||
		next.WorkspaceClaim != s.WorkspaceClaim || next.ResultsClaim != s.ResultsClaim {
		return false
	}
	if s.PreparationJob.ID != "" && next.PreparationJob != s.PreparationJob ||
		s.MavenJob.ID != "" && next.MavenJob != s.MavenJob ||
		s.PreparedHandoff != nil && (next.PreparedHandoff == nil || *next.PreparedHandoff != *s.PreparedHandoff) {
		return false
	}
	switch s.State {
	case "preparing":
		return next.State == "preparing" || next.State == "prepared" || next.State == "cancel_requested" || next.State == "failed" || next.State == "outcome_unknown"
	case "prepared":
		return next.State == "executing" || next.State == "cancel_requested" || next.State == "failed" || next.State == "outcome_unknown"
	case "executing":
		return next.State == "completed" || next.State == "cancel_requested" || next.State == "failed" || next.State == "outcome_unknown"
	case "cancel_requested":
		return next.State == "cancelled" || next.State == "completed" || next.State == "failed" || next.State == "outcome_unknown"
	default:
		return false
	}
}

type ExecutionStageStore interface {
	GetExecutionStage(context.Context, SubmitRequest) (ExecutionStageRecord, error)
	CreateExecutionStage(context.Context, SubmitRequest, ExecutionStageRecord) error
	UpdateExecutionStage(context.Context, SubmitRequest, int64, ExecutionStageRecord) error
}
