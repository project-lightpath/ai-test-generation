package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/admission"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/planning"
)

type planningTenant struct{ id string }

func (t planningTenant) ResolveTenant(context.Context, admission.Principal) (admission.Identity, error) {
	return admission.Identity{Kind: "tenant", ID: t.id}, nil
}

type planningAnalysis struct{}

func (planningAnalysis) ApprovedAnalysis(_ context.Context, _, runID, analysisID string) (planning.AnalysisApproval, error) {
	plan := planningTestPlan()
	if runID != plan.RunID || analysisID != plan.AnalysisID {
		return planning.AnalysisApproval{}, planning.ErrAnalysisNotReady
	}
	return planning.AnalysisApproval{AnalysisID: plan.AnalysisID, RunID: plan.RunID, Revision: plan.AnalysisRevision, Outcome: "validated", Artifact: plan.AnalysisArtifact,
		Subject: plan.Subject, ObjectiveRefs: plan.ObjectiveRefs, CheckpointID: "analysis-checkpoint-1", CheckpointState: "approved", CheckpointDigest: plan.AnalysisArtifact.Digest,
		Provenance: planning.Provenance{Contract: "atg.provenance", Version: "1.0", ProvenanceID: "analysis-provenance-1", RunID: plan.RunID,
			RecordedAt: time.Date(2026, 12, 4, 23, 0, 0, 0, time.UTC), Identities: []planning.Identity{plan.Subject}, Artifacts: []planning.Artifact{plan.AnalysisArtifact},
			ContractVersions: map[string]string{"atg.analysis": "1.0"}}}, nil
}

type planningHTTPStore struct {
	plan           planning.Record
	key            string
	digest         string
	created        int
	feedback       map[string]planning.FeedbackReplay
	feedbackDigest map[string]string
}

func (s *planningHTTPStore) CreatePlan(_ context.Context, tenant, key, digest string, record planning.Record, _ []planning.RunEvent) (planning.Record, bool, error) {
	if s.key != "" {
		if s.key != key || s.digest != digest {
			return planning.Record{}, false, planning.ErrConflict
		}
		return s.plan, false, nil
	}
	s.plan, s.key, s.digest, s.created = record, key, digest, 1
	return record, true, nil
}

func (s *planningHTTPStore) GetPlan(_ context.Context, tenant, planID string) (planning.Record, error) {
	if s.plan.TenantID != tenant || s.plan.Plan.PlanID != planID {
		return planning.Record{}, planning.ErrNotFound
	}
	return s.plan, nil
}

func (s *planningHTTPStore) GetPlanByIdempotencyKey(_ context.Context, tenant, key, digest string) (planning.Record, bool, error) {
	if s.plan.TenantID != tenant || s.key != key || s.key == "" {
		return planning.Record{}, false, nil
	}
	if s.digest != digest {
		return planning.Record{}, false, planning.ErrConflict
	}
	return s.plan, true, nil
}

func (s *planningHTTPStore) GetFeedback(_ context.Context, tenant, feedbackID string) (planning.FeedbackReplay, bool, error) {
	if s.feedback == nil {
		return planning.FeedbackReplay{}, false, nil
	}
	replay, ok := s.feedback[tenant+":"+feedbackID]
	return replay, ok, nil
}

func (s *planningHTTPStore) DecidePlan(_ context.Context, _, _ string, _ int64, _, _ string, record planning.Record, _ planning.RunEvent) (planning.Record, error) {
	s.plan = record
	return record, nil
}

func (s *planningHTTPStore) RevisePlanWithFeedback(_ context.Context, tenant, planID string, _ int64, digest string, feedback planning.Feedback, successor planning.Record, _ []planning.RunEvent) (planning.Record, bool, error) {
	if s.feedback == nil {
		s.feedback, s.feedbackDigest = map[string]planning.FeedbackReplay{}, map[string]string{}
	}
	key := tenant + ":" + feedback.FeedbackID
	if _, ok := s.feedback[key]; ok {
		if s.feedbackDigest[key] != digest {
			return planning.Record{}, false, planning.ErrConflict
		}
		return successor, false, nil
	}
	if s.plan.Plan.PlanID != planID {
		return planning.Record{}, false, planning.ErrConflict
	}
	s.feedback[key] = planning.FeedbackReplay{RequestDigest: digest, SuccessorPlanID: successor.Plan.PlanID}
	s.feedbackDigest[key] = digest
	s.plan = successor
	return successor, true, nil
}

func newPlanningAPI() (*PlanningAPI, *planningHTTPStore, *fakeAuthenticator, *fakeAuthorizer, *fakeAuditRecorder) {
	store := &planningHTTPStore{}
	principal := Principal{Identity: execution.Identity{Kind: "person", ID: "reviewer-1"}, Role: "reviewer", AuthorizationRef: "auth-1"}
	auth := &fakeAuthenticator{principal: principal}
	authorizer, audit := &fakeAuthorizer{}, &fakeAuditRecorder{}
	service := &planning.Service{Store: store, Analysis: planningAnalysis{}, Now: func() time.Time { return time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC) }}
	api := &PlanningAPI{Service: service, Tenants: planningTenant{id: "tenant-1"}, Authenticator: auth, Authorizer: authorizer, Audit: audit,
		Clock: func() time.Time { return time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC) }}
	return api, store, auth, authorizer, audit
}

func TestPlanningHTTPPersistsCanonicalDraftUnderTrustedTenant(t *testing.T) {
	api, store, _, authorizer, audit := newPlanningAPI()
	mux := http.NewServeMux()
	api.Register(mux)
	body, err := json.Marshal(planningTestPlan())
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/plans", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "plan-idempotency-1")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || store.created != 1 || audit.calls != 1 || authorizer.permission != PermissionCreatePlan || authorizer.resource != "tenant-1" {
		t.Fatalf("submit response=%d store=%d audit=%d permission=%q resource=%q body=%s", response.Code, store.created, audit.calls, authorizer.permission, authorizer.resource, response.Body)
	}
	var record planning.Record
	if err := json.Unmarshal(response.Body.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.TenantID != "tenant-1" || record.Plan.Status != "draft" || record.Checkpoint.State != "pending" || record.Provenance.ProvenanceID != record.Plan.ProvenanceRef {
		t.Fatalf("unexpected canonical plan response: %#v", record)
	}
	if response.Header().Get("Location") != "/plans/plan-1" || audit.last.Resource != "tenant-1" || audit.last.RequestDigest == "" {
		t.Fatalf("location/audit identity missing: location=%q audit=%#v", response.Header().Get("Location"), audit.last)
	}
}

func TestPlanningHTTPRejectsUnknownNullAndMissingContractFieldsBeforeAuthorization(t *testing.T) {
	base, err := json.Marshal(planningTestPlan())
	if err != nil {
		t.Fatal(err)
	}
	valid := string(base)
	tests := []struct{ name, body string }{
		{name: "unknown field", body: strings.TrimSuffix(valid, "}") + `,"extra":true}`},
		{name: "null optional array", body: strings.TrimSuffix(valid, "}") + `,"assumptions":null}`},
		{name: "missing zero-valued required field", body: strings.Replace(valid, `"analysis_revision":0,`, "", 1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			api, store, _, authorizer, audit := newPlanningAPI()
			mux := http.NewServeMux()
			api.Register(mux)
			request := httptest.NewRequest(http.MethodPost, "/plans", strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Idempotency-Key", "plan-idempotency-1")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || store.created != 0 || audit.calls != 0 || authorizer.resource != "" {
				t.Fatalf("invalid plan crossed auth or persistence boundary: status=%d created=%d audit=%d resource=%q body=%s", response.Code, store.created, audit.calls, authorizer.resource, response.Body)
			}
		})
	}
}

func TestPlanningHTTPRequiresTrustedAuthenticationAndAudit(t *testing.T) {
	api, store, auth, authorizer, audit := newPlanningAPI()
	auth.err = ErrUnauthenticated
	mux := http.NewServeMux()
	api.Register(mux)
	body, _ := json.Marshal(planningTestPlan())
	request := httptest.NewRequest(http.MethodPost, "/plans", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "plan-idempotency-1")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || authorizer.resource != "" || audit.calls != 0 || store.created != 0 {
		t.Fatalf("unauthenticated plan submission passed boundary: status=%d authorize=%q audit=%d store=%d", response.Code, authorizer.resource, audit.calls, store.created)
	}

	auth.err = nil
	audit.err = errors.New("audit unavailable")
	request = httptest.NewRequest(http.MethodPost, "/plans", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "plan-idempotency-1")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || store.created != 0 || authorizer.permission != PermissionCreatePlan {
		t.Fatalf("audit failure did not fail closed: status=%d created=%d permission=%q", response.Code, store.created, authorizer.permission)
	}
}

func TestPlanningHTTPReportsAnalysisAuthorityFailureAsUnavailable(t *testing.T) {
	api, store, _, _, _ := newPlanningAPI()
	api.Service.Analysis = failingPlanningAnalysis{err: errors.New("analysis database is unavailable")}
	mux := http.NewServeMux()
	api.Register(mux)
	body, _ := json.Marshal(planningTestPlan())
	request := httptest.NewRequest(http.MethodPost, "/plans", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "plan-idempotency-1")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || store.created != 0 || !strings.Contains(response.Body.String(), "planning_unavailable") {
		t.Fatalf("analysis authority failure response=%d created=%d body=%s", response.Code, store.created, response.Body)
	}
}

func TestPlanningHTTPRequiresRevisionBoundFeedbackFields(t *testing.T) {
	api, _, _, authorizer, audit := newPlanningAPI()
	mux := http.NewServeMux()
	api.Register(mux)
	feedback := map[string]any{
		"contract": "atg.feedback", "version": "1.0", "feedback_id": "feedback-1", "run_id": "run-1",
		"source": "human", "stage": "plan", "category": "requirement_clarification", "created_at": "2026-12-05T00:00:00Z",
		"message": "Clarify the planned behavior.", "severity": "warning",
	}
	body, err := json.Marshal(map[string]any{"expected_revision": 4, "feedback": feedback})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/plans/plan-1/feedback", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || audit.calls != 0 || authorizer.resource != "" {
		t.Fatalf("unbound feedback crossed authorization boundary: status=%d audit=%d resource=%q body=%s", response.Code, audit.calls, authorizer.resource, response.Body)
	}
}

type failingPlanningAnalysis struct{ err error }

func (a failingPlanningAnalysis) ApprovedAnalysis(context.Context, string, string, string) (planning.AnalysisApproval, error) {
	return planning.AnalysisApproval{}, a.err
}

func planningTestPlan() planning.Plan {
	return planning.Plan{Contract: "atg.plan", Version: "1.0", PlanID: "plan-1", RunID: "run-1", AnalysisID: "analysis-1",
		AnalysisArtifact: planning.Artifact{ArtifactID: "analysis-artifact-1", MediaType: "application/vnd.atg.analysis+json", Digest: "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"},
		AnalysisRevision: 0, Subject: planning.Identity{Kind: "git-repository", ID: "repo-1", Version: "commit-1"}, PlanRevision: 1,
		ObjectiveRefs: []string{"objective-1"}, Steps: []planning.Step{{StepID: "step-1", Stage: "execute", Action: "Run focused tests."}},
		Status: "draft", CreatedAt: time.Date(2026, 12, 4, 23, 0, 0, 0, time.UTC), ProvenanceRef: "untrusted-provenance",
		ArtifactRefs: []string{"untrusted-artifact"}, CoverageMatrix: []planning.Coverage{{ObjectiveRef: "objective-1", Disposition: "planned"}},
		Feasibility: []planning.Feasibility{{ObjectiveRef: "objective-1", Strategy: "focused", Status: "available"}}}
}
