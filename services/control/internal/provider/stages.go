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
	Version           int64            `json:"version"`
	AttemptID         string           `json:"attempt_id"`
	SubmissionToken   string           `json:"submission_token"`
	TaskSpecDigest    string           `json:"task_spec_digest"`
	ProviderJob       JobRef           `json:"provider_job"`
	State             string           `json:"state"`
	FailureCategory   string           `json:"failure_category,omitempty"`
	WorkspaceClaim    string           `json:"workspace_claim"`
	WorkspaceClaimUID string           `json:"workspace_claim_uid,omitempty"`
	ResultsClaim      string           `json:"results_claim"`
	ResultsClaimUID   string           `json:"results_claim_uid,omitempty"`
	PreparationJob    JobRef           `json:"preparation_job,omitempty"`
	PreparationPolicy JobRef           `json:"preparation_policy,omitempty"`
	MavenJob          JobRef           `json:"maven_job,omitempty"`
	MavenPolicy       JobRef           `json:"maven_policy,omitempty"`
	PreparedHandoff   *PreparedHandoff `json:"prepared_handoff,omitempty"`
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
	if s.PreparationPolicy.ID != "" && strings.TrimSpace(s.PreparationPolicy.ID) != s.PreparationPolicy.ID ||
		s.MavenJob.ID != "" && strings.TrimSpace(s.MavenJob.ID) != s.MavenJob.ID ||
		s.MavenPolicy.ID != "" && strings.TrimSpace(s.MavenPolicy.ID) != s.MavenPolicy.ID {
		return fmt.Errorf("%w: Maven Job identity is invalid", ErrInvalidSubmission)
	}
	if s.PreparedHandoff != nil && (s.PreparedHandoff.Status != "workspace_prepared" ||
		s.PreparedHandoff.AttemptID != request.AttemptID || s.PreparedHandoff.TaskSpecDigest != request.TaskSpecDigest ||
		s.PreparedHandoff.Workspace == "" || s.PreparedHandoff.MaterializedDigest == "") {
		return fmt.Errorf("%w: prepared workspace handoff is invalid", ErrInvalidSubmission)
	}
	switch s.State {
	case "preparing":
		if s.PreparedHandoff != nil || s.MavenJob.ID != "" || s.MavenPolicy.ID != "" {
			return fmt.Errorf("%w: preparation stage contains later-stage state", ErrInvalidSubmission)
		}
	case "prepared":
		if s.PreparationJob.ID == "" || s.PreparationPolicy.ID == "" || s.PreparedHandoff == nil || s.MavenJob.ID != "" || s.MavenPolicy.ID != "" || s.WorkspaceClaimUID == "" || s.ResultsClaimUID == "" {
			return fmt.Errorf("%w: prepared stage lacks preparation identity or handoff", ErrInvalidSubmission)
		}
	case "executing":
		if s.PreparationJob.ID == "" || s.PreparationPolicy.ID == "" || s.MavenJob.ID == "" || s.MavenPolicy.ID == "" || s.PreparedHandoff == nil || s.WorkspaceClaimUID == "" || s.ResultsClaimUID == "" {
			return fmt.Errorf("%w: execution stage lacks Job identities or prepared handoff", ErrInvalidSubmission)
		}
	case "completed":
		if s.PreparationJob.ID == "" || s.PreparationPolicy.ID == "" || s.MavenJob.ID == "" || s.MavenPolicy.ID == "" || s.PreparedHandoff == nil || s.WorkspaceClaimUID == "" || s.ResultsClaimUID == "" {
			return fmt.Errorf("%w: completed stage lacks Job identities or prepared handoff", ErrInvalidSubmission)
		}
	case "cancel_requested", "cancelled", "failed", "outcome_unknown":
		if s.State == "failed" && s.FailureCategory == "" {
			return fmt.Errorf("%w: failed execution stage lacks a failure category", ErrInvalidSubmission)
		}
	default:
		return fmt.Errorf("%w: unsupported execution stage %q", ErrInvalidSubmission, s.State)
	}
	return nil
}

func (s ExecutionStageRecord) CanAdvanceTo(next ExecutionStageRecord) bool {
	if next.Version != s.Version+1 || next.AttemptID != s.AttemptID || next.SubmissionToken != s.SubmissionToken ||
		next.TaskSpecDigest != s.TaskSpecDigest || next.ProviderJob != s.ProviderJob ||
		next.WorkspaceClaim != s.WorkspaceClaim || next.ResultsClaim != s.ResultsClaim ||
		s.FailureCategory != "" && next.FailureCategory != s.FailureCategory {
		return false
	}
	if s.PreparationJob.ID != "" && next.PreparationJob != s.PreparationJob ||
		s.PreparationPolicy.ID != "" && next.PreparationPolicy != s.PreparationPolicy ||
		s.MavenJob.ID != "" && next.MavenJob != s.MavenJob || s.MavenPolicy.ID != "" && next.MavenPolicy != s.MavenPolicy ||
		s.WorkspaceClaimUID != "" && next.WorkspaceClaimUID != s.WorkspaceClaimUID || s.ResultsClaimUID != "" && next.ResultsClaimUID != s.ResultsClaimUID ||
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
