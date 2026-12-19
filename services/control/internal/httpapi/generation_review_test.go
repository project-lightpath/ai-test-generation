package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestValidReviewerBindsReviewGateMode(t *testing.T) {
	valid := func() TestGenerationConfig {
		return TestGenerationConfig{InputMode: testgenflow.InputModeModelGeneration, ReviewerID: "unit-reviewer", ReviewerRole: "reviewer", ReviewAuthorizationRef: "authz://unit"}
	}
	for mode, ok := range map[string]bool{"": true, "manual": true, "automatic": true, "sometimes": false, "AUTO": false} {
		config := valid()
		config.ReviewGateMode = mode
		if ValidReviewer(config) != ok {
			t.Fatalf("gate mode %q validity = %t", mode, !ok)
		}
	}
	artifact := valid()
	artifact.InputMode = testgenflow.InputModeArtifactInput
	artifact.ReviewGateMode = "automatic"
	if ValidReviewer(artifact) {
		t.Fatal("automatic gate accepted outside model generation mode")
	}
}

func TestGenerationReconciliationMapsApplyConflicts(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	for _, tt := range []struct {
		err  error
		want int
		code string
	}{
		{testgenflow.ErrInvalidEvent, http.StatusConflict, "generation_reconciliation_conflict"},
		{testgenflow.ErrInvalidRun, http.StatusConflict, "generation_reconciliation_conflict"},
		{testgenflow.ErrEventConflict, http.StatusConflict, "generation_reconciliation_conflict"},
		{testgenflow.ErrInvalidTransition, http.StatusConflict, "generation_reconciliation_not_applicable"},
		{errors.New("backend unavailable"), http.StatusServiceUnavailable, "generation_reconciliation_unavailable"},
	} {
		t.Run(tt.err.Error(), func(t *testing.T) {
			f.api.ReconcileGeneration = func(_ context.Context, runID string, revision int64) (testgenflow.Run, error) {
				if runID != "test-run" || revision != 4 {
					t.Fatalf("reconcile got %q at revision %d", runID, revision)
				}
				return testgenflow.Run{}, fmt.Errorf("apply recovery: %w", tt.err)
			}
			response := testGenerationRequest(NewTestGenerationHandler(f.api), http.MethodPost, "/test-generation-runs/test-run/reconcile", `{"expected_revision":4}`, "", f.api.Config.BearerToken)
			if response.Code != tt.want || !strings.Contains(response.Body.String(), `"`+tt.code+`"`) {
				t.Fatalf("reconcile = %d %s; want %d %s", response.Code, response.Body.String(), tt.want, tt.code)
			}
		})
	}
}

func TestGenerationReviewCreateUsesServerPolicyAndRequiresAuthentication(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	for _, token := range []string{"", "incorrect-token"} {
		response := testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", `{"objective":"Verify the specified behavior"}`, "model-create", token)
		if response.Code != http.StatusUnauthorized || len(f.repository.runs) != 0 || f.approvalCalls != 0 {
			t.Fatalf("unauthenticated model create reached admission: %d %s", response.Code, response.Body.String())
		}
	}
	for _, body := range []string{
		`{}`,
		`{"objective":" "}`,
		`{"objective":"Verify behavior","model":"caller-model"}`,
		`{"objective":"Verify behavior","harness":"caller-harness"}`,
		`{"objective":"Verify behavior","policy_digest":"caller-policy"}`,
		`{"objective":"Verify behavior","context_paths":["unapproved/source"]}`,
		`{"context_input":{"references":["user/path"]}}`,
		`{"objective":"Verify behavior","input_artifact_digest":"sha256:` + strings.Repeat("a", 64) + `"}`,
	} {
		response := testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", body, "invalid-model-create", f.api.Config.BearerToken)
		if response.Code != http.StatusBadRequest || len(f.repository.runs) != 0 || f.approvalCalls != 0 {
			t.Fatalf("invalid model create reached admission: %d %s", response.Code, response.Body.String())
		}
	}
	run := f.createRun(t)
	if run.Request.InputMode != testgenflow.InputModeModelGeneration || run.Request.CompletionMode != testgenflow.CompletionModePatchOnly || run.Request.InputArtifactDigest != "" || run.Request.Generation == nil || run.Request.Generation.Objective != "Verify the specified behavior" || run.Request.Generation.PolicyDigest != f.api.Config.GenerationPolicyDigest || !slices.Equal(run.Request.Generation.ContextPaths, []string{"pom.xml"}) || run.Status != testgenflow.StatusQueued || run.AttemptCount() != 0 || f.approvalCalls != 0 {
		t.Fatalf("model creation lost server-selected policy or fabricated work: %#v", run)
	}
}

func TestGenerationCreateEnforcesRequiredReviewModeBeforeAdmission(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	f.api.Config.ReviewGateMode = "automatic"
	const body = `{"objective":"Verify the specified behavior","required_review_mode":"manual"}`
	response := testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", body, "require-manual", f.api.Config.BearerToken)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "required_review_mode_mismatch") || len(f.repository.runs) != 0 {
		t.Fatalf("review mismatch did not stop admission: %d %s", response.Code, response.Body.String())
	}
	f.api.Config.ReviewGateMode = "manual"
	response = testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", body, "require-manual", f.api.Config.BearerToken)
	if response.Code != http.StatusCreated || len(f.repository.runs) != 1 {
		t.Fatalf("matching review mode did not admit request: %d %s", response.Code, response.Body.String())
	}
}

func TestGenerationCreateUsesProfileDiscoveryWithoutClientSourcePaths(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	f.api.Config.GenerationContextMode = testgenflow.ContextModeProfileDiscovery
	f.api.Config.GenerationContextPaths = nil
	response := testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", `{"objective":"Verify behavior","context_input":{"references":[{"path":"src/example/Service.java"}],"origin":"user"}}`, "context-discovery-objective", f.api.Config.BearerToken)
	var body TestGenerationResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusCreated {
		t.Fatalf("create discovered-context run: %d %s %v", response.Code, response.Body.String(), err)
	}
	generation := body.Run.Request.Generation
	if generation == nil || generation.ContextMode != testgenflow.ContextModeProfileDiscovery || len(generation.ContextPaths) != 0 || string(generation.ContextInput) != `{"references":[{"path":"src/example/Service.java"}],"origin":"user"}` || generation.PolicyDigest != f.api.Config.GenerationPolicyDigest {
		t.Fatalf("generation request did not preserve opaque context alongside discovery: %#v", generation)
	}
}

func TestCanonicalAdmissionRetainsReadinessDecisionAcrossReplay(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	f.api.Config.AdmissionPrincipal = testgenflow.AdmissionPrincipal{RequesterID: "local-operator", TenantID: "demo-team", AuthorizationRef: "local-test-policy"}
	repoReady := false
	probes := 0
	handler := NewHandler(Dependencies{Postgres: true, ArtifactStore: true, Provider: true, ExecutionOptional: true, QualityOptional: true,
		TestGeneration: f.api, ApplicationReady: func(context.Context) error {
			probes++
			if !repoReady {
				return errors.New("worker readiness failed")
			}
			return nil
		}})
	payload := `{"canonical_objective":{"contract":"atg.objective","version":"1.0","objective_id":"objective-display","statement":"Verify display formatting","kind":"behavior","priority":"medium","acceptance":["Display matches expected format"],"evidence_refs":[]},"requested_capabilities":["local-test-generation"]}`
	create := func(key string, want int) testgenflow.Run {
		t.Helper()
		response := testGenerationRequest(handler, http.MethodPost, "/test-generation-runs", payload, key, f.api.Config.BearerToken)
		var body TestGenerationResponse
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != want {
			t.Fatalf("create = %d %s, decode: %v", response.Code, response.Body.String(), err)
		}
		return body.Run
	}
	response := testGenerationRequest(handler, http.MethodGet, "/readiness", "", "", "")
	var platform testgenflow.PlatformReadiness
	if err := json.Unmarshal(response.Body.Bytes(), &platform); err != nil || response.Code != http.StatusOK || platform.Status != "blocked" {
		t.Fatalf("platform readiness = %d %s, decode: %v", response.Code, response.Body.String(), err)
	}
	blocked := create("readiness-blocked", http.StatusCreated)
	var docs struct {
		Readiness testgenflow.PlatformReadiness `json:"readiness"`
		Result    struct {
			ReadinessID string `json:"platform_readiness_id"`
			Status      string `json:"status"`
		} `json:"result"`
		Terminal struct {
			Status string `json:"status"`
		} `json:"terminal"`
	}
	if err := json.Unmarshal(blocked.Admission, &docs); err != nil || blocked.Status != testgenflow.StatusBlocked ||
		blocked.Revision != 1 || docs.Readiness.Status != "blocked" || docs.Readiness.ID != docs.Result.ReadinessID ||
		docs.Result.Status != "blocked" || docs.Terminal.Status != "blocked" || blocked.AttemptCount() != 0 {
		t.Fatalf("readiness did not block admission before dispatch: %s (%v)", blocked.Admission, err)
	}
	repoReady = true
	if replay := create("readiness-blocked", http.StatusOK); replay.RunID != blocked.RunID || !bytes.Equal(replay.Admission, blocked.Admission) {
		t.Fatal("recovery rewrote the retained blocked admission")
	}
	admitted := create("readiness-ready", http.StatusCreated)
	if admitted.Status != testgenflow.StatusQueued {
		t.Fatalf("healthy request status = %s", admitted.Status)
	}
	repoReady = false
	if replay := create("readiness-ready", http.StatusOK); replay.RunID != admitted.RunID || !bytes.Equal(replay.Admission, admitted.Admission) {
		t.Fatal("outage rewrote the retained admitted decision")
	}
	if probes != 3 {
		t.Fatalf("expected one status and two fresh admission probes, got %d", probes)
	}
}

func TestCanonicalAdmissionRejectsMalformedObjectiveBeforeAdmission(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	f.api.Config.AdmissionPrincipal = testgenflow.AdmissionPrincipal{RequesterID: "operator", TenantID: "local", AuthorizationRef: "local-auth"}
	const valid = `{"contract":"atg.objective","version":"1.0","objective_id":"test-objective","statement":"Verify routine behavior","kind":"behavior","priority":"medium","acceptance":["The expected result is returned"],"evidence_refs":[]}`
	for name, objective := range map[string]string{
		"wrong type":       `[]`,
		"unknown field":    strings.TrimSuffix(valid, "}") + `,"surprise":true}`,
		"wrong version":    strings.Replace(valid, `"1.0"`, `"2.0"`, 1),
		"blank criterion":  strings.Replace(valid, `"The expected result is returned"`, `" "`, 1),
		"missing evidence": strings.Replace(valid, `,"evidence_refs":[]`, "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"canonical_objective":` + objective + `,"requested_capabilities":["local-test-generation"]}`
			response := testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", body, "reject-objective", f.api.Config.BearerToken)
			if response.Code != http.StatusBadRequest || len(f.repository.runs) != 0 {
				t.Fatalf("malformed objective reached admission: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestCanonicalAdmissionUsesAuthenticatedPrincipalAndPinnedSource(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	f.api.Config.AdmissionPrincipal = testgenflow.AdmissionPrincipal{RequesterID: "local-operator", TenantID: "demo-team", AuthorizationRef: "local-test-policy"}
	create := func(body, key, token string) *httptest.ResponseRecorder {
		return testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", body, key, token)
	}
	payload := `{"canonical_objective":{"contract":"atg.objective","version":"1.0","objective_id":"objective-display","statement":"Verify the account display format","kind":"behavior","priority":"medium","acceptance":["The display uses the expected format"],"evidence_refs":[]},"context_input":{"scenario_label":"demo-display"},"requested_capabilities":["local-test-generation"]}`
	token := f.api.Config.BearerToken
	if response := create(payload, "unauthorized", "wrong-token"); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated admission status = %d", response.Code)
	}
	for _, invalid := range []string{`{"objective":"bypass canonical admission"}`, strings.TrimSuffix(payload, "}") + `,"requested_by":"spoofed"}`} {
		if response := create(invalid, "malformed", token); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid admission status = %d: %s", response.Code, response.Body.String())
		}
	}
	if len(f.repository.runs) != 0 {
		t.Fatal("invalid or unauthenticated input created a run")
	}
	decode := func(response *httptest.ResponseRecorder, expected int) testgenflow.Run {
		t.Helper()
		var body TestGenerationResponse
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != expected {
			t.Fatalf("admission response = %d %s, decode error = %v", response.Code, response.Body.String(), err)
		}
		return body.Run
	}
	admitted := decode(create(payload, "non-vpe", token), http.StatusCreated)
	var docs struct {
		Request struct {
			RunID         string   `json:"run_id"`
			RequestedBy   string   `json:"requested_by"`
			TenantID      string   `json:"tenant_id"`
			Authorization string   `json:"authorization_ref"`
			ObjectiveIDs  []string `json:"objective_ids"`
			Repository    struct{ ID, Version string }
			Source        struct {
				ContentDigest string `json:"content_digest"`
				Identity      struct{ Kind, Digest string }
			}
		}
		Result struct{ Status string }
	}
	if err := json.Unmarshal(admitted.Admission, &docs); err != nil || admitted.Status != testgenflow.StatusQueued || docs.Result.Status != "admitted" ||
		docs.Request.RunID != admitted.RunID || docs.Request.RequestedBy != "local-operator" || docs.Request.TenantID != "demo-team" || docs.Request.Authorization != "local-test-policy" ||
		!slices.Equal(docs.Request.ObjectiveIDs, []string{"objective-display"}) || docs.Request.Repository.ID != f.api.Config.RepositoryURL || docs.Request.Repository.Version != f.api.Config.PinnedRevision ||
		docs.Request.Source.Identity.Kind != "operator-submission" || docs.Request.Source.ContentDigest != docs.Request.Source.Identity.Digest || !strings.HasPrefix(docs.Request.Source.ContentDigest, "sha256:") {
		t.Fatalf("canonical request lost its source/objective/repository/principal binding: %s (%v)", admitted.Admission, err)
	}
	if replay := decode(create(payload, "non-vpe", token), http.StatusOK); replay.RunID != admitted.RunID || !bytes.Equal(replay.Admission, admitted.Admission) {
		t.Fatal("exact replay did not return the retained admission")
	}
	blockedPayload := strings.Replace(payload, "local-test-generation", "unsupported-capability", 1)
	if response := create(blockedPayload, "non-vpe", token); response.Code != http.StatusConflict {
		t.Fatalf("changed request reused idempotency key: %d", response.Code)
	}
	blocked := decode(create(blockedPayload, "blocked-non-vpe", token), http.StatusCreated)
	var denied map[string]json.RawMessage
	if err := json.Unmarshal(blocked.Admission, &denied); err != nil || blocked.Status != testgenflow.StatusBlocked || !bytes.Contains(denied["terminal"], []byte(`"status":"blocked"`)) || blocked.EvidenceRef != "" || blocked.AttemptCount() != 0 {
		t.Fatalf("required check did not create an evidence-free terminal outcome: %#v (%v)", blocked, err)
	}
	var result, terminal struct {
		AdmissionID   string `json:"admission_id"`
		RequestDigest string `json:"request_digest"`
	}
	if err := json.Unmarshal(denied["result"], &result); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(denied["terminal"], &terminal); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(denied["request"]))
	if result.AdmissionID == "" || terminal != result || result.RequestDigest != digest {
		t.Fatalf("terminal or admission digest does not bind the retained request: admission=%#v terminal=%#v expected=%s", result, terminal, digest)
	}
}

func TestCanonicalAdmissionAcceptsIssueLinkageAndRequestPinnedRevision(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	f.api.Config.AdmissionPrincipal = testgenflow.AdmissionPrincipal{RequesterID: "local-operator", TenantID: "demo-team", AuthorizationRef: "local-test-policy"}
	f.api.Config.RequestPinnedSource = true
	token := f.api.Config.BearerToken
	objective := `"canonical_objective":{"contract":"atg.objective","version":"1.0","objective_id":"objective-request-pinned","statement":"Verify the request-bound source","kind":"coverage","priority":"medium","acceptance":["The generated tests pass on the submitted source"],"evidence_refs":[]}`
	create := func(body, key string) *httptest.ResponseRecorder {
		return testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", body, key, token)
	}
	if response := create(`{`+objective+`,"requested_capabilities":["local-test-generation"]}`, "request-pinned-missing-revision"); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "revision_required") {
		t.Fatalf("missing request revision status = %d %s", response.Code, response.Body.String())
	}
	if response := create(`{`+objective+`,"revision":"not-a-commit","requested_capabilities":["local-test-generation"]}`, "request-pinned-invalid-revision"); response.Code != http.StatusBadRequest || len(f.repository.runs) != 0 {
		t.Fatalf("invalid request revision status = %d %s", response.Code, response.Body.String())
	}
	revision := strings.Repeat("e", 40)
	response := create(`{`+objective+`,"issue_iid":"42","revision":"`+revision+`","requested_capabilities":["local-test-generation"]}`, "request-pinned")
	var body TestGenerationResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusCreated {
		t.Fatalf("request-pinned admission status = %d %s (%v)", response.Code, response.Body.String(), err)
	}
	run := body.Run
	if run.Request.Revision != revision || run.Request.RepositoryURL != f.api.Config.RepositoryURL || run.Request.IssueIID != "42" || run.Request.ProfileID != f.api.Config.ProfileID {
		t.Fatalf("request-pinned run lost its request identity: %#v", run.Request)
	}
	var docs struct {
		Request struct {
			Repository struct{ ID, Version string }
		}
		Result struct{ Status string }
	}
	if err := json.Unmarshal(run.Admission, &docs); err != nil || docs.Result.Status != "admitted" || docs.Request.Repository.ID != f.api.Config.RepositoryURL || docs.Request.Repository.Version != revision {
		t.Fatalf("admission did not bind the request-carried revision: %s (%v)", run.Admission, err)
	}
	if replay := create(`{`+objective+`,"issue_iid":"42","revision":"`+strings.Repeat("f", 40)+`","requested_capabilities":["local-test-generation"]}`, "request-pinned"); replay.Code != http.StatusConflict {
		t.Fatalf("changed revision reused idempotency key: %d %s", replay.Code, replay.Body.String())
	}

	f.api.Config.RequestPinnedSource = false
	if response := create(`{`+objective+`,"revision":"`+revision+`","requested_capabilities":["local-test-generation"]}`, "pinned-rejects-revision"); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "unsupported_revision_option") {
		t.Fatalf("profile-pinned deployment accepted a caller revision: %d %s", response.Code, response.Body.String())
	}
	if response := create(`{`+objective+`,"issue_iid":"43","requested_capabilities":["local-test-generation"]}`, "pinned-accepts-issue"); response.Code != http.StatusCreated {
		t.Fatalf("profile-pinned canonical admission rejected the issue linkage: %d %s", response.Code, response.Body.String())
	}
}

func TestGenerationReviewIdentityIsServerOwnedAndPlanApprovalResumesRun(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	run := f.planCheckpoint(t)
	body := generationReviewBody(run, "approve", nil)
	for _, token := range []string{"", "wrong-review-token"} {
		beforeEvents := len(f.repository.events[run.RunID])
		response := testGenerationRequest(f.handler, http.MethodPost, generationReviewPath(run), generationReviewJSON(t, body), "", token)
		if response.Code != http.StatusUnauthorized || len(f.repository.events[run.RunID]) != beforeEvents || f.approvalCalls != 0 {
			t.Fatalf("unauthenticated review changed state: %d %s", response.Code, response.Body.String())
		}
	}
	for _, field := range []string{"reviewer_id", "reviewer_role", "authorization_ref", "attempt", "decided_at", "approved_test_artifact_digest"} {
		t.Run(field, func(t *testing.T) {
			input := generationReviewBody(run, "approve", nil)
			input[field] = "caller-controlled"
			f.assertRejected(t, run, input, http.StatusBadRequest)
		})
	}
	approved := f.review(t, run, body)
	if approved.Status != testgenflow.StatusRunning || approved.Stage != testgenflow.StageGenerate || approved.Checkpoint != nil || approved.Revision != run.Revision+1 || len(approved.Reviews) != 2 || f.approvalCalls != 0 {
		t.Fatalf("plan approval did not resume generation without code retention: %#v", approved)
	}
	review := approved.Reviews[len(approved.Reviews)-1]
	if review.DecisionID != body["decision_id"] || review.CheckpointID != run.Checkpoint.ID || review.ArtifactRef != run.Checkpoint.ArtifactRef || review.Attempt != 1 || review.Stage != "plan" || review.Action != "approve" || review.ReviewerID != "unit-reviewer" || review.ReviewerRole != "reviewer" || review.AuthorizationRef != "authz:test" || review.Rationale != body["rationale"] || len(review.ExpectedTestIDs) != 0 || review.ApprovedTestArtifactDigest != "" || !review.DecidedAt.Equal(f.now.Truncate(time.Microsecond)) {
		t.Fatalf("plan approval lost scope, attribution, or canonical decision time: %#v", review)
	}
}

func TestGenerationReviewInvalidScopeNeverCallsArtifactRetention(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, test := range []struct {
			name   string
			mutate func(*generationReviewTestAPI, testgenflow.Run, map[string]any)
		}{
			{"wrong artifact", func(_ *generationReviewTestAPI, _ testgenflow.Run, body map[string]any) {
				body["artifact_ref"] = artifact.Digest([]byte("unreviewed artifact"))
			}},
			{"wrong checkpoint", func(_ *generationReviewTestAPI, _ testgenflow.Run, body map[string]any) {
				body["checkpoint_id"] = artifact.Digest([]byte("different checkpoint"))
			}},
			{"wrong stage", func(_ *generationReviewTestAPI, _ testgenflow.Run, body map[string]any) {
				if stage == "plan" {
					body["stage"], body["expected_test_ids"] = "code", []string{"example.GeneratedTest#alpha"}
				} else {
					body["stage"] = "plan"
					delete(body, "expected_test_ids")
				}
			}},
			{"stale revision", func(_ *generationReviewTestAPI, run testgenflow.Run, body map[string]any) {
				body["expected_revision"] = run.Revision - 1
			}},
			{"future revision", func(_ *generationReviewTestAPI, run testgenflow.Run, body map[string]any) {
				body["expected_revision"] = run.Revision + 1
			}},
			{"at expiry", func(f *generationReviewTestAPI, run testgenflow.Run, _ map[string]any) {
				f.now = run.Checkpoint.ExpiresAt
			}},
			{"after expiry", func(f *generationReviewTestAPI, run testgenflow.Run, _ map[string]any) {
				f.now = run.Checkpoint.ExpiresAt.Add(time.Second)
			}},
		} {
			t.Run(stage+"/"+test.name, func(t *testing.T) {
				f := newGenerationReviewTestAPI(t)
				run := f.planCheckpoint(t)
				var ids []string
				if stage == "code" {
					run = f.review(t, run, generationReviewBody(run, "approve", nil))
					run = f.checkpoint(t, run, "code")
					ids = []string{"example.GeneratedTest#alpha"}
				}
				body := generationReviewBody(run, "approve", ids)
				test.mutate(f, run, body)
				f.assertRejected(t, run, body, http.StatusConflict)
			})
		}
	}
}

func TestGenerationCodeReviewValidatesIndependentInventoryAndRationaleBeforeRetention(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing IDs", func(body map[string]any) { delete(body, "expected_test_ids") }},
		{"empty IDs", func(body map[string]any) { body["expected_test_ids"] = []string{} }},
		{"duplicate IDs", func(body map[string]any) {
			body["expected_test_ids"] = []string{"example.GeneratedTest#alpha", "example.GeneratedTest#alpha"}
		}},
		{"control ID", func(body map[string]any) { body["expected_test_ids"] = []string{"generated\ncase"} }},
		{"blank ID", func(body map[string]any) { body["expected_test_ids"] = []string{" "} }},
		{"missing rationale", func(body map[string]any) { delete(body, "rationale") }},
		{"blank rationale", func(body map[string]any) { body["rationale"] = " " }},
		{"control rationale", func(body map[string]any) { body["rationale"] = "Reviewed\nforged authorization" }},
		{"oversized rationale", func(body map[string]any) { body["rationale"] = strings.Repeat("r", 2049) }},
		{"invalid decision ID", func(body map[string]any) { body["decision_id"] = "invalid decision identity" }},
		{"caller approved digest", func(body map[string]any) {
			body["approved_test_artifact_digest"] = artifact.Digest([]byte("caller-claimed artifact"))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newGenerationReviewTestAPI(t)
			run := f.planCheckpoint(t)
			run = f.review(t, run, generationReviewBody(run, "approve", nil))
			run = f.checkpoint(t, run, "code")
			body := generationReviewBody(run, "approve", []string{"example.GeneratedTest#alpha"})
			test.mutate(body)
			f.assertRejected(t, run, body, http.StatusBadRequest)
		})
	}
}

func TestGenerationCodeApprovalRetainsCanonicalArtifactWithHumanInventory(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	run := f.planCheckpoint(t)
	run = f.review(t, run, generationReviewBody(run, "approve", nil))
	run = f.checkpoint(t, run, "code")
	ids := []string{"test:generated/beta", "test:generated/alpha"}
	body := generationReviewBody(run, "approve", ids)
	approved := f.review(t, run, body)
	wantIDs := []string{"test:generated/alpha", "test:generated/beta"}
	if approved.Status != testgenflow.StatusRunning || approved.Checkpoint != nil || approved.Stage != testgenflow.StageGenerate || len(approved.Reviews) != 3 || f.approvalCalls != 1 || !reflect.DeepEqual(f.receivedIDs, [][]string{wantIDs}) || !slices.Equal(f.receivedRefs, []string{run.Checkpoint.ArtifactRef}) {
		t.Fatalf("code approval did not bind independent inventory/current artifact: run=%#v calls=%d ids=%v refs=%v", approved, f.approvalCalls, f.receivedIDs, f.receivedRefs)
	}
	wantBytes := generationReviewArtifact(t, wantIDs)
	wantDigest := artifact.Digest(wantBytes)
	review := approved.Reviews[len(approved.Reviews)-1]
	if review.ApprovedTestArtifactDigest != wantDigest || !slices.Equal(review.ExpectedTestIDs, wantIDs) || review.ArtifactRef != run.Checkpoint.ArtifactRef || review.CheckpointID != run.Checkpoint.ID || review.ReviewerID != f.api.Config.ReviewerID || review.AuthorizationRef != f.api.Config.ReviewAuthorizationRef {
		t.Fatalf("persisted code approval lost content or human scope: %#v", review)
	}
	retained, err := f.store.Get(t.Context(), wantDigest, 1<<20)
	if err != nil || !bytes.Equal(retained, wantBytes) {
		t.Fatalf("code approval digest is not a retained canonical artifact: %q %v", retained, err)
	}
	response := testGenerationRequest(f.handler, http.MethodGet, "/artifacts/"+wantDigest, "", "", f.api.Config.BearerToken)
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), wantBytes) {
		t.Fatalf("approved artifact not retrievable: %d %q", response.Code, response.Body.Bytes())
	}
	if approved.TestsAdded != 0 || approved.PatchDigest != "" || approved.PRURL != "" || approved.ResultArtifactRef != "" || approved.Attempts[0].Status != testgenflow.AttemptRunning {
		t.Fatalf("review response fabricated generated/executed/published tests: %#v", approved)
	}
}

func TestGenerationCodeRetentionFailureLeavesCheckpointUndecided(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	run := f.planCheckpoint(t)
	run = f.review(t, run, generationReviewBody(run, "approve", nil))
	run = f.checkpoint(t, run, "code")
	f.approvalErr = errors.New("injected CAS retention failure")
	body := generationReviewBody(run, "approve", []string{"example.GeneratedTest#alpha"})
	beforeEvents := len(f.repository.events[run.RunID])
	response := testGenerationRequest(f.handler, http.MethodPost, generationReviewPath(run), generationReviewJSON(t, body), "", f.api.Config.BearerToken)
	stored, err := f.repository.GetRun(t.Context(), run.RunID)
	if response.Code != http.StatusBadRequest || err != nil || f.approvalCalls != 1 || !reflect.DeepEqual(stored, run) || len(f.repository.events[run.RunID]) != beforeEvents {
		t.Fatalf("failed CAS retention approved code: status=%d body=%s stored=%#v calls=%d err=%v", response.Code, response.Body.String(), stored, f.approvalCalls, err)
	}
}

func TestGenerationPlanApprovalAndRejectionCannotSupplyTestInventory(t *testing.T) {
	for _, test := range []struct{ stage, action string }{{"plan", "approve"}, {"plan", "reject"}, {"code", "reject"}} {
		t.Run(test.stage+"/"+test.action, func(t *testing.T) {
			f := newGenerationReviewTestAPI(t)
			run := f.planCheckpoint(t)
			if test.stage == "code" {
				run = f.review(t, run, generationReviewBody(run, "approve", nil))
				run = f.checkpoint(t, run, "code")
			}
			f.assertRejected(t, run, generationReviewBody(run, test.action, []string{"example.GeneratedTest#alpha"}), http.StatusBadRequest)
		})
	}
}

func TestGenerationReviewRejectionIsAttributableTerminalAndReplayable(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		t.Run(stage, func(t *testing.T) {
			f := newGenerationReviewTestAPI(t)
			run := f.planCheckpoint(t)
			if stage == "code" {
				run = f.review(t, run, generationReviewBody(run, "approve", nil))
				run = f.checkpoint(t, run, "code")
			}
			body := generationReviewBody(run, "reject", nil)
			rejected := f.review(t, run, body)
			last := rejected.Reviews[len(rejected.Reviews)-1]
			if rejected.Status != testgenflow.StatusRejected || rejected.Stage != testgenflow.StageGenerate || rejected.Checkpoint != nil || rejected.TestsAdded != 0 || rejected.PRURL != "" || rejected.ResultArtifactRef != "" || last.Action != "reject" || last.ReviewerID != "unit-reviewer" || last.AuthorizationRef != "authz:test" || last.ApprovedTestArtifactDigest != "" || len(last.ExpectedTestIDs) != 0 || f.approvalCalls != 0 || rejected.Attempts[0].Status != testgenflow.AttemptRejected {
				t.Fatalf("rejection invented approval, worker failure, or execution: %#v calls=%d", rejected, f.approvalCalls)
			}
			beforeEvents := len(f.repository.events[run.RunID])
			f.now = f.now.Add(72 * time.Hour)
			body["expected_revision"] = rejected.Revision
			replayed := f.review(t, rejected, body)
			if !reflect.DeepEqual(replayed, rejected) || len(f.repository.events[run.RunID]) != beforeEvents || f.approvalCalls != 0 {
				t.Fatalf("terminal rejection replay changed state: %#v", replayed)
			}
			changed := generationReviewBody(run, "reject", nil)
			changed["rationale"] = "Changed rejection rationale"
			f.assertRejected(t, rejected, changed, http.StatusConflict)
		})
	}
}

func TestGenerationReviewReplayPreservesFractionalTimeAcrossLaterPhasesAndCancellation(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	run := f.planCheckpoint(t)
	planBody := generationReviewBody(run, "approve", nil)
	run = f.review(t, run, planBody)
	planDecision := run.Reviews[len(run.Reviews)-1]
	if planDecision.DecidedAt.Nanosecond() != 123456000 {
		t.Fatalf("decision time lost expected microsecond projection: %s", planDecision.DecidedAt)
	}
	f.now = f.now.Add(48 * time.Hour)
	beforeEvents := len(f.repository.events[run.RunID])
	if replay := f.review(t, run, planBody); !reflect.DeepEqual(replay, run) || len(f.repository.events[run.RunID]) != beforeEvents {
		t.Fatalf("plan replay changed timestamp/revision: %#v", replay)
	}
	run = f.checkpoint(t, run, "code")
	beforeEvents = len(f.repository.events[run.RunID])
	planBody["expected_revision"] = run.Revision
	if replay := f.review(t, run, planBody); !reflect.DeepEqual(replay, run) || len(f.repository.events[run.RunID]) != beforeEvents || f.approvalCalls != 0 {
		t.Fatalf("plan replay at code checkpoint advanced state: %#v", replay)
	}
	codeBody := generationReviewBody(run, "approve", []string{"example.GeneratedTest#alpha"})
	run = f.review(t, run, codeBody)
	approvedDigest := run.Reviews[len(run.Reviews)-1].ApprovedTestArtifactDigest
	// These are synthetic ledger observations, not model or Maven execution.
	run = f.apply(t, run, testgenflow.Event{Type: testgenflow.EventGenerationCompleted, ChangedTestPaths: []string{"src/test/java/example/GeneratedTest.java"}, PatchDigest: artifact.Digest([]byte("synthetic patch observation")), TestArtifactDigest: approvedDigest})
	if run.Stage != testgenflow.StageFocusedTest {
		t.Fatalf("synthetic ledger did not reach later stage: %#v", run)
	}
	f.now = f.now.Add(48 * time.Hour)
	beforeEvents = len(f.repository.events[run.RunID])
	codeBody["expected_revision"] = run.Revision
	if replay := f.review(t, run, codeBody); !reflect.DeepEqual(replay, run) || len(f.repository.events[run.RunID]) != beforeEvents || f.approvalCalls != 1 {
		t.Fatalf("code replay at later stage repeated artifact retention: %#v calls=%d", replay, f.approvalCalls)
	}
	run = f.apply(t, run, testgenflow.Event{Type: testgenflow.EventCancelRequested})
	run = f.apply(t, run, testgenflow.Event{Type: testgenflow.EventCancelled, TerminationConfirmed: true})
	f.now = f.now.Add(48 * time.Hour)
	beforeEvents = len(f.repository.events[run.RunID])
	codeBody["expected_revision"] = run.Revision
	if replay := f.review(t, run, codeBody); !reflect.DeepEqual(replay, run) || replay.Status != testgenflow.StatusCancelled || len(f.repository.events[run.RunID]) != beforeEvents || f.approvalCalls != 1 {
		t.Fatalf("code replay after cancellation changed terminal state: %#v calls=%d", replay, f.approvalCalls)
	}
}

func TestGenerationReviewDecisionIdentityBindsPayloadAndServerActor(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*generationReviewTestAPI, map[string]any)
	}{
		{"rationale", func(_ *generationReviewTestAPI, body map[string]any) {
			body["rationale"] = "A different human rationale"
		}},
		{"action", func(_ *generationReviewTestAPI, body map[string]any) { body["action"] = "reject" }},
		{"artifact", func(_ *generationReviewTestAPI, body map[string]any) {
			body["artifact_ref"] = artifact.Digest([]byte("different artifact"))
		}},
		{"checkpoint", func(_ *generationReviewTestAPI, body map[string]any) {
			body["checkpoint_id"] = artifact.Digest([]byte("different checkpoint"))
		}},
		{"reviewer", func(f *generationReviewTestAPI, _ map[string]any) { f.api.Config.ReviewerID = "other-server-reviewer" }},
		{"authorization", func(f *generationReviewTestAPI, _ map[string]any) {
			f.api.Config.ReviewAuthorizationRef = "authz:different"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newGenerationReviewTestAPI(t)
			run := f.planCheckpoint(t)
			body := generationReviewBody(run, "approve", nil)
			run = f.review(t, run, body)
			f.now = f.now.Add(48 * time.Hour)
			test.mutate(f, body)
			f.assertRejected(t, run, body, http.StatusConflict)
		})
	}
	f := newGenerationReviewTestAPI(t)
	run := f.planCheckpoint(t)
	planBody := generationReviewBody(run, "approve", nil)
	run = f.review(t, run, planBody)
	run = f.checkpoint(t, run, "code")
	codeBody := generationReviewBody(run, "approve", []string{"example.GeneratedTest#alpha"})
	codeBody["decision_id"] = planBody["decision_id"]
	f.assertRejected(t, run, codeBody, http.StatusConflict)
	codeBody = generationReviewBody(run, "approve", []string{"example.GeneratedTest#alpha"})
	run = f.review(t, run, codeBody)
	codeBody["expected_test_ids"] = []string{"example.GeneratedTest#beta"}
	beforeCalls := f.approvalCalls
	f.assertRejected(t, run, codeBody, http.StatusConflict)
	if beforeCalls != 1 || f.approvalCalls != 1 {
		t.Fatalf("altered inventory repeated code retention: calls=%d->%d", beforeCalls, f.approvalCalls)
	}
}

func TestGenerationWaitingReviewCancellationReplaysWithoutGrantingApproval(t *testing.T) {
	f := newGenerationReviewTestAPI(t)
	run := f.planCheckpoint(t)
	path := "/test-generation-runs/" + run.RunID + "/cancel"
	body := fmt.Sprintf(`{"expected_revision":%d}`, run.Revision)
	beforeEvents := len(f.repository.events[run.RunID])
	response := testGenerationRequest(f.handler, http.MethodPost, path, body, "cancel-waiting-model", f.api.Config.BearerToken)
	var pending TestGenerationResponse
	if err := json.Unmarshal(response.Body.Bytes(), &pending); err != nil || response.Code != http.StatusAccepted || pending.Run.Status != testgenflow.StatusCancelRequested || pending.Run.Checkpoint != nil || pending.Run.CancelRequestedAt == nil || !pending.Run.CancelRequestedAt.Equal(f.now.Truncate(time.Microsecond)) || len(pending.Run.Reviews) != 1 || f.approvalCalls != 0 || len(f.repository.events[run.RunID]) != beforeEvents+1 {
		t.Fatalf("waiting model cancellation fabricated review/termination: %d %s %v", response.Code, response.Body.String(), err)
	}
	f.now = f.now.Add(48 * time.Hour)
	response = testGenerationRequest(f.handler, http.MethodPost, path, body, "cancel-waiting-model", f.api.Config.BearerToken)
	var replayed TestGenerationResponse
	if err := json.Unmarshal(response.Body.Bytes(), &replayed); err != nil || response.Code != http.StatusAccepted || !reflect.DeepEqual(replayed.Run, pending.Run) || len(f.repository.events[run.RunID]) != beforeEvents+1 {
		t.Fatalf("model cancel replay changed timestamp/state: %d %s %v", response.Code, response.Body.String(), err)
	}
	terminal := f.apply(t, pending.Run, testgenflow.Event{Type: testgenflow.EventCancelled, TerminationConfirmed: true})
	f.now = f.now.Add(48 * time.Hour)
	response = testGenerationRequest(f.handler, http.MethodPost, path, body, "cancel-waiting-model", f.api.Config.BearerToken)
	if err := json.Unmarshal(response.Body.Bytes(), &replayed); err != nil || response.Code != http.StatusAccepted || !reflect.DeepEqual(replayed.Run, terminal) || len(f.repository.events[run.RunID]) != beforeEvents+2 || f.approvalCalls != 0 {
		t.Fatalf("terminal model cancel replay granted approval: %d %s %v", response.Code, response.Body.String(), err)
	}
}

func TestGenerationReviewAndCancellationRejectInactiveProfilePolicyAndModes(t *testing.T) {
	for _, scope := range []string{"profile", "policy", "artifact run", "legacy run", "artifact server"} {
		t.Run(scope, func(t *testing.T) {
			f := newGenerationReviewTestAPI(t)
			run := f.planCheckpoint(t)
			body := generationReviewBody(run, "reject", nil)
			reviewStatus := http.StatusConflict
			switch scope {
			case "profile":
				f.api.Config.ProfileDigest = artifact.Digest([]byte("new execution profile"))
			case "policy":
				f.api.Config.GenerationPolicyDigest = artifact.Digest([]byte("new generation policy"))
			case "artifact server":
				f.api.Config.InputMode = testgenflow.InputModeArtifactInput
				f.handler = NewTestGenerationHandler(f.api)
				reviewStatus = http.StatusNotFound
			case "artifact run", "legacy run":
				request := run.Request
				request.Generation, request.InputMode = nil, ""
				if scope == "artifact run" {
					request.InputMode = testgenflow.InputModeArtifactInput
					request.InputArtifactDigest = artifact.Digest([]byte(localTestArtifactJSON))
				}
				other, err := testgenflow.NewRun("other-mode-run", "other-mode-key", request, 3, f.now)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.repository.CreateRun(t.Context(), other); err != nil {
					t.Fatal(err)
				}
				run = other
				body["expected_revision"] = run.Revision
			}
			f.assertRejected(t, run, body, reviewStatus)
			beforeEvents := len(f.repository.events[run.RunID])
			response := testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs/"+run.RunID+"/cancel", fmt.Sprintf(`{"expected_revision":%d}`, run.Revision), "inactive-cancel", f.api.Config.BearerToken)
			stored, err := f.repository.GetRun(t.Context(), run.RunID)
			if response.Code != http.StatusConflict || err != nil || !reflect.DeepEqual(stored, run) || len(f.repository.events[run.RunID]) != beforeEvents || f.approvalCalls != 0 {
				t.Fatalf("inactive %s cancellation changed state: %d %s stored=%#v err=%v", scope, response.Code, response.Body.String(), stored, err)
			}
		})
	}
}

type generationReviewTestAPI struct {
	api           *TestGenerationAPI
	repository    *memoryTestGenerationRepository
	store         *artifact.FileStore
	handler       http.Handler
	now           time.Time
	approvalCalls int
	receivedRefs  []string
	receivedIDs   [][]string
	approvalErr   error
}

func newGenerationReviewTestAPI(t *testing.T) *generationReviewTestAPI {
	t.Helper()
	api, repository, store := newLocalDevelopmentTestAPI(t)
	f := &generationReviewTestAPI{api: api, repository: repository, store: store, now: api.Config.Now().Add(123456789 * time.Nanosecond)}
	api.Config.InputMode = testgenflow.InputModeModelGeneration
	api.Config.GenerationPolicyDigest = artifact.Digest([]byte("server generation policy"))
	api.Config.GenerationContextPaths = []string{"pom.xml"}
	api.Config.ReviewerID, api.Config.ReviewerRole, api.Config.ReviewAuthorizationRef = "unit-reviewer", "reviewer", "authz:test"
	api.Config.Now = func() time.Time { return f.now }
	api.ApproveGeneratedCode = func(ctx context.Context, ref string, ids []string) (string, error) {
		f.approvalCalls++
		f.receivedRefs = append(f.receivedRefs, ref)
		f.receivedIDs = append(f.receivedIDs, slices.Clone(ids))
		if f.approvalErr != nil {
			return "", f.approvalErr
		}
		retained, err := store.Put(ctx, generationReviewArtifact(t, ids))
		if err != nil {
			return "", err
		}
		return retained.Digest, nil
	}
	f.handler = NewTestGenerationHandler(api)
	if !api.Ready() {
		t.Fatal("model review fixture is unconfigured")
	}
	return f
}

func (f *generationReviewTestAPI) createRun(t *testing.T) testgenflow.Run {
	t.Helper()
	response := testGenerationRequest(f.handler, http.MethodPost, "/test-generation-runs", `{"objective":"Verify the specified behavior"}`, "model-objective", f.api.Config.BearerToken)
	var body TestGenerationResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusCreated {
		t.Fatalf("create model run: %d %s %v", response.Code, response.Body.String(), err)
	}
	return body.Run
}

func (f *generationReviewTestAPI) planCheckpoint(t *testing.T) testgenflow.Run {
	t.Helper()
	run := f.createRun(t)
	for _, event := range []testgenflow.Event{
		{Type: testgenflow.EventSourceResolved, ResolvedCommit: run.Request.Revision},
		{Type: testgenflow.EventBaselineCompleted, Succeeded: true},
		{Type: testgenflow.EventGenerationStarted},
	} {
		run = f.apply(t, run, event)
	}
	analysis := f.checkpoint(t, run, "analysis")
	run = f.review(t, analysis, generationReviewBody(analysis, "approve", nil))
	return f.checkpoint(t, run, "plan")
}

func (f *generationReviewTestAPI) checkpoint(t *testing.T, run testgenflow.Run, stage string) testgenflow.Run {
	t.Helper()
	raw := []byte(fmt.Sprintf(`{"phase":%q,"model_suggested_ids":["model.SuggestedTest#unapproved"]}`, stage))
	ref, err := f.store.Put(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := testgenflow.GenerationCheckpoint{Stage: stage, ArtifactRef: ref.Digest, Attempt: run.AttemptCount(), IssuedRevision: run.Revision + 1, ExpiresAt: f.now.Truncate(time.Microsecond).Add(time.Hour)}
	checkpoint.ID = testgenflow.GenerationCheckpointID(run.RunID, run.RequestDigest, run.AttemptCount(), stage, ref.Digest, checkpoint.IssuedRevision)
	return f.apply(t, run, testgenflow.Event{Type: testgenflow.EventGenerationCheckpointRequested, Checkpoint: &checkpoint})
}

func (f *generationReviewTestAPI) apply(t *testing.T, run testgenflow.Run, event testgenflow.Event) testgenflow.Run {
	t.Helper()
	f.now = f.now.Add(time.Second)
	event.ID, event.ExpectedRevision, event.OccurredAt = fmt.Sprintf("fixture-event-%d", run.Revision), run.Revision, f.now.Truncate(time.Microsecond)
	updated, err := f.repository.ApplyEvent(t.Context(), run.RunID, event)
	if err != nil {
		t.Fatalf("apply synthetic %s: %v", event.Type, err)
	}
	return updated
}

func (f *generationReviewTestAPI) review(t *testing.T, run testgenflow.Run, input map[string]any) testgenflow.Run {
	t.Helper()
	response := testGenerationRequest(f.handler, http.MethodPost, generationReviewPath(run), generationReviewJSON(t, input), "", f.api.Config.BearerToken)
	var body TestGenerationResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusAccepted {
		t.Fatalf("review: %d %s %v", response.Code, response.Body.String(), err)
	}
	return body.Run
}

func (f *generationReviewTestAPI) assertRejected(t *testing.T, run testgenflow.Run, input map[string]any, status int) {
	t.Helper()
	beforeEvents, beforeCalls := len(f.repository.events[run.RunID]), f.approvalCalls
	response := testGenerationRequest(f.handler, http.MethodPost, generationReviewPath(run), generationReviewJSON(t, input), "", f.api.Config.BearerToken)
	if response.Code != status {
		t.Errorf("review status=%d, want %d: %s", response.Code, status, response.Body.String())
	}
	stored, err := f.repository.GetRun(t.Context(), run.RunID)
	if err != nil || !reflect.DeepEqual(stored, run) || len(f.repository.events[run.RunID]) != beforeEvents || f.approvalCalls != beforeCalls {
		t.Errorf("rejected review changed ledger or called retention: state_equal=%t calls=%d->%d events=%d->%d err=%v", reflect.DeepEqual(stored, run), beforeCalls, f.approvalCalls, beforeEvents, len(f.repository.events[run.RunID]), err)
	}
}

func generationReviewBody(run testgenflow.Run, action string, ids []string) map[string]any {
	c := run.Checkpoint
	body := map[string]any{"expected_revision": run.Revision, "decision_id": "decision-" + c.Stage, "checkpoint_id": c.ID, "stage": c.Stage, "artifact_ref": c.ArtifactRef, "action": action, "rationale": "Human reviewed this exact immutable artifact"}
	if ids != nil {
		body["expected_test_ids"] = ids
	}
	return body
}

func generationReviewPath(run testgenflow.Run) string {
	return "/test-generation-runs/" + run.RunID + "/reviews"
}

func generationReviewJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func generationReviewArtifact(t *testing.T, ids []string) []byte {
	t.Helper()
	return []byte(generationReviewJSON(t, map[string]any{
		"schema_version":    "1",
		"files":             []map[string]string{{"path": "src/test/java/example/GeneratedTest.java", "content": "package example; class GeneratedTest { void alpha() {} void beta() {} }\n"}},
		"expected_test_ids": ids,
	}))
}
