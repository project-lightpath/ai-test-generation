package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestPostgresCanonicalAdmissionCannotQueueBlockedRequests(t *testing.T) {
	ctx := t.Context()
	store := integrationStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	request := testgenflow.Request{
		RepositoryURL: "https://git.example/ledger.git", Revision: strings.Repeat("a", 40), BaseBranch: "main", Subdirectory: ".",
		ProfileID: "ledger-test", ProfileVersion: "1.0.0", ProfileDigest: testGenerationStateDigest([]byte(testID(t, "profile"))),
		InputMode: testgenflow.InputModeModelGeneration, CompletionMode: testgenflow.CompletionModePatchOnly,
		Generation: &testgenflow.GenerationRequest{Objective: "Verify account formatting", ContextMode: testgenflow.ContextModeProfileDiscovery, PolicyDigest: testGenerationStateDigest([]byte("model-policy"))},
		Admission: &testgenflow.AdmissionBinding{
			Principal:    testgenflow.AdmissionPrincipal{RequesterID: "operator", TenantID: "demo", AuthorizationRef: "demo-admission-policy"},
			Objective:    testgenflow.AdmissionObjective{Contract: "atg.objective", Version: "1.0", ID: "ledger-display", Statement: "Verify account formatting", Kind: "behavior", Priority: "medium", Acceptance: []string{"Display matches the agreed format"}, EvidenceRefs: []string{}},
			Capabilities: []string{"unsupported-capability"},
		},
	}
	create := func(key string, req testgenflow.Request) testgenflow.Run {
		t.Helper()
		run, err := testgenflow.NewRun(testID(t, "testgen-admission"), key, req, 1, now)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	blocked := create(testID(t, "blocked-key"), request)
	if _, created, err := store.CreateRun(ctx, blocked); err != nil || !created {
		t.Fatalf("persist blocked admission: created=%t err=%v", created, err)
	}
	cleanupTestGenerationFlowRun(t, store, blocked.RunID)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := readTestGenerationJournal(ctx, tx, blocked.RunID)
	tx.Rollback()
	if err != nil || len(journal) != 1 || journal[0].Type != "admission_blocked" || journal[0].ExpectedRevision != 0 || journal[0].Revision != 1 {
		t.Fatalf("blocked admission journal = %#v err=%v", journal, err)
	}
	restarted := integrationStore(t)
	if rebuilt, err := restarted.RebuildTestGenerationRun(ctx, blocked.RunID); err != nil || !runsEqual(rebuilt, blocked) {
		t.Fatalf("blocked seed did not survive replay: %#v err=%v", rebuilt, err)
	}
	if claim, err := restarted.ClaimNextModelGenerationRun(ctx, "model-holder", request.ProfileDigest, request.Generation.PolicyDigest, time.Minute); err != nil || claim != nil {
		t.Fatalf("blocked admission became claimable: %#v err=%v", claim, err)
	}
	advance := func(run testgenflow.Run) (testgenflow.Run, error) {
		return restarted.ApplyEvent(ctx, run.RunID, testgenflow.Event{ID: testID(t, "source-resolved"), ExpectedRevision: 1, Type: testgenflow.EventSourceResolved, OccurredAt: now.Add(time.Second), ResolvedCommit: request.Revision})
	}
	if _, err := advance(blocked); !errors.Is(err, testgenflow.ErrInvalidTransition) {
		t.Fatalf("blocked run accepted a downstream event: %v", err)
	}
	if operations, err := restarted.ListTestGenerationOperations(ctx, blocked.RunID); err != nil || len(operations) != 0 {
		t.Fatalf("blocked run has downstream operations: %#v err=%v", operations, err)
	}
	request.Admission.Capabilities = []string{testgenflow.LocalGenerationCapability}
	failed, err := testgenflow.NewPlatformReadiness([]testgenflow.ReadinessCheck{
		{Name: "generation-worker", Category: "self_verification", Status: "not_run", Required: true},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	request.Admission.Readiness = &failed
	denied := create(testID(t, "readiness-denied-key"), request)
	if _, created, err := store.CreateRun(ctx, denied); err != nil || !created || denied.Status != testgenflow.StatusBlocked {
		t.Fatalf("persist readiness denial: status=%s created=%t err=%v", denied.Status, created, err)
	}
	cleanupTestGenerationFlowRun(t, store, denied.RunID)
	if rebuilt, err := restarted.RebuildTestGenerationRun(ctx, denied.RunID); err != nil || !runsEqual(rebuilt, denied) {
		t.Fatalf("readiness denial did not survive replay: %#v err=%v", rebuilt, err)
	}
	if prior, err := restarted.GetRunByIdempotencyKey(ctx, denied.IdempotencyKey); err != nil || !runsEqual(prior, denied) {
		t.Fatalf("idempotency lookup lost the original readiness denial: %#v err=%v", prior, err)
	}
	if claim, err := restarted.ClaimNextModelGenerationRun(ctx, "model-holder", request.ProfileDigest, request.Generation.PolicyDigest, time.Minute); err != nil || claim != nil {
		t.Fatalf("readiness-denied admission became claimable: %#v err=%v", claim, err)
	}
	ready, err := testgenflow.NewPlatformReadiness([]testgenflow.ReadinessCheck{
		{Name: "generation-worker", Category: "self_verification", Status: "pass", Required: true},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	request.Admission.Readiness = &ready
	if replayed, created, err := restarted.CreateRun(ctx, create(denied.IdempotencyKey, request)); err != nil || created || !runsEqual(replayed, denied) {
		t.Fatalf("readiness recovery rewrote blocked admission: %#v created=%t err=%v", replayed, created, err)
	}
	admitted := create(testID(t, "admitted-key"), request)
	if _, created, err := store.CreateRun(ctx, admitted); err != nil || !created {
		t.Fatalf("persist admitted run: created=%t err=%v", created, err)
	}
	cleanupTestGenerationFlowRun(t, store, admitted.RunID)
	advanced, err := advance(admitted)
	if err != nil || advanced.Revision != 2 || advanced.Stage != testgenflow.StageBaseline {
		t.Fatalf("admitted run did not advance: %#v err=%v", advanced, err)
	}
	if rebuilt, err := restarted.RebuildTestGenerationRun(ctx, admitted.RunID); err != nil || !runsEqual(rebuilt, advanced) || !bytes.Equal(rebuilt.Admission, admitted.Admission) {
		t.Fatalf("admitted seed did not survive replay: %#v err=%v", rebuilt, err)
	}
	if replayed, created, err := restarted.CreateRun(ctx, create(admitted.IdempotencyKey, request)); err != nil || created || !runsEqual(replayed, advanced) {
		t.Fatalf("exact replay reran admission: %#v created=%t err=%v", replayed, created, err)
	}
	request.Admission.Objective.Acceptance[0] = "A different acceptance criterion"
	if _, created, err := restarted.CreateRun(ctx, create(admitted.IdempotencyKey, request)); created || !errors.Is(err, testgenflow.ErrIdempotencyConflict) {
		t.Fatalf("changed objective reused the same key: created=%t err=%v", created, err)
	}
}

func TestPostgresTestGenerationFlowIdempotencyRevisionFencingAndRestart(t *testing.T) {
	ctx := context.Background()
	store := integrationStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	request := testgenflow.Request{
		RepositoryURL:  "https://gitlab.example/group/spring-demo.git",
		Revision:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		BaseBranch:     "main",
		IssueIID:       "42",
		Subdirectory:   "source",
		ProfileID:      "spring-java17-maven",
		ProfileVersion: "0.1.0",
		ProfileDigest:  "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
	}
	runID := testID(t, "testgen-run")
	idempotencyKey := testID(t, "test-generation-idempotency")
	run, err := testgenflow.NewRun(runID, idempotencyKey, request, 6, now)
	if err != nil {
		t.Fatal(err)
	}
	created, inserted, err := store.CreateRun(ctx, run)
	if err != nil || !inserted || created.Revision != 1 {
		t.Fatalf("create test-generation run = %#v inserted=%t err=%v", created, inserted, err)
	}
	cleanupTestGenerationFlowRun(t, store, runID)

	duplicateRun, err := testgenflow.NewRun(testID(t, "other-run"), idempotencyKey, request, 6, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	existing, inserted, err := store.CreateRun(ctx, duplicateRun)
	if err != nil || inserted || existing.RunID != runID {
		t.Fatalf("idempotent test-generation run = %#v inserted=%t err=%v", existing, inserted, err)
	}

	changedRequest := request
	changedRequest.BaseBranch = "release"
	changedRun, err := testgenflow.NewRun(testID(t, "changed-run"), idempotencyKey, changedRequest, 6, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := store.CreateRun(ctx, changedRun); !errors.Is(err, testgenflow.ErrIdempotencyConflict) || inserted {
		t.Fatalf("changed idempotent run inserted=%t err=%v, want idempotency conflict", inserted, err)
	}

	resolved := testgenflow.Event{
		ID:               testID(t, "testgen-event"),
		ExpectedRevision: 1,
		Type:             testgenflow.EventSourceResolved,
		OccurredAt:       now.Add(time.Second),
		ResolvedCommit:   request.Revision,
	}
	run, err = store.ApplyEvent(ctx, runID, resolved)
	if err != nil || run.Revision != 2 || run.Stage != testgenflow.StageBaseline {
		t.Fatalf("apply source event = %#v err=%v", run, err)
	}
	duplicate, err := store.ApplyEvent(ctx, runID, resolved)
	if err != nil || duplicate.Revision != 2 {
		t.Fatalf("duplicate source event = %#v err=%v", duplicate, err)
	}
	conflicting := resolved
	conflicting.ResolvedCommit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := store.ApplyEvent(ctx, runID, conflicting); !errors.Is(err, testgenflow.ErrEventConflict) {
		t.Fatalf("same event ID with new payload error = %v, want event conflict", err)
	}
	stale := resolved
	stale.ID = testID(t, "test-generation-stale-event")
	if _, err := store.ApplyEvent(ctx, runID, stale); !errors.Is(err, testgenflow.ErrRevisionConflict) {
		t.Fatalf("stale event error = %v, want revision conflict", err)
	}

	restarted := integrationStore(t)
	persisted, err := restarted.GetRun(ctx, runID)
	if err != nil || persisted.Revision != 2 || persisted.ResolvedCommit != request.Revision || persisted.Stage != testgenflow.StageBaseline {
		t.Fatalf("restarted test-generation run = %#v err=%v", persisted, err)
	}
	rebuilt, err := restarted.RebuildTestGenerationRun(ctx, runID)
	if err != nil || !runsEqual(rebuilt, persisted) {
		t.Fatalf("rebuild test-generation journal = %#v err=%v; want persisted run %#v", rebuilt, err, persisted)
	}
}

func TestPostgresTestGenerationJournalDetectsSnapshotDivergence(t *testing.T) {
	ctx := context.Background()
	store := integrationStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	request := testgenflow.Request{
		RepositoryURL: "https://gitlab.example/group/spring-demo.git", Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		BaseBranch: "main", Subdirectory: "source", ProfileID: "spring-java17-maven", ProfileVersion: "0.1.0",
		ProfileDigest: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
	}
	runID := testID(t, "testgen-journal-divergence")
	run, err := testgenflow.NewRun(runID, testID(t, "testgen-journal-key"), request, 2, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := store.CreateRun(ctx, run); err != nil || !inserted {
		t.Fatalf("create run = inserted %t, err %v", inserted, err)
	}
	cleanupTestGenerationFlowRun(t, store, runID)

	request.BaseBranch = "release"
	divergent, err := testgenflow.NewRun(run.RunID, run.IdempotencyKey, request, run.MaxAttempts, now)
	if err != nil {
		t.Fatal(err)
	}
	stateBytes, err := json.Marshal(divergent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		UPDATE development_test_generation_runs
		SET request_digest = $2, state_digest = $3, state_bytes = $4
		WHERE run_id = $1`, runID, divergent.RequestDigest, testGenerationStateDigest(stateBytes), stateBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetRun(ctx, runID); err != nil {
		t.Fatalf("valid but divergent retained snapshot was rejected before replay: %v", err)
	}
	if _, err := store.RebuildTestGenerationRun(ctx, runID); !errors.Is(err, testgenflow.ErrRunCorrupt) {
		t.Fatalf("journal/snapshot divergence error = %v, want corrupt run", err)
	}
}

func TestPostgresTestGenerationJournalDetectsPayloadDigestCorruption(t *testing.T) {
	ctx := context.Background()
	store := integrationStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	request := testgenflow.Request{
		RepositoryURL: "https://gitlab.example/group/spring-demo.git", Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		BaseBranch: "main", Subdirectory: "source", ProfileID: "spring-java17-maven", ProfileVersion: "0.1.0",
		ProfileDigest: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
	}
	runID := testID(t, "testgen-journal-payload")
	run, err := testgenflow.NewRun(runID, testID(t, "testgen-journal-payload-key"), request, 2, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := store.CreateRun(ctx, run); err != nil || !inserted {
		t.Fatalf("create run = inserted %t, err %v", inserted, err)
	}
	cleanupTestGenerationFlowRun(t, store, runID)
	if _, err := store.db.ExecContext(ctx, `UPDATE development_test_generation_run_events SET payload_bytes = '{}' WHERE run_id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RebuildTestGenerationRun(ctx, runID); !errors.Is(err, testgenflow.ErrRunCorrupt) {
		t.Fatalf("journal payload corruption error = %v, want corrupt run", err)
	}
}

func cleanupTestGenerationFlowRun(t *testing.T, store *Store, runID string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := store.db.ExecContext(context.Background(), `DELETE FROM development_test_generation_runs WHERE run_id = $1`, runID); err != nil {
			t.Errorf("delete test-generation development run: %v", err)
		}
	})
}
