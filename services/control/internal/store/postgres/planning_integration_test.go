package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/admission"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/planning"
)

func TestCanonicalPlanFeedbackRevisionAtomicReplayAndConcurrency(t *testing.T) {
	store := integrationStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	suffix := fmt.Sprintf("%d", now.UnixNano())
	runID, requestID := "plan-run-"+suffix, "plan-request-"+suffix
	admissionKey := "plan-admission-" + suffix
	requestDigest := "sha256:" + fmt.Sprintf("%064x", now.UnixNano())
	request := admission.Request{Contract: "atg.request", Version: "1.0", RequestID: requestID, RunID: runID,
		SubmittedAt: now.Format(time.RFC3339Nano), Source: admission.Source{Identity: admission.Identity{Kind: "source", ID: "source-" + suffix}, Locator: "immutable-ref"},
		Repository: admission.Identity{Kind: "git-repository", ID: "repo-" + suffix}, RequestedBy: "reviewer-" + suffix, Mode: "full",
		ObjectiveIDs: []string{"objective-1"}, TenantID: "tenant-" + suffix, AuthorizationRef: "authorization-" + suffix}
	requestJSON, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	tenant := admission.Identity{Kind: "tenant", ID: request.TenantID}
	authorization := admission.Identity{Kind: "authorization", ID: request.AuthorizationRef}
	result := admission.Result{Contract: "atg.run_admission", Version: "1.0", AdmissionID: "admission-" + suffix,
		RequestID: requestID, RunID: runID, EvaluatedAt: now.Format(time.RFC3339Nano), Status: "admitted", RequestDigest: requestDigest,
		Checks:     []admission.Check{{Name: "source-authority", RequiredCheck: true, Status: "pass"}},
		Identities: admission.Identities{Tenant: &tenant, Authorization: &authorization}}
	event := admission.Event{Contract: "atg.run_event", Version: "1.0", EventID: "admission-event-" + suffix, RunID: runID,
		EventType: "admit", ExpectedRevision: 0, OccurredAt: now.Format(time.RFC3339Nano)}
	if _, _, err := store.RecordAdmission(ctx, admissionKey, requestDigest, requestJSON, result, nil, event); err != nil {
		t.Fatalf("record admitted run fixture: %v", err)
	}
	t.Cleanup(func() {
		for _, query := range []string{
			`DELETE FROM atg_canonical_feedback WHERE run_id = $1`,
			`DELETE FROM atg_plan_events WHERE run_id = $1`,
			`DELETE FROM atg_canonical_plans WHERE run_id = $1`,
			`DELETE FROM atg_plan_lifecycles WHERE run_id = $1`,
			`DELETE FROM atg_canonical_admissions WHERE run_id = $1`,
		} {
			if _, err := store.db.ExecContext(context.Background(), query, runID); err != nil {
				t.Errorf("cleanup plan integration fixture: %v", err)
			}
		}
	})

	plan := integrationPlan(runID, suffix)
	principal := planning.Principal{Identity: planning.Identity{Kind: "person", ID: request.RequestedBy}, Role: "reviewer", AuthorizationRef: request.AuthorizationRef}
	service := &planning.Service{Store: store, Analysis: integrationAnalysisAuthority{plan: plan}, Now: func() time.Time { return now.Add(time.Second) }}
	created, fresh, err := service.Submit(ctx, request.TenantID, "plan-key-"+suffix, "sha256:"+fmt.Sprintf("%064x", now.UnixNano()+1), principal, plan)
	if err != nil || !fresh || created.Checkpoint.State != "pending" {
		t.Fatalf("submit plan = %#v fresh=%v err=%v", created, fresh, err)
	}
	if _, _, err := service.Submit(ctx, request.TenantID, "plan-key-"+suffix, "sha256:"+fmt.Sprintf("%064x", now.UnixNano()+1), principal, plan); err != nil {
		t.Fatalf("exact plan replay: %v", err)
	}
	approved, err := service.Decide(ctx, request.TenantID, plan.PlanID, created.LifecycleRevision, created.Checkpoint.CheckpointID,
		"plan-decision-"+suffix, "approved", "Approved after review.", principal)
	if err != nil || approved.Plan.Status != "approved" || approved.Checkpoint.State != "approved" {
		t.Fatalf("approve plan = %#v err=%v", approved, err)
	}

	feedback := planning.Feedback{Contract: "atg.feedback", Version: "1.0", FeedbackID: "feedback-" + suffix, RunID: runID,
		CheckpointID: approved.Checkpoint.CheckpointID, PlanID: plan.PlanID, PlanRevision: plan.PlanRevision,
		PlanArtifactDigest: approved.PlanArtifact.Digest, Source: "human", Stage: "plan", Category: "requirement_clarification",
		CreatedAt: now.Add(2 * time.Second), Message: "Add a bounded setup step.", Severity: "warning"}
	const workers = 8
	var createdCount, replayCount, failureCount atomic.Int32
	var group sync.WaitGroup
	for i := 0; i < workers; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			record, created, err := service.Feedback(ctx, request.TenantID, plan.PlanID, approved.LifecycleRevision, feedback, principal)
			if err != nil || record.Plan.PlanID != plan.PlanID+"-r2" {
				failureCount.Add(1)
				return
			}
			if created {
				createdCount.Add(1)
			} else {
				replayCount.Add(1)
			}
		}()
	}
	group.Wait()
	if failureCount.Load() != 0 || createdCount.Load() != 1 || replayCount.Load() != workers-1 {
		t.Fatalf("feedback concurrency failures/created/replayed = %d/%d/%d", failureCount.Load(), createdCount.Load(), replayCount.Load())
	}
	prior, err := service.Get(ctx, request.TenantID, plan.PlanID)
	if err != nil || prior.Plan.Status != "superseded" || prior.Checkpoint.State != "superseded" {
		t.Fatalf("old plan after feedback = %#v err=%v", prior, err)
	}
	successor, err := service.Get(ctx, request.TenantID, plan.PlanID+"-r2")
	if err != nil || successor.Plan.Status != "draft" || successor.Plan.Supersedes != plan.PlanID || successor.Checkpoint.State != "pending" {
		t.Fatalf("successor after feedback = %#v err=%v", successor, err)
	}
	var events int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM atg_plan_events WHERE run_id = $1`, runID).Scan(&events); err != nil || events != 7 {
		t.Fatalf("event count = %d err=%v, want admission+plan+decision+feedback events", events, err)
	}
	rows, err := store.db.QueryContext(ctx, `SELECT payload_digest, payload_bytes FROM atg_plan_events WHERE run_id = $1`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var want string
		var payload []byte
		if err := rows.Scan(&want, &payload); err != nil {
			t.Fatal(err)
		}
		if got := planningDigest(payload); got != want {
			t.Fatalf("event payload digest = %s, want %s", got, want)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	restarted, err := Open(ctx, os.Getenv("ATG_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("reopen planning store: %v", err)
	}
	defer restarted.Close()
	loaded, err := restarted.GetPlan(ctx, request.TenantID, successor.Plan.PlanID)
	if err != nil || loaded.Checkpoint.CheckpointID != successor.Checkpoint.CheckpointID || loaded.Provenance.ProvenanceID != successor.Provenance.ProvenanceID {
		t.Fatalf("successor after restart = %#v err=%v", loaded, err)
	}
	if _, _, err := service.Feedback(ctx, request.TenantID, "another-plan", approved.LifecycleRevision, feedback, principal); !errors.Is(err, planning.ErrConflict) {
		t.Fatalf("feedback reused across plan path = %v", err)
	}
}

func TestCanonicalFeedbackIDConflictAcrossRuns(t *testing.T) {
	store := integrationStore(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	suffix := fmt.Sprintf("%d", now.UnixNano())
	tenantID := "tenant-shared-" + suffix
	firstService, firstPrincipal, first := createApprovedIntegrationPlan(t, store, tenantID, "first-"+suffix, now)
	secondService, secondPrincipal, second := createApprovedIntegrationPlan(t, store, tenantID, "second-"+suffix, now)

	firstFeedback := integrationFeedback(first, "shared-feedback-"+suffix, now.Add(2*time.Second))
	secondFeedback := integrationFeedback(second, firstFeedback.FeedbackID, now.Add(2*time.Second))
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	barrierStore := feedbackLookupBarrier{Store: store, arrived: arrived, release: release}
	firstService.Store, secondService.Store = barrierStore, barrierStore
	type result struct {
		created bool
		err     error
	}
	results := make(chan result, 2)
	go func() {
		_, created, err := firstService.Feedback(context.Background(), tenantID, first.Plan.PlanID, first.LifecycleRevision, firstFeedback, firstPrincipal)
		results <- result{created: created, err: err}
	}()
	go func() {
		_, created, err := secondService.Feedback(context.Background(), tenantID, second.Plan.PlanID, second.LifecycleRevision, secondFeedback, secondPrincipal)
		results <- result{created: created, err: err}
	}()
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatal("cross-run feedback requests did not reach the synchronized lookup")
		}
	}
	close(release)

	createdCount, conflictCount := 0, 0
	for range 2 {
		result := <-results
		switch {
		case result.err == nil && result.created:
			createdCount++
		case errors.Is(result.err, planning.ErrConflict):
			conflictCount++
		default:
			t.Errorf("cross-run feedback result = created:%v err:%v, want one creation and one conflict", result.created, result.err)
		}
	}
	if createdCount != 1 || conflictCount != 1 {
		t.Fatalf("cross-run feedback created/conflicted = %d/%d, want 1/1", createdCount, conflictCount)
	}
}

type feedbackLookupBarrier struct {
	planning.Store
	arrived chan<- struct{}
	release <-chan struct{}
}

func (s feedbackLookupBarrier) GetFeedback(ctx context.Context, tenantID, feedbackID string) (planning.FeedbackReplay, bool, error) {
	replay, found, err := s.Store.GetFeedback(ctx, tenantID, feedbackID)
	if err == nil && !found {
		s.arrived <- struct{}{}
		<-s.release
	}
	return replay, found, err
}

func createApprovedIntegrationPlan(t *testing.T, store *Store, tenantID, suffix string, now time.Time) (*planning.Service, planning.Principal, planning.Record) {
	t.Helper()
	ctx := context.Background()
	runID, requestID := "plan-run-"+suffix, "plan-request-"+suffix
	requestDigest := "sha256:" + fmt.Sprintf("%064x", now.UnixNano()+int64(len(suffix)))
	request := admission.Request{Contract: "atg.request", Version: "1.0", RequestID: requestID, RunID: runID,
		SubmittedAt: now.Format(time.RFC3339Nano), Source: admission.Source{Identity: admission.Identity{Kind: "source", ID: "source-" + suffix}, Locator: "immutable-ref"},
		Repository: admission.Identity{Kind: "git-repository", ID: "repo-" + suffix}, RequestedBy: "reviewer-" + suffix, Mode: "full",
		ObjectiveIDs: []string{"objective-1"}, TenantID: tenantID, AuthorizationRef: "authorization-" + suffix}
	requestJSON, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	tenant := admission.Identity{Kind: "tenant", ID: tenantID}
	authorization := admission.Identity{Kind: "authorization", ID: request.AuthorizationRef}
	result := admission.Result{Contract: "atg.run_admission", Version: "1.0", AdmissionID: "admission-" + suffix,
		RequestID: requestID, RunID: runID, EvaluatedAt: now.Format(time.RFC3339Nano), Status: "admitted", RequestDigest: requestDigest,
		Checks:     []admission.Check{{Name: "source-authority", RequiredCheck: true, Status: "pass"}},
		Identities: admission.Identities{Tenant: &tenant, Authorization: &authorization}}
	event := admission.Event{Contract: "atg.run_event", Version: "1.0", EventID: "admission-event-" + suffix, RunID: runID,
		EventType: "admit", ExpectedRevision: 0, OccurredAt: now.Format(time.RFC3339Nano)}
	if _, _, err := store.RecordAdmission(ctx, "plan-admission-"+suffix, requestDigest, requestJSON, result, nil, event); err != nil {
		t.Fatalf("record admitted run %s: %v", runID, err)
	}
	t.Cleanup(func() {
		for _, query := range []string{
			`DELETE FROM atg_canonical_feedback WHERE run_id = $1`,
			`DELETE FROM atg_plan_events WHERE run_id = $1`,
			`DELETE FROM atg_canonical_plans WHERE run_id = $1`,
			`DELETE FROM atg_plan_lifecycles WHERE run_id = $1`,
			`DELETE FROM atg_canonical_admissions WHERE run_id = $1`,
		} {
			if _, err := store.db.ExecContext(context.Background(), query, runID); err != nil {
				t.Errorf("cleanup plan integration fixture %s: %v", runID, err)
			}
		}
	})

	plan := integrationPlan(runID, suffix)
	principal := planning.Principal{Identity: planning.Identity{Kind: "person", ID: request.RequestedBy}, Role: "reviewer", AuthorizationRef: request.AuthorizationRef}
	service := &planning.Service{Store: store, Analysis: integrationAnalysisAuthority{plan: plan}, Now: func() time.Time { return now.Add(time.Second) }}
	created, _, err := service.Submit(ctx, tenantID, "plan-key-"+suffix, "sha256:"+fmt.Sprintf("%064x", now.UnixNano()+int64(len(suffix))+1), principal, plan)
	if err != nil {
		t.Fatalf("submit approved-feedback fixture plan: %v", err)
	}
	approved, err := service.Decide(ctx, tenantID, plan.PlanID, created.LifecycleRevision, created.Checkpoint.CheckpointID,
		"plan-decision-"+suffix, "approved", "Approved after review.", principal)
	if err != nil {
		t.Fatalf("approve feedback fixture plan: %v", err)
	}
	return service, principal, approved
}

func integrationFeedback(record planning.Record, feedbackID string, createdAt time.Time) planning.Feedback {
	return planning.Feedback{Contract: "atg.feedback", Version: "1.0", FeedbackID: feedbackID, RunID: record.Plan.RunID,
		CheckpointID: record.Checkpoint.CheckpointID, PlanID: record.Plan.PlanID, PlanRevision: record.Plan.PlanRevision,
		PlanArtifactDigest: record.PlanArtifact.Digest, Source: "human", Stage: "plan", Category: "requirement_clarification",
		CreatedAt: createdAt, Message: "Add a bounded setup step.", Severity: "warning"}
}

func integrationPlan(runID, suffix string) planning.Plan {
	return planning.Plan{Contract: "atg.plan", Version: "1.0", PlanID: "plan-" + suffix, RunID: runID, AnalysisID: "analysis-" + suffix,
		AnalysisArtifact: planning.Artifact{ArtifactID: "analysis-artifact-" + suffix, MediaType: "application/vnd.atg.analysis+json", Digest: "sha256:" + fmt.Sprintf("%064x", 7)},
		AnalysisRevision: 1, Subject: planning.Identity{Kind: "git-repository", ID: "repo-" + suffix, Version: "commit-1"}, PlanRevision: 1,
		ObjectiveRefs: []string{"objective-1"}, Steps: []planning.Step{{StepID: "step-1", Stage: "execute", Action: "Run the focused test."}},
		Status: "draft", CreatedAt: time.Now().UTC().Add(-time.Minute), ProvenanceRef: "provenance-" + suffix,
		ArtifactRefs: []string{"artifact-" + suffix}, CoverageMatrix: []planning.Coverage{{ObjectiveRef: "objective-1", Disposition: "planned"}},
		Feasibility: []planning.Feasibility{{ObjectiveRef: "objective-1", Strategy: "focused test", Status: "available"}}}
}

type integrationAnalysisAuthority struct{ plan planning.Plan }

func (a integrationAnalysisAuthority) ApprovedAnalysis(_ context.Context, _, runID, analysisID string) (planning.AnalysisApproval, error) {
	plan := a.plan
	if runID != plan.RunID || analysisID != plan.AnalysisID {
		return planning.AnalysisApproval{}, planning.ErrAnalysisNotReady
	}
	return planning.AnalysisApproval{AnalysisID: plan.AnalysisID, RunID: plan.RunID, Revision: plan.AnalysisRevision, Outcome: "validated", Artifact: plan.AnalysisArtifact,
		Subject: plan.Subject, ObjectiveRefs: plan.ObjectiveRefs, CheckpointID: "analysis-checkpoint-" + plan.AnalysisID, CheckpointState: "approved",
		CheckpointDigest: plan.AnalysisArtifact.Digest, Provenance: planning.Provenance{Contract: "atg.provenance", Version: "1.0",
			ProvenanceID: "analysis-provenance-" + plan.AnalysisID, RunID: plan.RunID, RecordedAt: time.Now().UTC(),
			Identities: []planning.Identity{plan.Subject}, Artifacts: []planning.Artifact{plan.AnalysisArtifact}, ContractVersions: map[string]string{"atg.analysis": "1.0"}}}, nil
}

func planningDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
