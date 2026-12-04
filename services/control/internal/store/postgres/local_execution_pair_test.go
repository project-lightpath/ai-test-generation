package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestValidateLocalExecutionResult(t *testing.T) {
	now := time.Now().UTC()
	input := pairInput(t, now, "differential", nil)
	base, _ := decodeInputSpecs(t, input)
	result := localTestResult(t, base, input.BaseSpec, now, testGenerationStateDigest([]byte("verify")))
	ref := localTestResultRef(t, result)
	if err := validateLocalExecutionResult(base, input.BaseSpec, result, ref); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*execution.ExecutionResult)
		want   error
	}{
		{"task", func(r *execution.ExecutionResult) { r.TaskID = "some-other-task" }, execution.ErrResultConflict},
		{"source", func(r *execution.ExecutionResult) { r.Source.ID = "some-other-source" }, execution.ErrResultConflict},
		{"spec digest", func(r *execution.ExecutionResult) { r.TaskSpecDigest = r.Source.Digest }, execution.ErrResultConflict},
		{"attempt number", func(r *execution.ExecutionResult) { r.AttemptNumber++ }, execution.ErrResultNotReady},
		{"task revision", func(r *execution.ExecutionResult) { r.ExpectedTaskRevision++ }, execution.ErrResultNotReady},
		{"different observed outcome", func(r *execution.ExecutionResult) { r.ObservedOutcome = execution.ResultCompleted }, execution.ErrResultNotReady},
		{"unconfirmed cleanup", func(r *execution.ExecutionResult) {
			r.Cleanup.Status = "unknown"
			r.Cleanup.TerminationConfirmed = false
		}, execution.ErrResultNotReady},
		{"cleanup after finalization", func(r *execution.ExecutionResult) { r.Cleanup.FinishedAt = now.Add(time.Hour).Format(time.RFC3339Nano) }, execution.ErrResultConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := result
			tc.change(&changed)
			if err := validateLocalExecutionResult(base, input.BaseSpec, changed, localTestResultRef(t, changed)); !errors.Is(err, tc.want) {
				t.Fatalf("validate = %v, want %v", err, tc.want)
			}
		})
	}
	ref.SizeBytes++
	if err := validateLocalExecutionResult(base, input.BaseSpec, result, ref); err == nil {
		t.Fatal("result reference with different bytes accepted")
	}
}

func TestRecordLocalExecutionPairIsAtomicAndIdempotent(t *testing.T) {
	store := integrationStore(t)
	ctx := context.Background()
	run := createClaimableTestGenerationRun(t, store, "")
	verifyRef := testGenerationStateDigest([]byte("pair verification"))
	patch := testGenerationStateDigest([]byte("published patch"))
	input, base, candidate := localTestObservations(t, run, verifyRef, patch)
	baseRef, candidateRef := localTestResultRef(t, base), localTestResultRef(t, candidate)

	if _, err := store.RecordLocalExecutionPair(ctx, input, base, candidate, baseRef, candidateRef); !errors.Is(err, execution.ErrResultNotReady) {
		t.Fatalf("record against queued run = %v, want not ready", err)
	}
	claim := claimTestGenerationRun(t, store, run, "local-observation")
	t.Cleanup(func() { _ = store.ReleaseTestGenerationClaim(ctx, claim) })
	publicationRef := testGenerationStateDigest([]byte("finalized local publication"))
	receipt := func(step, kind string, value any) {
		t.Helper()
		key := testgenflow.WorkKey(run.RunID, step, run.AttemptCount())
		if _, _, err := store.BeginTestGenerationOperation(ctx, claim, key, kind, testGenerationStateDigest([]byte(key))); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.FinishTestGenerationOperation(ctx, claim, key, "completed", encoded, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, event := range []testgenflow.Event{
		{Type: testgenflow.EventSourceResolved, ResolvedCommit: run.Request.Revision},
		{Type: testgenflow.EventBaselineCompleted, Succeeded: true},
		{Type: testgenflow.EventArtifactInputCompleted, ChangedTestPaths: []string{"src/test/java/fixture/SmokeTest.java"}, PatchDigest: patch, TestArtifactDigest: run.Request.InputArtifactDigest},
		{Type: testgenflow.EventFocusedTestCompleted, Succeeded: true, EvidenceRef: testGenerationStateDigest([]byte("focused pair"))},
		{Type: testgenflow.EventFinalVerifyCompleted, Succeeded: true, EvidenceRef: verifyRef},
		{Type: testgenflow.EventPatchPublished, Succeeded: true, ResultArtifactRef: publicationRef},
	} {
		if event.Type == testgenflow.EventFinalVerifyCompleted {
			receipt("verify", "execution:verify", testgenflow.ExecutionResult{Succeeded: true, EvidenceRef: verifyRef})
		}
		event.ID, event.ExpectedRevision, event.OccurredAt = testID(t, "step"), run.Revision, run.UpdatedAt.Add(time.Millisecond)
		var err error
		run, err = store.ApplyClaimedTestGenerationEvent(ctx, claim, event)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.RecordLocalExecutionPair(ctx, input, base, candidate, baseRef, candidateRef); !errors.Is(err, testgenflow.ErrRevisionConflict) {
		t.Fatalf("record at stale run revision = %v, want revision conflict", err)
	}
	input, base, candidate = localTestObservations(t, run, verifyRef, patch)
	baseRef, candidateRef = localTestResultRef(t, base), localTestResultRef(t, candidate)
	cleanupPair(t, store, base.PairID)
	if _, err := store.RecordLocalExecutionPair(ctx, input, base, candidate, baseRef, candidateRef); !errors.Is(err, execution.ErrResultNotReady) {
		t.Fatalf("record completed run without a publication receipt = %v, want not ready", err)
	}
	receipt("publish-patch", "publish_patch", publicationRef)
	bad := candidate
	bad.Artifacts = []execution.Artifact{}
	if _, err := store.RecordLocalExecutionPair(ctx, input, base, bad, baseRef, localTestResultRef(t, bad)); !errors.Is(err, execution.ErrResultConflict) {
		t.Fatalf("record unrelated verification evidence = %v, want result conflict", err)
	}

	type write struct {
		pair execution.PairRecord
		err  error
	}
	writes := make(chan write, 2)
	for range 2 {
		go func() {
			pair, err := store.RecordLocalExecutionPair(ctx, input, base, candidate, baseRef, candidateRef)
			writes <- write{pair, err}
		}()
	}
	first, second := <-writes, <-writes
	if first.err != nil || second.err != nil || first.pair != second.pair || first.pair.PairID != base.PairID ||
		first.pair.BaseTaskID != base.TaskID || first.pair.CandidateTaskID != candidate.TaskID {
		t.Fatalf("concurrent observations = %#v and %#v", first, second)
	}
	for _, item := range []struct {
		result execution.ExecutionResult
		ref    execution.Artifact
		spec   []byte
	}{{base, baseRef, input.BaseSpec}, {candidate, candidateRef, input.CandidateSpec}} {
		task, err := store.GetTask(ctx, item.result.TaskID)
		if err != nil || task.ExecutionResult == nil || *task.ExecutionResult != item.ref || task.Status != string(item.result.Status) ||
			task.Revision != 1 || task.ActiveAttemptID != item.result.AttemptID || task.AttemptCount != 1 ||
			task.SpecificationDigest != item.result.TaskSpecDigest || !bytes.Equal(task.Specification, item.spec) {
			t.Fatalf("stored task = %#v, %v", task, err)
		}
		var status, jobID string
		var confirmed, unclaimed bool
		if err := store.db.QueryRowContext(ctx, `
			SELECT status, provider_job_id, termination_confirmed, claim_holder IS NULL AND lease_expires_at IS NULL
			FROM execution_attempts WHERE attempt_id = $1 AND task_id = $2`, task.ActiveAttemptID, task.TaskID).
			Scan(&status, &jobID, &confirmed, &unclaimed); err != nil || status != task.Status || jobID != item.result.ProviderJob.ID || !confirmed || !unclaimed {
			t.Fatalf("stored attempt = %s, %s, confirmed=%t, unclaimed=%t, err=%v", status, jobID, confirmed, unclaimed, err)
		}
	}
	if _, err := store.AuthorizeRetry(ctx, base.TaskID, "local-must-not-retry", time.Now()); !errors.Is(err, execution.ErrRetryNotAuthorized) {
		t.Fatalf("authorize local retry = %v", err)
	}
	if work, err := store.ClaimNext(ctx, "local-must-not-dispatch", provider.Identity(base.Provider), time.Now(), time.Minute, time.Second); err != nil || work != nil {
		t.Fatalf("claim finalized local work = %#v, %v", work, err)
	}
	changed := candidate
	changed.Worker.ID = "different-worker-for-same-result"
	if _, err := store.RecordLocalExecutionPair(ctx, input, base, changed, baseRef, localTestResultRef(t, changed)); !errors.Is(err, execution.ErrIdempotencyConflict) {
		t.Fatalf("changed replay = %v, want idempotency conflict", err)
	}
	changedRef := candidateRef
	changedRef.URI = "https://artifacts.example.invalid/different-location"
	if _, err := store.RecordLocalExecutionPair(ctx, input, base, candidate, baseRef, changedRef); !errors.Is(err, execution.ErrIdempotencyConflict) {
		t.Fatalf("changed result reference replay = %v, want idempotency conflict", err)
	}
	newKey := input
	newKey.IdempotencyKey = testID(t, "different-pair-key")
	_, err := store.RecordLocalExecutionPair(ctx, newKey, base, candidate, baseRef, candidateRef)
	var collision *pgconn.PgError
	if errors.Is(err, execution.ErrIdempotencyConflict) || !errors.As(err, &collision) || collision.Code != "23505" {
		t.Fatalf("pair-ID collision was confused with a replay-key conflict: %v", err)
	}
	if unchanged, err := store.GetPair(ctx, base.PairID); err != nil || unchanged != first.pair {
		t.Fatalf("pair collision modified the prior observation: %#v, %v", unchanged, err)
	}

	// Collide on the second attempt only, after the other pair and base
	// observations have been inserted in the new transaction.
	other, otherBase, otherCandidate := localTestObservations(t, run, verifyRef, patch)
	otherCandidate.AttemptID = candidate.AttemptID
	_, err = store.RecordLocalExecutionPair(ctx, other, otherBase, otherCandidate, localTestResultRef(t, otherBase), localTestResultRef(t, otherCandidate))
	if !errors.Is(err, execution.ErrIdempotencyConflict) {
		t.Fatalf("conflicting candidate attempt = %v", err)
	}
	if _, err := store.GetPair(ctx, otherBase.PairID); !errors.Is(err, execution.ErrPairNotFound) {
		t.Fatalf("conflict left pair behind: %v", err)
	}
	for _, taskID := range []string{otherBase.TaskID, otherCandidate.TaskID} {
		if _, err := store.GetTask(ctx, taskID); !errors.Is(err, execution.ErrTaskNotFound) {
			t.Fatalf("conflict left task %s behind: %v", taskID, err)
		}
	}
}

func localTestObservations(t *testing.T, run testgenflow.Run, verifyRef, patch string) (execution.PairInput, execution.ExecutionResult, execution.ExecutionResult) {
	t.Helper()
	input := pairInput(t, run.UpdatedAt, "differential", []string{"worker_lost"})
	base, candidate := decodeInputSpecs(t, input)
	for _, spec := range []*execution.TaskSpec{&base, &candidate} {
		spec.RunID, spec.ExpectedRunRevision = run.RunID, run.Revision
		spec.Profile.ProfileID, spec.Profile.ProfileVersion = run.Request.ProfileID, run.Request.ProfileVersion
		spec.Subject.Source.Locator = run.Request.RepositoryURL
		spec.Generation.Patch.Digest = patch
		spec.RetryPolicy.MaxAttempts = 1
	}
	base.Subject.Source.Identity.ID = run.Request.Revision
	input.BaseSpec, input.CandidateSpec = marshalSpecs(t, base, candidate)
	return input, localTestResult(t, base, input.BaseSpec, run.UpdatedAt, verifyRef), localTestResult(t, candidate, input.CandidateSpec, run.UpdatedAt, verifyRef)
}

func localTestResult(t *testing.T, spec execution.TaskSpec, body []byte, now time.Time, evidence string) execution.ExecutionResult {
	t.Helper()
	stamp := now.UTC().Format(time.RFC3339Nano)
	result := execution.ExecutionResult{
		Contract: "atg.execution_result", Version: "1.0", ResultID: testID(t, "result"),
		TaskID: spec.TaskSpecID, RunID: spec.RunID, PairID: spec.PairID, SubjectRole: spec.SubjectRole,
		AttemptID: testID(t, "attempt"), AttemptNumber: 1, ExpectedTaskRevision: 1, TaskSpecDigest: execution.DigestTaskSpec(body),
		Source: spec.Subject.Source.Identity, Subject: spec.Subject.Identity,
		Profile:  execution.ResultProfile{ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion, Digest: spec.Profile.Artifact.Digest},
		Provider: execution.Identity{Kind: "provider", ID: "local-oci"}, ProviderJob: execution.Identity{Kind: "job", ID: testID(t, "local-job")},
		Worker:      execution.Identity{Kind: "worker", ID: "local-worker", Digest: evidence},
		Environment: execution.Identity{Kind: "environment", ID: "local-environment", Digest: evidence},
		Status:      execution.ResultCompleted, ObservedOutcome: execution.ResultCompleted,
		Phases: []execution.ExecutionPhase{{Phase: "test", CommandID: "verify", Status: "succeeded", StartedAt: stamp, FinishedAt: stamp}},
		Tests: execution.TestExecutionEvidence{ExpectedTestIDs: spec.ExpectedTestIDs, DiscoveredTestIDs: []string{}, SelectedTestIDs: []string{},
			ExecutedTestIDs: []string{}, FailedTestIDs: []string{}, SkippedTestIDs: []string{}},
		Artifacts: []execution.Artifact{{ArtifactID: "verify-pair", MediaType: "application/json", Digest: evidence}},
		Cleanup:   execution.CleanupEvidence{Status: "succeeded", TerminationConfirmed: true, FinishedAt: stamp},
		StartedAt: stamp, UpdatedAt: stamp, FinalizedAt: stamp,
	}
	if spec.SubjectRole == "base" {
		result.Status, result.ObservedOutcome, result.FailureCategory = execution.ResultFailed, execution.ResultFailed, "test_assertion_failed"
		result.Phases[0].Status, result.Phases[0].FailureCategory = "failed", result.FailureCategory
	}
	return result
}

func localTestResultRef(t *testing.T, result execution.ExecutionResult) execution.Artifact {
	t.Helper()
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return execution.Artifact{ArtifactID: result.ResultID, MediaType: execution.ExecutionResultMediaType,
		Digest: execution.DigestTaskSpec(encoded), SizeBytes: int64(len(encoded))}
}
