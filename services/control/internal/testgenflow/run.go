package testgenflow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const DefaultMaxGenerationAttempts = 6

const (
	InputModeArtifactInput   = "artifact_input"
	InputModeModelGeneration = "model_generation"
	CompletionModePatchOnly  = "patch_only"
)

var (
	ErrInvalidRequest      = errors.New("invalid test-generation development request")
	ErrInvalidRun          = errors.New("invalid test-generation development run")
	ErrInvalidEvent        = errors.New("invalid test-generation development event")
	ErrInvalidTransition   = errors.New("invalid test-generation development transition")
	ErrRevisionConflict    = errors.New("test-generation development run revision conflict")
	ErrRunNotFound         = errors.New("test-generation development run not found")
	ErrIdempotencyConflict = errors.New("test-generation development idempotency conflict")
	ErrEventConflict       = errors.New("test-generation development event conflict")
	ErrRunCorrupt          = errors.New("stored test-generation development run is corrupt")

	flowIDPattern         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)
	commitPattern         = regexp.MustCompile(`^(?:[A-Fa-f0-9]{40}|[A-Fa-f0-9]{64})$`)
	sha256Pattern         = regexp.MustCompile(`^sha256:[A-Fa-f0-9]{64}$`)
	profileVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	issueIIDPattern       = regexp.MustCompile(`^[0-9]{1,20}$`)
	branchNameRegexp      = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)
)

type Status string

const (
	StatusQueued          Status = "queued"
	StatusRunning         Status = "running"
	StatusCancelRequested Status = "cancel_requested"
	StatusCompleted       Status = "completed"
	StatusFailed          Status = "failed"
	StatusCancelled       Status = "cancelled"
	StatusOutcomeUnknown  Status = "outcome_unknown"
	StatusWaitingReview   Status = "waiting_review"
	StatusRejected        Status = "rejected"
	StatusBlocked         Status = "blocked"
)

type Stage string

const (
	StageSource        Stage = "source"
	StageVerifyCommit  Stage = "verify_commit"
	StageBaseline      Stage = "baseline_package"
	StageGenerate      Stage = "generate_tests"
	StageArtifactInput Stage = "artifact_input"
	StageFocusedTest   Stage = "focused_test"
	StageFinalVerify   Stage = "final_verify"
	StageOpenPR        Stage = "open_pr"
	StagePublishPatch  Stage = "publish_patch"
	StageDone          Stage = "done"
)

type AttemptStatus string

const (
	AttemptRunning   AttemptStatus = "running"
	AttemptGenerated AttemptStatus = "generated"
	AttemptAccepted  AttemptStatus = "accepted"
	AttemptNoTests   AttemptStatus = "no_tests"
	AttemptFailed    AttemptStatus = "failed"
	AttemptRejected  AttemptStatus = "rejected"
	AttemptBlocked   AttemptStatus = "blocked"
)

type EventType string

const (
	EventSourceResolved                EventType = "source_resolved"
	EventSignatureVerified             EventType = "signature_verified"
	EventBaselineCompleted             EventType = "baseline_completed"
	EventGenerationStarted             EventType = "generation_started"
	EventGenerationCompleted           EventType = "generation_completed"
	EventGenerationCheckpointRequested EventType = "generation_checkpoint_requested"
	EventGenerationCheckpointExpired   EventType = "generation_checkpoint_expired"
	EventGenerationRecovered           EventType = "generation_recovered"
	EventGenerationReviewDecided       EventType = "generation_review_decided"
	EventGenerationPlanFeedback        EventType = "generation_plan_feedback"
	EventGenerationStopped             EventType = "generation_stopped"
	EventArtifactInputCompleted        EventType = "artifact_input_completed"
	EventFocusedTestCompleted          EventType = "focused_test_completed"
	EventFinalVerifyCompleted          EventType = "final_verify_completed"
	EventPRCompleted                   EventType = "pr_completed"
	EventPatchPublished                EventType = "patch_published"
	EventStageFailed                   EventType = "stage_failed"
	EventCancelRequested               EventType = "cancel_requested"
	EventCancelled                     EventType = "cancelled"
	EventOutcomeUnknown                EventType = "outcome_unknown"
)

type Request struct {
	RepositoryURL       string             `json:"repository_url"`
	Revision            string             `json:"revision"`
	BaseBranch          string             `json:"base_branch"`
	IssueIID            string             `json:"issue_iid,omitempty"`
	Subdirectory        string             `json:"subdirectory"`
	ProfileID           string             `json:"profile_id"`
	ProfileVersion      string             `json:"profile_version"`
	ProfileDigest       string             `json:"profile_digest"`
	VerifyCommit        bool               `json:"verify_commit"`
	InputMode           string             `json:"input_mode,omitempty"`
	InputArtifactDigest string             `json:"input_artifact_digest,omitempty"`
	CompletionMode      string             `json:"completion_mode,omitempty"`
	Generation          *GenerationRequest `json:"generation,omitempty"`
	Admission           *AdmissionBinding  `json:"admission,omitempty"`
}

type GenerationAttempt struct {
	Number                 int           `json:"number"`
	Status                 AttemptStatus `json:"status"`
	ChangedTestPaths       []string      `json:"changed_test_paths,omitempty"`
	PatchDigest            string        `json:"patch_digest,omitempty"`
	TestArtifactDigest     string        `json:"test_artifact_digest,omitempty"`
	FocusedTestEvidenceRef string        `json:"focused_test_evidence_ref,omitempty"`
	LastError              string        `json:"last_error,omitempty"`
	StartedAt              time.Time     `json:"started_at"`
	FinishedAt             *time.Time    `json:"finished_at,omitempty"`
}

type Candidate struct {
	Status                 AttemptStatus `json:"status"`
	ChangedTestPaths       []string      `json:"changed_test_paths"`
	PatchDigest            string        `json:"patch_digest"`
	TestArtifactDigest     string        `json:"test_artifact_digest"`
	FocusedTestEvidenceRef string        `json:"focused_test_evidence_ref,omitempty"`
}

type Run struct {
	RunID                   string                   `json:"run_id"`
	IdempotencyKey          string                   `json:"idempotency_key"`
	RequestDigest           string                   `json:"request_digest"`
	Request                 Request                  `json:"request"`
	Status                  Status                   `json:"status"`
	Stage                   Stage                    `json:"stage"`
	Revision                int64                    `json:"revision"`
	MaxAttempts             int                      `json:"max_attempts"`
	ResolvedCommit          string                   `json:"resolved_commit,omitempty"`
	Attempts                []GenerationAttempt      `json:"generation_attempts"`
	TestsAdded              int                      `json:"tests_added"`
	ChangedTestPaths        []string                 `json:"changed_test_paths"`
	PatchDigest             string                   `json:"patch_digest,omitempty"`
	Candidate               *Candidate               `json:"candidate,omitempty"`
	TestArtifactDigest      string                   `json:"test_artifact_digest,omitempty"`
	ResultArtifactRef       string                   `json:"result_artifact_ref,omitempty"`
	PRURL                   string                   `json:"pr_url"`
	EvidenceRef             string                   `json:"evidence_ref,omitempty"`
	LastError               string                   `json:"last_error,omitempty"`
	CreatedAt               time.Time                `json:"created_at"`
	UpdatedAt               time.Time                `json:"updated_at"`
	CancelRequestedAt       *time.Time               `json:"cancel_requested_at,omitempty"`
	Checkpoint              *GenerationCheckpoint    `json:"checkpoint,omitempty"`
	PlanRevision            int64                    `json:"plan_revision,omitempty"`
	PlanArtifactRef         string                   `json:"plan_artifact_ref,omitempty"`
	ExpiredCheckpointIDs    []string                 `json:"expired_checkpoint_ids,omitempty"`
	SupersededCheckpointIDs []string                 `json:"superseded_checkpoint_ids,omitempty"`
	Reviews                 []GenerationReview       `json:"reviews,omitempty"`
	PlanFeedback            []GenerationPlanFeedback `json:"plan_feedback,omitempty"`
	GenerationOutcome       string                   `json:"generation_outcome,omitempty"`
	Admission               json.RawMessage          `json:"admission,omitempty"`
}

type Event struct {
	ID                   string                  `json:"event_id"`
	ExpectedRevision     int64                   `json:"expected_revision"`
	Type                 EventType               `json:"event_type"`
	OccurredAt           time.Time               `json:"occurred_at"`
	ResolvedCommit       string                  `json:"resolved_commit,omitempty"`
	Succeeded            bool                    `json:"succeeded,omitempty"`
	ChangedTestPaths     []string                `json:"changed_test_paths,omitempty"`
	PatchDigest          string                  `json:"patch_digest,omitempty"`
	TestArtifactDigest   string                  `json:"test_artifact_digest,omitempty"`
	ResultArtifactRef    string                  `json:"result_artifact_ref,omitempty"`
	Diagnostic           string                  `json:"diagnostic,omitempty"`
	PRURL                string                  `json:"pr_url,omitempty"`
	EvidenceRef          string                  `json:"evidence_ref,omitempty"`
	TerminationConfirmed bool                    `json:"termination_confirmed,omitempty"`
	Checkpoint           *GenerationCheckpoint   `json:"checkpoint,omitempty"`
	CheckpointID         string                  `json:"checkpoint_id,omitempty"`
	Recovery             *GenerationRecovery     `json:"recovery,omitempty"`
	Review               *GenerationReview       `json:"review,omitempty"`
	PlanFeedback         *GenerationPlanFeedback `json:"plan_feedback,omitempty"`
	Outcome              string                  `json:"outcome,omitempty"`
}

func NewRun(runID, idempotencyKey string, request Request, maxAttempts int, now time.Time) (Run, error) {
	run, err := newRunSeed(runID, idempotencyKey, request, maxAttempts, now)
	if err != nil {
		return Run{}, err
	}
	if err := run.Validate(); err != nil {
		return Run{}, err
	}
	return run, nil
}

func newRunSeed(runID, idempotencyKey string, request Request, maxAttempts int, now time.Time) (Run, error) {
	request.Revision = strings.ToLower(request.Revision)
	if err := request.Validate(); err != nil {
		return Run{}, err
	}
	if !validFlowIdent(runID) || !validFlowIdent(idempotencyKey) || strings.TrimSpace(idempotencyKey) != idempotencyKey {
		return Run{}, fmt.Errorf("%w: run and idempotency identities are required", ErrInvalidRequest)
	}
	if maxAttempts < 1 || maxAttempts > DefaultMaxGenerationAttempts {
		return Run{}, fmt.Errorf("%w: generation attempts must be between 1 and %d", ErrInvalidRequest, DefaultMaxGenerationAttempts)
	}
	if now.IsZero() {
		return Run{}, fmt.Errorf("%w: creation time is required", ErrInvalidRequest)
	}
	now = now.UTC().Truncate(time.Microsecond)
	requestDigest, err := requestDigest(request, maxAttempts)
	if err != nil {
		return Run{}, fmt.Errorf("%w: encode request: %v", ErrInvalidRequest, err)
	}
	run := Run{
		RunID:            runID,
		IdempotencyKey:   idempotencyKey,
		RequestDigest:    requestDigest,
		Request:          request,
		Status:           StatusQueued,
		Stage:            StageSource,
		Revision:         1,
		MaxAttempts:      maxAttempts,
		Attempts:         []GenerationAttempt{},
		ChangedTestPaths: []string{},
		PRURL:            "",
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if request.Admission != nil && request.Admission.blocked() {
		run.Status, run.LastError = StatusBlocked, request.Admission.blockedReason()
	}
	if request.Admission != nil {
		run.Admission, err = run.encodeAdmissionDocuments()
		if err != nil {
			return Run{}, fmt.Errorf("%w: encode admission documents: %v", ErrInvalidRequest, err)
		}
	}
	return cloneRun(run), nil
}

func (r Request) Validate() error {
	repository, err := url.Parse(r.RepositoryURL)
	if err != nil || repository.Host == "" || repository.User != nil || repository.RawQuery != "" || repository.Fragment != "" || !validRepositoryScheme(repository) {
		return fmt.Errorf("%w: repository URL must be credential-free HTTPS, or host-local HTTP for local development", ErrInvalidRequest)
	}
	if !commitPattern.MatchString(r.Revision) {
		return fmt.Errorf("%w: revision must be an immutable Git commit", ErrInvalidRequest)
	}
	if !validBranch(r.BaseBranch) {
		return fmt.Errorf("%w: base branch is invalid", ErrInvalidRequest)
	}
	if r.IssueIID != "" && !issueIIDPattern.MatchString(r.IssueIID) {
		return fmt.Errorf("%w: issue IID is invalid", ErrInvalidRequest)
	}
	if !validSubdirectory(r.Subdirectory) {
		return fmt.Errorf("%w: project subdirectory must be a normalized relative path", ErrInvalidRequest)
	}
	if !validFlowIdent(r.ProfileID) || !profileVersionPattern.MatchString(r.ProfileVersion) || !sha256Pattern.MatchString(r.ProfileDigest) {
		return fmt.Errorf("%w: immutable execution-profile identity is required", ErrInvalidRequest)
	}
	if r.InputMode != "" && r.InputMode != InputModeArtifactInput && r.InputMode != InputModeModelGeneration {
		return fmt.Errorf("%w: unsupported input mode", ErrInvalidRequest)
	}
	if r.InputMode == InputModeArtifactInput && !sha256Pattern.MatchString(r.InputArtifactDigest) || r.InputMode != InputModeArtifactInput && r.InputArtifactDigest != "" {
		return fmt.Errorf("%w: artifact input requires a SHA256 content address and explicit mode", ErrInvalidRequest)
	}
	if r.CompletionMode != "" && r.CompletionMode != CompletionModePatchOnly {
		return fmt.Errorf("%w: unsupported completion mode", ErrInvalidRequest)
	}
	if r.InputMode == InputModeModelGeneration {
		if r.Generation == nil || r.CompletionMode != CompletionModePatchOnly {
			return fmt.Errorf("%w: model generation requires generation input and patch-only completion", ErrInvalidRequest)
		}
		if err := r.Generation.Validate(); err != nil {
			return err
		}
	} else if r.Generation != nil {
		return fmt.Errorf("%w: generation input requires explicit model generation mode", ErrInvalidRequest)
	}
	if r.Admission != nil {
		if !contractIDPattern.MatchString(r.ProfileID) {
			return fmt.Errorf("%w: invalid admission profile identity", ErrInvalidRequest)
		}
		return r.Admission.validate(r)
	}
	return nil
}

func (r Run) Apply(event Event) (Run, error) {
	if err := r.Validate(); err != nil {
		return Run{}, err
	}
	if !validFlowIdent(event.ID) || event.ExpectedRevision < 1 || event.OccurredAt.IsZero() || event.OccurredAt.Before(r.CreatedAt) {
		return Run{}, fmt.Errorf("%w: event identity, revision, or timestamp is invalid", ErrInvalidEvent)
	}
	if event.ExpectedRevision != r.Revision {
		return Run{}, ErrRevisionConflict
	}
	if !isActive(r.Status) && !(r.Status == StatusCancelRequested && (event.Type == EventCancelled || event.Type == EventOutcomeUnknown)) && !(r.Status == StatusOutcomeUnknown && event.Type == EventGenerationRecovered) {
		return Run{}, fmt.Errorf("%w: run is already %s", ErrInvalidTransition, r.Status)
	}
	if event.OccurredAt.Before(r.UpdatedAt) {
		return Run{}, fmt.Errorf("%w: event timestamp precedes the current run state", ErrInvalidEvent)
	}
	if err := r.validateGenerationEvent(event); err != nil {
		return Run{}, err
	}
	event.OccurredAt = event.OccurredAt.UTC().Truncate(time.Microsecond)
	if event.Type == EventGenerationReviewDecided && event.Review != nil {
		review := *event.Review
		review.DecidedAt = event.OccurredAt
		event.Review = &review
	}
	next := cloneRun(r)
	next.Revision++
	next.UpdatedAt = event.OccurredAt

	switch event.Type {
	case EventSourceResolved:
		if r.Status != StatusQueued || r.Stage != StageSource || !commitPattern.MatchString(event.ResolvedCommit) || !strings.EqualFold(event.ResolvedCommit, r.Request.Revision) {
			return Run{}, fmt.Errorf("%w: resolved source must match the pinned request revision", ErrInvalidTransition)
		}
		next.Status = StatusRunning
		next.ResolvedCommit = strings.ToLower(event.ResolvedCommit)
		if r.Request.VerifyCommit {
			next.Stage = StageVerifyCommit
		} else {
			next.Stage = StageBaseline
		}
	case EventSignatureVerified:
		if r.Status != StatusRunning || r.Stage != StageVerifyCommit {
			return Run{}, fmt.Errorf("%w: signature result is not expected at this stage", ErrInvalidTransition)
		}
		if !event.Succeeded {
			return failedRun(r, event, "source signature verification failed")
		}
		next.Stage = StageBaseline
	case EventBaselineCompleted:
		if r.Status != StatusRunning || r.Stage != StageBaseline {
			return Run{}, fmt.Errorf("%w: baseline result is not expected at this stage", ErrInvalidTransition)
		}
		if !event.Succeeded {
			return failedRun(r, event, "baseline execution failed")
		}
		if r.Request.InputMode == InputModeArtifactInput {
			next.Stage = StageArtifactInput
		} else {
			next.Stage = StageGenerate
		}
	case EventGenerationStarted:
		if r.Status != StatusRunning || r.Stage != StageGenerate || r.Request.InputMode == InputModeArtifactInput || len(r.Attempts) >= r.MaxAttempts || len(r.Attempts) > 0 && r.Attempts[len(r.Attempts)-1].Status == AttemptRunning {
			return Run{}, fmt.Errorf("%w: generation attempt is not authorized", ErrInvalidTransition)
		}
		next.Attempts = append(next.Attempts, GenerationAttempt{
			Number:    len(r.Attempts) + 1,
			Status:    AttemptRunning,
			StartedAt: event.OccurredAt.UTC(),
		})
	case EventGenerationCompleted:
		if r.Status != StatusRunning || r.Stage != StageGenerate || len(r.Attempts) == 0 || r.Attempts[len(r.Attempts)-1].Status != AttemptRunning {
			return Run{}, fmt.Errorf("%w: generation result has no active attempt", ErrInvalidTransition)
		}
		paths, err := validateTestPaths(event.ChangedTestPaths)
		if err != nil {
			return Run{}, err
		}
		attempt := &next.Attempts[len(next.Attempts)-1]
		attempt.ChangedTestPaths = paths
		finishedAt := event.OccurredAt.UTC()
		attempt.FinishedAt = &finishedAt
		if len(paths) == 0 {
			if event.PatchDigest != "" || event.TestArtifactDigest != "" || r.Request.CompletionMode == CompletionModePatchOnly {
				return Run{}, fmt.Errorf("%w: no-test generation cannot reference a patch", ErrInvalidEvent)
			}
			attempt.Status = AttemptNoTests
			next.TestsAdded = 0
			next.ChangedTestPaths = []string{}
			next.PatchDigest = ""
			next.LastError = ""
			next.Stage = StageDone
			next.Status = StatusCompleted
			break
		}
		if !sha256Pattern.MatchString(event.PatchDigest) {
			return Run{}, fmt.Errorf("%w: generated test patch digest is required", ErrInvalidEvent)
		}
		if event.TestArtifactDigest != "" && !sha256Pattern.MatchString(event.TestArtifactDigest) {
			return Run{}, fmt.Errorf("%w: generated test artifact digest is invalid", ErrInvalidEvent)
		}
		attempt.Status = AttemptGenerated
		attempt.PatchDigest = strings.ToLower(event.PatchDigest)
		attempt.TestArtifactDigest = strings.ToLower(event.TestArtifactDigest)
		next.Stage = StageFocusedTest
	case EventGenerationCheckpointRequested, EventGenerationCheckpointExpired, EventGenerationRecovered, EventGenerationReviewDecided, EventGenerationPlanFeedback, EventGenerationStopped:
		if err := next.applyGenerationEvent(r, event); err != nil {
			return Run{}, err
		}
	case EventArtifactInputCompleted:
		if r.Status != StatusRunning || r.Stage != StageArtifactInput || r.Request.InputMode != InputModeArtifactInput || r.Candidate != nil {
			return Run{}, fmt.Errorf("%w: artifact input is not expected at this stage", ErrInvalidTransition)
		}
		paths, err := validateTestPaths(event.ChangedTestPaths)
		if err != nil {
			return Run{}, err
		}
		if len(paths) == 0 || !sha256Pattern.MatchString(event.PatchDigest) || !sha256Pattern.MatchString(event.TestArtifactDigest) {
			return Run{}, fmt.Errorf("%w: artifact input requires test paths, patch digest, and retrievable artifact digest", ErrInvalidEvent)
		}
		next.Candidate = &Candidate{
			Status:             AttemptGenerated,
			ChangedTestPaths:   paths,
			PatchDigest:        strings.ToLower(event.PatchDigest),
			TestArtifactDigest: strings.ToLower(event.TestArtifactDigest),
		}
		next.Stage = StageFocusedTest
	case EventFocusedTestCompleted:
		if r.Status != StatusRunning || r.Stage != StageFocusedTest {
			return Run{}, fmt.Errorf("%w: focused test result has no generated candidate", ErrInvalidTransition)
		}
		evidenceRef, err := boundedValue(event.EvidenceRef, 2048, "focused test evidence reference")
		if err != nil {
			return Run{}, err
		}
		if event.Succeeded {
			if evidenceRef == "" {
				return Run{}, fmt.Errorf("%w: successful focused tests require a report reference", ErrInvalidEvent)
			}
			if next.Candidate != nil {
				next.Candidate.Status = AttemptAccepted
				next.Candidate.FocusedTestEvidenceRef = evidenceRef
				next.ChangedTestPaths = append([]string(nil), next.Candidate.ChangedTestPaths...)
				next.PatchDigest = next.Candidate.PatchDigest
				next.TestArtifactDigest = next.Candidate.TestArtifactDigest
			} else {
				attempt := &next.Attempts[len(next.Attempts)-1]
				finishedAt := event.OccurredAt.UTC()
				attempt.FinishedAt = &finishedAt
				attempt.Status = AttemptAccepted
				attempt.FocusedTestEvidenceRef = evidenceRef
				next.ChangedTestPaths = append([]string(nil), attempt.ChangedTestPaths...)
				next.PatchDigest = attempt.PatchDigest
				next.TestArtifactDigest = attempt.TestArtifactDigest
			}
			next.TestsAdded = len(next.ChangedTestPaths)
			next.LastError = ""
			next.Stage = StageFinalVerify
			break
		}
		diagnostic, err := boundedDiagnostic(event.Diagnostic)
		if err != nil {
			return Run{}, err
		}
		next.LastError = diagnostic
		if next.Candidate != nil {
			next.Candidate.Status = AttemptFailed
			next.Candidate.FocusedTestEvidenceRef = evidenceRef
			next.Status = StatusFailed
		} else {
			attempt := &next.Attempts[len(next.Attempts)-1]
			finishedAt := event.OccurredAt.UTC()
			attempt.FinishedAt = &finishedAt
			attempt.Status = AttemptFailed
			attempt.FocusedTestEvidenceRef = evidenceRef
			attempt.LastError = diagnostic
			if len(next.Attempts) >= next.MaxAttempts {
				next.Status = StatusFailed
			} else {
				next.Stage = StageGenerate
			}
		}
	case EventFinalVerifyCompleted:
		if r.Status != StatusRunning || r.Stage != StageFinalVerify || r.TestsAdded == 0 {
			return Run{}, fmt.Errorf("%w: final verification is not expected at this stage", ErrInvalidTransition)
		}
		if !event.Succeeded {
			return failedRun(r, event, "final verification failed")
		}
		evidenceRef, err := boundedValue(event.EvidenceRef, 2048, "verification evidence reference")
		if err != nil || evidenceRef == "" {
			return Run{}, fmt.Errorf("%w: successful final verification requires a report reference", ErrInvalidEvent)
		}
		next.EvidenceRef = evidenceRef
		if r.Request.CompletionMode == CompletionModePatchOnly {
			next.Stage = StagePublishPatch
		} else {
			next.Stage = StageOpenPR
		}
	case EventPatchPublished:
		if r.Status != StatusRunning || r.Stage != StagePublishPatch || r.Request.CompletionMode != CompletionModePatchOnly || r.TestsAdded == 0 {
			return Run{}, fmt.Errorf("%w: patch publication is not expected at this stage", ErrInvalidTransition)
		}
		if !event.Succeeded {
			return failedRun(r, event, "patch publication failed")
		}
		ref, err := boundedValue(event.ResultArtifactRef, 2048, "result artifact reference")
		if err != nil || strings.TrimSpace(ref) == "" {
			return Run{}, fmt.Errorf("%w: patch publication requires a durable result artifact reference", ErrInvalidEvent)
		}
		next.ResultArtifactRef = ref
		next.Stage = StageDone
		next.Status = StatusCompleted
	case EventPRCompleted:
		if r.Status != StatusRunning || r.Stage != StageOpenPR || r.TestsAdded == 0 {
			return Run{}, fmt.Errorf("%w: PR result is not expected at this stage", ErrInvalidTransition)
		}
		prURL, err := boundedURL(event.PRURL, "PR_URL")
		if err != nil {
			return Run{}, err
		}
		if !event.Succeeded {
			return failedRun(r, event, event.Diagnostic)
		}
		if event.EvidenceRef != "" && event.EvidenceRef != r.EvidenceRef {
			return Run{}, fmt.Errorf("%w: PR event evidence differs from the verified report", ErrInvalidEvent)
		}
		next.PRURL = prURL
		next.Stage = StageDone
		next.Status = StatusCompleted
	case EventStageFailed:
		return failedRun(r, event, event.Diagnostic)
	case EventCancelRequested:
		if r.Status != StatusQueued && r.Status != StatusRunning && r.Status != StatusWaitingReview {
			return Run{}, fmt.Errorf("%w: cancellation is not available for %s runs", ErrInvalidTransition, r.Status)
		}
		at := event.OccurredAt.UTC()
		next.CancelRequestedAt = &at
		next.Status = StatusCancelRequested
		next.Checkpoint = nil
	case EventCancelled:
		if r.Status != StatusCancelRequested || !event.TerminationConfirmed {
			return Run{}, fmt.Errorf("%w: cancellation requires a pending request and confirmed worker termination", ErrInvalidTransition)
		}
		if event.EvidenceRef != "" {
			evidenceRef, err := boundedValue(event.EvidenceRef, 2048, "cancellation evidence reference")
			if err != nil || strings.TrimSpace(evidenceRef) == "" {
				return Run{}, fmt.Errorf("%w: cancellation evidence reference is invalid", ErrInvalidEvent)
			}
			next.EvidenceRef = evidenceRef
		}
		next.Status = StatusCancelled
	case EventOutcomeUnknown:
		if r.Status != StatusQueued && r.Status != StatusRunning && r.Status != StatusCancelRequested {
			return Run{}, fmt.Errorf("%w: outcome cannot become unknown from %s", ErrInvalidTransition, r.Status)
		}
		diagnostic, err := boundedDiagnostic(event.Diagnostic)
		if err != nil {
			return Run{}, err
		}
		next.LastError = diagnostic
		next.Status = StatusOutcomeUnknown
		if event.EvidenceRef != "" {
			ref, err := boundedValue(event.EvidenceRef, 2048, "unknown-outcome evidence reference")
			if err != nil || strings.TrimSpace(ref) == "" {
				return Run{}, fmt.Errorf("%w: unknown-outcome evidence reference is invalid", ErrInvalidEvent)
			}
			next.EvidenceRef = ref
		}
	default:
		return Run{}, fmt.Errorf("%w: unsupported event type %q", ErrInvalidEvent, event.Type)
	}
	if err := next.Validate(); err != nil {
		return Run{}, err
	}
	return next, nil
}

func (r Run) Validate() error {
	if !validFlowIdent(r.RunID) || !validFlowIdent(r.IdempotencyKey) || strings.TrimSpace(r.IdempotencyKey) != r.IdempotencyKey || !sha256Pattern.MatchString(r.RequestDigest) {
		return fmt.Errorf("%w: run identity or request digest is invalid", ErrInvalidRun)
	}
	if err := r.Request.Validate(); err != nil {
		return err
	}
	requestDigest, err := requestDigest(r.Request, r.MaxAttempts)
	if err != nil || requestDigest != strings.ToLower(r.RequestDigest) {
		return fmt.Errorf("%w: request digest does not bind the immutable request", ErrInvalidRun)
	}
	if !validStatus(r.Status) || !validStage(r.Stage) || r.Revision < 1 || r.MaxAttempts < 1 || r.MaxAttempts > DefaultMaxGenerationAttempts || len(r.Attempts) > r.MaxAttempts {
		return fmt.Errorf("%w: state, revision, or attempt count is invalid", ErrInvalidRun)
	}
	if r.CreatedAt.IsZero() || r.UpdatedAt.Before(r.CreatedAt) || r.Attempts == nil || r.ChangedTestPaths == nil {
		return fmt.Errorf("%w: timestamps and collections are invalid", ErrInvalidRun)
	}
	if r.Request.Admission != nil {
		if !contractIDPattern.MatchString("admission-" + r.RunID) {
			return fmt.Errorf("%w: canonical admission ID is invalid", ErrInvalidRun)
		}
		expected, err := r.encodeAdmissionDocuments()
		if err != nil || !bytes.Equal(expected, r.Admission) {
			return fmt.Errorf("%w: canonical admission record differs from its inputs", ErrInvalidRun)
		}
		if r.Request.Admission.blocked() {
			seed, err := newRunSeed(r.RunID, r.IdempotencyKey, r.Request, r.MaxAttempts, r.CreatedAt)
			if err != nil || !reflect.DeepEqual(seed, r) {
				return fmt.Errorf("%w: blocked admission cannot dispatch or attach evidence", ErrInvalidRun)
			}
			return nil
		}
	} else if len(r.Admission) != 0 {
		return fmt.Errorf("%w: admission record lacks a request binding", ErrInvalidRun)
	}
	if r.ResolvedCommit != "" && (!commitPattern.MatchString(r.ResolvedCommit) || !strings.EqualFold(r.ResolvedCommit, r.Request.Revision)) {
		return fmt.Errorf("%w: resolved commit differs from immutable request revision", ErrInvalidRun)
	}
	if r.Request.InputMode == InputModeArtifactInput {
		if len(r.Attempts) != 0 || r.Stage == StageGenerate {
			return fmt.Errorf("%w: artifact input cannot create generation attempts", ErrInvalidRun)
		}
		if r.Status == StatusCompleted && r.TestsAdded == 0 {
			return fmt.Errorf("%w: artifact input cannot complete without accepted tests", ErrInvalidRun)
		}
	} else if r.Candidate != nil || r.Stage == StageArtifactInput {
		return fmt.Errorf("%w: artifact candidate requires explicit artifact input mode", ErrInvalidRun)
	}
	if r.Candidate != nil {
		candidate := r.Candidate
		paths, err := validateTestPaths(candidate.ChangedTestPaths)
		if err != nil || len(paths) == 0 || !sha256Pattern.MatchString(candidate.PatchDigest) || !sha256Pattern.MatchString(candidate.TestArtifactDigest) {
			return fmt.Errorf("%w: artifact candidate must bind paths, patch, and artifact", ErrInvalidRun)
		}
		if candidate.Status != AttemptGenerated && candidate.Status != AttemptAccepted && candidate.Status != AttemptFailed {
			return fmt.Errorf("%w: artifact candidate status is invalid", ErrInvalidRun)
		}
		if _, err := boundedValue(candidate.FocusedTestEvidenceRef, 2048, "focused test evidence reference"); err != nil || candidate.Status == AttemptAccepted && strings.TrimSpace(candidate.FocusedTestEvidenceRef) == "" {
			return fmt.Errorf("%w: accepted artifact candidate requires focused test evidence", ErrInvalidRun)
		}
		if r.Stage == StageSource || r.Stage == StageVerifyCommit || r.Stage == StageBaseline || r.Stage == StageArtifactInput {
			return fmt.Errorf("%w: artifact candidate precedes artifact preparation", ErrInvalidRun)
		}
	}
	for i, attempt := range r.Attempts {
		if attempt.Number != i+1 || !validAttemptStatus(attempt.Status) || attempt.StartedAt.IsZero() || attempt.StartedAt.Before(r.CreatedAt) {
			return fmt.Errorf("%w: generation attempt identity or timestamps are invalid", ErrInvalidRun)
		}
		if attempt.FinishedAt != nil && attempt.FinishedAt.Before(attempt.StartedAt) {
			return fmt.Errorf("%w: generation attempt finish precedes start", ErrInvalidRun)
		}
		if len(attempt.ChangedTestPaths) > 0 {
			if _, err := validateTestPaths(attempt.ChangedTestPaths); err != nil {
				return err
			}
			if !sha256Pattern.MatchString(attempt.PatchDigest) {
				return fmt.Errorf("%w: generated attempt patch digest is invalid", ErrInvalidRun)
			}
		}
		if len(attempt.LastError) > 1024 {
			return fmt.Errorf("%w: generation error exceeds limit", ErrInvalidRun)
		}
		if attempt.TestArtifactDigest != "" && (!sha256Pattern.MatchString(attempt.TestArtifactDigest) || len(attempt.ChangedTestPaths) == 0) {
			return fmt.Errorf("%w: generation attempt artifact digest is invalid", ErrInvalidRun)
		}
		if _, err := boundedValue(attempt.FocusedTestEvidenceRef, 2048, "focused test evidence reference"); err != nil {
			return fmt.Errorf("%w: focused test evidence reference is invalid", ErrInvalidRun)
		}
		if attempt.Status == AttemptAccepted && attempt.FocusedTestEvidenceRef == "" {
			return fmt.Errorf("%w: accepted generation requires focused test evidence", ErrInvalidRun)
		}
	}
	paths, err := validateTestPaths(r.ChangedTestPaths)
	if err != nil {
		return err
	}
	if r.TestsAdded != len(paths) {
		return fmt.Errorf("%w: tests_added must equal the accepted changed-test file count", ErrInvalidRun)
	}
	if r.TestsAdded > 0 && !sha256Pattern.MatchString(r.PatchDigest) {
		return fmt.Errorf("%w: accepted patch digest is invalid", ErrInvalidRun)
	}
	if r.TestsAdded > 0 {
		var accepted Candidate
		if r.Candidate != nil {
			accepted = *r.Candidate
		} else if len(r.Attempts) > 0 {
			attempt := r.Attempts[len(r.Attempts)-1]
			accepted = Candidate{Status: attempt.Status, ChangedTestPaths: attempt.ChangedTestPaths, PatchDigest: attempt.PatchDigest, TestArtifactDigest: attempt.TestArtifactDigest}
		}
		if accepted.Status != AttemptAccepted || !slices.Equal(paths, accepted.ChangedTestPaths) || r.PatchDigest != accepted.PatchDigest || r.TestArtifactDigest != accepted.TestArtifactDigest {
			return fmt.Errorf("%w: accepted paths, patch, and artifact differ from the focused candidate", ErrInvalidRun)
		}
	}
	if r.Stage == StageFocusedTest && (r.Status == StatusRunning || r.Status == StatusCancelRequested) {
		if r.Candidate != nil {
			if r.Candidate.Status != AttemptGenerated {
				return fmt.Errorf("%w: focused tests require a pending artifact candidate", ErrInvalidRun)
			}
		} else if len(r.Attempts) == 0 || r.Attempts[len(r.Attempts)-1].Status != AttemptGenerated {
			return fmt.Errorf("%w: focused tests require a pending generation candidate", ErrInvalidRun)
		}
	}
	if (r.Stage == StageFinalVerify || r.Stage == StageOpenPR || r.Stage == StagePublishPatch) && r.TestsAdded == 0 {
		return fmt.Errorf("%w: verification and publication require accepted tests", ErrInvalidRun)
	}
	if r.TestsAdded > 0 && (r.Stage == StageOpenPR || r.Stage == StagePublishPatch || r.Status == StatusCompleted) && strings.TrimSpace(r.EvidenceRef) == "" {
		return fmt.Errorf("%w: verified tests require a durable report reference before PR or completion", ErrInvalidRun)
	}
	if r.TestsAdded == 0 && (len(paths) != 0 || r.PatchDigest != "" || r.TestArtifactDigest != "" || r.PRURL != "" || r.ResultArtifactRef != "") {
		return fmt.Errorf("%w: zero-test result cannot reference a patch or PR", ErrInvalidRun)
	}
	if r.TestArtifactDigest != "" && !sha256Pattern.MatchString(r.TestArtifactDigest) {
		return fmt.Errorf("%w: accepted artifact digest is invalid", ErrInvalidRun)
	}
	if r.Request.CompletionMode == CompletionModePatchOnly {
		if r.PRURL != "" || r.Stage == StageOpenPR || r.Status == StatusCompleted && strings.TrimSpace(r.ResultArtifactRef) == "" {
			return fmt.Errorf("%w: patch-only completion requires a result artifact and no SCM result", ErrInvalidRun)
		}
	} else if r.ResultArtifactRef != "" || r.Stage == StagePublishPatch {
		return fmt.Errorf("%w: patch publication requires explicit patch-only mode", ErrInvalidRun)
	}
	if r.ResultArtifactRef != "" && (r.Status != StatusCompleted || r.Stage != StageDone) {
		return fmt.Errorf("%w: result artifact can only be exposed after publication completes", ErrInvalidRun)
	}
	if _, err := boundedValue(r.ResultArtifactRef, 2048, "result artifact reference"); err != nil {
		return err
	}
	if _, err := boundedURL(r.PRURL, "PR_URL"); err != nil {
		return err
	}
	if _, err := boundedValue(r.EvidenceRef, 2048, "evidence reference"); err != nil {
		return err
	}
	if len(r.LastError) > 1024 {
		return fmt.Errorf("%w: last error exceeds limit", ErrInvalidRun)
	}
	if r.Status == StatusCompleted && r.Stage != StageDone || r.Status == StatusQueued && r.Stage != StageSource {
		return fmt.Errorf("%w: status and stage disagree", ErrInvalidRun)
	}
	if r.Stage == StageDone && r.Status != StatusCompleted && r.Status != StatusCancelled {
		return fmt.Errorf("%w: only completed or cancelled runs can be at the done stage", ErrInvalidRun)
	}
	if r.CancelRequestedAt != nil && r.CancelRequestedAt.Before(r.CreatedAt) {
		return fmt.Errorf("%w: cancellation timestamp is invalid", ErrInvalidRun)
	}
	if err := r.validateGenerationState(); err != nil {
		return err
	}
	return nil
}

func (r Run) AttemptCount() int { return len(r.Attempts) }

func cloneRun(r Run) Run {
	r.Admission = slices.Clone(r.Admission)
	if r.Request.Generation != nil {
		generation := *r.Request.Generation
		generation.ContextPaths = slices.Clone(generation.ContextPaths)
		generation.ContextInput = slices.Clone(generation.ContextInput)
		r.Request.Generation = &generation
	}
	if r.Request.Admission != nil {
		admission := *r.Request.Admission
		admission.Objective.Acceptance = slices.Clone(admission.Objective.Acceptance)
		admission.Objective.EvidenceRefs = slices.Clone(admission.Objective.EvidenceRefs)
		admission.Capabilities = slices.Clone(admission.Capabilities)
		if admission.Readiness != nil {
			readiness := *admission.Readiness
			readiness.Checks = slices.Clone(readiness.Checks)
			admission.Readiness = &readiness
		}
		r.Request.Admission = &admission
	}
	if r.Checkpoint != nil {
		checkpoint := *r.Checkpoint
		r.Checkpoint = &checkpoint
	}
	r.ExpiredCheckpointIDs = slices.Clone(r.ExpiredCheckpointIDs)
	r.SupersededCheckpointIDs = slices.Clone(r.SupersededCheckpointIDs)
	r.Reviews = slices.Clone(r.Reviews)
	r.PlanFeedback = slices.Clone(r.PlanFeedback)
	for i := range r.Reviews {
		r.Reviews[i].ExpectedTestIDs = slices.Clone(r.Reviews[i].ExpectedTestIDs)
	}
	if r.Candidate != nil {
		candidate := *r.Candidate
		candidate.ChangedTestPaths = append([]string(nil), candidate.ChangedTestPaths...)
		r.Candidate = &candidate
	}
	if r.Attempts == nil {
		r.Attempts = []GenerationAttempt{}
	} else {
		r.Attempts = append([]GenerationAttempt{}, r.Attempts...)
	}
	for i := range r.Attempts {
		r.Attempts[i].ChangedTestPaths = append([]string(nil), r.Attempts[i].ChangedTestPaths...)
		if r.Attempts[i].FinishedAt != nil {
			finishedAt := *r.Attempts[i].FinishedAt
			r.Attempts[i].FinishedAt = &finishedAt
		}
	}
	if r.ChangedTestPaths == nil {
		r.ChangedTestPaths = []string{}
	} else {
		r.ChangedTestPaths = append([]string{}, r.ChangedTestPaths...)
	}
	if r.CancelRequestedAt != nil {
		cancelledAt := *r.CancelRequestedAt
		r.CancelRequestedAt = &cancelledAt
	}
	return r
}

func failedRun(r Run, event Event, fallback string) (Run, error) {
	diagnostic := event.Diagnostic
	if strings.TrimSpace(diagnostic) == "" {
		diagnostic = fallback
	}
	diagnostic, err := boundedDiagnostic(diagnostic)
	if err != nil {
		return Run{}, err
	}
	next := cloneRun(r)
	next.Revision++
	next.UpdatedAt = event.OccurredAt.UTC()
	next.Status = StatusFailed
	next.LastError = diagnostic
	if event.EvidenceRef != "" {
		evidenceRef, err := boundedValue(event.EvidenceRef, 2048, "evidence reference")
		if err != nil {
			return Run{}, err
		}
		next.EvidenceRef = evidenceRef
	}
	if len(next.Attempts) > 0 && next.Attempts[len(next.Attempts)-1].Status == AttemptRunning {
		attempt := &next.Attempts[len(next.Attempts)-1]
		attempt.Status = AttemptFailed
		attempt.LastError = diagnostic
		finishedAt := event.OccurredAt.UTC()
		attempt.FinishedAt = &finishedAt
	}
	if err := next.Validate(); err != nil {
		return Run{}, err
	}
	return next, nil
}

func validateTestPaths(values []string) ([]string, error) {
	if len(values) > 1000 {
		return nil, fmt.Errorf("%w: changed test path count exceeds limit", ErrInvalidEvent)
	}
	paths := append([]string(nil), values...)
	seen := make(map[string]struct{}, len(paths))
	for _, value := range paths {
		if value == "" || value == "." || value == ".." || strings.HasPrefix(value, "../") || strings.ContainsAny(value, "\\:\x00") || path.IsAbs(value) || path.Clean(value) != value || len(value) > 1024 || strings.IndexFunc(value, unicode.IsControl) >= 0 || !utf8.ValidString(value) {
			return nil, fmt.Errorf("%w: changed test path is not normalized and relative", ErrInvalidEvent)
		}
		if _, exists := seen[value]; exists {
			return nil, fmt.Errorf("%w: changed test paths must be unique", ErrInvalidEvent)
		}
		seen[value] = struct{}{}
	}
	sort.Strings(paths)
	return paths, nil
}

func boundedDiagnostic(value string) (string, error) {
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\x00' || r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, value))
	if value == "" || len(value) > 1024 {
		return "", fmt.Errorf("%w: diagnostic must be non-empty and at most 1024 bytes", ErrInvalidEvent)
	}
	return value, nil
}

func boundedURL(value, name string) (string, error) {
	if value == "" {
		return "", nil
	}
	if len(value) > 2048 || strings.ContainsAny(value, "\x00\r\n") {
		return "", fmt.Errorf("%w: %s is invalid or oversized", ErrInvalidRun, name)
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil {
		return "", fmt.Errorf("%w: %s must be a credential-free HTTP URL", ErrInvalidRun, name)
	}
	return value, nil
}

func boundedValue(value string, maximum int, name string) (string, error) {
	if len(value) > maximum || strings.ContainsAny(value, "\x00\r\n") {
		return "", fmt.Errorf("%w: %s is invalid or oversized", ErrInvalidEvent, name)
	}
	return value, nil
}

func validFlowIdent(value string) bool { return flowIDPattern.MatchString(value) }

func validCommit(value string) bool { return commitPattern.MatchString(value) }

// validRepositoryScheme accepts credential-free HTTPS everywhere, and plain
// HTTP only for host-local development remotes (a local GitLab, for example).
func validRepositoryScheme(repository *url.URL) bool {
	if repository.Scheme == "https" {
		return true
	}
	if repository.Scheme == "http" {
		host := repository.Hostname()
		return host == "host.containers.internal" || host == "localhost" || host == "127.0.0.1"
	}
	return false
}

func validBranch(value string) bool {
	return branchNameRegexp.MatchString(value) && value != "@" && !strings.HasPrefix(value, "-") &&
		!strings.HasPrefix(value, "/") && !strings.HasSuffix(value, "/") && !strings.HasSuffix(value, ".") &&
		!strings.Contains(value, "..") && !strings.Contains(value, "//") && !strings.Contains(value, "@{") &&
		!strings.HasSuffix(value, ".lock")
}

func validSubdirectory(value string) bool {
	return value != "" && !strings.ContainsAny(value, "\\\x00") && !path.IsAbs(value) &&
		path.Clean(value) == value && value != ".." && !strings.HasPrefix(value, "../")
}

func validStatus(value Status) bool {
	switch value {
	case StatusQueued, StatusRunning, StatusCancelRequested, StatusCompleted, StatusFailed, StatusCancelled, StatusOutcomeUnknown, StatusWaitingReview, StatusRejected, StatusBlocked:
		return true
	default:
		return false
	}
}

func validStage(value Stage) bool {
	switch value {
	case StageSource, StageVerifyCommit, StageBaseline, StageGenerate, StageArtifactInput, StageFocusedTest, StageFinalVerify, StageOpenPR, StagePublishPatch, StageDone:
		return true
	default:
		return false
	}
}

func validAttemptStatus(value AttemptStatus) bool {
	switch value {
	case AttemptRunning, AttemptGenerated, AttemptAccepted, AttemptNoTests, AttemptFailed, AttemptRejected, AttemptBlocked:
		return true
	default:
		return false
	}
}

func isActive(status Status) bool {
	return status == StatusQueued || status == StatusRunning || status == StatusWaitingReview
}

func digest(value []byte) string {
	sum := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func requestDigest(request Request, maxAttempts int) (string, error) {
	if request.Admission != nil && request.Admission.Readiness != nil {
		// An observation belongs to the decision, not the caller's replay identity.
		binding := *request.Admission
		binding.Readiness = nil
		request.Admission = &binding
	}
	data, err := json.Marshal(struct {
		Request     Request `json:"request"`
		MaxAttempts int     `json:"max_attempts"`
	}{Request: request, MaxAttempts: maxAttempts})
	if err != nil {
		return "", err
	}
	return digest(data), nil
}
