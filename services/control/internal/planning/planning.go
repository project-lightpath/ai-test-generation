package planning

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrConflict            = errors.New("planning lifecycle conflict")
	ErrNotFound            = errors.New("plan not found")
	ErrAnalysisNotReady    = errors.New("plan requires an approved analysis")
	ErrAnalysisUnavailable = errors.New("approved-analysis authority is unavailable")
	ErrRunNotAdmitted      = errors.New("plan requires an admitted run")
	identifierPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)
	digestPattern          = regexp.MustCompile(`^[A-Za-z0-9_-]+:[A-Fa-f0-9]{8,}$`)
	sha256Pattern          = regexp.MustCompile(`^sha256:[A-Fa-f0-9]{64}$`)
	testIDPattern          = regexp.MustCompile(`^[A-Za-z0-9_$][A-Za-z0-9._$:/#-]*$`)
	symbolPattern          = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.]*#[A-Za-z_$][A-Za-z0-9_$]*$`)
	allowedPathPattern     = regexp.MustCompile(`^(src/test|tests)/$`)
)

const planMediaType = "application/vnd.atg.plan+json"

type Identity struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
}

type Artifact struct {
	ArtifactID string `json:"artifact_id"`
	MediaType  string `json:"media_type"`
	Digest     string `json:"digest"`
	URI        string `json:"uri,omitempty"`
	SizeBytes  *int64 `json:"size_bytes,omitempty"`
}

type Limitation struct {
	Code        string `json:"code"`
	Description string `json:"description"`
	Severity    string `json:"severity,omitempty"`
}

type Provenance struct {
	Contract         string            `json:"contract"`
	Version          string            `json:"version"`
	ProvenanceID     string            `json:"provenance_id"`
	RunID            string            `json:"run_id"`
	RecordedAt       time.Time         `json:"recorded_at"`
	Identities       []Identity        `json:"identities"`
	Artifacts        []Artifact        `json:"artifacts"`
	ContractVersions map[string]string `json:"contract_versions"`
	SourceRefs       []string          `json:"source_refs,omitempty"`
	Model            *Identity         `json:"model,omitempty"`
	Tools            []Identity        `json:"tools,omitempty"`
	Commands         []Artifact        `json:"commands,omitempty"`
	Environment      *Identity         `json:"environment,omitempty"`
	PromptDigest     string            `json:"prompt_digest,omitempty"`
	ArtifactManifest *Artifact         `json:"artifact_manifest,omitempty"`
	Limitations      []Limitation      `json:"limitations,omitempty"`
}

type ExpectedOutcome struct {
	TestID    string `json:"test_id"`
	Base      string `json:"base"`
	Candidate string `json:"candidate"`
}

type Coverage struct {
	ObjectiveRef     string            `json:"objective_ref"`
	Disposition      string            `json:"disposition"`
	Reason           string            `json:"reason,omitempty"`
	TestIDs          []string          `json:"test_ids,omitempty"`
	TargetSymbols    []string          `json:"target_symbols,omitempty"`
	ExpectedOutcomes []ExpectedOutcome `json:"expected_outcomes,omitempty"`
}

type Feasibility struct {
	ObjectiveRef string `json:"objective_ref"`
	Strategy     string `json:"strategy"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
}

type Step struct {
	StepID           string   `json:"step_id"`
	Stage            string   `json:"stage"`
	Action           string   `json:"action"`
	TestLevel        string   `json:"test_level,omitempty"`
	Setup            []string `json:"setup,omitempty"`
	Oracle           []string `json:"oracle,omitempty"`
	Cleanup          []string `json:"cleanup,omitempty"`
	MockPolicy       []string `json:"mock_policy,omitempty"`
	Exclusions       []string `json:"exclusions,omitempty"`
	ScenarioRefs     []string `json:"scenario_refs,omitempty"`
	Command          string   `json:"command,omitempty"`
	ExpectedEvidence []string `json:"expected_evidence,omitempty"`
}

// Plan is the canonical atg.plan v1 document. The API rejects unknown fields.
type Plan struct {
	Contract         string        `json:"contract"`
	Version          string        `json:"version"`
	PlanID           string        `json:"plan_id"`
	RunID            string        `json:"run_id"`
	AnalysisID       string        `json:"analysis_id"`
	AnalysisArtifact Artifact      `json:"analysis_artifact"`
	AnalysisRevision int64         `json:"analysis_revision"`
	Subject          Identity      `json:"subject"`
	PlanRevision     int64         `json:"plan_revision"`
	Supersedes       string        `json:"supersedes,omitempty"`
	FeedbackRefs     []string      `json:"feedback_refs,omitempty"`
	ObjectiveRefs    []string      `json:"objective_refs"`
	Steps            []Step        `json:"steps"`
	Status           string        `json:"status"`
	CreatedAt        time.Time     `json:"created_at"`
	ProvenanceRef    string        `json:"provenance_ref"`
	ArtifactRefs     []string      `json:"artifact_refs"`
	AllowedPaths     []string      `json:"allowed_paths,omitempty"`
	ApprovedBy       string        `json:"approved_by,omitempty"`
	Assumptions      []string      `json:"assumptions,omitempty"`
	Gaps             []string      `json:"gaps,omitempty"`
	CoverageMatrix   []Coverage    `json:"coverage_matrix"`
	Feasibility      []Feasibility `json:"feasibility"`
}

type Feedback struct {
	Contract           string    `json:"contract"`
	Version            string    `json:"version"`
	FeedbackID         string    `json:"feedback_id"`
	RunID              string    `json:"run_id"`
	CheckpointID       string    `json:"checkpoint_id,omitempty"`
	PlanID             string    `json:"plan_id,omitempty"`
	PlanRevision       int64     `json:"plan_revision,omitempty"`
	PlanArtifactDigest string    `json:"plan_artifact_digest,omitempty"`
	Source             string    `json:"source"`
	Actor              *Identity `json:"actor,omitempty"`
	Stage              string    `json:"stage"`
	Category           string    `json:"category"`
	AppliesTo          []string  `json:"applies_to,omitempty"`
	Resolution         string    `json:"resolution,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	Message            string    `json:"message"`
	Severity           string    `json:"severity"`
	EvidenceRefs       []string  `json:"evidence_refs,omitempty"`
}

type Reviewer struct {
	Identity         Identity `json:"identity"`
	Role             string   `json:"role"`
	AuthorizationRef string   `json:"authorization_ref"`
}

type Decision struct {
	DecisionID string    `json:"decision_id"`
	Reviewer   Reviewer  `json:"reviewer"`
	DecidedAt  time.Time `json:"decided_at"`
	Value      string    `json:"value"`
	Rationale  string    `json:"rationale,omitempty"`
}

type Checkpoint struct {
	Contract         string     `json:"contract"`
	Version          string     `json:"version"`
	CheckpointID     string     `json:"checkpoint_id"`
	RunID            string     `json:"run_id"`
	Kind             string     `json:"kind"`
	Revision         int64      `json:"revision"`
	State            string     `json:"state"`
	CreatedAt        time.Time  `json:"created_at"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	SupersededBy     string     `json:"superseded_by,omitempty"`
	Decision         *Decision  `json:"decision,omitempty"`
	Supersedes       string     `json:"supersedes,omitempty"`
	ReviewedArtifact *Artifact  `json:"reviewed_artifact,omitempty"`
}

type Record struct {
	TenantID                 string          `json:"tenant_id"`
	LifecycleRevision        int64           `json:"lifecycle_revision"`
	DecisionExpectedRevision int64           `json:"decision_expected_revision,omitempty"`
	Plan                     Plan            `json:"plan"`
	PlanArtifact             Artifact        `json:"plan_artifact"`
	PlanArtifactContent      json.RawMessage `json:"plan_artifact_content"`
	Provenance               Provenance      `json:"provenance"`
	Checkpoint               Checkpoint      `json:"checkpoint"`
}

type AnalysisApproval struct {
	AnalysisID       string
	RunID            string
	Revision         int64
	Outcome          string
	Artifact         Artifact
	Subject          Identity
	ObjectiveRefs    []string
	CheckpointID     string
	CheckpointState  string
	CheckpointDigest string
	Provenance       Provenance
	AllowedPaths     []string
}

type Principal struct {
	Identity         Identity
	Role             string
	AuthorizationRef string
}

type AnalysisAuthority interface {
	ApprovedAnalysis(context.Context, string, string, string) (AnalysisApproval, error)
}

type Store interface {
	CreatePlan(context.Context, string, string, string, Record, []RunEvent) (Record, bool, error)
	GetPlan(context.Context, string, string) (Record, error)
	GetPlanByIdempotencyKey(context.Context, string, string, string) (Record, bool, error)
	GetFeedback(context.Context, string, string) (FeedbackReplay, bool, error)
	DecidePlan(context.Context, string, string, int64, string, string, Record, RunEvent) (Record, error)
	RevisePlanWithFeedback(context.Context, string, string, int64, string, Feedback, Record, []RunEvent) (Record, bool, error)
}

type FeedbackReplay struct {
	RequestDigest   string
	SuccessorPlanID string
}

type RunEvent struct {
	Contract           string    `json:"contract"`
	Version            string    `json:"version"`
	EventID            string    `json:"event_id"`
	RunID              string    `json:"run_id"`
	EventType          string    `json:"event_type"`
	ExpectedRevision   int64     `json:"expected_revision"`
	OccurredAt         time.Time `json:"occurred_at"`
	CheckpointID       string    `json:"checkpoint_id,omitempty"`
	CheckpointKind     string    `json:"checkpoint_kind,omitempty"`
	Decision           string    `json:"decision,omitempty"`
	Supersedes         string    `json:"supersedes,omitempty"`
	Reason             string    `json:"reason,omitempty"`
	ActorID            string    `json:"actor_id,omitempty"`
	ActorRole          string    `json:"actor_role,omitempty"`
	AuthorizationRef   string    `json:"authorization_ref,omitempty"`
	DecisionID         string    `json:"decision_id,omitempty"`
	PlanID             string    `json:"plan_id,omitempty"`
	PlanRevision       int64     `json:"plan_revision,omitempty"`
	PlanArtifactID     string    `json:"plan_artifact_id,omitempty"`
	PlanArtifactDigest string    `json:"plan_artifact_digest,omitempty"`
	FeedbackID         string    `json:"feedback_id,omitempty"`
}

type Service struct {
	Store    Store
	Analysis AnalysisAuthority
	Now      func() time.Time
}

func (s *Service) Submit(ctx context.Context, tenantID, key, requestDigest string, principal Principal, plan Plan) (Record, bool, error) {
	if s == nil || s.Store == nil || s.Analysis == nil || !validID(tenantID) || !validID(key) || !sha256Pattern.MatchString(requestDigest) {
		return Record{}, false, errors.New("planning service is unavailable")
	}
	if !validReviewer(principal) {
		return Record{}, false, ErrConflict
	}
	if err := plan.Validate(); err != nil || plan.Status != "draft" || plan.PlanRevision != 1 || plan.Supersedes != "" || len(plan.FeedbackRefs) != 0 || plan.ApprovedBy != "" {
		return Record{}, false, fmt.Errorf("%w: new plan must be an unapproved revision-one draft", ErrConflict)
	}
	if prior, found, err := s.Store.GetPlanByIdempotencyKey(ctx, tenantID, key, requestDigest); err != nil {
		return Record{}, false, err
	} else if found {
		return prior, false, nil
	}
	approved, err := s.Analysis.ApprovedAnalysis(ctx, tenantID, plan.RunID, plan.AnalysisID)
	if err != nil {
		if errors.Is(err, ErrAnalysisNotReady) {
			return Record{}, false, ErrAnalysisNotReady
		}
		return Record{}, false, fmt.Errorf("%w: %v", ErrAnalysisUnavailable, err)
	}
	if !matchesApprovedAnalysis(plan, approved) {
		return Record{}, false, ErrAnalysisNotReady
	}
	created := s.now()
	if plan.CreatedAt.After(created.Add(time.Minute)) {
		return Record{}, false, fmt.Errorf("%w: plan creation time is in the future", ErrConflict)
	}
	plan.CreatedAt = created
	plan.ArtifactRefs = []string{planArtifactID(plan.PlanID, plan.PlanRevision)}
	plan.ProvenanceRef = derivedID("provenance-", plan.PlanID)
	planBytes, err := CanonicalJSON(plan)
	if err != nil {
		return Record{}, false, err
	}
	artifact := Artifact{ArtifactID: planArtifactID(plan.PlanID, plan.PlanRevision), MediaType: planMediaType, Digest: digest(planBytes), SizeBytes: int64Pointer(int64(len(planBytes)))}
	provenance := cloneProvenance(approved.Provenance)
	provenance.ProvenanceID, provenance.RunID, provenance.RecordedAt = plan.ProvenanceRef, plan.RunID, created
	provenance.Identities = appendUniqueIdentity(provenance.Identities, plan.Subject)
	provenance.Identities = appendUniqueIdentity(provenance.Identities, principal.Identity)
	provenance.Artifacts = []Artifact{artifact}
	provenance.SourceRefs = appendUniqueString(provenance.SourceRefs, approved.CheckpointID)
	provenance.SourceRefs = appendUniqueString(provenance.SourceRefs, approved.Provenance.ProvenanceID)
	provenance.ContractVersions["atg.plan"] = "1.0"
	provenance.ContractVersions["atg.feedback"] = "1.0"
	provenance.ContractVersions["atg.checkpoint"] = "1.0"
	checkpoint := Checkpoint{Contract: "atg.checkpoint", Version: "1.0", CheckpointID: checkpointID(plan.RunID, plan.PlanID, plan.PlanRevision, artifact.Digest),
		RunID: plan.RunID, Kind: "plan_review", Revision: plan.PlanRevision, State: "pending", CreatedAt: created,
		ReviewedArtifact: &artifact}
	record := Record{TenantID: tenantID, LifecycleRevision: 3, Plan: plan, PlanArtifact: artifact, PlanArtifactContent: planBytes, Provenance: provenance, Checkpoint: checkpoint}
	if err := record.Validate(); err != nil {
		return Record{}, false, err
	}
	events := []RunEvent{
		{Contract: "atg.run_event", Version: "1.0", EventID: eventID(plan.PlanID, "submitted"), RunID: plan.RunID, EventType: "plan_submitted", ExpectedRevision: 1, OccurredAt: created,
			PlanID: plan.PlanID, PlanRevision: plan.PlanRevision, PlanArtifactID: artifact.ArtifactID, PlanArtifactDigest: artifact.Digest},
		{Contract: "atg.run_event", Version: "1.0", EventID: eventID(plan.PlanID, "review-created"), RunID: plan.RunID, EventType: "checkpoint_created", ExpectedRevision: 2, OccurredAt: created,
			CheckpointID: checkpoint.CheckpointID, CheckpointKind: checkpoint.Kind},
	}
	return s.Store.CreatePlan(ctx, tenantID, key, requestDigest, record, events)
}

func (s *Service) Get(ctx context.Context, tenantID, planID string) (Record, error) {
	if s == nil || s.Store == nil || !validID(tenantID) || !validID(planID) {
		return Record{}, ErrNotFound
	}
	return s.Store.GetPlan(ctx, tenantID, planID)
}

func (s *Service) Decide(ctx context.Context, tenantID, planID string, expectedRevision int64, checkpointID, decisionID, action, rationale string, principal Principal) (Record, error) {
	if s == nil || s.Store == nil || expectedRevision < 1 || expectedRevision == 1<<63-1 || !validID(decisionID) || !validID(checkpointID) ||
		(action != "approved" && action != "rejected") || !validReviewer(principal) || len(rationale) > 2048 {
		return Record{}, ErrConflict
	}
	prior, err := s.Store.GetPlan(ctx, tenantID, planID)
	if err != nil {
		return Record{}, err
	}
	if prior.Checkpoint.Decision != nil && prior.Checkpoint.Decision.DecisionID == decisionID {
		decision := prior.Checkpoint.Decision
		if expectedRevision != prior.DecisionExpectedRevision || decision.Value != action || decision.Reviewer.Identity != principal.Identity || decision.Reviewer.Role != principal.Role ||
			decision.Reviewer.AuthorizationRef != principal.AuthorizationRef || decision.Rationale != rationale || prior.Checkpoint.CheckpointID != checkpointID {
			return Record{}, ErrConflict
		}
		return prior, nil
	}
	if prior.LifecycleRevision != expectedRevision || prior.Plan.Status != "draft" || prior.Checkpoint.State != "pending" || prior.Checkpoint.CheckpointID != checkpointID {
		return Record{}, ErrConflict
	}
	decidedAt := s.now()
	decision := &Decision{DecisionID: decisionID, Reviewer: Reviewer{Identity: principal.Identity, Role: principal.Role, AuthorizationRef: principal.AuthorizationRef},
		DecidedAt: decidedAt, Value: action, Rationale: rationale}
	prior.Plan.Status = action
	if action == "approved" {
		prior.Plan.ApprovedBy = principal.Identity.ID
	}
	prior.DecisionExpectedRevision = expectedRevision
	prior.Checkpoint.State = action
	prior.Checkpoint.Decision = decision
	prior.LifecycleRevision++
	event := RunEvent{Contract: "atg.run_event", Version: "1.0", EventID: eventID(decisionID, "decision"), RunID: prior.Plan.RunID, EventType: "decision_recorded", ExpectedRevision: expectedRevision,
		OccurredAt: decidedAt, CheckpointID: checkpointID, Decision: action, ActorID: principal.Identity.ID, ActorRole: principal.Role,
		AuthorizationRef: principal.AuthorizationRef, DecisionID: decisionID}
	return s.Store.DecidePlan(ctx, tenantID, planID, expectedRevision, checkpointID, decisionID, prior, event)
}

func (s *Service) Feedback(ctx context.Context, tenantID, planID string, expectedRevision int64, feedback Feedback, principal Principal) (Record, bool, error) {
	if s == nil || s.Store == nil || !validID(tenantID) || !validID(planID) || expectedRevision < 1 || expectedRevision > 1<<63-4 || !validReviewer(principal) {
		return Record{}, false, ErrConflict
	}
	if err := feedback.Validate(); err != nil || feedback.Actor != nil && *feedback.Actor != principal.Identity || feedback.PlanID != planID {
		return Record{}, false, ErrConflict
	}
	if feedback.Resolution != "" && feedback.Resolution != "open" {
		return Record{}, false, ErrConflict
	}
	feedback.Actor = &principal.Identity
	feedbackDigest := digestJSON(struct {
		ExpectedRevision int64    `json:"expected_revision"`
		Feedback         Feedback `json:"feedback"`
		Role             string   `json:"actor_role"`
		AuthorizationRef string   `json:"authorization_ref"`
	}{ExpectedRevision: expectedRevision, Feedback: feedback, Role: principal.Role, AuthorizationRef: principal.AuthorizationRef})
	feedback.Resolution = "applied"
	if previous, found, err := s.Store.GetFeedback(ctx, tenantID, feedback.FeedbackID); err != nil {
		return Record{}, false, err
	} else if found {
		if previous.RequestDigest != feedbackDigest {
			return Record{}, false, ErrConflict
		}
		replay, err := s.Store.GetPlan(ctx, tenantID, previous.SuccessorPlanID)
		return replay, false, err
	}
	prior, err := s.Store.GetPlan(ctx, tenantID, planID)
	if err != nil {
		return Record{}, false, err
	}
	if prior.LifecycleRevision != expectedRevision || prior.Plan.Status != "approved" || prior.Checkpoint.State != "approved" || prior.Checkpoint.Decision == nil ||
		prior.Checkpoint.Decision.Value != "approved" || prior.Plan.RunID != feedback.RunID || feedback.PlanID != planID ||
		feedback.PlanRevision != prior.Plan.PlanRevision || feedback.CheckpointID != prior.Checkpoint.CheckpointID ||
		feedback.PlanArtifactDigest != prior.PlanArtifact.Digest || feedback.Source != "human" || feedback.Stage != "plan" ||
		feedback.CreatedAt.Before(prior.Checkpoint.Decision.DecidedAt) || feedback.CreatedAt.After(s.now().Add(time.Minute)) {
		return Record{}, false, ErrConflict
	}
	created := feedback.CreatedAt
	successor := prior.Plan
	if prior.Plan.PlanRevision == 1<<63-1 {
		return Record{}, false, ErrConflict
	}
	successor.PlanID = revisionPlanID(prior.Plan.PlanID, prior.Plan.PlanRevision+1)
	if !validID(successor.PlanID) {
		return Record{}, false, ErrConflict
	}
	successor.PlanRevision++
	successor.Supersedes = prior.Plan.PlanID
	successor.FeedbackRefs = []string{feedback.FeedbackID}
	successor.Status = "draft"
	successor.ApprovedBy = ""
	successor.CreatedAt = created
	successor.ProvenanceRef = derivedID("provenance-", successor.PlanID)
	successor.ArtifactRefs = []string{planArtifactID(successor.PlanID, successor.PlanRevision)}
	planBytes, err := CanonicalJSON(successor)
	if err != nil {
		return Record{}, false, err
	}
	artifact := Artifact{ArtifactID: planArtifactID(successor.PlanID, successor.PlanRevision), MediaType: planMediaType, Digest: digest(planBytes), SizeBytes: int64Pointer(int64(len(planBytes)))}
	provenance := cloneProvenance(prior.Provenance)
	provenance.ProvenanceID, provenance.RecordedAt = successor.ProvenanceRef, created
	provenance.Identities = appendUniqueIdentity(provenance.Identities, principal.Identity)
	provenance.Artifacts = []Artifact{artifact}
	provenance.SourceRefs = appendUniqueString(provenance.SourceRefs, feedback.FeedbackID)
	provenance.ContractVersions["atg.feedback"] = "1.0"
	checkpoint := Checkpoint{Contract: "atg.checkpoint", Version: "1.0", CheckpointID: checkpointID(successor.RunID, successor.PlanID, successor.PlanRevision, artifact.Digest),
		RunID: successor.RunID, Kind: "plan_review", Revision: successor.PlanRevision, State: "pending", CreatedAt: created,
		Supersedes: prior.Checkpoint.CheckpointID, ReviewedArtifact: &artifact}
	newRecord := Record{TenantID: tenantID, LifecycleRevision: expectedRevision + 3, Plan: successor, PlanArtifact: artifact,
		PlanArtifactContent: planBytes, Provenance: provenance, Checkpoint: checkpoint}
	if err := newRecord.Validate(); err != nil {
		return Record{}, false, err
	}
	prior.Plan.Status = "superseded"
	prior.Checkpoint.State = "superseded"
	prior.Checkpoint.SupersededBy = checkpoint.CheckpointID
	events := []RunEvent{
		{Contract: "atg.run_event", Version: "1.0", EventID: eventID(feedback.FeedbackID, "return"), RunID: feedback.RunID, EventType: "return_to_plan", ExpectedRevision: expectedRevision,
			OccurredAt: created, Reason: feedback.Message, FeedbackID: feedback.FeedbackID, ActorID: principal.Identity.ID, ActorRole: principal.Role,
			AuthorizationRef: principal.AuthorizationRef},
		{Contract: "atg.run_event", Version: "1.0", EventID: eventID(successor.PlanID, "submitted"), RunID: successor.RunID, EventType: "plan_submitted", ExpectedRevision: expectedRevision + 1,
			OccurredAt: created, Supersedes: prior.Plan.PlanID, PlanID: successor.PlanID, PlanRevision: successor.PlanRevision,
			PlanArtifactID: artifact.ArtifactID, PlanArtifactDigest: artifact.Digest},
		{Contract: "atg.run_event", Version: "1.0", EventID: eventID(successor.PlanID, "review-created"), RunID: successor.RunID, EventType: "checkpoint_created", ExpectedRevision: expectedRevision + 2,
			OccurredAt: created, CheckpointID: checkpoint.CheckpointID, CheckpointKind: checkpoint.Kind},
	}
	return s.Store.RevisePlanWithFeedback(ctx, tenantID, planID, expectedRevision, feedbackDigest, feedback, newRecord, events)
}

func (p Plan) Validate() error {
	if p.Contract != "atg.plan" || p.Version != "1.0" || !validID(p.PlanID) || !validID(p.RunID) || !validID(p.AnalysisID) ||
		!validArtifact(p.AnalysisArtifact) || p.AnalysisArtifact.MediaType != "application/vnd.atg.analysis+json" || p.AnalysisRevision < 0 ||
		!validIdentity(p.Subject) || p.PlanRevision < 1 || !slices.Contains([]string{"draft", "approved", "rejected", "superseded"}, p.Status) || p.CreatedAt.IsZero() ||
		!validID(p.ProvenanceRef) || len(p.ObjectiveRefs) == 0 || len(p.Steps) == 0 || len(p.ArtifactRefs) == 0 || len(p.CoverageMatrix) == 0 || len(p.Feasibility) == 0 {
		return fmt.Errorf("invalid atg.plan document")
	}
	if p.Supersedes != "" && !validID(p.Supersedes) || p.ApprovedBy != "" && !validID(p.ApprovedBy) || !uniqueIDs(p.ObjectiveRefs) || !uniqueIDs(p.FeedbackRefs) || !uniqueIDs(p.ArtifactRefs) {
		return fmt.Errorf("invalid atg.plan identity references")
	}
	if p.PlanRevision == 1 && (p.Supersedes != "" || len(p.FeedbackRefs) != 0) || p.PlanRevision > 1 && (p.Supersedes == "" || len(p.FeedbackRefs) == 0) {
		return fmt.Errorf("plan revision lineage is incomplete")
	}
	for _, id := range p.ObjectiveRefs {
		if !validID(id) {
			return fmt.Errorf("invalid objective reference")
		}
	}
	if p.AllowedPaths != nil && len(p.AllowedPaths) == 0 || !uniqueStrings(p.AllowedPaths) {
		return fmt.Errorf("invalid allowed paths")
	}
	for _, path := range p.AllowedPaths {
		if !allowedPathPattern.MatchString(path) {
			return fmt.Errorf("invalid allowed path")
		}
	}
	stepIDs := map[string]bool{}
	for _, step := range p.Steps {
		if !validID(step.StepID) || step.Action == "" || !slices.Contains([]string{"analyze", "plan", "code", "execute", "evaluate"}, step.Stage) ||
			step.TestLevel != "" && !slices.Contains([]string{"unit", "component", "integration", "contract", "e2e"}, step.TestLevel) ||
			stepIDs[step.StepID] || !uniqueIDs(step.ScenarioRefs) || !uniqueIDs(step.ExpectedEvidence) {
			return fmt.Errorf("invalid plan step")
		}
		stepIDs[step.StepID] = true
	}
	coverageSeen := map[string]bool{}
	objectiveSet := make(map[string]bool, len(p.ObjectiveRefs))
	for _, id := range p.ObjectiveRefs {
		objectiveSet[id] = true
	}
	for _, coverage := range p.CoverageMatrix {
		if !objectiveSet[coverage.ObjectiveRef] || coverageSeen[coverage.ObjectiveRef] || !slices.Contains([]string{"planned", "excluded", "stated_gap", "not_evaluable"}, coverage.Disposition) ||
			(coverage.Disposition != "planned" && coverage.Reason == "") || !uniqueStrings(coverage.TestIDs) || !uniqueStrings(coverage.TargetSymbols) {
			return fmt.Errorf("invalid plan coverage matrix")
		}
		coverageSeen[coverage.ObjectiveRef] = true
		for _, id := range coverage.TestIDs {
			if !testIDPattern.MatchString(id) || len(id) > 1024 {
				return fmt.Errorf("invalid plan test id")
			}
		}
		for _, symbol := range coverage.TargetSymbols {
			if !symbolPattern.MatchString(symbol) {
				return fmt.Errorf("invalid plan target symbol")
			}
		}
		outcomes := map[string]bool{}
		for _, outcome := range coverage.ExpectedOutcomes {
			if !testIDPattern.MatchString(outcome.TestID) || len(outcome.TestID) > 1024 || (outcome.Base != "pass" && outcome.Base != "fail") || (outcome.Candidate != "pass" && outcome.Candidate != "fail") {
				return fmt.Errorf("invalid expected outcome")
			}
			key := outcome.TestID + "\x00" + outcome.Base + "\x00" + outcome.Candidate
			if outcomes[key] {
				return fmt.Errorf("duplicate expected outcome")
			}
			outcomes[key] = true
		}
	}
	if len(coverageSeen) != len(objectiveSet) {
		return fmt.Errorf("plan coverage must account for each objective")
	}
	feasibilitySeen := map[string]bool{}
	for _, item := range p.Feasibility {
		if !objectiveSet[item.ObjectiveRef] || feasibilitySeen[item.ObjectiveRef] || item.Strategy == "" ||
			!slices.Contains([]string{"available", "infeasible", "not_evaluable", "inconclusive"}, item.Status) {
			return fmt.Errorf("invalid plan feasibility")
		}
		feasibilitySeen[item.ObjectiveRef] = true
	}
	if len(feasibilitySeen) != len(objectiveSet) {
		return fmt.Errorf("plan feasibility must account for each objective")
	}
	return nil
}

func (r Record) Validate() error {
	if !validID(r.TenantID) || r.LifecycleRevision < 1 || r.Plan.Validate() != nil || !validArtifact(r.PlanArtifact) ||
		r.PlanArtifact.MediaType != planMediaType || r.PlanArtifactContent == nil || digest(r.PlanArtifactContent) != r.PlanArtifact.Digest ||
		r.PlanArtifact.SizeBytes == nil || *r.PlanArtifact.SizeBytes != int64(len(r.PlanArtifactContent)) || !validProvenance(r.Provenance) ||
		r.Provenance.ProvenanceID != r.Plan.ProvenanceRef || r.Provenance.RunID != r.Plan.RunID || !containsArtifact(r.Provenance.Artifacts, r.PlanArtifact) ||
		!slices.Contains(r.Plan.ArtifactRefs, r.PlanArtifact.ArtifactID) ||
		!slices.Contains(r.Provenance.Identities, r.Plan.Subject) ||
		r.Checkpoint.Contract != "atg.checkpoint" || r.Checkpoint.Version != "1.0" || !validID(r.Checkpoint.CheckpointID) ||
		r.Checkpoint.RunID != r.Plan.RunID || r.Checkpoint.Kind != "plan_review" || r.Checkpoint.Revision != r.Plan.PlanRevision || r.Checkpoint.CreatedAt.IsZero() ||
		r.Checkpoint.ReviewedArtifact == nil || !sameArtifact(*r.Checkpoint.ReviewedArtifact, r.PlanArtifact) {
		return fmt.Errorf("invalid canonical plan record")
	}
	if (r.Plan.PlanRevision == 1 && r.Checkpoint.Supersedes != "") || (r.Plan.PlanRevision > 1 && r.Checkpoint.Supersedes == "") {
		return fmt.Errorf("plan checkpoint lineage does not match its revision")
	}
	if !slices.Contains([]string{"pending", "approved", "rejected", "superseded"}, r.Checkpoint.State) ||
		r.Checkpoint.Supersedes != "" && !validID(r.Checkpoint.Supersedes) || r.Checkpoint.SupersededBy != "" && !validID(r.Checkpoint.SupersededBy) {
		return fmt.Errorf("invalid plan checkpoint state")
	}
	if r.Checkpoint.Decision != nil {
		decision := r.Checkpoint.Decision
		if !validID(decision.DecisionID) || !validReviewer(Principal{Identity: decision.Reviewer.Identity, Role: decision.Reviewer.Role, AuthorizationRef: decision.Reviewer.AuthorizationRef}) ||
			decision.DecidedAt.IsZero() || decision.Value != "approved" && decision.Value != "rejected" {
			return fmt.Errorf("invalid plan checkpoint decision")
		}
	} else if r.Checkpoint.State != "pending" {
		return fmt.Errorf("decided plan checkpoint has no decision")
	}
	var artifactPlan Plan
	decoder := json.NewDecoder(strings.NewReader(string(r.PlanArtifactContent)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&artifactPlan); err != nil || ValidatePlanJSON(r.PlanArtifactContent, artifactPlan) != nil || artifactPlan.Status != "draft" || artifactPlan.ApprovedBy != "" {
		return fmt.Errorf("invalid immutable plan artifact content")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("immutable plan artifact has trailing data")
	}
	statePlan := r.Plan
	statePlan.Status, statePlan.ApprovedBy = "draft", ""
	artifactJSON, err := CanonicalJSON(artifactPlan)
	if err != nil {
		return fmt.Errorf("encode immutable plan artifact: %w", err)
	}
	stateJSON, err := CanonicalJSON(statePlan)
	if err != nil || string(artifactJSON) != string(stateJSON) {
		return fmt.Errorf("plan state differs from its immutable artifact content")
	}
	if r.Plan.Status == "approved" && (r.Checkpoint.State != "approved" || r.Checkpoint.Decision == nil || r.Checkpoint.Decision.Value != "approved" ||
		r.Plan.ApprovedBy != r.Checkpoint.Decision.Reviewer.Identity.ID || r.DecisionExpectedRevision < 1) ||
		r.Plan.Status == "rejected" && (r.Checkpoint.State != "rejected" || r.Checkpoint.Decision == nil || r.Checkpoint.Decision.Value != "rejected" ||
			r.Plan.ApprovedBy != "" || r.DecisionExpectedRevision < 1) ||
		r.Plan.Status == "draft" && (r.Checkpoint.State != "pending" || r.Checkpoint.Decision != nil || r.Plan.ApprovedBy != "" || r.DecisionExpectedRevision != 0) ||
		r.Plan.Status == "superseded" && (r.Checkpoint.State != "superseded" || r.Checkpoint.SupersededBy == "" || r.Checkpoint.Decision == nil ||
			r.Checkpoint.Decision.Value != "approved" || r.Plan.ApprovedBy != r.Checkpoint.Decision.Reviewer.Identity.ID || r.DecisionExpectedRevision < 1) {
		return fmt.Errorf("canonical plan and review checkpoint state disagree")
	}
	return nil
}

func (f Feedback) Validate() error {
	if f.Contract != "atg.feedback" || f.Version != "1.0" || !validID(f.FeedbackID) || !validID(f.RunID) || !validID(f.CheckpointID) ||
		!validID(f.PlanID) || f.PlanRevision < 1 || !sha256Pattern.MatchString(f.PlanArtifactDigest) || f.Source != "human" || f.Stage != "plan" ||
		!slices.Contains([]string{"scope_change", "requirement_clarification", "expected_behavior", "excluded_case", "fixture_preference", "safety_constraint", "classification_override", "assertion_correction", "infrastructure", "other"}, f.Category) ||
		f.CreatedAt.IsZero() || strings.TrimSpace(f.Message) == "" || len(f.Message) > 8192 || !slices.Contains([]string{"info", "warning", "error"}, f.Severity) ||
		f.Resolution != "" && !slices.Contains([]string{"open", "applied", "rejected", "superseded"}, f.Resolution) || !uniqueIDs(f.AppliesTo) || !uniqueIDs(f.EvidenceRefs) ||
		f.Actor != nil && !validIdentity(*f.Actor) {
		return fmt.Errorf("invalid atg.feedback document")
	}
	return nil
}

func ValidatePlanJSON(raw []byte, plan Plan) error {
	if !utf8.Valid(raw) {
		return fmt.Errorf("atg.plan must use valid UTF-8")
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil || document == nil {
		return fmt.Errorf("atg.plan must be a JSON object")
	}
	for _, field := range []string{"contract", "version", "plan_id", "run_id", "analysis_id", "analysis_artifact", "analysis_revision", "subject",
		"plan_revision", "objective_refs", "steps", "status", "created_at", "provenance_ref", "artifact_refs", "coverage_matrix", "feasibility"} {
		if _, ok := document[field]; !ok {
			return fmt.Errorf("atg.plan is missing required field %q", field)
		}
	}
	if err := rejectJSONNull(raw); err != nil {
		return err
	}
	return plan.Validate()
}

func ValidateFeedbackJSON(raw []byte, feedback Feedback) error {
	if !utf8.Valid(raw) {
		return fmt.Errorf("atg.feedback must use valid UTF-8")
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil || document == nil {
		return fmt.Errorf("atg.feedback must be a JSON object")
	}
	for _, field := range []string{"contract", "version", "feedback_id", "run_id", "source", "stage", "category", "created_at", "message", "severity"} {
		if _, ok := document[field]; !ok {
			return fmt.Errorf("atg.feedback is missing required field %q", field)
		}
	}
	if err := rejectJSONNull(raw); err != nil {
		return err
	}
	return feedback.Validate()
}

func rejectJSONNull(raw []byte) error {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	var visit func(any) bool
	visit = func(current any) bool {
		switch item := current.(type) {
		case nil:
			return false
		case []any:
			for _, child := range item {
				if !visit(child) {
					return false
				}
			}
		case map[string]any:
			for _, child := range item {
				if !visit(child) {
					return false
				}
			}
		}
		return true
	}
	if !visit(value) {
		return fmt.Errorf("contract documents do not permit null values")
	}
	return nil
}

func matchesApprovedAnalysis(plan Plan, analysis AnalysisApproval) bool {
	return analysis.AnalysisID == plan.AnalysisID && analysis.RunID == plan.RunID && analysis.Revision == plan.AnalysisRevision &&
		(analysis.Outcome == "validated" || analysis.Outcome == "needs_human_review") && analysis.CheckpointState == "approved" &&
		sameArtifact(analysis.Artifact, plan.AnalysisArtifact) && analysis.Subject == plan.Subject && analysis.CheckpointID != "" &&
		analysis.CheckpointDigest == plan.AnalysisArtifact.Digest && sameIDs(analysis.ObjectiveRefs, plan.ObjectiveRefs) &&
		validProvenance(analysis.Provenance) && analysis.Provenance.RunID == plan.RunID &&
		containsArtifact(analysis.Provenance.Artifacts, analysis.Artifact) && slices.Contains(analysis.Provenance.Identities, plan.Subject) &&
		pathsWithin(plan.AllowedPaths, analysis.AllowedPaths)
}

func pathsWithin(requested, approved []string) bool {
	for _, path := range requested {
		if !slices.Contains(approved, path) {
			return false
		}
	}
	return true
}

func validProvenance(p Provenance) bool {
	if p.Contract != "atg.provenance" || p.Version != "1.0" || !validID(p.ProvenanceID) || !validID(p.RunID) || p.RecordedAt.IsZero() ||
		len(p.Identities) == 0 || len(p.Artifacts) == 0 || p.ContractVersions == nil || len(p.ContractVersions) == 0 ||
		p.PromptDigest != "" && !sha256Pattern.MatchString(p.PromptDigest) {
		return false
	}
	identities := map[Identity]bool{}
	for _, identity := range p.Identities {
		if !validIdentity(identity) || identities[identity] {
			return false
		}
		identities[identity] = true
	}
	for _, artifact := range p.Artifacts {
		if !validArtifact(artifact) {
			return false
		}
	}
	for contract, version := range p.ContractVersions {
		if strings.TrimSpace(contract) == "" || strings.TrimSpace(version) == "" {
			return false
		}
	}
	if !uniqueIDs(p.SourceRefs) {
		return false
	}
	if p.Model != nil && !validIdentity(*p.Model) || p.Environment != nil && !validIdentity(*p.Environment) ||
		p.ArtifactManifest != nil && !validArtifact(*p.ArtifactManifest) {
		return false
	}
	for _, tool := range p.Tools {
		if !validIdentity(tool) {
			return false
		}
	}
	for _, command := range p.Commands {
		if !validArtifact(command) {
			return false
		}
	}
	for _, limitation := range p.Limitations {
		if !validID(limitation.Code) || limitation.Description == "" || limitation.Severity != "" && !slices.Contains([]string{"info", "warning", "error"}, limitation.Severity) {
			return false
		}
	}
	return true
}

func containsArtifact(artifacts []Artifact, want Artifact) bool {
	for _, artifact := range artifacts {
		if sameArtifact(artifact, want) {
			return true
		}
	}
	return false
}

func sameArtifact(a, b Artifact) bool {
	if a.ArtifactID != b.ArtifactID || a.MediaType != b.MediaType || a.Digest != b.Digest || a.URI != b.URI {
		return false
	}
	if a.SizeBytes == nil || b.SizeBytes == nil {
		return a.SizeBytes == nil && b.SizeBytes == nil
	}
	return *a.SizeBytes == *b.SizeBytes
}

func cloneProvenance(provenance Provenance) Provenance {
	versions := make(map[string]string, len(provenance.ContractVersions))
	for key, value := range provenance.ContractVersions {
		versions[key] = value
	}
	provenance.ContractVersions = versions
	provenance.Identities = slices.Clone(provenance.Identities)
	provenance.Artifacts = slices.Clone(provenance.Artifacts)
	provenance.SourceRefs = slices.Clone(provenance.SourceRefs)
	provenance.Tools = slices.Clone(provenance.Tools)
	provenance.Commands = slices.Clone(provenance.Commands)
	provenance.Limitations = slices.Clone(provenance.Limitations)
	return provenance
}

func appendUniqueIdentity(values []Identity, value Identity) []Identity {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func appendUniqueString(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

func validIdentity(i Identity) bool {
	return i.Kind != "" && validID(i.ID) && (i.Version == "" || strings.TrimSpace(i.Version) == i.Version) &&
		(i.Digest == "" || digestPattern.MatchString(i.Digest))
}

func validArtifact(a Artifact) bool {
	return validID(a.ArtifactID) && a.MediaType != "" && digestPattern.MatchString(a.Digest) && (a.SizeBytes == nil || *a.SizeBytes >= 0)
}

func validReviewer(p Principal) bool {
	return validIdentity(p.Identity) && strings.TrimSpace(p.Role) != "" && len(p.Role) <= 128 &&
		!strings.ContainsAny(p.Role, "\x00\t\n\v\f\r") && validID(p.AuthorizationRef)
}

func validID(v string) bool { return identifierPattern.MatchString(v) }

func uniqueIDs(values []string) bool {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if !validID(value) || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

func uniqueStrings(values []string) bool {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

func sameIDs(a, b []string) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC().Truncate(time.Microsecond)
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func planArtifactID(planID string, _ int64) string {
	candidate := "artifact-" + planID
	if validID(candidate) {
		return candidate
	}
	return derivedID("artifact-", planID)
}

func revisionPlanID(planID string, revision int64) string {
	candidate := fmt.Sprintf("%s-r%d", planID, revision)
	if validID(candidate) {
		return candidate
	}
	return derivedID("plan-r", fmt.Sprintf("%s:%d", planID, revision))
}

func checkpointID(runID, planID string, revision int64, digest string) string {
	return derivedID("checkpoint-", fmt.Sprintf("%s:%s:%d:%s", runID, planID, revision, digest))
}

func eventID(id, suffix string) string { return derivedID("event-", id+":"+suffix) }

func derivedID(prefix, value string) string {
	candidate := prefix + value
	if len(candidate) <= 256 && identifierPattern.MatchString(candidate) {
		return candidate
	}
	sum := sha256.Sum256([]byte(value))
	return prefix + hex.EncodeToString(sum[:])
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func digestJSON(value any) string {
	data, _ := CanonicalJSON(value)
	return digest(data)
}

func CanonicalJSON(value any) ([]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var normalized any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(normalized); err != nil {
		return nil, err
	}
	canonical := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
	return escapeNonASCII(canonical), nil
}

func escapeNonASCII(value []byte) []byte {
	var builder strings.Builder
	for len(value) > 0 {
		r, size := utf8.DecodeRune(value)
		if r <= 0x7f {
			builder.WriteByte(byte(r))
		} else if r <= 0xffff {
			fmt.Fprintf(&builder, "\\u%04x", r)
		} else {
			r -= 0x10000
			fmt.Fprintf(&builder, "\\u%04x\\u%04x", 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		}
		value = value[size:]
	}
	return []byte(builder.String())
}

func int64Pointer(value int64) *int64 { return &value }
