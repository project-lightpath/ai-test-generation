package execution

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testkit"
)

func TestControllerBlocksSubmissionWhenAdmissionIsDenied(t *testing.T) {
	controller, repository, executionProvider, now := newControllerHarness(t, ActionSubmit)
	controller.admission = AdmissionFunc(func(context.Context, TaskSpec, provider.Identity) error {
		return AdmissionError{Category: "profile_unapproved", Reason: "untrusted reason"}
	})

	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil {
		t.Fatalf("ProcessNext() = (%t, %v), want (true, nil)", worked, err)
	}
	if executionProvider.submitCalls != 0 {
		t.Fatalf("provider submit calls = %d, want 0", executionProvider.submitCalls)
	}
	if repository.blockedCategory != "profile_unapproved" || repository.blockedReason != "dispatch admission denied: profile_unapproved" || !repository.blockedAt.Equal(now) {
		t.Fatalf("blocked claim = (%q, %q, %s), want sanitized admission decision at %s", repository.blockedCategory, repository.blockedReason, repository.blockedAt, now)
	}
}

func TestControllerReconcilesAmbiguousSubmissionWithoutRetry(t *testing.T) {
	controller, repository, executionProvider, now := newControllerHarness(t, ActionSubmit)
	executionProvider.submitErr = &provider.SubmissionError{
		Category: "provider_unavailable", OutcomeUnknown: true, Err: errors.New("connection closed after send"),
	}

	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil {
		t.Fatalf("ProcessNext() = (%t, %v), want (true, nil)", worked, err)
	}
	if executionProvider.submitCalls != 1 || repository.uncertainCalls != 1 {
		t.Fatalf("submit calls = %d, uncertain records = %d, want 1 each", executionProvider.submitCalls, repository.uncertainCalls)
	}
	if repository.retryCalls != 0 || repository.submittedCalls != 0 {
		t.Fatalf("retry calls = %d, submitted records = %d, want 0", repository.retryCalls, repository.submittedCalls)
	}
	if !repository.uncertainAt.Equal(now) || repository.uncertainInterval != controller.config.PollInterval {
		t.Fatalf("uncertain submission schedule = (%s, %s), want (%s, %s)", repository.uncertainAt, repository.uncertainInterval, now, controller.config.PollInterval)
	}
}

func TestControllerPassesAttemptAndApprovedProfileIdentityToProvider(t *testing.T) {
	controller, repository, executionProvider, _ := newControllerHarness(t, ActionSubmit)
	references := testkit.ReferenceStore{}
	taskArtifact, err := references.Resolve("application/json", DigestTaskSpec(repository.claim.TaskSpec), int64(len(repository.claim.TaskSpec)))
	if err != nil {
		t.Fatal(err)
	}
	profile := validTaskSpec().Profile.Artifact
	profileArtifact, err := references.Resolve(profile.MediaType, profile.Digest, profile.SizeBytes)
	if err != nil {
		t.Fatal(err)
	}
	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil {
		t.Fatalf("ProcessNext() = (%t, %v), want (true, nil)", worked, err)
	}
	want := provider.SubmitRequest{
		SubmissionToken: "submission-1", TaskID: "task-1", AttemptID: "attempt-1",
		TaskSpecDigest: DigestTaskSpec(repository.claim.TaskSpec),
		ProfileID:      "profile-1", ProfileVersion: "1.0.0",
		ProfileDigest:    validTaskSpec().Profile.Artifact.Digest,
		TaskSpecArtifact: taskArtifact,
		ProfileArtifact:  profileArtifact,
	}
	if executionProvider.submitRequest != want {
		t.Fatalf("provider request = %#v, want %#v", executionProvider.submitRequest, want)
	}
	if refs := controller.config.References.(*controllerReferenceStore); refs.putCalls != 1 {
		t.Fatalf("published task-spec artifacts = %d, want one before dispatch", refs.putCalls)
	}
}

func TestControllerDoesNotDispatchWhenTaskSpecArtifactPublicationFails(t *testing.T) {
	controller, repository, executionProvider, now := newControllerHarness(t, ActionSubmit)
	refs := &controllerReferenceStore{putErr: errors.New("artifact store unavailable")}
	controller.config.References = refs

	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil || refs.putCalls != 1 || executionProvider.submitCalls != 0 || repository.reconciliationCalls != 1 || repository.blockedCategory != "" {
		t.Fatalf("failed artifact publication: worked=%t err=%v puts=%d submits=%d reconciliations=%d blocked=%q at=%s", worked, err, refs.putCalls, executionProvider.submitCalls, repository.reconciliationCalls, repository.blockedCategory, now)
	}
}

func TestControllerBlocksWhenArtifactPublisherReturnsDifferentTaskBytes(t *testing.T) {
	controller, repository, executionProvider, _ := newControllerHarness(t, ActionSubmit)
	wrong := artifact.Reference{
		URI: "s3://test-artifacts/sha256/wrong", Digest: "sha256:" + strings.Repeat("0", 64),
		MediaType: "application/json", SizeBytes: 1,
	}
	controller.config.References = &controllerReferenceStore{putRef: &wrong}

	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil || executionProvider.submitCalls != 0 || repository.blockedCategory != "capability_unavailable" {
		t.Fatalf("mismatched task artifact: worked=%t err=%v submits=%d blocked=%q", worked, err, executionProvider.submitCalls, repository.blockedCategory)
	}
}

func TestControllerPassesPersistedJobBeforeProviderReconciliation(t *testing.T) {
	for _, action := range []ClaimAction{ActionObserve, ActionCancel} {
		t.Run(string(action), func(t *testing.T) {
			controller, repository, executionProvider, now := newControllerHarness(t, action)
			repository.claim.ProviderJob = provider.JobRef{ID: "ns/run:original-uid"}
			executionProvider.observation = provider.Observation{
				SubmissionToken: "submission-1", TaskID: "task-1", AttemptID: "attempt-1",
				TaskSpecDigest: repository.claim.TaskSpecDigest, ProfileID: "profile-1", ProfileVersion: "1.0.0",
				ProfileDigest: validTaskSpec().Profile.Artifact.Digest, Job: repository.claim.ProviderJob,
				Status: provider.StatusRunning, ObservedAt: now,
			}
			worked, err := controller.ProcessNext(context.Background(), "restarted-controller")
			if !worked || err != nil || repository.observationCalls != 1 {
				t.Fatalf("reconciliation: worked=%t err=%v observations=%d", worked, err, repository.observationCalls)
			}
			request := executionProvider.observeRequest
			if action == ActionCancel {
				request = executionProvider.cancelRequest
			}
			if request.KnownJob != repository.claim.ProviderJob {
				t.Fatalf("provider operation did not receive persisted job: request=%#v claim=%#v", request, repository.claim)
			}
		})
	}
}

func TestControllerRejectsObservationForReplacementKnownJob(t *testing.T) {
	controller, repository, executionProvider, now := newControllerHarness(t, ActionObserve)
	repository.claim.ProviderJob = provider.JobRef{ID: "ns/run:original-uid"}
	executionProvider.observation = provider.Observation{
		SubmissionToken: "submission-1", TaskID: "task-1", AttemptID: "attempt-1",
		TaskSpecDigest: repository.claim.TaskSpecDigest, ProfileID: "profile-1", ProfileVersion: "1.0.0",
		ProfileDigest: validTaskSpec().Profile.Artifact.Digest, Job: provider.JobRef{ID: "ns/run:replacement-uid"},
		Status: provider.StatusCompleted, TerminationConfirmed: true, ObservedAt: now,
	}
	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || !errors.Is(err, provider.ErrObservationConflict) || repository.observationCalls != 0 {
		t.Fatalf("replacement observation: worked=%t err=%v records=%d", worked, err, repository.observationCalls)
	}
}

func TestControllerAuthorizesRetryAfterFailedProviderObservation(t *testing.T) {
	controller, repository, executionProvider, now := newControllerHarness(t, ActionObserve)
	executionProvider.observation = provider.Observation{
		SubmissionToken: "submission-1", TaskID: "task-1", AttemptID: "attempt-1",
		TaskSpecDigest: DigestTaskSpec(repository.claim.TaskSpec), ProfileID: "profile-1", ProfileVersion: "1.0.0",
		ProfileDigest: validTaskSpec().Profile.Artifact.Digest, Job: provider.JobRef{ID: "job-1"}, Sequence: 1,
		Status: provider.StatusFailed, FailureCategory: "worker_lost", ObservedAt: now,
	}

	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil {
		t.Fatalf("ProcessNext() = (%t, %v), want (true, nil)", worked, err)
	}
	if executionProvider.observeCalls != 1 || repository.observationCalls != 1 {
		t.Fatalf("observe calls = %d, observation records = %d, want 1 each", executionProvider.observeCalls, repository.observationCalls)
	}
	if repository.retryCalls != 1 || repository.retryTaskID != "task-1" || repository.retryDecisionID == "" || !repository.retryAt.Equal(now) {
		t.Fatalf("retry authorization = (%d, %q, %q, %s), want one task-1 decision at %s", repository.retryCalls, repository.retryTaskID, repository.retryDecisionID, repository.retryAt, now)
	}
}

func TestControllerSchedulesReconciliationWhenObservationFails(t *testing.T) {
	controller, repository, executionProvider, now := newControllerHarness(t, ActionObserve)
	executionProvider.observeErr = errors.New("provider unavailable")

	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil {
		t.Fatalf("ProcessNext() = (%t, %v), want (true, nil)", worked, err)
	}
	if repository.reconciliationCalls != 1 || repository.observationCalls != 0 || repository.retryCalls != 0 {
		t.Fatalf("reconciliation = %d, observations = %d, retries = %d, want (1, 0, 0)", repository.reconciliationCalls, repository.observationCalls, repository.retryCalls)
	}
	if !repository.reconciliationAt.Equal(now) || repository.reconciliationInterval != controller.config.PollInterval {
		t.Fatalf("reconciliation schedule = (%s, %s), want (%s, %s)", repository.reconciliationAt, repository.reconciliationInterval, now, controller.config.PollInterval)
	}
}

func TestControllerProcessesCompletedAttemptCollection(t *testing.T) {
	controller, repository, _, _ := newControllerHarness(t, ActionCollect)
	repository.claim.ProviderJob = provider.JobRef{ID: "job-1"}
	completion := &completionTestProcessor{}
	controller.config.Completion = completion

	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil || completion.calls != 1 {
		t.Fatalf("ProcessNext() = (%t, %v), completion calls = %d; want one successful collection", worked, err, completion.calls)
	}
	if completion.claim.Action != ActionCollect || completion.claim.ProviderJob != repository.claim.ProviderJob ||
		completion.request.KnownJob != repository.claim.ProviderJob || completion.request.AttemptID != repository.claim.AttemptID {
		t.Fatalf("completion binding = claim %#v, request %#v", completion.claim, completion.request)
	}
	if repository.reconciliationCalls != 0 {
		t.Fatalf("successful collection was rescheduled: %d", repository.reconciliationCalls)
	}
}

func TestControllerRetriesCompletedAttemptCollectionWithoutReleasingEvidenceGate(t *testing.T) {
	controller, repository, _, now := newControllerHarness(t, ActionCollect)
	fault := errors.New("evidence store unavailable")
	controller.config.Completion = &completionTestProcessor{err: fault}

	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil || repository.reconciliationCalls != 1 ||
		!repository.reconciliationAt.Equal(now) || repository.reconciliationInterval != controller.config.PollInterval {
		t.Fatalf("failed collection retry: worked=%t err=%v reconciliations=%d at=%s interval=%s", worked, err, repository.reconciliationCalls, repository.reconciliationAt, repository.reconciliationInterval)
	}
}

func TestControllerUsesDurableClaimFenceForProviderObservationSequence(t *testing.T) {
	controller, repository, executionProvider, now := newControllerHarness(t, ActionObserve)
	repository.claim.FencingToken = 12
	executionProvider.observation = provider.Observation{
		SubmissionToken: "submission-1", TaskID: "task-1", AttemptID: "attempt-1",
		TaskSpecDigest: DigestTaskSpec(repository.claim.TaskSpec), ProfileID: "profile-1", ProfileVersion: "1.0.0",
		ProfileDigest: validTaskSpec().Profile.Artifact.Digest, Job: provider.JobRef{ID: "ns/run:uid-1"},
		Sequence: 2, Status: provider.StatusRunning, ProviderRevision: "opaque-resource-version", ObservedAt: now,
	}
	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || err != nil {
		t.Fatalf("ProcessNext() = (%t, %v), want (true, nil)", worked, err)
	}
	if repository.lastObservation.Sequence != 12 || repository.lastObservation.ProviderRevision != "opaque-resource-version" {
		t.Fatalf("provider observation = %#v, want sequence bound to fencing token", repository.lastObservation)
	}
}

func TestControllerRejectsObservationBoundToDifferentTaskSpec(t *testing.T) {
	controller, repository, executionProvider, now := newControllerHarness(t, ActionObserve)
	executionProvider.observation = provider.Observation{
		SubmissionToken: "submission-1", TaskID: "task-1", AttemptID: "attempt-1",
		TaskSpecDigest: "sha256:" + strings.Repeat("0", 64), ProfileID: "profile-1", ProfileVersion: "1.0.0",
		ProfileDigest: validTaskSpec().Profile.Artifact.Digest, Job: provider.JobRef{ID: "ns/run:uid-1"},
		Sequence: 1, Status: provider.StatusCompleted, TerminationConfirmed: true, ObservedAt: now,
	}
	worked, err := controller.ProcessNext(context.Background(), "controller-1")
	if !worked || !errors.Is(err, provider.ErrObservationConflict) || repository.observationCalls != 0 {
		t.Fatalf("mismatched provider observation = worked %t, err %v, recorded %d; want conflict without acceptance", worked, err, repository.observationCalls)
	}
}

func newControllerHarness(t *testing.T, action ClaimAction) (*Controller, *controllerTestRepository, *controllerTestProvider, time.Time) {
	t.Helper()
	now := time.Date(2026, time.November, 17, 19, 0, 0, 0, time.UTC)
	spec := validTaskSpec()
	spec.TaskSpecID = "task-1"
	specBytes, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal task spec: %v", err)
	}
	repository := &controllerTestRepository{claim: &Claim{
		TaskID: "task-1", PairID: "pair-1", RunID: "run-1", AttemptID: "attempt-1",
		TaskSpec: specBytes, TaskSpecDigest: DigestTaskSpec(specBytes), SubmissionToken: "submission-1",
		Action: action, FencingToken: 1,
	}}
	executionProvider := &controllerTestProvider{}
	providerID := provider.Identity{Kind: "test-provider", ID: "provider-1", Version: "1"}
	controller, err := NewController(repository, executionProvider, providerID, fixedControllerClock{now}, AdmissionFunc(func(context.Context, TaskSpec, provider.Identity) error {
		return nil
	}), ControllerConfig{ClaimLease: 10 * time.Second, PollInterval: 5 * time.Second, References: &controllerReferenceStore{}})
	if err != nil {
		t.Fatalf("create controller: %v", err)
	}
	return controller, repository, executionProvider, now
}

type fixedControllerClock struct{ now time.Time }

func (c fixedControllerClock) Now() time.Time { return c.now }

type controllerReferenceStore struct {
	putErr   error
	putRef   *artifact.Reference
	putCalls int
}

func (s *controllerReferenceStore) Publish(ctx context.Context, mediaType string, content []byte) (artifact.Reference, error) {
	s.putCalls++
	if s.putErr != nil {
		return artifact.Reference{}, s.putErr
	}
	if s.putRef != nil {
		return *s.putRef, nil
	}
	return testkit.ReferenceStore{}.Publish(ctx, mediaType, content)
}

func (s *controllerReferenceStore) Resolve(mediaType, digest string, size int64) (artifact.Reference, error) {
	return testkit.ReferenceStore{}.Resolve(mediaType, digest, size)
}

type controllerTestRepository struct {
	claim                  *Claim
	blockedCategory        string
	blockedReason          string
	blockedAt              time.Time
	submittedCalls         int
	uncertainCalls         int
	uncertainAt            time.Time
	uncertainInterval      time.Duration
	observationCalls       int
	lastObservation        provider.Observation
	reconciliationCalls    int
	reconciliationAt       time.Time
	reconciliationInterval time.Duration
	retryCalls             int
	retryTaskID            string
	retryDecisionID        string
	retryAt                time.Time
}

func (r *controllerTestRepository) CreatePair(context.Context, PairInput) (PairRecord, bool, error) {
	return PairRecord{}, false, errors.New("unexpected CreatePair call")
}

func (r *controllerTestRepository) GetPair(context.Context, string) (PairRecord, error) {
	return PairRecord{}, errors.New("unexpected GetPair call")
}

func (r *controllerTestRepository) GetTask(context.Context, string) (TaskRecord, error) {
	return TaskRecord{}, errors.New("unexpected GetTask call")
}

func (r *controllerTestRepository) ScheduleRetryableFailures(context.Context, time.Time) error {
	return nil
}

func (r *controllerTestRepository) ClaimNext(context.Context, string, provider.Identity, time.Time, time.Duration, time.Duration) (*Claim, error) {
	return r.claim, nil
}

func (r *controllerTestRepository) RecordSubmitted(_ context.Context, _ Claim, _ provider.JobRef, _ time.Time, _ time.Duration) error {
	r.submittedCalls++
	return nil
}

func (r *controllerTestRepository) RecordSubmissionUncertain(_ context.Context, _ Claim, now time.Time, interval time.Duration) error {
	r.uncertainCalls++
	r.uncertainAt, r.uncertainInterval = now, interval
	return nil
}

func (r *controllerTestRepository) RecordSubmitFailure(context.Context, Claim, string, time.Time) error {
	return errors.New("unexpected RecordSubmitFailure call")
}

func (r *controllerTestRepository) ScheduleReconciliation(_ context.Context, _ Claim, now time.Time, interval time.Duration) error {
	r.reconciliationCalls++
	r.reconciliationAt, r.reconciliationInterval = now, interval
	return nil
}

func (r *controllerTestRepository) BlockClaim(_ context.Context, _ Claim, category, reason string, now time.Time) error {
	r.blockedCategory, r.blockedReason, r.blockedAt = category, reason, now
	return nil
}

func (r *controllerTestRepository) RecordObservation(_ context.Context, _ Claim, observation provider.Observation, _ time.Time, _ time.Duration) error {
	r.observationCalls++
	r.lastObservation = observation
	return nil
}

func (r *controllerTestRepository) AuthorizeRetry(_ context.Context, taskID, decisionID string, now time.Time) (RetryDecision, error) {
	r.retryCalls++
	r.retryTaskID, r.retryDecisionID, r.retryAt = taskID, decisionID, now
	return RetryDecision{}, nil
}

func (r *controllerTestRepository) RequestCancel(context.Context, string, int64, time.Time) (TaskRecord, error) {
	return TaskRecord{}, errors.New("unexpected RequestCancel call")
}

type controllerTestProvider struct {
	submitCalls    int
	submitRequest  provider.SubmitRequest
	observeCalls   int
	observeRequest provider.SubmitRequest
	cancelRequest  provider.SubmitRequest
	submitErr      error
	observeErr     error
	observation    provider.Observation
}

type completionTestProcessor struct {
	calls   int
	claim   Claim
	request provider.SubmitRequest
	err     error
}

func (p *completionTestProcessor) Process(_ context.Context, claim Claim, request provider.SubmitRequest, _ time.Time) error {
	p.calls++
	p.claim, p.request = claim, request
	return p.err
}

func (p *controllerTestProvider) Submit(_ context.Context, request provider.SubmitRequest) (provider.JobRef, error) {
	p.submitCalls++
	p.submitRequest = request
	if p.submitErr != nil {
		return provider.JobRef{}, p.submitErr
	}
	return provider.JobRef{ID: "job-1"}, nil
}

func (p *controllerTestProvider) Observe(_ context.Context, request provider.SubmitRequest) (provider.Observation, error) {
	p.observeCalls++
	p.observeRequest = request
	return p.observation, p.observeErr
}

func (p *controllerTestProvider) Cancel(_ context.Context, request provider.SubmitRequest) (provider.Observation, error) {
	p.cancelRequest = request
	return p.observation, nil
}

func (p *controllerTestProvider) Cleanup(context.Context, provider.SubmitRequest) error { return nil }
