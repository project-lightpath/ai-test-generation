package testgenflow

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const ContextModeProfileDiscovery = "profile_discovery"

type GenerationRequest struct {
	Objective    string          `json:"objective"`
	ContextMode  string          `json:"context_mode,omitempty"`
	ContextPaths []string        `json:"context_paths,omitempty"`
	ContextInput json.RawMessage `json:"context_input,omitempty"`
	PolicyDigest string          `json:"policy_digest"`
}

type GenerationCheckpoint struct {
	ID                     string    `json:"id"`
	Stage                  string    `json:"stage"`
	ArtifactRef            string    `json:"artifact_ref"`
	Attempt                int       `json:"attempt"`
	PlanRevision           int64     `json:"plan_revision,omitempty"`
	PlanCheckpointID       string    `json:"plan_checkpoint_id,omitempty"`
	SupersedesCheckpointID string    `json:"supersedes_checkpoint_id,omitempty"`
	IssuedRevision         int64     `json:"issued_revision,omitempty"`
	ExpiresAt              time.Time `json:"expires_at"`
}

type GenerationRecovery struct {
	OperationKey string `json:"operation_key"`
	InputDigest  string `json:"input_digest"`
}

type GenerationReview struct {
	DecisionID                 string    `json:"decision_id"`
	CheckpointID               string    `json:"checkpoint_id"`
	CheckpointRevision         int64     `json:"checkpoint_revision,omitempty"`
	PlanRevision               int64     `json:"plan_revision,omitempty"`
	CheckpointExpiresAt        time.Time `json:"checkpoint_expires_at,omitempty"`
	RunRevision                int64     `json:"run_revision,omitempty"`
	PlanCheckpointID           string    `json:"plan_checkpoint_id,omitempty"`
	SupersedesCheckpointID     string    `json:"supersedes_checkpoint_id,omitempty"`
	Stage                      string    `json:"stage"`
	ArtifactRef                string    `json:"artifact_ref"`
	Attempt                    int       `json:"attempt"`
	Action                     string    `json:"action"`
	ReviewerID                 string    `json:"reviewer_id"`
	ReviewerRole               string    `json:"reviewer_role"`
	AuthorizationRef           string    `json:"authorization_ref"`
	Rationale                  string    `json:"rationale"`
	ExpectedTestIDs            []string  `json:"expected_test_ids,omitempty"`
	ApprovedTestArtifactDigest string    `json:"approved_test_artifact_digest,omitempty"`
	DecisionMode               string    `json:"decision_mode,omitempty"`
	DecidedAt                  time.Time `json:"decided_at"`
}

// GenerationPlanFeedback is an attributable request to supersede the current
// approved Plan. Its digest binds the exact request payload for replay safety.
type GenerationPlanFeedback struct {
	FeedbackID       string    `json:"feedback_id"`
	RunID            string    `json:"run_id"`
	PlanCheckpointID string    `json:"plan_checkpoint_id"`
	PlanRevision     int64     `json:"plan_revision"`
	ArtifactRef      string    `json:"artifact_ref"`
	Reason           string    `json:"reason"`
	ActorID          string    `json:"actor_id"`
	ActorRole        string    `json:"actor_role"`
	AuthorizationRef string    `json:"authorization_ref"`
	PayloadDigest    string    `json:"payload_digest"`
	CreatedAt        time.Time `json:"created_at"`
	RunRevision      int64     `json:"run_revision,omitempty"`
}

func (f GenerationPlanFeedback) Digest() string {
	payload, _ := json.Marshal(struct {
		FeedbackID       string `json:"feedback_id"`
		RunID            string `json:"run_id"`
		PlanCheckpointID string `json:"plan_checkpoint_id"`
		PlanRevision     int64  `json:"plan_revision"`
		ArtifactRef      string `json:"artifact_ref"`
		Reason           string `json:"reason"`
		ActorID          string `json:"actor_id"`
		ActorRole        string `json:"actor_role"`
		AuthorizationRef string `json:"authorization_ref"`
	}{f.FeedbackID, f.RunID, f.PlanCheckpointID, f.PlanRevision, f.ArtifactRef, f.Reason, f.ActorID, f.ActorRole, f.AuthorizationRef})
	return digest(payload)
}

func (f GenerationPlanFeedback) Validate() error {
	if !validFlowIdent(f.FeedbackID) || !validFlowIdent(f.RunID) || !validFlowIdent(f.PlanCheckpointID) || f.PlanRevision < 1 || !sha256Pattern.MatchString(f.ArtifactRef) ||
		strings.TrimSpace(f.Reason) == "" || len(f.Reason) > 2048 || !utf8.ValidString(f.Reason) || strings.IndexFunc(f.Reason, unicode.IsControl) >= 0 ||
		strings.TrimSpace(f.ActorID) == "" || len(f.ActorID) > 256 || strings.IndexFunc(f.ActorID, unicode.IsControl) >= 0 || !utf8.ValidString(f.ActorID) ||
		(f.ActorRole != "reviewer" && f.ActorRole != "developer") || strings.TrimSpace(f.AuthorizationRef) == "" || len(f.AuthorizationRef) > 2048 ||
		strings.IndexFunc(f.AuthorizationRef, unicode.IsControl) >= 0 || !utf8.ValidString(f.AuthorizationRef) || f.CreatedAt.IsZero() || !sha256Pattern.MatchString(f.PayloadDigest) || f.PayloadDigest != f.Digest() {
		return fmt.Errorf("%w: Plan feedback identity, binding, attribution, reason, or digest is invalid", ErrInvalidEvent)
	}
	return nil
}

func (g GenerationRequest) Validate() error {
	if strings.TrimSpace(g.Objective) == "" || len(g.Objective) > 8192 || !utf8.ValidString(g.Objective) || strings.ContainsRune(g.Objective, '\x00') || !sha256Pattern.MatchString(g.PolicyDigest) {
		return fmt.Errorf("%w: objective must be 1..8192 bytes and policy must be a SHA256 digest", ErrInvalidRequest)
	}
	if len(g.ContextInput) > 64*1024 || len(g.ContextInput) > 0 && (!utf8.Valid(g.ContextInput) || !json.Valid(g.ContextInput)) {
		return fmt.Errorf("%w: optional context input must be valid JSON no larger than 65536 bytes", ErrInvalidRequest)
	}
	switch g.ContextMode {
	case "":
		if len(g.ContextPaths) < 1 || len(g.ContextPaths) > 64 {
			return fmt.Errorf("%w: legacy context path count must be 1..64", ErrInvalidRequest)
		}
		seen := make(map[string]bool, len(g.ContextPaths))
		for _, value := range g.ContextPaths {
			if !validSubdirectory(value) || len(value) > 1024 || strings.IndexFunc(value, unicode.IsControl) >= 0 || !utf8.ValidString(value) || seen[value] {
				return fmt.Errorf("%w: legacy context paths must be unique bounded normalized repository-relative paths", ErrInvalidRequest)
			}
			seen[value] = true
		}
	case ContextModeProfileDiscovery:
		if len(g.ContextPaths) != 0 {
			return fmt.Errorf("%w: profile discovery cannot include client-selected source paths", ErrInvalidRequest)
		}
	default:
		return fmt.Errorf("%w: unsupported source context mode", ErrInvalidRequest)
	}
	return nil
}

// GenerationCheckpointID binds the approval scope to immutable run inputs and
// this checkpoint issuance, never to an identity chosen by a model.
func GenerationCheckpointID(runID, requestDigest string, attempt int, stage, artifactRef string, issuedRevision int64) string {
	if issuedRevision == 0 {
		return legacyGenerationCheckpointID(runID, requestDigest, attempt, stage, artifactRef)
	}
	data, _ := json.Marshal([]any{runID, requestDigest, attempt, stage, artifactRef, issuedRevision})
	return digest(data)
}

func legacyGenerationCheckpointID(runID, requestDigest string, attempt int, stage, artifactRef string) string {
	data, _ := json.Marshal([]any{runID, requestDigest, attempt, stage, artifactRef})
	return digest(data)
}

func (c GenerationCheckpoint) Validate(run Run) error {
	if run.Request.InputMode != InputModeModelGeneration || c.Attempt < 1 || c.Attempt != len(run.Attempts) || run.Attempts[c.Attempt-1].Status != AttemptRunning || run.Stage != StageGenerate {
		return fmt.Errorf("%w: checkpoint must bind the currently running model generation attempt", ErrInvalidEvent)
	}
	validID := c.ID == legacyGenerationCheckpointID(run.RunID, run.RequestDigest, c.Attempt, c.Stage, c.ArtifactRef)
	if c.IssuedRevision > 0 {
		validID = c.ID == GenerationCheckpointID(run.RunID, run.RequestDigest, c.Attempt, c.Stage, c.ArtifactRef, c.IssuedRevision)
	}
	if c.Stage != "analysis" && c.Stage != "plan" && c.Stage != "code" || !sha256Pattern.MatchString(c.ArtifactRef) || !validID || c.ExpiresAt.IsZero() || c.IssuedRevision < 0 || c.IssuedRevision > run.Revision+1 || c.PlanRevision < 0 || c.Stage == "analysis" && c.PlanRevision != 0 || c.PlanCheckpointID != "" && !validFlowIdent(c.PlanCheckpointID) || c.SupersedesCheckpointID != "" && !validFlowIdent(c.SupersedesCheckpointID) {
		return fmt.Errorf("%w: checkpoint identity, stage, content-addressed artifact, or expiry is invalid", ErrInvalidEvent)
	}
	return nil
}

// NextPlanRevision assigns a revision to immutable Plan content, independently
// of the run revision used to issue a checkpoint.
func (r Run) NextPlanRevision(artifactRef string) int64 {
	if len(r.PlanFeedback) > 0 && r.PlanRevision == r.PlanFeedback[len(r.PlanFeedback)-1].PlanRevision {
		return r.PlanRevision + 1
	}
	if r.PlanRevision == 0 || r.PlanArtifactRef == "" {
		return 1
	}
	if r.PlanArtifactRef == artifactRef {
		return r.PlanRevision
	}
	return r.PlanRevision + 1
}

func (r GenerationReview) Validate() error {
	if !validFlowIdent(r.DecisionID) || !validFlowIdent(r.CheckpointID) || r.Attempt < 1 || r.Stage != "analysis" && r.Stage != "plan" && r.Stage != "code" || !sha256Pattern.MatchString(r.ArtifactRef) || r.Action != "approve" && r.Action != "reject" || r.DecidedAt.IsZero() || r.CheckpointRevision < 0 || r.PlanRevision < 0 || r.Stage == "analysis" && r.PlanRevision != 0 || r.PlanCheckpointID != "" && !validFlowIdent(r.PlanCheckpointID) || r.SupersedesCheckpointID != "" && !validFlowIdent(r.SupersedesCheckpointID) {
		return fmt.Errorf("%w: review identity, scope, action, or time is invalid", ErrInvalidEvent)
	}
	if r.DecisionMode != "" && r.DecisionMode != "manual" && r.DecisionMode != "automatic" {
		return fmt.Errorf("%w: review decision mode must be manual or automatic", ErrInvalidEvent)
	}
	if strings.TrimSpace(r.ReviewerID) == "" || strings.TrimSpace(r.ReviewerID) != r.ReviewerID || len(r.ReviewerID) > 256 || strings.IndexFunc(r.ReviewerID, unicode.IsControl) >= 0 || !utf8.ValidString(r.ReviewerID) || r.ReviewerRole != "reviewer" && r.ReviewerRole != "developer" || strings.TrimSpace(r.AuthorizationRef) == "" || len(r.AuthorizationRef) > 2048 || strings.IndexFunc(r.AuthorizationRef, unicode.IsControl) >= 0 || !utf8.ValidString(r.AuthorizationRef) {
		return fmt.Errorf("%w: an attributable authorized reviewer or developer is required", ErrInvalidEvent)
	}
	if strings.TrimSpace(r.Rationale) == "" || len(r.Rationale) > 2048 || !utf8.ValidString(r.Rationale) || strings.IndexFunc(r.Rationale, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w: bounded review rationale is required", ErrInvalidEvent)
	}
	if r.Action == "approve" && r.Stage == "code" {
		if len(r.ExpectedTestIDs) < 1 || len(r.ExpectedTestIDs) > 1000 || !sha256Pattern.MatchString(r.ApprovedTestArtifactDigest) {
			return fmt.Errorf("%w: code approval requires independently supplied test IDs and approved artifact digest", ErrInvalidEvent)
		}
		seen := make(map[string]bool, len(r.ExpectedTestIDs))
		for _, id := range r.ExpectedTestIDs {
			if strings.TrimSpace(id) == "" || len(id) > 1024 || !utf8.ValidString(id) || strings.IndexFunc(id, unicode.IsControl) >= 0 || seen[id] {
				return fmt.Errorf("%w: expected test IDs must be unique bounded opaque identifiers", ErrInvalidEvent)
			}
			seen[id] = true
		}
	} else if len(r.ExpectedTestIDs) != 0 || r.ApprovedTestArtifactDigest != "" {
		return fmt.Errorf("%w: only code approval may supply expected test IDs and an approved test artifact", ErrInvalidEvent)
	}
	return nil
}

func (r Run) ValidateGenerationReview(review GenerationReview, occurredAt time.Time) error {
	if err := review.Validate(); err != nil {
		return err
	}
	if r.Status != StatusWaitingReview || r.Checkpoint == nil || r.Request.InputMode != InputModeModelGeneration {
		return fmt.Errorf("%w: generation review requires a pending checkpoint", ErrInvalidTransition)
	}
	c := r.Checkpoint
	if err := c.Validate(r); err != nil {
		return err
	}
	if review.CheckpointID != c.ID || review.CheckpointRevision != c.IssuedRevision || review.PlanRevision > 0 && review.PlanRevision != c.PlanRevision || review.Stage != c.Stage || review.ArtifactRef != c.ArtifactRef || review.Attempt != c.Attempt || !review.DecidedAt.Equal(occurredAt) || occurredAt.Before(r.UpdatedAt) || !occurredAt.Before(c.ExpiresAt) || !review.CheckpointExpiresAt.IsZero() && !review.CheckpointExpiresAt.Equal(c.ExpiresAt) || review.Stage == "code" && review.PlanCheckpointID != "" && review.PlanCheckpointID != c.PlanCheckpointID {
		return fmt.Errorf("%w: decision must bind the current unexpired checkpoint and event time", ErrInvalidEvent)
	}
	for _, prior := range r.Reviews {
		if prior.DecisionID == review.DecisionID || prior.CheckpointID == review.CheckpointID {
			return fmt.Errorf("%w: review identity or checkpoint was already decided", ErrInvalidEvent)
		}
	}
	return nil
}

func (r Run) ValidateGenerationPlanFeedback(feedback GenerationPlanFeedback, occurredAt time.Time) error {
	if err := feedback.Validate(); err != nil {
		return err
	}
	if r.Request.InputMode != InputModeModelGeneration || r.Stage != StageGenerate || feedback.RunID != r.RunID || r.Status != StatusRunning && r.Status != StatusWaitingReview || len(r.Attempts) == 0 || r.Attempts[len(r.Attempts)-1].Status != AttemptRunning || !feedback.CreatedAt.Equal(occurredAt) || occurredAt.Before(r.UpdatedAt) {
		return fmt.Errorf("%w: Plan feedback requires an active staged generation run", ErrInvalidTransition)
	}
	var approved *GenerationReview
	for i := range r.Reviews {
		review := &r.Reviews[i]
		if review.Attempt == len(r.Attempts) && review.Stage == "plan" && review.Action == "approve" && review.CheckpointID == feedback.PlanCheckpointID {
			approved = review
		}
	}
	if approved == nil || approved.PlanRevision != feedback.PlanRevision || approved.PlanRevision < 1 || feedback.PlanRevision != r.PlanRevision || feedback.ArtifactRef != r.PlanArtifactRef || approved.ArtifactRef != feedback.ArtifactRef || approved.CheckpointExpiresAt.IsZero() || !occurredAt.Before(approved.CheckpointExpiresAt) {
		return fmt.Errorf("%w: feedback must bind the exact current approved unexpired Plan checkpoint", ErrInvalidEvent)
	}
	if current := r.generationApproval(len(r.Attempts), "plan"); current == nil || current.CheckpointID != approved.CheckpointID {
		return fmt.Errorf("%w: feedback does not target the current approved Plan", ErrInvalidEvent)
	}
	for _, prior := range r.PlanFeedback {
		if prior.FeedbackID == feedback.FeedbackID || prior.PlanCheckpointID == feedback.PlanCheckpointID {
			return fmt.Errorf("%w: feedback identity or Plan checkpoint was already superseded", ErrInvalidEvent)
		}
	}
	if r.Status == StatusWaitingReview && (r.Checkpoint == nil || r.Checkpoint.Stage != "code") {
		return fmt.Errorf("%w: Plan feedback cannot supersede a pending non-Code checkpoint", ErrInvalidTransition)
	}
	if r.Checkpoint != nil && !occurredAt.Before(r.Checkpoint.ExpiresAt) {
		return fmt.Errorf("%w: pending generation checkpoint has expired", ErrInvalidEvent)
	}
	return nil
}

func (r Run) generationApproval(attempt int, stage string) *GenerationReview {
	if stage == "plan" {
		for i := len(r.Reviews) - 1; i >= 0; i-- {
			review := &r.Reviews[i]
			if review.Attempt != attempt || review.Stage != stage || review.Action != "approve" {
				continue
			}
			superseded := false
			for _, feedback := range r.PlanFeedback {
				if feedback.PlanCheckpointID == review.CheckpointID {
					superseded = true
					break
				}
			}
			if !superseded {
				return review
			}
		}
		return nil
	}
	if stage == "code" {
		plan := r.generationApproval(attempt, "plan")
		if plan == nil {
			return nil
		}
		for i := len(r.Reviews) - 1; i >= 0; i-- {
			review := &r.Reviews[i]
			orderedAfterPlan := review.RunRevision > 0 && plan.RunRevision > 0 && review.RunRevision > plan.RunRevision || review.RunRevision == 0 && plan.RunRevision == 0 && !review.DecidedAt.Before(plan.DecidedAt)
			if review.Attempt == attempt && review.Stage == stage && review.Action == "approve" && (review.PlanCheckpointID == "" || review.PlanCheckpointID == plan.CheckpointID) && orderedAfterPlan {
				return review
			}
		}
		return nil
	}
	for i := range r.Reviews {
		if r.Reviews[i].Attempt == attempt && r.Reviews[i].Stage == stage && r.Reviews[i].Action == "approve" {
			return &r.Reviews[i]
		}
	}
	return nil
}

func (r Run) GenerationApproval(attempt int, stage string) *GenerationReview {
	return r.generationApproval(attempt, stage)
}

func (r Run) CurrentPlanApproval(attempt int) *GenerationReview {
	return r.generationApproval(attempt, "plan")
}

func (r Run) validateGenerationEvent(event Event) error {
	if event.Checkpoint != nil && event.Type != EventGenerationCheckpointRequested && event.Type != EventGenerationRecovered || event.CheckpointID != "" && event.Type != EventGenerationCheckpointExpired || event.Recovery != nil && event.Type != EventGenerationRecovered || event.Review != nil && event.Type != EventGenerationReviewDecided || event.PlanFeedback != nil && event.Type != EventGenerationPlanFeedback || event.Outcome != "" && event.Type != EventGenerationStopped {
		return fmt.Errorf("%w: generation payload is not valid for this event type", ErrInvalidEvent)
	}
	if event.Type == EventGenerationCheckpointRequested || event.Type == EventGenerationCheckpointExpired || event.Type == EventGenerationRecovered || event.Type == EventGenerationReviewDecided || event.Type == EventGenerationPlanFeedback || event.Type == EventGenerationStopped {
		if event.ResolvedCommit != "" || event.Succeeded || len(event.ChangedTestPaths) != 0 || event.PatchDigest != "" || event.TestArtifactDigest != "" || event.ResultArtifactRef != "" || event.PRURL != "" || event.TerminationConfirmed {
			return fmt.Errorf("%w: generation review or stop cannot carry execution or publication results", ErrInvalidEvent)
		}
	}
	if event.Type == EventGenerationRecovered {
		stage := ""
		if event.Checkpoint != nil {
			stage = event.Checkpoint.Stage
		}
		wantKey := WorkKey(r.RunID, "generate", len(r.Attempts)) + ":" + stage
		if stage == "plan" && len(r.PlanFeedback) > 0 {
			wantKey = GenerationPlanFeedbackOperationKey(r.RunID, len(r.Attempts), r.PlanFeedback[len(r.PlanFeedback)-1])
		}
		if event.Recovery == nil || event.Recovery.OperationKey != wantKey || !sha256Pattern.MatchString(event.Recovery.InputDigest) || event.Checkpoint == nil || stage != "analysis" && stage != "plan" {
			return fmt.Errorf("%w: generation recovery must bind the current Analyze or Plan operation and checkpoint", ErrInvalidEvent)
		}
	}
	if r.Status == StatusWaitingReview && event.Type != EventGenerationReviewDecided && event.Type != EventGenerationCheckpointExpired && event.Type != EventGenerationPlanFeedback && event.Type != EventCancelRequested {
		return fmt.Errorf("%w: pending generation review permits only a decision or cancellation", ErrInvalidTransition)
	}
	// Check expiry against the supplied instant before projection timestamps are
	// normalized to database precision; replay never consults the wall clock.
	if event.Type == EventGenerationReviewDecided && event.Review != nil {
		if err := r.ValidateGenerationReview(*event.Review, event.OccurredAt); err != nil {
			return err
		}
	}
	if event.Type == EventGenerationPlanFeedback && event.PlanFeedback != nil {
		if err := r.ValidateGenerationPlanFeedback(*event.PlanFeedback, event.OccurredAt); err != nil {
			return err
		}
	}
	if (event.Type == EventGenerationCheckpointRequested || event.Type == EventGenerationRecovered) && event.Checkpoint != nil && !event.Checkpoint.ExpiresAt.After(event.OccurredAt) {
		return fmt.Errorf("%w: checkpoint must expire after it is requested", ErrInvalidEvent)
	}
	if event.Type == EventGenerationCompleted && r.Request.InputMode == InputModeModelGeneration {
		approval := r.generationApproval(len(r.Attempts), "code")
		if r.Checkpoint != nil || approval == nil || !strings.EqualFold(event.TestArtifactDigest, approval.ApprovedTestArtifactDigest) {
			return fmt.Errorf("%w: model output must match this attempt's code-approved test artifact", ErrInvalidTransition)
		}
	}
	return nil
}

func (next *Run) applyGenerationEvent(r Run, event Event) error {
	if r.Request.InputMode != InputModeModelGeneration || r.Stage != StageGenerate || len(r.Attempts) == 0 || r.Attempts[len(r.Attempts)-1].Status != AttemptRunning {
		return fmt.Errorf("%w: generation event requires an active model generation attempt", ErrInvalidTransition)
	}
	switch event.Type {
	case EventGenerationCheckpointRequested:
		if r.Status != StatusRunning || r.Checkpoint != nil || event.Checkpoint == nil {
			return fmt.Errorf("%w: generation checkpoint is not expected", ErrInvalidTransition)
		}
		checkpoint := *event.Checkpoint
		if err := checkpoint.Validate(r); err != nil {
			return err
		}
		planApproval := r.generationApproval(checkpoint.Attempt, "plan")
		planRevisionMismatch := checkpoint.Stage == "plan" && (checkpoint.PlanRevision > 0 && checkpoint.PlanRevision != r.NextPlanRevision(checkpoint.ArtifactRef) || r.PlanRevision > 0 && checkpoint.PlanRevision == 0)
		if checkpoint.Stage == "code" && planApproval != nil && (checkpoint.PlanRevision > 0 && checkpoint.PlanRevision != planApproval.PlanRevision || planApproval.PlanRevision > 0 && checkpoint.PlanRevision == 0) {
			planRevisionMismatch = true
		}
		feedbackSupersedesMismatch := checkpoint.Stage == "plan" && (len(r.PlanFeedback) > 0 && checkpoint.SupersedesCheckpointID != r.PlanFeedback[len(r.PlanFeedback)-1].PlanCheckpointID || len(r.PlanFeedback) == 0 && checkpoint.SupersedesCheckpointID != "")
		if checkpoint.IssuedRevision != 0 && checkpoint.IssuedRevision != event.ExpectedRevision+1 || !checkpoint.ExpiresAt.After(event.OccurredAt) || r.generationApproval(checkpoint.Attempt, checkpoint.Stage) != nil || checkpoint.Stage == "plan" && r.generationApproval(checkpoint.Attempt, "analysis") == nil || feedbackSupersedesMismatch || planRevisionMismatch || checkpoint.Stage == "code" && (planApproval == nil || checkpoint.PlanCheckpointID != "" && checkpoint.PlanCheckpointID != planApproval.CheckpointID) || slices.Contains(r.ExpiredCheckpointIDs, checkpoint.ID) {
			return fmt.Errorf("%w: checkpoint must be fresh and follow required prior-stage approvals", ErrInvalidTransition)
		}
		next.Checkpoint = &checkpoint
		if checkpoint.Stage == "plan" && checkpoint.PlanRevision > 0 {
			next.PlanRevision = checkpoint.PlanRevision
			next.PlanArtifactRef = checkpoint.ArtifactRef
		}
		next.Status = StatusWaitingReview
	case EventGenerationCheckpointExpired:
		if r.Status != StatusWaitingReview || r.Checkpoint == nil || event.CheckpointID == "" || event.CheckpointID != r.Checkpoint.ID || event.OccurredAt.Before(r.Checkpoint.ExpiresAt) {
			return fmt.Errorf("%w: only the current expired checkpoint may be resumed", ErrInvalidTransition)
		}
		next.ExpiredCheckpointIDs = append(slices.Clone(r.ExpiredCheckpointIDs), event.CheckpointID)
		next.Checkpoint = nil
		next.Status = StatusRunning
	case EventGenerationRecovered:
		if r.Status != StatusOutcomeUnknown || r.Checkpoint != nil || event.Checkpoint == nil {
			return fmt.Errorf("%w: only an unknown run without a checkpoint can recover a completed generation stage", ErrInvalidTransition)
		}
		checkpoint := *event.Checkpoint
		feedbackSupersedesMismatch := checkpoint.Stage == "plan" && (len(r.PlanFeedback) > 0 && checkpoint.SupersedesCheckpointID != r.PlanFeedback[len(r.PlanFeedback)-1].PlanCheckpointID || len(r.PlanFeedback) == 0 && checkpoint.SupersedesCheckpointID != "")
		planRevisionMismatch := checkpoint.PlanRevision > 0 && checkpoint.PlanRevision != r.NextPlanRevision(checkpoint.ArtifactRef) || r.PlanRevision > 0 && checkpoint.PlanRevision == 0
		if checkpoint.Stage != "analysis" && checkpoint.Stage != "plan" || checkpoint.Stage == "plan" && r.generationApproval(checkpoint.Attempt, "analysis") == nil || feedbackSupersedesMismatch || planRevisionMismatch || checkpoint.Validate(r) != nil || checkpoint.IssuedRevision != 0 && checkpoint.IssuedRevision != event.ExpectedRevision+1 || !checkpoint.ExpiresAt.After(event.OccurredAt) || slices.Contains(r.ExpiredCheckpointIDs, checkpoint.ID) {
			return fmt.Errorf("%w: recovered stage checkpoint is invalid", ErrInvalidTransition)
		}
		next.Checkpoint = &checkpoint
		if checkpoint.Stage == "plan" && checkpoint.PlanRevision > 0 {
			next.PlanRevision = checkpoint.PlanRevision
			next.PlanArtifactRef = checkpoint.ArtifactRef
		}
		next.Status = StatusWaitingReview
		next.LastError = ""
	case EventGenerationReviewDecided:
		if event.Review == nil {
			return fmt.Errorf("%w: generation review payload is required", ErrInvalidEvent)
		}
		review := *event.Review
		review.RunRevision = event.ExpectedRevision + 1
		if review.CheckpointExpiresAt.IsZero() && r.Checkpoint != nil {
			review.CheckpointExpiresAt = r.Checkpoint.ExpiresAt
		}
		if review.PlanRevision == 0 && r.Checkpoint != nil {
			review.PlanRevision = r.Checkpoint.PlanRevision
		}
		if review.Stage == "code" && review.PlanCheckpointID == "" && r.Checkpoint != nil {
			review.PlanCheckpointID = r.Checkpoint.PlanCheckpointID
			if review.PlanCheckpointID == "" {
				if plan := r.generationApproval(review.Attempt, "plan"); plan != nil {
					review.PlanCheckpointID = plan.CheckpointID
				}
			}
		}
		if review.Stage == "plan" && r.Checkpoint != nil {
			review.SupersedesCheckpointID = r.Checkpoint.SupersedesCheckpointID
		}
		review.ExpectedTestIDs = slices.Clone(review.ExpectedTestIDs)
		next.Reviews = append(next.Reviews, review)
		next.Checkpoint = nil
		next.Status = StatusRunning
		if review.Action == "reject" {
			next.Status = StatusRejected
			next.Attempts[len(next.Attempts)-1].Status = AttemptRejected
			at := event.OccurredAt
			next.Attempts[len(next.Attempts)-1].FinishedAt = &at
		}
	case EventGenerationPlanFeedback:
		if event.PlanFeedback == nil {
			return fmt.Errorf("%w: Plan feedback payload is required", ErrInvalidEvent)
		}
		feedback := *event.PlanFeedback
		feedback.RunRevision = event.ExpectedRevision + 1
		next.PlanFeedback = append(next.PlanFeedback, feedback)
		next.SupersededCheckpointIDs = append(slices.Clone(r.SupersededCheckpointIDs), feedback.PlanCheckpointID)
		if r.Checkpoint != nil && r.Checkpoint.Stage == "code" {
			next.SupersededCheckpointIDs = append(next.SupersededCheckpointIDs, r.Checkpoint.ID)
		}
		next.Checkpoint = nil
		next.Status = StatusRunning
	case EventGenerationStopped:
		if r.Status != StatusRunning || r.Checkpoint != nil || event.Outcome != "blocked" && event.Outcome != "inconclusive" {
			return fmt.Errorf("%w: model generation may stop only with an explicit blocked or inconclusive outcome", ErrInvalidTransition)
		}
		diagnostic, err := boundedDiagnostic(event.Diagnostic)
		if err != nil {
			return err
		}
		ref, err := boundedValue(event.EvidenceRef, 2048, "generation stop evidence reference")
		if err != nil || strings.TrimSpace(ref) == "" {
			return fmt.Errorf("%w: stopped generation requires evidence", ErrInvalidEvent)
		}
		next.Status = StatusBlocked
		next.GenerationOutcome = event.Outcome
		next.LastError = diagnostic
		next.EvidenceRef = ref
		next.Attempts[len(next.Attempts)-1].Status = AttemptBlocked
		at := event.OccurredAt
		next.Attempts[len(next.Attempts)-1].FinishedAt = &at
	}
	return nil
}

func (r Run) validateGenerationState() error {
	if r.Request.InputMode != InputModeModelGeneration {
		if r.Checkpoint != nil || r.PlanRevision != 0 || r.PlanArtifactRef != "" || len(r.ExpiredCheckpointIDs) != 0 || len(r.SupersededCheckpointIDs) != 0 || len(r.Reviews) != 0 || len(r.PlanFeedback) != 0 || r.GenerationOutcome != "" || r.Status == StatusWaitingReview || r.Status == StatusRejected || r.Status == StatusBlocked {
			return fmt.Errorf("%w: generation reviews and outcomes require model generation mode", ErrInvalidRun)
		}
		for _, attempt := range r.Attempts {
			if attempt.Status == AttemptBlocked || attempt.Status == AttemptRejected {
				return fmt.Errorf("%w: model attempt outcomes require model generation mode", ErrInvalidRun)
			}
		}
		return nil
	}
	if len(r.Attempts) > 0 && (r.Stage == StageSource || r.Stage == StageVerifyCommit || r.Stage == StageBaseline || r.Stage == StageArtifactInput) {
		return fmt.Errorf("%w: model attempts cannot precede source and baseline preparation", ErrInvalidRun)
	}
	if (r.Status == StatusWaitingReview) != (r.Checkpoint != nil) {
		return fmt.Errorf("%w: waiting review must have exactly one pending checkpoint", ErrInvalidRun)
	}
	if r.PlanRevision < 0 || (r.PlanRevision == 0) != (r.PlanArtifactRef == "") || r.PlanArtifactRef != "" && !sha256Pattern.MatchString(r.PlanArtifactRef) {
		return fmt.Errorf("%w: current Plan artifact revision binding is invalid", ErrInvalidRun)
	}
	if r.Checkpoint != nil {
		if err := r.Checkpoint.Validate(r); err != nil {
			return fmt.Errorf("%w: invalid pending checkpoint: %v", ErrInvalidRun, err)
		}
		if r.Checkpoint.IssuedRevision > 0 && r.Checkpoint.IssuedRevision != r.Revision || slices.Contains(r.ExpiredCheckpointIDs, r.Checkpoint.ID) {
			return fmt.Errorf("%w: active checkpoint revision or expiration history is invalid", ErrInvalidRun)
		}
		plan := r.generationApproval(r.Checkpoint.Attempt, "plan")
		feedbackSupersedesMismatch := r.Checkpoint.Stage == "plan" && (len(r.PlanFeedback) > 0 && r.Checkpoint.SupersedesCheckpointID != r.PlanFeedback[len(r.PlanFeedback)-1].PlanCheckpointID || len(r.PlanFeedback) == 0 && r.Checkpoint.SupersedesCheckpointID != "")
		planRevisionMismatch := r.Checkpoint.Stage == "plan" && (r.Checkpoint.PlanRevision > 0 && (r.Checkpoint.PlanRevision != r.PlanRevision || r.Checkpoint.ArtifactRef != r.PlanArtifactRef) || r.PlanRevision > 0 && r.Checkpoint.PlanRevision == 0) || r.Checkpoint.Stage == "code" && plan != nil && (r.Checkpoint.PlanRevision > 0 && r.Checkpoint.PlanRevision != plan.PlanRevision || plan.PlanRevision > 0 && r.Checkpoint.PlanRevision == 0)
		if !r.Checkpoint.ExpiresAt.After(r.UpdatedAt) || r.generationApproval(r.Checkpoint.Attempt, r.Checkpoint.Stage) != nil || r.Checkpoint.Stage == "code" && (plan == nil || r.Checkpoint.PlanCheckpointID != "" && r.Checkpoint.PlanCheckpointID != plan.CheckpointID) || feedbackSupersedesMismatch || planRevisionMismatch || slices.Contains(r.SupersededCheckpointIDs, r.Checkpoint.ID) {
			return fmt.Errorf("%w: checkpoint is expired, decided, or precedes plan approval", ErrInvalidRun)
		}
	}
	seenExpired := make(map[string]bool, len(r.ExpiredCheckpointIDs))
	for _, checkpointID := range r.ExpiredCheckpointIDs {
		if !validFlowIdent(checkpointID) || seenExpired[checkpointID] {
			return fmt.Errorf("%w: expired checkpoint history is invalid", ErrInvalidRun)
		}
		seenExpired[checkpointID] = true
	}
	seenSuperseded := make(map[string]bool, len(r.SupersededCheckpointIDs))
	for _, checkpointID := range r.SupersededCheckpointIDs {
		if !validFlowIdent(checkpointID) || seenSuperseded[checkpointID] || seenExpired[checkpointID] {
			return fmt.Errorf("%w: superseded checkpoint history is invalid", ErrInvalidRun)
		}
		seenSuperseded[checkpointID] = true
	}
	if r.GenerationOutcome != "" && r.GenerationOutcome != "blocked" && r.GenerationOutcome != "inconclusive" || (r.Status == StatusBlocked) != (r.GenerationOutcome != "") {
		return fmt.Errorf("%w: blocked generation requires an explicit outcome", ErrInvalidRun)
	}
	if (r.Status == StatusBlocked || r.Status == StatusRejected) && (r.Stage != StageGenerate || len(r.Attempts) == 0 || r.TestsAdded != 0) {
		return fmt.Errorf("%w: stopped generation cannot execute or publish", ErrInvalidRun)
	}
	if r.Status == StatusBlocked && (strings.TrimSpace(r.EvidenceRef) == "" || strings.TrimSpace(r.LastError) == "") {
		return fmt.Errorf("%w: blocked generation requires diagnostics and evidence", ErrInvalidRun)
	}
	if len(r.Attempts) > 0 {
		last := r.Attempts[len(r.Attempts)-1]
		if r.Status == StatusBlocked && last.Status != AttemptBlocked || r.Status == StatusRejected && last.Status != AttemptRejected {
			return fmt.Errorf("%w: stopped generation must close its active attempt", ErrInvalidRun)
		}
	}
	seen := make(map[string]bool, len(r.Reviews))
	stages := make(map[string]bool, len(r.Reviews))
	rejected := false
	previousAt := r.CreatedAt
	previousAttempt := 0
	previousReviewRevision := int64(0)
	for _, review := range r.Reviews {
		key := fmt.Sprint(review.Attempt) + ":" + review.Stage
		checkpointID := legacyGenerationCheckpointID(r.RunID, r.RequestDigest, review.Attempt, review.Stage, review.ArtifactRef)
		if review.CheckpointRevision > 0 {
			checkpointID = GenerationCheckpointID(r.RunID, r.RequestDigest, review.Attempt, review.Stage, review.ArtifactRef, review.CheckpointRevision)
		}
		if err := review.Validate(); err != nil || rejected || seen[review.DecisionID] || stages[key] && review.Stage == "analysis" || review.Attempt > len(r.Attempts) || review.Attempt < previousAttempt || review.DecidedAt.Before(previousAt) || review.DecidedAt.After(r.UpdatedAt) || review.CheckpointID != checkpointID || review.RunRevision > r.Revision || review.RunRevision > 0 && previousReviewRevision > 0 && review.RunRevision <= previousReviewRevision || !review.CheckpointExpiresAt.IsZero() && !review.DecidedAt.Before(review.CheckpointExpiresAt) {
			return fmt.Errorf("%w: generation review history is invalid or unbound", ErrInvalidRun)
		}
		attempt := r.Attempts[review.Attempt-1]
		if review.DecidedAt.Before(attempt.StartedAt) || attempt.FinishedAt != nil && review.DecidedAt.After(*attempt.FinishedAt) || review.PlanRevision > r.PlanRevision || review.Stage == "plan" && review.PlanRevision == r.PlanRevision && review.PlanRevision > 0 && review.ArtifactRef != r.PlanArtifactRef || review.Stage == "code" && !hasPlanApprovalForCode(r, review) {
			return fmt.Errorf("%w: review precedes its attempt or plan approval", ErrInvalidRun)
		}
		if review.Stage == "plan" {
			var latestFeedback *GenerationPlanFeedback
			for i := range r.PlanFeedback {
				feedback := &r.PlanFeedback[i]
				if review.RunRevision > 0 && feedback.RunRevision < review.RunRevision && (latestFeedback == nil || feedback.RunRevision > latestFeedback.RunRevision) {
					latestFeedback = feedback
				}
			}
			wantSupersedes := ""
			if latestFeedback != nil {
				wantSupersedes = latestFeedback.PlanCheckpointID
			}
			if review.SupersedesCheckpointID != wantSupersedes {
				return fmt.Errorf("%w: successor Plan review does not retain its superseded checkpoint binding", ErrInvalidRun)
			}
		}
		seen[review.DecisionID], stages[key] = true, true
		rejected = review.Action == "reject"
		previousAt, previousAttempt = review.DecidedAt, review.Attempt
		if review.RunRevision > 0 {
			previousReviewRevision = review.RunRevision
		}
	}
	feedbackIDs := make(map[string]bool, len(r.PlanFeedback))
	feedbackCheckpoints := make(map[string]bool, len(r.PlanFeedback))
	for i, feedback := range r.PlanFeedback {
		if err := feedback.Validate(); err != nil || feedback.RunID != r.RunID || feedback.RunRevision < 1 || feedbackIDs[feedback.FeedbackID] || feedbackCheckpoints[feedback.PlanCheckpointID] || feedback.CreatedAt.Before(r.CreatedAt) || feedback.CreatedAt.After(r.UpdatedAt) || feedback.RunRevision > r.Revision || !slices.Contains(r.SupersededCheckpointIDs, feedback.PlanCheckpointID) {
			return fmt.Errorf("%w: Plan feedback history is invalid or unbound", ErrInvalidRun)
		}
		approved := false
		for _, review := range r.Reviews {
			if review.Attempt == len(r.Attempts) && review.Stage == "plan" && review.Action == "approve" && review.CheckpointID == feedback.PlanCheckpointID && review.PlanRevision == feedback.PlanRevision && review.ArtifactRef == feedback.ArtifactRef && review.RunRevision > 0 && review.RunRevision < feedback.RunRevision && !review.CheckpointExpiresAt.IsZero() && feedback.CreatedAt.Before(review.CheckpointExpiresAt) {
				approved = true
			}
		}
		if !approved || feedback.PlanRevision > r.PlanRevision || i > 0 && feedback.RunRevision > 0 && r.PlanFeedback[i-1].RunRevision >= feedback.RunRevision {
			return fmt.Errorf("%w: Plan feedback does not bind an approved unexpired checkpoint", ErrInvalidRun)
		}
		feedbackIDs[feedback.FeedbackID], feedbackCheckpoints[feedback.PlanCheckpointID] = true, true
	}
	if (r.Status == StatusRejected) != rejected {
		return fmt.Errorf("%w: rejected generation must retain its attributable rejection", ErrInvalidRun)
	}
	for _, attempt := range r.Attempts {
		if attempt.Status == AttemptRejected && r.Status != StatusRejected || attempt.Status == AttemptBlocked && r.Status != StatusBlocked || attempt.Status == AttemptNoTests {
			return fmt.Errorf("%w: model attempt outcome differs from generation outcome", ErrInvalidRun)
		}
		if (attempt.Status == AttemptRejected || attempt.Status == AttemptBlocked) && (attempt.Number != len(r.Attempts) || attempt.FinishedAt == nil || len(attempt.ChangedTestPaths) > 0 || attempt.LastError != "") {
			return fmt.Errorf("%w: stopped model attempt cannot claim generated tests or worker failure", ErrInvalidRun)
		}
		if attempt.Status == AttemptRunning && attempt.Number != len(r.Attempts) {
			return fmt.Errorf("%w: only the current generation attempt can be running", ErrInvalidRun)
		}
		approval := r.generationApproval(attempt.Number, "code")
		if len(attempt.ChangedTestPaths) > 0 && (approval == nil || !strings.EqualFold(attempt.TestArtifactDigest, approval.ApprovedTestArtifactDigest)) {
			return fmt.Errorf("%w: generated test artifact lacks this attempt's code approval", ErrInvalidRun)
		}
	}
	return nil
}

func hasPlanApprovalForCode(run Run, code GenerationReview) bool {
	for i := len(run.Reviews) - 1; i >= 0; i-- {
		plan := run.Reviews[i]
		orderedBeforeCode := plan.RunRevision > 0 && code.RunRevision > 0 && plan.RunRevision < code.RunRevision || plan.RunRevision == 0 && code.RunRevision == 0 && !plan.DecidedAt.After(code.DecidedAt)
		if plan.Attempt != code.Attempt || plan.Stage != "plan" || plan.Action != "approve" || !orderedBeforeCode {
			continue
		}
		if code.PlanCheckpointID != "" && code.PlanCheckpointID != plan.CheckpointID || code.PlanRevision > 0 && code.PlanRevision != plan.PlanRevision || plan.PlanRevision > 0 && code.PlanRevision == 0 {
			continue
		}
		invalidated := false
		for _, feedback := range run.PlanFeedback {
			if feedback.PlanCheckpointID == plan.CheckpointID && (feedback.RunRevision == 0 || code.RunRevision == 0 || feedback.RunRevision < code.RunRevision) {
				invalidated = true
				break
			}
		}
		if !invalidated {
			return true
		}
	}
	return false
}
