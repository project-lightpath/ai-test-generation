package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLivenessDoesNotDependOnExternalServices(t *testing.T) {
	response := httptest.NewRecorder()
	NewHandler(Dependencies{}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/live", nil))

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var body map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode liveness response: %v", err)
	}
	if body["status"] != "alive" {
		t.Fatalf("status body = %q, want alive", body["status"])
	}
}

func TestReadinessFailsClosedForUnconfiguredDependencies(t *testing.T) {
	response := httptest.NewRecorder()
	NewHandler(Dependencies{}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/ready", nil))

	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
	var body struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode readiness response: %v", err)
	}
	if body.Status != "not_ready" {
		t.Fatalf("readiness status = %q, want not_ready", body.Status)
	}
	for _, name := range []string{"postgres", "artifact_store", "provider", "execution_api", "quality_api"} {
		if body.Checks[name] != "unconfigured" {
			t.Errorf("check %q = %q, want unconfigured", name, body.Checks[name])
		}
	}
}

func TestReadinessRequiresEveryDependency(t *testing.T) {
	tests := []struct {
		name string
		deps Dependencies
	}{
		{name: "missing postgres", deps: Dependencies{ArtifactStore: true, Provider: true, Execution: readyExecutionAPI()}},
		{name: "missing artifact store", deps: Dependencies{Postgres: true, Provider: true, Execution: readyExecutionAPI()}},
		{name: "missing provider", deps: Dependencies{Postgres: true, ArtifactStore: true, Execution: readyExecutionAPI()}},
		{name: "missing execution API adapters", deps: Dependencies{Postgres: true, ArtifactStore: true, Provider: true}},
		{name: "missing quality analyzer", deps: Dependencies{Postgres: true, ArtifactStore: true, Provider: true, Execution: func() *ExecutionAPI {
			api := readyExecutionAPI()
			api.QualityAnalyzer = nil
			return api
		}()}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			NewHandler(test.deps).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusServiceUnavailable)
			}
		})
	}
}

func TestReadinessSucceedsOnlyWhenEveryDependencyIsReady(t *testing.T) {
	response := httptest.NewRecorder()
	NewHandler(Dependencies{Postgres: true, ArtifactStore: true, Provider: true, Execution: readyExecutionAPI()}).ServeHTTP(
		response,
		httptest.NewRequest(http.MethodGet, "/health/ready", nil),
	)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
}

func TestReadinessAllowsOptionalExecutionAPIWithoutQualityAdapter(t *testing.T) {
	response := httptest.NewRecorder()
	NewHandler(Dependencies{
		Postgres: true, ArtifactStore: true, Provider: true, Execution: &ExecutionAPI{}, ExecutionOptional: true, QualityOptional: true,
	}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("optional execution capability blocked core readiness: status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "ready" || body.Checks["execution_api"] != "" || body.Checks["quality_api"] != "" {
		t.Fatalf("optional execution checks = %#v", body.Checks)
	}
}

func TestReadinessAllowsQualityOnlyExecutionAPIWhenExecutionIsOptional(t *testing.T) {
	api := readyExecutionAPI()
	api.Resolver = nil
	response := httptest.NewRecorder()
	NewHandler(Dependencies{
		Postgres: true, ArtifactStore: true, Provider: true, Execution: api, ExecutionOptional: true, QualityOptional: true,
	}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/ready", nil))

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", response.Code, http.StatusOK, response.Body.String())
	}
	var body struct {
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode readiness response: %v", err)
	}
	if body.Checks["quality_api"] != "ready" {
		t.Fatalf("quality_api = %q, want ready", body.Checks["quality_api"])
	}
}

func TestReadinessRequiresExecutionButAllowsOptionalQuality(t *testing.T) {
	api := readyExecutionAPI()
	api.QualityRepository = nil
	api.QualityResolver = nil
	api.QualityAnalyzer = nil
	response := httptest.NewRecorder()
	NewHandler(Dependencies{
		Postgres: true, ArtifactStore: true, Provider: true, Execution: api, QualityOptional: true,
	}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("optional quality capability blocked execution readiness: status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Checks["execution_api"] != "ready" || body.Checks["quality_api"] != "" {
		t.Fatalf("execution/quality readiness checks = %#v", body.Checks)
	}
}

func TestQualityRoutesFailClosedWhenUnconfigured(t *testing.T) {
	for _, route := range []struct {
		method string
		path   string
	}{
		{method: http.MethodPost, path: "/execution-pairs/pair-1/quality"},
		{method: http.MethodGet, path: "/execution-pairs/pair-1/quality/quality-1"},
	} {
		response := httptest.NewRecorder()
		NewHandler(Dependencies{}).ServeHTTP(response, httptest.NewRequest(route.method, route.path, nil))
		if response.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s status = %d, want %d", route.method, route.path, response.Code, http.StatusServiceUnavailable)
		}
	}
}
