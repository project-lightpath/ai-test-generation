package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
)

type Dependencies struct {
	Postgres          bool
	ArtifactStore     bool
	Provider          bool
	Execution         *ExecutionAPI
	ExecutionOptional bool
	TestGeneration    *TestGenerationAPI
	Planning          *PlanningAPI
	ApplicationReady  func(context.Context) error
}

func NewHandler(dependencies Dependencies) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/live", live)
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
		ready(w, r.Context(), dependencies)
	})
	if dependencies.Execution != nil {
		dependencies.Execution.Register(mux)
	} else {
		mux.HandleFunc("POST /execution-pairs", unavailable)
		mux.HandleFunc("GET /execution-pairs/{pairID}", unavailable)
		mux.HandleFunc("POST /execution-pairs/{pairID}/quality", unavailable)
		mux.HandleFunc("GET /execution-pairs/{pairID}/quality/{qualityID}", unavailable)
		mux.HandleFunc("GET /executions/{taskID}", unavailable)
		mux.HandleFunc("POST /execution-pairs/{pairID}/cancel", unavailable)
	}
	if dependencies.TestGeneration != nil {
		dependencies.TestGeneration.Register(mux)
	}
	if dependencies.Planning != nil {
		dependencies.Planning.Register(mux)
	} else {
		mux.HandleFunc("POST /plans", planningUnavailable)
		mux.HandleFunc("GET /plans/{planID}", planningUnavailable)
		mux.HandleFunc("POST /plans/{planID}/decisions", planningUnavailable)
		mux.HandleFunc("POST /plans/{planID}/feedback", planningUnavailable)
	}
	return mux
}

func unavailable(w http.ResponseWriter, _ *http.Request) {
	writeAPIError(w, http.StatusServiceUnavailable, "execution_unconfigured", "execution API dependencies are not configured")
}

func planningUnavailable(w http.ResponseWriter, _ *http.Request) {
	writeAPIError(w, http.StatusServiceUnavailable, "planning_unconfigured", "canonical planning API dependencies are not configured")
}

func live(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "alive"})
}

func ready(w http.ResponseWriter, ctx context.Context, dependencies Dependencies) {
	checks := map[string]string{
		"postgres":       dependencyStatus(dependencies.Postgres),
		"artifact_store": dependencyStatus(dependencies.ArtifactStore),
		"provider":       dependencyStatus(dependencies.Provider),
	}
	if dependencies.Execution != nil {
		if dependencies.Execution.Ready() {
			checks["execution_api"] = "ready"
		} else if !dependencies.ExecutionOptional {
			checks["execution_api"] = "unconfigured"
		}
		checks["quality_api"] = dependencyStatus(dependencies.Execution.QualityReady())
	} else if !dependencies.ExecutionOptional {
		checks["execution_api"] = "unconfigured"
		checks["quality_api"] = "unconfigured"
	}
	if dependencies.Planning != nil {
		checks["planning_api"] = dependencyStatus(dependencies.Planning.Ready())
	}
	if dependencies.ApplicationReady != nil {
		checks["application"] = dependencyStatus(dependencies.ApplicationReady(ctx) == nil)
	}
	status := http.StatusOK
	state := "ready"
	for _, result := range checks {
		if result != "ready" {
			status = http.StatusServiceUnavailable
			state = "not_ready"
			break
		}
	}
	writeJSON(w, status, struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}{Status: state, Checks: checks})
}

func dependencyStatus(ready bool) string {
	if ready {
		return "ready"
	}
	return "unconfigured"
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
