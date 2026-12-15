package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type Dependencies struct {
	Postgres          bool
	ArtifactStore     bool
	Provider          bool
	Execution         *ExecutionAPI
	ExecutionOptional bool
	QualityOptional   bool
	TestGeneration    *TestGenerationAPI
	ApplicationReady  func(context.Context) error
}

func NewHandler(dependencies Dependencies) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/live", live)
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
		ready(w, r.Context(), dependencies)
	})
	observe := func(ctx context.Context) (testgenflow.PlatformReadiness, error) {
		checks := []testgenflow.ReadinessCheck{
			platformCheck("postgres", "self_verification", dependencies.Postgres, true, ""),
			platformCheck("artifact-store", "evidence", dependencies.ArtifactStore, true, ""),
			platformCheck("provider", "execution", dependencies.Provider, true, ""),
		}
		if dependencies.ApplicationReady != nil {
			checks = append(checks, platformCheck("application", "self_verification", dependencies.ApplicationReady(ctx) == nil, true, ""))
		}
		if !dependencies.ExecutionOptional {
			checks = append(checks, platformCheck("execution-api", "execution", dependencies.Execution != nil && dependencies.Execution.Ready(), true, ""))
		}
		if dependencies.Execution != nil {
			checks = append(checks, platformCheck("quality-api", "execution", dependencies.Execution.QualityReady(), !dependencies.QualityOptional, "quality-evaluation"))
		} else if !dependencies.QualityOptional {
			checks = append(checks, platformCheck("quality-api", "execution", false, true, "quality-evaluation"))
		}
		return testgenflow.NewPlatformReadiness(checks, time.Now())
	}
	mux.HandleFunc("GET /readiness", func(w http.ResponseWriter, r *http.Request) {
		report, err := observe(r.Context())
		if err != nil {
			writeAPIError(w, http.StatusServiceUnavailable, "readiness_unavailable", "platform readiness could not be evaluated")
			return
		}
		writeJSON(w, http.StatusOK, report)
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
		api := *dependencies.TestGeneration
		api.PlatformReadiness = observe
		api.Register(mux)
	}
	return mux
}

func platformCheck(name, category string, observed, required bool, capability string) testgenflow.ReadinessCheck {
	status := "fail"
	if observed {
		status = "pass"
	}
	return testgenflow.ReadinessCheck{Name: name, Category: category, Status: status, Required: required, Capability: capability}
}

func unavailable(w http.ResponseWriter, _ *http.Request) {
	writeAPIError(w, http.StatusServiceUnavailable, "execution_unconfigured", "execution API dependencies are not configured")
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
		if dependencies.Execution.QualityReady() {
			checks["quality_api"] = "ready"
		} else if !dependencies.QualityOptional {
			checks["quality_api"] = "unconfigured"
		}
	} else {
		if !dependencies.ExecutionOptional {
			checks["execution_api"] = "unconfigured"
		}
		if !dependencies.QualityOptional {
			checks["quality_api"] = "unconfigured"
		}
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
