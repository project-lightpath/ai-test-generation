package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

const testGenerationRevision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestQualityPairProjectionAuditsAuthenticatedOperationBeforeWritingAndOnReplay(t *testing.T) {
	api, repository := newTestGenerationAPI()
	_, _, authenticator, authorizer, _, audit, _ := newExecutionHandler()
	api.Authenticator, api.Authorizer, api.Audit = authenticator, authorizer, audit
	run := testgenflow.Run{RunID: "completed-run", Revision: 12, Status: testgenflow.StatusCompleted}
	repository.runs[run.RunID] = run
	calls := 0
	api.ProjectQualityPair = func(_ context.Context, actual testgenflow.Run) (execution.PairRecord, error) {
		calls++
		if audit.calls != calls || audit.last.Principal != authenticator.principal || actual.RunID != run.RunID || actual.Revision != run.Revision {
			t.Fatalf("projection before attributable audit: calls=%d audit=%#v run=%#v", calls, audit, actual)
		}
		return execution.PairRecord{PairID: "pair-1"}, nil
	}
	handler := NewTestGenerationHandler(api)
	var first AuditEvent
	for i := 0; i < 2; i++ {
		response := testGenerationRequest(handler, http.MethodPost, "/test-generation-runs/"+run.RunID+"/quality-pair", "", "", api.Config.BearerToken)
		if response.Code != http.StatusOK || response.Body.String() != "{\"pair_id\":\"pair-1\",\"run_revision\":12}\n" {
			t.Fatalf("projection response %d: %s", response.Code, response.Body)
		}
		if authorizer.principal != authenticator.principal || authorizer.permission != PermissionEvaluateQuality || authorizer.resource != run.RunID ||
			audit.last.Permission != PermissionEvaluateQuality || audit.last.Resource != run.RunID || !audit.last.AuthorizedAt.Equal(api.now()) ||
			!apiIDPattern.MatchString(audit.last.IdempotencyKey) || !strings.HasPrefix(audit.last.RequestDigest, "sha256:") {
			t.Fatalf("authorization/audit = %#v / %#v", authorizer, audit.last)
		}
		if i == 0 {
			first = audit.last
		} else if audit.last.IdempotencyKey != first.IdempotencyKey || audit.last.RequestDigest != first.RequestDigest || audit.calls != 2 {
			t.Fatal("replay changed the per-run authorization identity or dropped the retried audit record")
		}
	}
	// The audit identity is bound to the requested run; revision binding of the
	// projected operation itself is enforced by the durable pair projection.
	run.Revision++
	repository.runs[run.RunID] = run
	response := testGenerationRequest(handler, http.MethodPost, "/test-generation-runs/"+run.RunID+"/quality-pair", "", "", api.Config.BearerToken)
	if response.Code != http.StatusOK || response.Body.String() != "{\"pair_id\":\"pair-1\",\"run_revision\":13}\n" || audit.calls != 3 || audit.last.IdempotencyKey != first.IdempotencyKey {
		t.Fatalf("changed revision did not project with per-run audit identity: status=%d audit=%#v", response.Code, audit.last)
	}
}

func TestQualityPairProjectionAuditsBeforeRunLookup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		run    bool
		audit  bool
		status int
	}{
		{"missing run during audit outage", false, false, http.StatusServiceUnavailable},
		{"missing run records authorization first", false, true, http.StatusNotFound},
		{"existing run during audit outage", true, false, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, repository := newTestGenerationAPI()
			_, _, authenticator, authorizer, _, audit, _ := newExecutionHandler()
			api.Authenticator, api.Authorizer, api.Audit = authenticator, authorizer, audit
			if tc.run {
				repository.runs["run-1"] = testgenflow.Run{RunID: "run-1", Revision: 12, Status: testgenflow.StatusCompleted}
			}
			calls := 0
			api.ProjectQualityPair = func(context.Context, testgenflow.Run) (execution.PairRecord, error) {
				calls++
				return execution.PairRecord{}, nil
			}
			if !tc.audit {
				audit.err = errors.New("unavailable")
			}
			response := testGenerationRequest(NewTestGenerationHandler(api), http.MethodPost, "/test-generation-runs/run-1/quality-pair", "", "", api.Config.BearerToken)
			if response.Code != tc.status || calls != 0 {
				t.Fatalf("status=%d writes=%d: %s", response.Code, calls, response.Body)
			}
			if audit.calls != 1 || audit.last.Resource != "run-1" {
				t.Fatalf("authorization was not recorded against the requested run before lookup: %#v", audit.last)
			}
		})
	}
}

func TestQualityPairProjectionFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*TestGenerationAPI, *fakeAuthenticator, *fakeAuthorizer, *fakeAuditRecorder)
		status int
	}{
		{"weak configuration", func(a *TestGenerationAPI, _ *fakeAuthenticator, _ *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.Config.BearerToken = "short"
		}, http.StatusServiceUnavailable},
		{"missing repository", func(a *TestGenerationAPI, _ *fakeAuthenticator, _ *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.Repository = nil
		}, http.StatusServiceUnavailable},
		{"missing authenticator", func(a *TestGenerationAPI, _ *fakeAuthenticator, _ *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.Authenticator = nil
		}, http.StatusServiceUnavailable},
		{"missing authorizer", func(a *TestGenerationAPI, _ *fakeAuthenticator, _ *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.Authorizer = nil
		}, http.StatusServiceUnavailable},
		{"missing audit", func(a *TestGenerationAPI, _ *fakeAuthenticator, _ *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.Audit = nil
		}, http.StatusServiceUnavailable},
		{"unauthenticated", func(_ *TestGenerationAPI, a *fakeAuthenticator, _ *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.err = ErrUnauthenticated
		}, http.StatusUnauthorized},
		{"invalid principal", func(_ *TestGenerationAPI, a *fakeAuthenticator, _ *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.principal = Principal{}
		}, http.StatusServiceUnavailable},
		{"denied", func(_ *TestGenerationAPI, _ *fakeAuthenticator, a *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.err = ErrForbidden
		}, http.StatusForbidden},
		{"authorization unavailable", func(_ *TestGenerationAPI, _ *fakeAuthenticator, a *fakeAuthorizer, _ *fakeAuditRecorder) {
			a.err = errors.New("unavailable")
		}, http.StatusServiceUnavailable},
		{"audit unavailable", func(_ *TestGenerationAPI, _ *fakeAuthenticator, _ *fakeAuthorizer, a *fakeAuditRecorder) {
			a.err = errors.New("unavailable")
		}, http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			api, repository := newTestGenerationAPI()
			_, _, authenticator, authorizer, _, audit, _ := newExecutionHandler()
			api.Authenticator, api.Authorizer, api.Audit = authenticator, authorizer, audit
			repository.runs["run-1"] = testgenflow.Run{RunID: "run-1", Revision: 12, Status: testgenflow.StatusCompleted}
			calls := 0
			api.ProjectQualityPair = func(context.Context, testgenflow.Run) (execution.PairRecord, error) {
				calls++
				return execution.PairRecord{}, nil
			}
			test.mutate(api, authenticator, authorizer, audit)
			response := testGenerationRequest(NewTestGenerationHandler(api), http.MethodPost, "/test-generation-runs/run-1/quality-pair", "", "", api.Config.BearerToken)
			if response.Code != test.status || calls != 0 {
				t.Fatalf("status=%d writes=%d: %s", response.Code, calls, response.Body)
			}
			if test.name != "audit unavailable" && audit.calls != 0 {
				t.Fatal("failed authorization recorded as authorized")
			}
		})
	}
}

func TestDevelopmentAPIStartsPinnedRunAndProjectsLegacyFields(t *testing.T) {
	api, repository := newTestGenerationAPI()
	server := NewTestGenerationHandler(api)
	requestBody := `{"issue_iid":"42"}`
	response := testGenerationRequest(server, http.MethodPost, "/test-generation-runs", requestBody, "trigger:42", api.Config.BearerToken)
	if response.Code != http.StatusCreated {
		t.Fatalf("start status = %d, body %s", response.Code, response.Body.String())
	}
	var body TestGenerationResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	if body.Run.Request.RepositoryURL != api.Config.RepositoryURL || body.Run.Request.Revision != api.Config.PinnedRevision || body.Run.Request.IssueIID != "42" {
		t.Fatalf("run accepted an unconfigured source: %#v", body.Run.Request)
	}
	if body.Run.Request.ProfileID != api.Config.ProfileID || body.Run.Request.ProfileVersion != api.Config.ProfileVersion || body.Run.Request.ProfileDigest != api.Config.ProfileDigest {
		t.Fatalf("run profile identity = %#v, want configured identity", body.Run.Request)
	}
	if body.PipelineResults.ChainsGitURL != api.Config.RepositoryURL || body.PipelineResults.ChainsGitCommit != "" ||
		body.PipelineResults.TestsAdded != "0" || body.PipelineResults.PRURL != "" || body.PipelineResults.RunRef != body.Run.RunID {
		t.Fatalf("initial pipeline results = %#v", body.PipelineResults)
	}
	if body.GenerationTaskResults.Attempts != "0" || body.GenerationTaskResults.LastError != "" {
		t.Fatalf("initial generation task results = %#v", body.GenerationTaskResults)
	}
	if response.Header().Get("Location") != "/test-generation-runs/"+body.Run.RunID {
		t.Fatalf("Location = %q", response.Header().Get("Location"))
	}

	replayed := testGenerationRequest(server, http.MethodPost, "/test-generation-runs", requestBody, "trigger:42", api.Config.BearerToken)
	if replayed.Code != http.StatusOK {
		t.Fatalf("idempotent start status = %d, body %s", replayed.Code, replayed.Body.String())
	}
	var replayedBody TestGenerationResponse
	if err := json.Unmarshal(replayed.Body.Bytes(), &replayedBody); err != nil || replayedBody.Run.RunID != body.Run.RunID {
		t.Fatalf("idempotent response = %#v, err %v", replayedBody, err)
	}
	if _, err := repository.GetRun(t.Context(), body.Run.RunID); err != nil {
		t.Fatalf("stored run not found: %v", err)
	}
}

func TestDevelopmentAPIRejectsChangedIdempotencyAndUnconfiguredSource(t *testing.T) {
	api, _ := newTestGenerationAPI()
	server := NewTestGenerationHandler(api)
	started := testGenerationRequest(server, http.MethodPost, "/test-generation-runs", `{"issue_iid":"42"}`, "trigger:42", api.Config.BearerToken)
	if started.Code != http.StatusCreated {
		t.Fatalf("start status = %d, body %s", started.Code, started.Body.String())
	}
	changed := testGenerationRequest(server, http.MethodPost, "/test-generation-runs", `{"issue_iid":"42","base_branch":"release"}`, "trigger:42", api.Config.BearerToken)
	if changed.Code != http.StatusConflict {
		t.Fatalf("changed idempotent request status = %d, body %s", changed.Code, changed.Body.String())
	}
	unknownSource := testGenerationRequest(server, http.MethodPost, "/test-generation-runs", `{"repository_url":"https://attacker.example/repo.git","revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, "other-trigger", api.Config.BearerToken)
	if unknownSource.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured source fields status = %d, body %s", unknownSource.Code, unknownSource.Body.String())
	}
}

func TestDevelopmentAPIRequiresDevelopmentBearerToken(t *testing.T) {
	api, _ := newTestGenerationAPI()
	server := NewTestGenerationHandler(api)
	for _, token := range []string{"", "wrong-token"} {
		response := testGenerationRequest(server, http.MethodPost, "/test-generation-runs", `{}`, "trigger:42", token)
		if response.Code != http.StatusUnauthorized {
			t.Errorf("token %q status = %d, want 401", token, response.Code)
		}
	}
	unconfigured := httptest.NewRecorder()
	NewTestGenerationHandler(nil).ServeHTTP(unconfigured, httptest.NewRequest(http.MethodPost, "/test-generation-runs", nil))
	if unconfigured.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled development API status = %d, want 503", unconfigured.Code)
	}
}

func TestDevelopmentAPIDoesNotLetWorkerCallerMutateRunState(t *testing.T) {
	api, _ := newTestGenerationAPI()
	server := NewTestGenerationHandler(api)
	started := testGenerationRequest(server, http.MethodPost, "/test-generation-runs", `{"issue_iid":"42"}`, "trigger:42", api.Config.BearerToken)
	var body TestGenerationResponse
	if err := json.Unmarshal(started.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	workerMutation := testGenerationRequest(server, http.MethodPost, "/test-generation-runs/"+body.Run.RunID+"/events", `{}`, "", api.Config.BearerToken)
	if workerMutation.Code != http.StatusNotFound {
		t.Fatalf("unexposed worker mutation status = %d, want 404", workerMutation.Code)
	}
	get := testGenerationRequest(server, http.MethodGet, "/test-generation-runs/"+body.Run.RunID, "", "", api.Config.BearerToken)
	if get.Code != http.StatusOK {
		t.Fatalf("get run status = %d, body %s", get.Code, get.Body.String())
	}
	var unchanged TestGenerationResponse
	if err := json.Unmarshal(get.Body.Bytes(), &unchanged); err != nil {
		t.Fatal(err)
	}
	if unchanged.Run.Revision != body.Run.Revision || unchanged.Run.Status != testgenflow.StatusQueued {
		t.Fatalf("worker changed controller-owned state: %#v", unchanged.Run)
	}
}

func TestDevelopmentAPIRejectsWeakConfiguration(t *testing.T) {
	api, _ := newTestGenerationAPI()
	api.Config.BearerToken = "short"
	response := testGenerationRequest(NewTestGenerationHandler(api), http.MethodPost, "/test-generation-runs", `{}`, "trigger:42", "short")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("weak configuration status = %d, want 503", response.Code)
	}
	api, _ = newTestGenerationAPI()
	api.Config.ProfileDigest = ""
	response = testGenerationRequest(NewTestGenerationHandler(api), http.MethodPost, "/test-generation-runs", `{}`, "trigger:42", api.Config.BearerToken)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing Maven profile identity status = %d, want 503", response.Code)
	}
}

func TestOfflineSimulationEndpointRejectsUnknownFieldsAndScenarios(t *testing.T) {
	server := NewTestGenerationSimulationHandler()
	for _, body := range []string{
		`{}`,
		`{"scenario":"live"}`,
		`{"scenario":"success","revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`,
		`{"scenario":"success","scenario":"retry"}`,
	} {
		response := testGenerationRequest(server, http.MethodPost, "/development/simulations/test-generation", body, "", "")
		if response.Code != http.StatusBadRequest {
			t.Errorf("body %s status = %d, want 400", body, response.Code)
		}
	}
}

func newTestGenerationAPI() (*TestGenerationAPI, *memoryTestGenerationRepository) {
	now := time.Date(2026, 11, 18, 20, 0, 0, 0, time.UTC)
	repository := &memoryTestGenerationRepository{runs: make(map[string]testgenflow.Run), keys: make(map[string]string), events: make(map[string]map[string]string)}
	return &TestGenerationAPI{
		Repository: repository,
		Config: TestGenerationConfig{
			BearerToken:       strings.Repeat("d", 32),
			RepositoryURL:     "https://gitlab.example/group/spring-demo.git",
			PinnedRevision:    testGenerationRevision,
			DefaultBaseBranch: "main",
			Subdirectory:      "source",
			ProfileID:         "spring-java17-maven",
			ProfileVersion:    "0.1.0",
			ProfileDigest:     "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
			MaxAttempts:       6,
			Now:               func() time.Time { return now },
		},
	}, repository
}

func testGenerationRequest(handler http.Handler, method, path, body, idempotencyKey, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		request.Header.Set("Idempotency-Key", idempotencyKey)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

type memoryTestGenerationRepository struct {
	mu     sync.Mutex
	runs   map[string]testgenflow.Run
	keys   map[string]string
	events map[string]map[string]string
}

func (r *memoryTestGenerationRepository) CreateRun(_ context.Context, run testgenflow.Run) (testgenflow.Run, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if runID, exists := r.keys[run.IdempotencyKey]; exists {
		existing := r.runs[runID]
		if existing.RequestDigest != run.RequestDigest {
			return testgenflow.Run{}, false, testgenflow.ErrIdempotencyConflict
		}
		return cloneTestGenerationRun(existing), false, nil
	}
	r.runs[run.RunID] = cloneTestGenerationRun(run)
	r.keys[run.IdempotencyKey] = run.RunID
	r.events[run.RunID] = make(map[string]string)
	return cloneTestGenerationRun(run), true, nil
}

func (r *memoryTestGenerationRepository) GetRunByIdempotencyKey(ctx context.Context, key string) (testgenflow.Run, error) {
	r.mu.Lock()
	runID := r.keys[key]
	r.mu.Unlock()
	return r.GetRun(ctx, runID)
}

func (r *memoryTestGenerationRepository) GetRun(_ context.Context, runID string) (testgenflow.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, exists := r.runs[runID]
	if !exists {
		return testgenflow.Run{}, testgenflow.ErrRunNotFound
	}
	return cloneTestGenerationRun(run), nil
}

func (r *memoryTestGenerationRepository) ApplyEvent(_ context.Context, runID string, event testgenflow.Event) (testgenflow.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, exists := r.runs[runID]
	if !exists {
		return testgenflow.Run{}, testgenflow.ErrRunNotFound
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return testgenflow.Run{}, err
	}
	digest := sha256.Sum256(encoded)
	eventDigest := hex.EncodeToString(digest[:])
	if prior, exists := r.events[runID][event.ID]; exists {
		if prior != eventDigest {
			return testgenflow.Run{}, testgenflow.ErrEventConflict
		}
		return cloneTestGenerationRun(run), nil
	}
	next, err := run.Apply(event)
	if err != nil {
		return testgenflow.Run{}, err
	}
	r.runs[runID] = cloneTestGenerationRun(next)
	r.events[runID][event.ID] = eventDigest
	return cloneTestGenerationRun(next), nil
}

func cloneTestGenerationRun(run testgenflow.Run) testgenflow.Run {
	encoded, _ := json.Marshal(run)
	var cloned testgenflow.Run
	_ = json.Unmarshal(encoded, &cloned)
	return cloned
}

var _ testgenflow.Repository = (*memoryTestGenerationRepository)(nil)
