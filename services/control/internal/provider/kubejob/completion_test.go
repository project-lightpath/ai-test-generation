package kubejob

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/evidence"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
)

func TestMavenCompletionPersistsProvisionalBeforeCleanupAndRecovers(t *testing.T) {
	fixture := newMavenCompletionFixture(t, `<testsuite><testcase classname="fixture.SmokeTest" name="works"/></testsuite>`)
	cleanupErr := errors.New("cleanup acknowledgement lost")
	cleaner := &completionCleanerStub{beforeCall: func() {
		if fixture.recorder.provisional == (execution.Artifact{}) {
			t.Error("cleanup ran before the provisional result was durable")
		}
	}, err: cleanupErr}
	processor := fixture.processor(t, cleaner)

	if err := processor.Process(t.Context(), fixture.claim, fixture.request, fixture.now); !errors.Is(err, cleanupErr) {
		t.Fatalf("first completion returned %v; want cleanup retry", err)
	}
	if fixture.recorder.provisional == (execution.Artifact{}) || fixture.recorder.finalized != nil || cleaner.calls != 1 {
		t.Fatalf("after failed cleanup: provisional=%v finalized=%v cleanup calls=%d", fixture.recorder.provisional, fixture.recorder.finalized, cleaner.calls)
	}

	cleaner.err = nil
	retry := fixture.claim
	retry.TaskRevision++
	if err := processor.Process(t.Context(), retry, fixture.request, fixture.now.Add(time.Second)); err != nil {
		t.Fatalf("recovered completion: %v", err)
	}
	if fixture.checkpointer.calls != 1 || fixture.checkpointer.reportOpens != 1 || cleaner.calls != 2 || fixture.recorder.finalized == nil {
		t.Fatalf("recovery repeated evidence collection or missed cleanup: checkpoints=%d report_opens=%d cleanups=%d finalized=%v",
			fixture.checkpointer.calls, fixture.checkpointer.reportOpens, cleaner.calls, fixture.recorder.finalized)
	}
	if fixture.tasks.task.Status != "completed" || fixture.tasks.task.ExecutionResult == nil || fixture.tasks.task.ExecutionResult.MediaType != execution.ExecutionResultMediaType {
		t.Fatalf("task did not retain finalized result: %#v", fixture.tasks.task)
	}
	encoded, err := fixture.store.Get(t.Context(), fixture.recorder.finalized.Digest, fixture.recorder.finalized.SizeBytes)
	if err != nil {
		t.Fatal(err)
	}
	var result execution.ExecutionResult
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	if err := result.Validate(); err != nil || result.Status != execution.ResultCompleted || result.Cleanup.Status != "succeeded" ||
		result.ProviderJob.ID != fixture.stages.record.MavenJob.ID || len(result.Tests.ExecutedTestIDs) != 1 || result.Tests.ExecutedTestIDs[0] != "fixture.SmokeTest#works" {
		t.Fatalf("final result = %#v, validation error %v", result, err)
	}
}

func TestMavenCompletionRejectsReportMismatchWithoutCleanup(t *testing.T) {
	fixture := newMavenCompletionFixture(t, `<testsuite><testcase classname="fixture.SmokeTest" name="different"/></testsuite>`)
	cleaner := &completionCleanerStub{}
	processor := fixture.processor(t, cleaner)

	if err := processor.Process(t.Context(), fixture.claim, fixture.request, fixture.now); err == nil {
		t.Fatal("report with an unexpected test was accepted")
	}
	if cleaner.calls != 0 || fixture.recorder.provisional != (execution.Artifact{}) {
		t.Fatalf("invalid report crossed the cleanup gate: cleanup calls=%d provisional=%v", cleaner.calls, fixture.recorder.provisional)
	}
}

type mavenCompletionFixture struct {
	claim        execution.Claim
	request      provider.SubmitRequest
	taskBytes    []byte
	profileBytes []byte
	now          time.Time
	store        *artifact.FileStore
	ledger       *mavenLedgerStub
	checkpointer *completionCheckpointerStub
	stages       *completionStageStoreStub
	tasks        *completionTaskReaderStub
	recorder     *completionResultRecorder
}

func newMavenCompletionFixture(t *testing.T, junit string) *mavenCompletionFixture {
	t.Helper()
	assets := filepath.Join("..", "..", "..", "..", "..", "contracts", "examples")
	taskBytes, err := os.ReadFile(filepath.Join(assets, "execution-task-spec.json"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := execution.DecodeTaskSpec(taskBytes)
	if err != nil {
		t.Fatal(err)
	}
	profileBytes, err := os.ReadFile(filepath.Join(assets, "execution-profile-test.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile execution.ExecutionProfile
	if err := json.Unmarshal(profileBytes, &profile); err != nil {
		t.Fatal(err)
	}
	profile.TestSelection.ReportMediaType = report.JUnitMediaType
	profileBytes, err = json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	spec.ExpectedTestIDs = []string{"fixture.SmokeTest#works"}
	spec.Profile.Artifact = execution.Artifact{ArtifactID: "profile-artifact", MediaType: "application/vnd.atg.execution-profile+json", Digest: artifact.Digest(profileBytes), SizeBytes: int64(len(profileBytes))}
	spec.ProfileApproval.ApprovedProfileDigest = spec.Profile.Artifact.Digest
	taskBytes, err = json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	_, request := verifierFixture()
	request.AttemptID, request.TaskID, request.TaskSpecDigest = "attempt-completion", spec.TaskSpecID, artifact.Digest(taskBytes)
	request.ProfileID, request.ProfileVersion, request.ProfileDigest = spec.Profile.ProfileID, spec.Profile.ProfileVersion, spec.Profile.Artifact.Digest
	request.TaskSpecArtifact.Digest, request.TaskSpecArtifact.SizeBytes = request.TaskSpecDigest, int64(len(taskBytes))
	request.ProfileArtifact.Digest, request.ProfileArtifact.SizeBytes = request.ProfileDigest, int64(len(profileBytes))
	request.KnownJob = provider.JobRef{ID: "logical-attempt-1"}
	store, err := artifact.NewFileStore(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Put(t.Context(), profileBytes); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)
	claim := execution.Claim{
		TaskID: request.TaskID, PairID: spec.PairID, RunID: spec.RunID, AttemptID: request.AttemptID, AttemptNumber: 1,
		TaskSpecDigest: request.TaskSpecDigest, TaskSpec: taskBytes, TaskRevision: 4, StartedAt: now.Add(-time.Minute),
		Action: execution.ActionCollect, Provider: provider.Identity{Kind: "kubernetes", ID: "test-provider"}, ProviderJob: request.KnownJob,
	}
	stages := &completionStageStoreStub{record: provider.ExecutionStageRecord{
		Version: 1, AttemptID: claim.AttemptID, SubmissionToken: request.SubmissionToken, TaskSpecDigest: claim.TaskSpecDigest,
		ProviderJob: request.KnownJob, State: "completed", WorkspaceClaim: "inputs-attempt", WorkspaceClaimUID: "workspace-claim-uid",
		ResultsClaim: "results-attempt", ResultsClaimUID: "results-claim-uid",
		PreparationJob: provider.JobRef{ID: "preparation-job-uid"}, PreparationPolicy: provider.JobRef{ID: "prep-policy-uid"},
		MavenJob:    provider.JobRef{ID: "maven-job-uid"},
		MavenPolicy: provider.JobRef{ID: "maven-policy-uid"},
		PreparedHandoff: &provider.PreparedHandoff{Status: "workspace_prepared", AttemptID: claim.AttemptID, TaskSpecDigest: claim.TaskSpecDigest,
			Workspace: "/work/atg-checkout-1", MaterializedDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	}}
	tasks := &completionTaskReaderStub{task: execution.TaskRecord{
		TaskID: request.TaskID, RunID: spec.RunID, PairID: spec.PairID, Status: "collecting", Revision: claim.TaskRevision,
		ActiveAttemptID: claim.AttemptID, Specification: taskBytes, SpecificationDigest: request.TaskSpecDigest,
	}}
	return &mavenCompletionFixture{
		claim: claim, request: request, taskBytes: taskBytes, profileBytes: profileBytes, now: now, store: store,
		ledger: &mavenLedgerStub{}, checkpointer: &completionCheckpointerStub{junit: []byte(junit)}, stages: stages, tasks: tasks,
		recorder: &completionResultRecorder{tasks: tasks},
	}
}

func (f *mavenCompletionFixture) processor(t *testing.T, cleaner *completionCleanerStub) *MavenCompletionProcessor {
	t.Helper()
	publisher, err := evidence.NewPublisher(f.store, f.recorder, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	cleaner.originalBeforeCall = cleaner.beforeCall
	cleaner.beforeCall = func() {
		if f.recorder.provisional == (execution.Artifact{}) {
			t.Error("cleanup ran before the provisional result was durable")
		}
		if cleaner.originalBeforeCall != nil {
			cleaner.originalBeforeCall()
		}
	}
	processor, err := NewMavenCompletionProcessor(f.checkpointer, f.stages, f.tasks, f.store, f.ledger, publisher, cleaner,
		MavenCompletionConfig{
			ReaderImage: "example.invalid/reader@sha256:" + strings.Repeat("d", 64), ReaderServiceAccount: "reader",
			Environment: execution.Identity{Kind: "cluster-namespace", ID: "fixture/atg", Digest: "sha256:" + strings.Repeat("e", 64)},
		})
	if err != nil {
		t.Fatal(err)
	}
	return processor
}

type completionTaskReaderStub struct {
	task execution.TaskRecord
}

func (s *completionTaskReaderStub) GetTask(context.Context, string) (execution.TaskRecord, error) {
	return s.task, nil
}

type completionStageStoreStub struct {
	record provider.ExecutionStageRecord
}

func (s *completionStageStoreStub) GetExecutionStage(context.Context, provider.SubmitRequest) (provider.ExecutionStageRecord, error) {
	return s.record, nil
}

func (*completionStageStoreStub) CreateExecutionStage(context.Context, provider.SubmitRequest, provider.ExecutionStageRecord) error {
	return nil
}

func (*completionStageStoreStub) UpdateExecutionStage(context.Context, provider.SubmitRequest, int64, provider.ExecutionStageRecord) error {
	return nil
}

type completionResultRecorder struct {
	tasks       *completionTaskReaderStub
	provisional execution.Artifact
	finalized   *execution.Artifact
}

func (r *completionResultRecorder) RecordProvisional(_ context.Context, _ execution.ExecutionResult, reference execution.Artifact) error {
	r.provisional = reference
	r.tasks.task.ExecutionResult = &reference
	r.tasks.task.Revision++
	return nil
}

func (r *completionResultRecorder) RecordFinalized(_ context.Context, result execution.ExecutionResult, _ execution.Artifact, reference execution.Artifact) error {
	r.finalized = &reference
	r.tasks.task.ExecutionResult = &reference
	r.tasks.task.Status = string(result.Status)
	r.tasks.task.Revision++
	return nil
}

type completionCheckpointerStub struct {
	checks, calls, reportOpens int
	junit                      []byte
}

func (s *completionCheckpointerStub) CheckpointMavenEvidence(ctx context.Context, ledger MavenEvidenceLedger, store artifact.Store,
	request provider.SubmitRequest, mavenJobUID string, taskBytes, profileBytes []byte, open func(context.Context, string) (io.ReadCloser, error),
) (artifact.Ref, error) {
	s.calls++
	if ref, err := ledger.MavenEvidence(ctx, request, mavenJobUID); err != nil || ref != (artifact.Ref{}) {
		return ref, err
	}
	reader, err := open(ctx, "results")
	if err != nil {
		return artifact.Ref{}, err
	}
	defer reader.Close()
	if _, err := io.ReadAll(reader); err != nil {
		return artifact.Ref{}, err
	}
	s.reportOpens++
	data, err := json.Marshal(MavenEvidence{
		Version: 1, Namespace: "fixture", JobUID: mavenJobUID, PodUID: "maven-pod-uid", AttemptID: request.AttemptID,
		TaskSpecDigest: request.TaskSpecDigest, ProfileDigest: request.ProfileDigest,
		Image: "example.invalid/maven@sha256:" + strings.Repeat("c", 64), ResultsClaim: "results",
		ReportDigest: artifact.Digest(s.junit), JUnit: s.junit,
	})
	if err != nil {
		return artifact.Ref{}, err
	}
	ref, err := store.Put(ctx, data)
	if err != nil {
		return artifact.Ref{}, err
	}
	if err := ledger.RecordMavenEvidence(ctx, request, mavenJobUID, ref); err != nil {
		return artifact.Ref{}, err
	}
	return ref, nil
}

func (s *completionCheckpointerStub) OpenMavenReport(_ context.Context, _, _, _, claim, testClass string, maxBytes int64) (io.ReadCloser, error) {
	if claim != "results" || testClass != "SmokeTest" || maxBytes <= 0 {
		return nil, errors.New("unexpected report reader request")
	}
	return io.NopCloser(strings.NewReader(string(s.junit))), nil
}

type completionCleanerStub struct {
	calls              int
	err                error
	beforeCall         func()
	originalBeforeCall func()
}

func (s *completionCleanerStub) Cleanup(context.Context, provider.SubmitRequest) error {
	s.calls++
	if s.beforeCall != nil {
		s.beforeCall()
	}
	return s.err
}
