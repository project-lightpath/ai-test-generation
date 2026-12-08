package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

var generationReviewIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)

func ValidReviewer(config TestGenerationConfig) bool {
	for _, value := range []string{config.ReviewerID, config.ReviewerRole, config.ReviewAuthorizationRef} {
		if value == "" || value != strings.TrimSpace(value) || len(value) > 2048 || strings.IndexFunc(value, unicode.IsControl) >= 0 || !utf8.ValidString(value) {
			return false
		}
	}
	if config.ReviewGateMode != "" && config.ReviewGateMode != "manual" && config.ReviewGateMode != "automatic" {
		return false
	}
	if config.ReviewGateMode == "automatic" && config.InputMode != testgenflow.InputModeModelGeneration {
		return false
	}
	return generationReviewIDPattern.MatchString(config.ReviewerID) && (config.ReviewerRole == "developer" || config.ReviewerRole == "reviewer")
}

func (a *TestGenerationAPI) reviewGeneration(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		unavailableTestGeneration(w, r)
		return
	}
	if !a.authenticate(w, r) {
		return
	}
	body, err := decodeJSONBody(w, r, 256<<10)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var input struct {
		ExpectedRevision *int64   `json:"expected_revision"`
		DecisionID       string   `json:"decision_id"`
		FeedbackID       string   `json:"feedback_id,omitempty"`
		CheckpointID     string   `json:"checkpoint_id"`
		PlanRevision     *int64   `json:"plan_revision,omitempty"`
		Stage            string   `json:"stage"`
		ArtifactRef      string   `json:"artifact_ref"`
		Action           string   `json:"action"`
		Rationale        string   `json:"rationale,omitempty"`
		Reason           string   `json:"reason,omitempty"`
		ExpectedTestIDs  []string `json:"expected_test_ids,omitempty"`
	}
	if decodeOneJSON(body, &input) != nil || input.ExpectedRevision == nil || *input.ExpectedRevision < 1 || (input.Stage != "analysis" && input.Stage != "plan" && input.Stage != "code") || (input.Action != "approve" && input.Action != "reject" && input.Action != "return_to_plan") || len(input.ExpectedTestIDs) > 1000 || input.Action != "return_to_plan" && (!generationReviewIDPattern.MatchString(input.DecisionID) || input.FeedbackID != "" || input.PlanRevision != nil || input.Reason != "" || strings.TrimSpace(input.Rationale) == "" || len(input.Rationale) > 2048 || strings.IndexFunc(input.Rationale, unicode.IsControl) >= 0 || !utf8.ValidString(input.Rationale)) || input.Action == "return_to_plan" && (!generationReviewIDPattern.MatchString(input.FeedbackID) || input.DecisionID != "" || input.PlanRevision == nil || *input.PlanRevision < 1 || input.Stage != "plan" || len(input.ExpectedTestIDs) != 0 || input.Rationale != "" || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 || strings.IndexFunc(input.Reason, unicode.IsControl) >= 0 || !utf8.ValidString(input.Reason)) {
		writeTestGenerationError(w, http.StatusBadRequest, "invalid_generation_review")
		return
	}
	ids := slices.Clone(input.ExpectedTestIDs)
	for _, id := range ids {
		if id == "" || len(id) > 1024 || strings.TrimSpace(id) != id || !utf8.ValidString(id) || strings.IndexFunc(id, unicode.IsControl) >= 0 {
			writeTestGenerationError(w, http.StatusBadRequest, "invalid_expected_test_id")
			return
		}
	}
	slices.Sort(ids)
	if len(slices.Compact(slices.Clone(ids))) != len(ids) {
		writeTestGenerationError(w, http.StatusBadRequest, "duplicate_expected_test_id")
		return
	}
	if input.Stage != "code" || input.Action != "approve" {
		if len(ids) != 0 {
			writeTestGenerationError(w, http.StatusBadRequest, "test_inventory_requires_code_approval")
			return
		}
	} else if len(ids) == 0 {
		writeTestGenerationError(w, http.StatusBadRequest, "independent_test_inventory_required")
		return
	}
	run, err := a.Repository.GetRun(r.Context(), r.PathValue("runID"))
	if err != nil {
		if errors.Is(err, testgenflow.ErrRunNotFound) {
			writeTestGenerationError(w, http.StatusNotFound, "run_not_found")
		} else {
			writeTestGenerationError(w, http.StatusServiceUnavailable, "run_store_unavailable")
		}
		return
	}
	if run.Request.InputMode != testgenflow.InputModeModelGeneration || run.Request.Generation == nil || run.Request.ProfileDigest != a.Config.ProfileDigest || run.Request.Generation.PolicyDigest != a.Config.GenerationPolicyDigest {
		writeTestGenerationError(w, http.StatusConflict, "generation_policy_not_active")
		return
	}
	if input.Action == "return_to_plan" {
		at := a.now().Truncate(time.Microsecond)
		feedback := testgenflow.GenerationPlanFeedback{
			FeedbackID: input.FeedbackID, RunID: run.RunID, PlanCheckpointID: input.CheckpointID, PlanRevision: *input.PlanRevision,
			ArtifactRef: input.ArtifactRef, Reason: strings.TrimSpace(input.Reason), ActorID: a.Config.ReviewerID,
			ActorRole: a.Config.ReviewerRole, AuthorizationRef: a.Config.ReviewAuthorizationRef, CreatedAt: at,
		}
		feedback.PayloadDigest = feedback.Digest()
		for _, prior := range run.PlanFeedback {
			if prior.FeedbackID != feedback.FeedbackID {
				continue
			}
			if prior.PayloadDigest != feedback.PayloadDigest || prior.RunRevision != *input.ExpectedRevision+1 || prior.PlanCheckpointID != feedback.PlanCheckpointID || prior.PlanRevision != feedback.PlanRevision || prior.ArtifactRef != feedback.ArtifactRef || prior.ActorID != feedback.ActorID || prior.ActorRole != feedback.ActorRole || prior.AuthorizationRef != feedback.AuthorizationRef || prior.Reason != feedback.Reason {
				writeTestGenerationError(w, http.StatusConflict, "plan_feedback_conflict")
				return
			}
			writeTestGenerationResponse(w, http.StatusAccepted, run)
			return
		}
		if run.Revision != *input.ExpectedRevision || input.Stage != "plan" || run.Checkpoint != nil && (run.Checkpoint.Stage != "code" || !at.Before(run.Checkpoint.ExpiresAt)) {
			writeTestGenerationError(w, http.StatusConflict, "plan_feedback_conflict_or_expired")
			return
		}
		if err := run.ValidateGenerationPlanFeedback(feedback, at); err != nil {
			writeTestGenerationError(w, http.StatusConflict, "plan_feedback_binding_conflict")
			return
		}
		sum := sha256.Sum256([]byte(feedback.FeedbackID))
		updated, err := a.Repository.ApplyEvent(r.Context(), run.RunID, testgenflow.Event{
			ID: "generation-plan-feedback:" + hex.EncodeToString(sum[:]), ExpectedRevision: *input.ExpectedRevision,
			Type: testgenflow.EventGenerationPlanFeedback, OccurredAt: at, PlanFeedback: &feedback,
		})
		if err != nil {
			if errors.Is(err, testgenflow.ErrRevisionConflict) || errors.Is(err, testgenflow.ErrEventConflict) || errors.Is(err, testgenflow.ErrInvalidEvent) || errors.Is(err, testgenflow.ErrInvalidTransition) {
				writeTestGenerationError(w, http.StatusConflict, "plan_feedback_conflict_or_expired")
			} else {
				writeTestGenerationError(w, http.StatusServiceUnavailable, "plan_feedback_persistence_unavailable")
			}
			return
		}
		writeTestGenerationResponse(w, http.StatusAccepted, updated)
		return
	}
	decision := testgenflow.GenerationReview{
		DecisionID: input.DecisionID, CheckpointID: input.CheckpointID, Stage: input.Stage, ArtifactRef: input.ArtifactRef,
		Action: input.Action, ReviewerID: a.Config.ReviewerID, ReviewerRole: a.Config.ReviewerRole, AuthorizationRef: a.Config.ReviewAuthorizationRef,
		Rationale: strings.TrimSpace(input.Rationale), ExpectedTestIDs: ids, DecidedAt: a.now().Truncate(time.Microsecond),
	}
	var previous *testgenflow.GenerationReview
	for i := range run.Reviews {
		if run.Reviews[i].DecisionID == input.DecisionID {
			previous = &run.Reviews[i]
			break
		}
	}
	if previous != nil {
		decision.Attempt = previous.Attempt
		decision.DecidedAt = previous.DecidedAt
		decision.ApprovedTestArtifactDigest = previous.ApprovedTestArtifactDigest
		if decision.CheckpointID != previous.CheckpointID || decision.Stage != previous.Stage || decision.ArtifactRef != previous.ArtifactRef || decision.Action != previous.Action || decision.ReviewerID != previous.ReviewerID || decision.ReviewerRole != previous.ReviewerRole || decision.AuthorizationRef != previous.AuthorizationRef || decision.Rationale != previous.Rationale || !slices.Equal(decision.ExpectedTestIDs, previous.ExpectedTestIDs) {
			writeTestGenerationError(w, http.StatusConflict, "review_decision_conflict")
			return
		}
		// This exact decision is already durable. Do not synthesize a new event
		// with the client's refreshed revision or repeat artifact retention.
		writeTestGenerationResponse(w, http.StatusAccepted, run)
		return
	} else {
		if run.Checkpoint == nil || run.Status != testgenflow.StatusWaitingReview || run.Checkpoint.ID != input.CheckpointID || run.Checkpoint.Stage != input.Stage || run.Checkpoint.ArtifactRef != input.ArtifactRef {
			writeTestGenerationError(w, http.StatusConflict, "checkpoint_not_current")
			return
		}
		decision.CheckpointRevision = run.Checkpoint.IssuedRevision
		decision.Attempt = run.Checkpoint.Attempt
		if run.Revision != *input.ExpectedRevision || !decision.DecidedAt.Before(run.Checkpoint.ExpiresAt) {
			writeTestGenerationError(w, http.StatusConflict, "review_conflict_or_expired")
			return
		}
		if input.Stage == "code" && input.Action == "approve" {
			decision.ApprovedTestArtifactDigest, err = a.ApproveGeneratedCode(r.Context(), input.ArtifactRef, ids)
			if err != nil {
				writeTestGenerationError(w, http.StatusBadRequest, "code_candidate_or_test_inventory_invalid")
				return
			}
		}
	}
	sum := sha256.Sum256([]byte(input.DecisionID))
	updated, err := a.Repository.ApplyEvent(r.Context(), run.RunID, testgenflow.Event{
		ID: "generation-review:" + hex.EncodeToString(sum[:]), ExpectedRevision: *input.ExpectedRevision,
		Type: testgenflow.EventGenerationReviewDecided, OccurredAt: decision.DecidedAt, Review: &decision,
	})
	if err != nil {
		if errors.Is(err, testgenflow.ErrRevisionConflict) || errors.Is(err, testgenflow.ErrEventConflict) || errors.Is(err, testgenflow.ErrInvalidEvent) || errors.Is(err, testgenflow.ErrInvalidTransition) {
			writeTestGenerationError(w, http.StatusConflict, "review_conflict_or_expired")
		} else {
			writeTestGenerationError(w, http.StatusServiceUnavailable, "review_persistence_unavailable")
		}
		return
	}
	writeTestGenerationResponse(w, http.StatusAccepted, updated)
}

func (a *TestGenerationAPI) reconcileGeneration(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		unavailableTestGeneration(w, r)
		return
	}
	if !a.authenticate(w, r) {
		return
	}
	body, err := decodeJSONBody(w, r, 1024)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var input struct {
		ExpectedRevision *int64 `json:"expected_revision"`
	}
	if decodeOneJSON(body, &input) != nil || input.ExpectedRevision == nil || *input.ExpectedRevision < 1 {
		writeTestGenerationError(w, http.StatusBadRequest, "invalid_generation_reconciliation")
		return
	}
	updated, err := a.ReconcileGeneration(r.Context(), r.PathValue("runID"), *input.ExpectedRevision)
	if err != nil {
		var failure *testgenflow.WorkerFailure
		switch {
		case errors.Is(err, testgenflow.ErrRevisionConflict), errors.Is(err, testgenflow.ErrFlowClaimLost), errors.Is(err, testgenflow.ErrEventConflict), errors.Is(err, testgenflow.ErrInvalidEvent), errors.Is(err, testgenflow.ErrInvalidRun):
			writeTestGenerationError(w, http.StatusConflict, "generation_reconciliation_conflict")
		case errors.Is(err, testgenflow.ErrInvalidTransition):
			writeTestGenerationError(w, http.StatusConflict, "generation_reconciliation_not_applicable")
		case errors.Is(err, testgenflow.ErrOperationConflict):
			writeTestGenerationError(w, http.StatusConflict, "generation_reconciliation_operation_conflict")
		case errors.As(err, &failure) && failure.OutcomeUnknown:
			code := "generation_reconciliation_worker_unconfirmed"
			switch failure.Diagnostic {
			case "completed generation worker is not available for recovery":
				code = "generation_reconciliation_worker_not_stopped"
			case "named generation worker identity conflict":
				code = "generation_reconciliation_worker_identity_mismatch"
			case "generation worker inspection failed":
				code = "generation_reconciliation_worker_inspection_failed"
			case "completed generation receipt cannot be reconciled":
				code = "generation_reconciliation_receipt_invalid"
			}
			writeTestGenerationError(w, http.StatusConflict, code)
		default:
			writeTestGenerationError(w, http.StatusServiceUnavailable, "generation_reconciliation_unavailable")
		}
		return
	}
	writeTestGenerationResponse(w, http.StatusAccepted, updated)
}
