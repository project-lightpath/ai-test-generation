package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestGenerationClaimValidationRequiresModelProfileAndPolicyBeforeStoreAccess(t *testing.T) {
	var store *Store
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, input := range []struct {
		holder, profile, policy string
		lease                   time.Duration
	}{
		{"holder", "", digest, time.Minute},
		{"holder", digest, "", time.Minute},
		{"holder", "mutable-profile", digest, time.Minute},
		{"holder", digest, "mutable-policy", time.Minute},
		{"", digest, digest, time.Minute},
		{"holder", digest, digest, 0},
		{"holder", digest, digest, time.Nanosecond},
	} {
		claim, err := store.ClaimNextModelGenerationRun(context.Background(), input.holder, input.profile, input.policy, input.lease)
		if err == nil || claim != nil || strings.Contains(err.Error(), "store is unavailable") {
			t.Fatalf("invalid model scope reached store: %#v, %v", input, err)
		}
	}
	if claim, err := store.ClaimNextModelGenerationRun(context.Background(), "holder", digest, digest, time.Minute); claim != nil || err == nil || !strings.Contains(err.Error(), "store is unavailable") {
		t.Fatalf("valid model claim did not reach store guard: %#v, %v", claim, err)
	}
	if claim, err := store.ClaimNextTestGenerationRun(context.Background(), "holder", "", time.Minute); claim != nil || err == nil || !strings.Contains(err.Error(), "store is unavailable") {
		t.Fatalf("legacy artifact claim lost optional-profile semantics: %#v, %v", claim, err)
	}
}

// These optional PostgreSQL scenarios are not part of the offline unit run.
func TestPostgresGenerationClaimsSeparateModesProfilesPoliciesAndPauseReviews(t *testing.T) {
	ctx := context.Background()
	store := integrationStore(t)
	artifact := createClaimableTestGenerationRun(t, store, "")
	request := artifact.Request
	request.InputMode, request.InputArtifactDigest = "", ""
	createTestGenerationRun(t, store, request, time.Now().Add(-time.Second))
	request.InputMode = testgenflow.InputModeModelGeneration
	request.Generation = &testgenflow.GenerationRequest{Objective: "Assert the specified behavior", ContextPaths: []string{"src/main/java"}, PolicyDigest: testGenerationStateDigest([]byte(testID(t, "policy")))}
	target := createTestGenerationRun(t, store, request, time.Now().Add(-time.Second))
	otherPolicy := *request.Generation
	otherPolicy.PolicyDigest = testGenerationStateDigest([]byte(testID(t, "other-policy")))
	request.Generation = &otherPolicy
	createTestGenerationRun(t, store, request, time.Now().Add(-time.Second))
	request = target.Request
	request.ProfileDigest = testGenerationStateDigest([]byte(testID(t, "other-profile")))
	createTestGenerationRun(t, store, request, time.Now().Add(-time.Second))
	artifactClaim, err := store.ClaimNextTestGenerationRun(ctx, "artifact-server", artifact.Request.ProfileDigest, time.Minute)
	if err != nil || artifactClaim == nil || artifactClaim.RunID != artifact.RunID {
		t.Fatalf("artifact server claimed model or legacy run: %#v, %v", artifactClaim, err)
	}
	claim, err := store.ClaimNextModelGenerationRun(ctx, "model-server", target.Request.ProfileDigest, target.Request.Generation.PolicyDigest, time.Minute)
	if err != nil || claim == nil || claim.RunID != target.RunID {
		t.Fatalf("model server crossed mode/profile/policy scope: %#v, %v", claim, err)
	}
	if err := store.ReleaseTestGenerationClaim(ctx, *claim); err != nil {
		t.Fatal(err)
	}
	target = postgresWaitingGenerationReview(t, store, target)
	if claim, err := store.ClaimNextModelGenerationRun(ctx, "paused-model-server", target.Request.ProfileDigest, target.Request.Generation.PolicyDigest, time.Minute); err != nil || claim != nil {
		t.Fatalf("paused generation review was claimed: %#v, %v", claim, err)
	}
	target, err = store.ApplyEvent(ctx, target.RunID, testgenflow.Event{ID: testID(t, "cancel-review"), ExpectedRevision: target.Revision, Type: testgenflow.EventCancelRequested, OccurredAt: target.UpdatedAt})
	if err != nil {
		t.Fatal(err)
	}
	claim, err = store.ClaimNextModelGenerationRun(ctx, "cancel-model-server", target.Request.ProfileDigest, target.Request.Generation.PolicyDigest, time.Minute)
	if err != nil || claim == nil || claim.RunID != target.RunID || target.Status != testgenflow.StatusCancelRequested || target.Checkpoint != nil {
		t.Fatalf("review cancellation did not reactivate claimable work: %#v run=%#v err=%v", claim, target, err)
	}
}

func TestPostgresGenerationReviewSurvivesRestartAndBindsReplayedPayload(t *testing.T) {
	ctx := context.Background()
	store := integrationStore(t)
	request := createClaimableTestGenerationRun(t, store, "").Request
	request.InputMode, request.InputArtifactDigest = testgenflow.InputModeModelGeneration, ""
	request.Generation = &testgenflow.GenerationRequest{Objective: "Review the exact plan", ContextPaths: []string{"src/main/java"}, PolicyDigest: testGenerationStateDigest([]byte(testID(t, "policy")))}
	run := postgresWaitingGenerationReview(t, store, createTestGenerationRun(t, store, request, time.Now().Add(-time.Second)))
	checkpoint := run.Checkpoint
	review := testgenflow.GenerationReview{DecisionID: testID(t, "decision"), CheckpointID: checkpoint.ID, CheckpointRevision: checkpoint.IssuedRevision, Stage: checkpoint.Stage, ArtifactRef: checkpoint.ArtifactRef, Attempt: checkpoint.Attempt, Action: "approve", ReviewerID: "human-reviewer", ReviewerRole: "reviewer", AuthorizationRef: "auth://local/review", Rationale: "Reviewed immutable plan", DecidedAt: run.UpdatedAt}
	submittedReview := review
	event := testgenflow.Event{ID: testID(t, "review-event"), ExpectedRevision: run.Revision, Type: testgenflow.EventGenerationReviewDecided, Review: &submittedReview, OccurredAt: review.DecidedAt}
	approved, err := store.ApplyEvent(ctx, run.RunID, event)
	review.RunRevision, review.PlanRevision, review.CheckpointExpiresAt = run.Revision+1, checkpoint.PlanRevision, checkpoint.ExpiresAt
	if err != nil || approved.Status != testgenflow.StatusRunning || approved.Checkpoint != nil || len(approved.Reviews) != 2 || !reflect.DeepEqual(approved.Reviews[len(approved.Reviews)-1], review) {
		t.Fatalf("durable review = %#v, %v", approved, err)
	}
	restarted := integrationStore(t)
	if replayed, err := restarted.ApplyEvent(ctx, run.RunID, event); err != nil || !reflect.DeepEqual(replayed, approved) {
		t.Fatalf("restarted review replay changed state: %#v, %v", replayed, err)
	}
	changedRevision := event
	changedRevision.ExpectedRevision = approved.Revision
	if _, err := restarted.ApplyEvent(ctx, run.RunID, changedRevision); !errors.Is(err, testgenflow.ErrEventConflict) {
		t.Fatalf("raw event replay lost original revision binding: %v", err)
	}
	changed := review
	changed.AuthorizationRef = "auth://different"
	event.Review = &changed
	if _, err := restarted.ApplyEvent(ctx, run.RunID, event); !errors.Is(err, testgenflow.ErrEventConflict) {
		t.Fatalf("changed review reused event identity: %v", err)
	}
	claim, err := restarted.ClaimNextModelGenerationRun(ctx, "resume-model", run.Request.ProfileDigest, run.Request.Generation.PolicyDigest, time.Minute)
	if err != nil || claim == nil || claim.RunID != run.RunID {
		t.Fatalf("approval did not resume model work: %#v, %v", claim, err)
	}
	// A corrupt snapshot is a read failure, not an operation-identity conflict.
	if _, err := restarted.db.ExecContext(ctx, `UPDATE development_test_generation_runs SET state_bytes = $2 WHERE run_id = $1`, run.RunID, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	codeKey := testgenflow.GenerationCodeOperationKey(run.RunID, 1, checkpoint.ID, false)
	if _, _, err := restarted.BeginTestGenerationOperation(ctx, *claim, codeKey, "generation:code", run.RequestDigest); !errors.Is(err, testgenflow.ErrRunCorrupt) {
		t.Fatalf("Code operation hid a corrupt run snapshot: %v", err)
	}
}

func TestPostgresPlanFeedbackIsJournaledAndReplaysAfterRestart(t *testing.T) {
	ctx := context.Background()
	store := integrationStore(t)
	request := createClaimableTestGenerationRun(t, store, "").Request
	request.InputMode, request.InputArtifactDigest = testgenflow.InputModeModelGeneration, ""
	request.Generation = &testgenflow.GenerationRequest{Objective: "Review the exact plan", ContextPaths: []string{"src/main/java"}, PolicyDigest: testGenerationStateDigest([]byte(testID(t, "policy")))}
	run := postgresWaitingGenerationReview(t, store, createTestGenerationRun(t, store, request, time.Now().Add(-time.Second)))
	checkpoint := run.Checkpoint
	if checkpoint.PlanRevision != 1 || checkpoint.IssuedRevision == checkpoint.PlanRevision {
		t.Fatalf("Plan artifact revision was conflated with run revision: %#v", checkpoint)
	}
	review := testgenflow.GenerationReview{DecisionID: testID(t, "plan-approval"), CheckpointID: checkpoint.ID, CheckpointRevision: checkpoint.IssuedRevision, Stage: checkpoint.Stage, ArtifactRef: checkpoint.ArtifactRef, Attempt: checkpoint.Attempt, Action: "approve", ReviewerID: "human-reviewer", ReviewerRole: "reviewer", AuthorizationRef: "auth://local/review", Rationale: "Approved the immutable Plan", DecidedAt: run.UpdatedAt}
	approved, err := store.ApplyEvent(ctx, run.RunID, testgenflow.Event{ID: testID(t, "plan-approval-event"), ExpectedRevision: run.Revision, Type: testgenflow.EventGenerationReviewDecided, Review: &review, OccurredAt: review.DecidedAt})
	if err != nil {
		t.Fatal(err)
	}
	feedback := testgenflow.GenerationPlanFeedback{FeedbackID: testID(t, "plan-feedback"), RunID: run.RunID, PlanCheckpointID: checkpoint.ID, PlanRevision: checkpoint.PlanRevision, ArtifactRef: checkpoint.ArtifactRef, Reason: "Clarify the expected negative path", ActorID: "human-reviewer", ActorRole: "reviewer", AuthorizationRef: "auth://local/review", CreatedAt: approved.UpdatedAt}
	feedback.PayloadDigest = feedback.Digest()
	event := testgenflow.Event{ID: testID(t, "plan-feedback-event"), ExpectedRevision: approved.Revision, Type: testgenflow.EventGenerationPlanFeedback, PlanFeedback: &feedback, OccurredAt: feedback.CreatedAt}
	claim, err := store.ClaimNextModelGenerationRun(ctx, "prepared-code-before-feedback", run.Request.ProfileDigest, run.Request.Generation.PolicyDigest, time.Minute)
	if err != nil || claim == nil {
		t.Fatalf("claim before Code intent: %#v %v", claim, err)
	}
	codeKey := testgenflow.GenerationCodeOperationKey(run.RunID, 1, checkpoint.ID, false)
	if _, created, err := store.BeginTestGenerationOperation(ctx, *claim, codeKey, "generation:code", run.RequestDigest); err != nil || !created {
		t.Fatalf("prepare pre-feedback Code created=%t err=%v", created, err)
	}
	retryKey := testgenflow.GenerationProtocolRetryKey(codeKey, 1)
	if _, _, err := store.BeginTestGenerationOperation(ctx, *claim, retryKey, "generation:code", run.RequestDigest); !errors.Is(err, testgenflow.ErrOperationConflict) {
		t.Fatalf("prepared Code implicitly authorized a retry: %v", err)
	}
	if _, err := store.ApplyEvent(ctx, run.RunID, event); !errors.Is(err, testgenflow.ErrInvalidTransition) {
		t.Fatalf("Plan feedback raced an unresolved Code operation: %v", err)
	}
	if err := store.FinishTestGenerationOperation(ctx, *claim, codeKey, "completed", json.RawMessage(`{"status":"inconclusive","retryable":true}`), ""); err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.BeginTestGenerationOperation(ctx, *claim, retryKey, "generation:code", run.RequestDigest); err != nil || !created {
		t.Fatalf("retained validation failure did not authorize the bounded retry: created=%t err=%v", created, err)
	}
	if _, _, err := store.BeginTestGenerationOperation(ctx, *claim, testgenflow.GenerationProtocolRetryKey(codeKey, testgenflow.MaxProtocolValidationRetries+1), "generation:code", run.RequestDigest); !errors.Is(err, testgenflow.ErrOperationConflict) {
		t.Fatalf("Code retry exceeded its configured bound: %v", err)
	}
	if err := store.FinishTestGenerationOperation(ctx, *claim, retryKey, "completed", json.RawMessage(`{"status":"completed"}`), ""); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseTestGenerationClaim(ctx, *claim); err != nil {
		t.Fatal(err)
	}
	returned, err := store.ApplyEvent(ctx, run.RunID, event)
	if err != nil || returned.Status != testgenflow.StatusRunning || returned.Checkpoint != nil || len(returned.PlanFeedback) != 1 || returned.PlanFeedback[0].RunRevision != approved.Revision+1 || !slices.Contains(returned.SupersededCheckpointIDs, checkpoint.ID) {
		t.Fatalf("durable Plan feedback = %#v, %v", returned, err)
	}
	restarted := integrationStore(t)
	rebuilt, err := restarted.RebuildTestGenerationRun(ctx, run.RunID)
	if err != nil || !reflect.DeepEqual(rebuilt, returned) {
		t.Fatalf("Plan feedback journal did not recover exact run state: %#v %v", rebuilt, err)
	}
	if replayed, err := restarted.ApplyEvent(ctx, run.RunID, event); err != nil || !reflect.DeepEqual(replayed, returned) {
		t.Fatalf("exact Plan feedback replay changed state: %#v %v", replayed, err)
	}
	changed := feedback
	changed.Reason = "Changed payload under the original feedback identity"
	changed.PayloadDigest = changed.Digest()
	event.PlanFeedback = &changed
	if _, err := restarted.ApplyEvent(ctx, run.RunID, event); !errors.Is(err, testgenflow.ErrEventConflict) {
		t.Fatalf("changed feedback payload reused journal event identity: %v", err)
	}
}

func TestPostgresGenerationReviewsMigrationPreservesHistoricalBytes(t *testing.T) {
	ctx := context.Background()
	store := integrationStore(t)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	schema := strings.ReplaceAll(testID(t, "generation_migration"), "-", "_")
	if _, err := tx.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path TO `+schema); err != nil {
		t.Fatal(err)
	}
	for _, migration := range []string{"0003_test_generation_development_runs.sql", "0004_local_test_generation.sql"} {
		raw, err := migrationFiles.ReadFile("migrations/" + migration)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	request := testgenflow.Request{RepositoryURL: "https://git.example/project.git", Revision: strings.Repeat("a", 40), BaseBranch: "main", Subdirectory: ".", ProfileID: "java17", ProfileVersion: "1.0.0", ProfileDigest: "sha256:" + strings.Repeat("b", 64)}
	run, err := testgenflow.NewRun("historical-run", "historical-key", request, 3, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	digest := testGenerationStateDigest(payload)
	if _, err := tx.ExecContext(ctx, `INSERT INTO development_test_generation_runs(run_id,idempotency_key,request_digest,state_digest,state_bytes,status,stage,revision,next_action_at,created_at,updated_at) VALUES ($1,$2,$3,$4,$5,'queued','source',1,$6,$6,$6)`, run.RunID, run.IdempotencyKey, run.RequestDigest, digest, payload, run.CreatedAt); err != nil {
		t.Fatal(err)
	}
	upgrade, err := migrationFiles.ReadFile("migrations/0005_generation_reviews.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, string(upgrade)); err != nil {
		t.Fatal(err)
	}
	expiryMigration, err := migrationFiles.ReadFile("migrations/0008_generation_checkpoint_expiry.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, string(expiryMigration)); err != nil {
		t.Fatal(err)
	}
	var persisted []byte
	var persistedDigest string
	if err := tx.QueryRowContext(ctx, `SELECT state_bytes,state_digest FROM development_test_generation_runs WHERE run_id=$1`, run.RunID).Scan(&persisted, &persistedDigest); err != nil || string(persisted) != string(payload) || persistedDigest != digest {
		t.Fatalf("status migration rewrote historical payload: %s, %s, %v", persisted, persistedDigest, err)
	}
	for _, status := range []string{"waiting_review", "rejected", "blocked"} {
		if _, err := tx.ExecContext(ctx, `UPDATE development_test_generation_runs SET status=$2, review_expires_at=CASE WHEN $2='waiting_review' THEN clock_timestamp() ELSE NULL END WHERE run_id=$1`, run.RunID, status); err != nil {
			t.Fatalf("migration rejected status %s: %v", status, err)
		}
	}
}

func postgresWaitingGenerationReview(t *testing.T, store *Store, run testgenflow.Run) testgenflow.Run {
	t.Helper()
	for _, event := range []testgenflow.Event{
		{Type: testgenflow.EventSourceResolved, ResolvedCommit: run.Request.Revision},
		{Type: testgenflow.EventBaselineCompleted, Succeeded: true},
		{Type: testgenflow.EventGenerationStarted},
	} {
		event.ID, event.ExpectedRevision, event.OccurredAt = testID(t, "generation-event"), run.Revision, run.UpdatedAt
		var err error
		run, err = store.ApplyEvent(context.Background(), run.RunID, event)
		if err != nil {
			t.Fatal(err)
		}
	}
	analysisRef := testGenerationStateDigest([]byte("immutable analysis"))
	analysisCheckpoint := testgenflow.GenerationCheckpoint{Stage: "analysis", ArtifactRef: analysisRef, Attempt: 1, IssuedRevision: run.Revision + 1, ExpiresAt: run.UpdatedAt.Add(time.Hour)}
	analysisCheckpoint.ID = testgenflow.GenerationCheckpointID(run.RunID, run.RequestDigest, 1, "analysis", analysisRef, analysisCheckpoint.IssuedRevision)
	run, err := store.ApplyEvent(context.Background(), run.RunID, testgenflow.Event{ID: testID(t, "analysis-checkpoint"), ExpectedRevision: run.Revision, Type: testgenflow.EventGenerationCheckpointRequested, Checkpoint: &analysisCheckpoint, OccurredAt: run.UpdatedAt})
	if err != nil {
		t.Fatal(err)
	}
	analysisReview := testgenflow.GenerationReview{DecisionID: testID(t, "analysis-approval"), CheckpointID: run.Checkpoint.ID, CheckpointRevision: run.Checkpoint.IssuedRevision, Stage: "analysis", ArtifactRef: run.Checkpoint.ArtifactRef, Attempt: 1, Action: "approve", ReviewerID: "human-reviewer", ReviewerRole: "reviewer", AuthorizationRef: "auth://local/review", Rationale: "Approved immutable analysis", DecidedAt: run.UpdatedAt}
	run, err = store.ApplyEvent(context.Background(), run.RunID, testgenflow.Event{ID: testID(t, "analysis-review"), ExpectedRevision: run.Revision, Type: testgenflow.EventGenerationReviewDecided, Review: &analysisReview, OccurredAt: run.UpdatedAt})
	if err != nil {
		t.Fatal(err)
	}
	ref := testGenerationStateDigest([]byte("immutable plan"))
	checkpoint := testgenflow.GenerationCheckpoint{Stage: "plan", ArtifactRef: ref, Attempt: 1, PlanRevision: 1, IssuedRevision: run.Revision + 1, ExpiresAt: run.UpdatedAt.Add(time.Hour)}
	checkpoint.ID = testgenflow.GenerationCheckpointID(run.RunID, run.RequestDigest, 1, "plan", ref, checkpoint.IssuedRevision)
	waiting, err := store.ApplyEvent(context.Background(), run.RunID, testgenflow.Event{ID: testID(t, "checkpoint"), ExpectedRevision: run.Revision, Type: testgenflow.EventGenerationCheckpointRequested, Checkpoint: &checkpoint, OccurredAt: run.UpdatedAt})
	if err != nil {
		t.Fatal(err)
	}
	return waiting
}
