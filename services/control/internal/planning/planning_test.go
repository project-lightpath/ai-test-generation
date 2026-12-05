package planning

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestApprovedPlanFeedbackCreatesSupersedingDraftAndReview(t *testing.T) {
	store := newMemoryStore()
	service := &Service{Store: store, Analysis: testAnalysisAuthority{}, Now: func() time.Time { return time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC) }}
	plan := testPlan()
	created, fresh, err := service.Submit(context.Background(), "tenant-1", "plan-key", "sha256:"+repeat("a", 64), testPrincipal(), plan)
	if err != nil || !fresh || created.Plan.Status != "draft" || created.Checkpoint.State != "pending" || created.LifecycleRevision != 3 {
		t.Fatalf("created = %#v, fresh = %v, err = %v", created, fresh, err)
	}
	replayedPlan, fresh, err := service.Submit(context.Background(), "tenant-1", "plan-key", "sha256:"+repeat("a", 64), testPrincipal(), plan)
	if err != nil || fresh || replayedPlan.PlanArtifact.Digest != created.PlanArtifact.Digest {
		t.Fatalf("Plan replay = %#v fresh=%v err=%v", replayedPlan, fresh, err)
	}
	approved, err := service.Decide(context.Background(), "tenant-1", plan.PlanID, created.LifecycleRevision, created.Checkpoint.CheckpointID,
		"decision-1", "approved", "reviewed", testPrincipal())
	if err != nil || approved.Plan.Status != "approved" || approved.Checkpoint.State != "approved" || approved.LifecycleRevision != 4 {
		t.Fatalf("approved = %#v, err = %v", approved, err)
	}
	decisionReplay, err := service.Decide(context.Background(), "tenant-1", plan.PlanID, created.LifecycleRevision, created.Checkpoint.CheckpointID,
		"decision-1", "approved", "reviewed", testPrincipal())
	if err != nil || decisionReplay.Checkpoint.Decision.DecisionID != "decision-1" {
		t.Fatalf("decision replay = %#v err=%v", decisionReplay, err)
	}
	if _, err := service.Decide(context.Background(), "tenant-1", plan.PlanID, created.LifecycleRevision, created.Checkpoint.CheckpointID,
		"decision-1", "approved", "changed rationale", testPrincipal()); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed decision reuse = %v", err)
	}
	if _, err := service.Decide(context.Background(), "tenant-1", plan.PlanID, created.LifecycleRevision+1, created.Checkpoint.CheckpointID,
		"decision-1", "approved", "reviewed", testPrincipal()); !errors.Is(err, ErrConflict) {
		t.Fatalf("decision replay with changed expected revision = %v", err)
	}
	feedback := Feedback{Contract: "atg.feedback", Version: "1.0", FeedbackID: "feedback-1", RunID: plan.RunID,
		CheckpointID: approved.Checkpoint.CheckpointID, PlanID: plan.PlanID, PlanRevision: plan.PlanRevision,
		PlanArtifactDigest: approved.PlanArtifact.Digest, Source: "human", Stage: "plan", Category: "requirement_clarification",
		CreatedAt: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), Message: "Add a bounded fixture setup step.", Severity: "warning"}
	for _, mutate := range []struct {
		name string
		fn   func(*Feedback)
	}{
		{name: "wrong checkpoint", fn: func(value *Feedback) { value.CheckpointID = "another-checkpoint" }},
		{name: "wrong artifact digest", fn: func(value *Feedback) { value.PlanArtifactDigest = "sha256:" + repeat("b", 64) }},
		{name: "wrong plan ID", fn: func(value *Feedback) { value.PlanID = "another-plan" }},
		{name: "spoofed actor", fn: func(value *Feedback) { value.Actor = &Identity{Kind: "person", ID: "someone-else"} }},
	} {
		invalid := feedback
		mutate.fn(&invalid)
		if _, _, err := service.Feedback(context.Background(), "tenant-1", plan.PlanID, approved.LifecycleRevision, invalid, testPrincipal()); !errors.Is(err, ErrConflict) {
			t.Errorf("%s feedback = %v, want conflict", mutate.name, err)
		}
	}
	stillApproved, err := service.Get(context.Background(), "tenant-1", plan.PlanID)
	if err != nil || stillApproved.Plan.Status != "approved" || len(store.feedback) != 0 {
		t.Fatalf("invalid feedback mutated lifecycle: %#v, err=%v", stillApproved, err)
	}
	successor, fresh, err := service.Feedback(context.Background(), "tenant-1", plan.PlanID, approved.LifecycleRevision, feedback, testPrincipal())
	if err != nil || !fresh {
		t.Fatalf("successor = %#v, fresh = %v, err = %v", successor, fresh, err)
	}
	if successor.Plan.PlanID != "plan-1-r2" || successor.Plan.PlanRevision != 2 || successor.Plan.Status != "draft" ||
		successor.Plan.Supersedes != plan.PlanID || !reflect.DeepEqual(successor.Plan.FeedbackRefs, []string{"feedback-1"}) ||
		successor.Checkpoint.State != "pending" || successor.Checkpoint.Supersedes != approved.Checkpoint.CheckpointID || successor.Checkpoint.Revision != 2 ||
		successor.LifecycleRevision != 7 || successor.Plan.ApprovedBy != "" {
		t.Fatalf("invalid successor lifecycle: %#v", successor)
	}
	if !reflect.DeepEqual(successor.Plan.Steps, plan.Steps) || successor.Plan.CoverageMatrix[0].ObjectiveRef != plan.CoverageMatrix[0].ObjectiveRef ||
		string(successor.PlanArtifactContent) == string(approved.PlanArtifactContent) || string(priorArtifactFromStore(store, plan.PlanID)) != string(approved.PlanArtifactContent) {
		t.Fatal("feedback revision unexpectedly claimed to reinterpret plan content")
	}
	prior, err := service.Get(context.Background(), "tenant-1", plan.PlanID)
	if err != nil || prior.Plan.Status != "superseded" || prior.Checkpoint.State != "superseded" || prior.Checkpoint.SupersededBy != successor.Checkpoint.CheckpointID {
		t.Fatalf("prior plan supersession = %#v, err = %v", prior, err)
	}
	replay, fresh, err := service.Feedback(context.Background(), "tenant-1", plan.PlanID, approved.LifecycleRevision, feedback, testPrincipal())
	if err != nil || fresh || replay.Plan.PlanID != successor.Plan.PlanID {
		t.Fatalf("feedback replay = %#v, fresh = %v, err = %v", replay, fresh, err)
	}
	feedback.Resolution = "open"
	if _, _, err := service.Feedback(context.Background(), "tenant-1", plan.PlanID, approved.LifecycleRevision, feedback, testPrincipal()); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed feedback resolution under the same ID = %v", err)
	}
	feedback.Resolution = ""
	feedback.Message = "different content under the same ID"
	if _, _, err := service.Feedback(context.Background(), "tenant-1", plan.PlanID, approved.LifecycleRevision, feedback, testPrincipal()); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed feedback ID reuse = %v", err)
	}
}

func TestPlanSubmissionRequiresExactApprovedAnalysisBinding(t *testing.T) {
	tests := []struct {
		name   string
		change func(*AnalysisApproval)
	}{
		{name: "wrong analysis", change: func(value *AnalysisApproval) { value.AnalysisID = "wrong-analysis" }},
		{name: "unapproved checkpoint", change: func(value *AnalysisApproval) { value.CheckpointState = "pending" }},
		{name: "blocked analysis", change: func(value *AnalysisApproval) { value.Outcome = "blocked" }},
		{name: "wrong checkpoint digest", change: func(value *AnalysisApproval) { value.CheckpointDigest = "sha256:" + repeat("a", 64) }},
		{name: "missing provenance", change: func(value *AnalysisApproval) { value.Provenance.Artifacts = nil }},
		{name: "wrong subject", change: func(value *AnalysisApproval) { value.Subject.ID = "another-repo" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := testPlan()
			analysis := validTestAnalysis()
			test.change(&analysis)
			store := newMemoryStore()
			service := &Service{Store: store, Analysis: testAnalysisAuthority{analysis: analysis}}
			if _, _, err := service.Submit(context.Background(), "tenant-1", "plan-key", "sha256:"+repeat("a", 64), testPrincipal(), plan); !errors.Is(err, ErrAnalysisNotReady) {
				t.Fatalf("untrusted analysis binding accepted: %v", err)
			}
			if len(store.plans) != 0 {
				t.Fatal("unverified plan was persisted")
			}
		})
	}
}

func TestPlanSubmissionDistinguishesAnalysisAuthorityFailure(t *testing.T) {
	store := newMemoryStore()
	authorityErr := errors.New("analysis database is unavailable")
	service := &Service{Store: store, Analysis: failingAnalysisAuthority{err: authorityErr}}
	_, _, err := service.Submit(context.Background(), "tenant-1", "plan-key", "sha256:"+repeat("a", 64), testPrincipal(), testPlan())
	if !errors.Is(err, ErrAnalysisUnavailable) || errors.Is(err, ErrAnalysisNotReady) {
		t.Fatalf("analysis backend failure = %v, want unavailable rather than not-ready", err)
	}
}

func TestPlanDecisionAndFeedbackRequireCurrentRevision(t *testing.T) {
	store := newMemoryStore()
	service := &Service{Store: store, Analysis: testAnalysisAuthority{}}
	plan := testPlan()
	created, _, err := service.Submit(context.Background(), "tenant-1", "plan-key", "sha256:"+repeat("a", 64), testPrincipal(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Decide(context.Background(), "tenant-1", plan.PlanID, created.LifecycleRevision+1, created.Checkpoint.CheckpointID,
		"decision-stale", "approved", "reviewed", testPrincipal()); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale decision = %v", err)
	}
}

func TestCanonicalJSONMatchesStableCrossRuntimeArtifactEncoding(t *testing.T) {
	got, err := CanonicalJSON(map[string]any{"z": "é", "a": "<"})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"a":"<","z":"\u00e9"}` {
		t.Fatalf("canonical JSON = %s", got)
	}
}

func testPlan() Plan {
	return Plan{Contract: "atg.plan", Version: "1.0", PlanID: "plan-1", RunID: "run-1", AnalysisID: "analysis-1",
		AnalysisArtifact: Artifact{ArtifactID: "artifact-analysis-1", MediaType: "application/vnd.atg.analysis+json", Digest: "sha256:" + repeat("d", 64)},
		AnalysisRevision: 1, Subject: Identity{Kind: "git-repository", ID: "repo-1", Version: "commit-1"}, PlanRevision: 1,
		ObjectiveRefs: []string{"objective-1"}, Steps: []Step{{StepID: "step-1", Stage: "execute", Action: "Run the focused test."}},
		Status: "draft", CreatedAt: time.Date(2026, 12, 4, 23, 0, 0, 0, time.UTC), ProvenanceRef: "provenance-plan-1",
		ArtifactRefs: []string{"supporting-artifact-1"}, CoverageMatrix: []Coverage{{ObjectiveRef: "objective-1", Disposition: "planned"}},
		Feasibility: []Feasibility{{ObjectiveRef: "objective-1", Strategy: "focused test", Status: "available"}}}
}

func testPrincipal() Principal {
	return Principal{Identity: Identity{Kind: "person", ID: "reviewer-1"}, Role: "reviewer", AuthorizationRef: "auth-1"}
}

func validTestAnalysis() AnalysisApproval {
	plan := testPlan()
	analysis, _ := (testAnalysisAuthority{}).ApprovedAnalysis(context.Background(), "tenant-1", plan.RunID, plan.AnalysisID)
	return analysis
}

func priorArtifactFromStore(store *memoryStore, planID string) []byte {
	return store.plans[planID].PlanArtifactContent
}

type testAnalysisAuthority struct{ analysis AnalysisApproval }

type failingAnalysisAuthority struct{ err error }

func (a failingAnalysisAuthority) ApprovedAnalysis(context.Context, string, string, string) (AnalysisApproval, error) {
	return AnalysisApproval{}, a.err
}

func (a testAnalysisAuthority) ApprovedAnalysis(context.Context, string, string, string) (AnalysisApproval, error) {
	if a.analysis.AnalysisID != "" {
		return a.analysis, nil
	}
	plan := testPlan()
	return AnalysisApproval{AnalysisID: plan.AnalysisID, RunID: plan.RunID, Revision: plan.AnalysisRevision, Outcome: "validated", Artifact: plan.AnalysisArtifact,
		Subject: plan.Subject, ObjectiveRefs: plan.ObjectiveRefs, CheckpointID: "checkpoint-analysis-1", CheckpointState: "approved", CheckpointDigest: plan.AnalysisArtifact.Digest,
		Provenance: Provenance{Contract: "atg.provenance", Version: "1.0", ProvenanceID: "provenance-analysis-1", RunID: plan.RunID,
			RecordedAt: time.Date(2026, 12, 4, 22, 0, 0, 0, time.UTC), Identities: []Identity{plan.Subject}, Artifacts: []Artifact{plan.AnalysisArtifact},
			ContractVersions: map[string]string{"atg.analysis": "1.0"}}}, nil
}

type memoryStore struct {
	plans          map[string]Record
	keys           map[string]string
	keyDigests     map[string]string
	feedback       map[string]FeedbackReplay
	feedbackDigest map[string]string
	current        map[string]string
	revisions      map[string]int64
}

func newMemoryStore() *memoryStore {
	return &memoryStore{plans: map[string]Record{}, keys: map[string]string{}, feedback: map[string]FeedbackReplay{}, feedbackDigest: map[string]string{},
		keyDigests: map[string]string{}, current: map[string]string{}, revisions: map[string]int64{}}
}

func (s *memoryStore) CreatePlan(_ context.Context, tenant, key, requestDigest string, record Record, events []RunEvent) (Record, bool, error) {
	key = tenant + ":" + key
	if planID, ok := s.keys[key]; ok {
		if s.keyDigests[key] != requestDigest {
			return Record{}, false, ErrConflict
		}
		if s.plans[planID].TenantID == tenant {
			return s.plans[planID], false, nil
		}
	}
	runKey := tenant + ":" + record.Plan.RunID
	if s.current[runKey] != "" || len(events) != 2 {
		return Record{}, false, ErrConflict
	}
	s.plans[record.Plan.PlanID] = record
	s.keys[key] = record.Plan.PlanID
	s.keyDigests[key] = requestDigest
	s.current[runKey], s.revisions[runKey] = record.Plan.PlanID, record.LifecycleRevision
	return record, true, nil
}

func (s *memoryStore) GetPlan(_ context.Context, tenant, planID string) (Record, error) {
	record, ok := s.plans[planID]
	if !ok || record.TenantID != tenant {
		return Record{}, ErrNotFound
	}
	return record, nil
}

func (s *memoryStore) GetPlanByIdempotencyKey(_ context.Context, tenant, key, requestDigest string) (Record, bool, error) {
	mapKey := tenant + ":" + key
	planID, ok := s.keys[mapKey]
	if !ok {
		return Record{}, false, nil
	}
	if s.keyDigests[mapKey] != requestDigest {
		return Record{}, false, ErrConflict
	}
	record, err := s.GetPlan(context.Background(), tenant, planID)
	return record, err == nil, err
}

func (s *memoryStore) GetFeedback(_ context.Context, tenant, feedbackID string) (FeedbackReplay, bool, error) {
	replay, ok := s.feedback[tenant+":"+feedbackID]
	return replay, ok, nil
}

func (s *memoryStore) DecidePlan(_ context.Context, tenant, planID string, expected int64, checkpointID, decisionID string, next Record, event RunEvent) (Record, error) {
	prior, err := s.GetPlan(context.Background(), tenant, planID)
	if err != nil {
		return Record{}, err
	}
	runKey := tenant + ":" + prior.Plan.RunID
	if s.revisions[runKey] != expected || prior.Checkpoint.CheckpointID != checkpointID || event.DecisionID != decisionID {
		return Record{}, ErrConflict
	}
	s.plans[planID] = next
	s.revisions[runKey] = next.LifecycleRevision
	return next, nil
}

func (s *memoryStore) RevisePlanWithFeedback(_ context.Context, tenant, planID string, expected int64, feedbackDigest string, feedback Feedback, successor Record, events []RunEvent) (Record, bool, error) {
	key := tenant + ":" + feedback.FeedbackID
	if replay, ok := s.feedback[key]; ok {
		if s.feedbackDigest[key] != feedbackDigest {
			return Record{}, false, ErrConflict
		}
		return s.plans[replay.SuccessorPlanID], false, nil
	}
	prior, err := s.GetPlan(context.Background(), tenant, planID)
	if err != nil {
		return Record{}, false, err
	}
	runKey := tenant + ":" + prior.Plan.RunID
	if s.revisions[runKey] != expected || s.current[runKey] != planID || len(events) != 3 {
		return Record{}, false, ErrConflict
	}
	prior.Plan.Status, prior.Checkpoint.State, prior.Checkpoint.SupersededBy = "superseded", "superseded", successor.Checkpoint.CheckpointID
	prior.LifecycleRevision = successor.LifecycleRevision
	s.plans[planID] = prior
	s.plans[successor.Plan.PlanID] = successor
	s.current[runKey], s.revisions[runKey] = successor.Plan.PlanID, successor.LifecycleRevision
	s.feedback[key] = FeedbackReplay{RequestDigest: feedbackDigest, SuccessorPlanID: successor.Plan.PlanID}
	s.feedbackDigest[key] = feedbackDigest
	return successor, true, nil
}

func repeat(value string, n int) string {
	result := ""
	for i := 0; i < n; i++ {
		result += value
	}
	return result
}
