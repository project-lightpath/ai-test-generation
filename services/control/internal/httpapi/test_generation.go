package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgensim"
)

const maxTestGenerationRequestBytes = 80 * 1024

type TestGenerationConfig struct {
	BearerToken            string
	RepositoryURL          string
	PinnedRevision         string
	RequestPinnedSource    bool
	DefaultBaseBranch      string
	Subdirectory           string
	ProfileID              string
	ProfileVersion         string
	ProfileDigest          string
	MaxAttempts            int
	InputMode              string
	CompletionMode         string
	GenerationPolicyDigest string
	GenerationContextMode  string
	GenerationContextPaths []string
	ReviewerID             string
	ReviewerRole           string
	ReviewAuthorizationRef string
	ReviewGateMode         string
	AdmissionPrincipal     testgenflow.AdmissionPrincipal
	Now                    func() time.Time
}

type TestGenerationAPI struct {
	PlatformReadiness    func(context.Context) (testgenflow.PlatformReadiness, error)
	ProjectQualityPair   func(context.Context, testgenflow.Run) (execution.PairRecord, error)
	Authenticator        Authenticator
	Authorizer           Authorizer
	Audit                AuditRecorder
	Repository           testgenflow.Repository
	Config               TestGenerationConfig
	Artifacts            artifact.Store
	ValidateTestArtifact func([]byte) error
	MaxTestArtifactBytes int64
	Operations           func(context.Context, string) ([]testgenflow.Operation, error)
	ApproveGeneratedCode func(context.Context, string, []string) (string, error)
	ReconcileGeneration  func(context.Context, string, int64) (testgenflow.Run, error)
}

type StartTestGenerationRequest struct {
	BaseBranch            string                          `json:"base_branch,omitempty"`
	Revision              string                          `json:"revision,omitempty"`
	IssueIID              string                          `json:"issue_iid,omitempty"`
	Subdirectory          string                          `json:"subdirectory,omitempty"`
	VerifyCommit          bool                            `json:"verify_commit,omitempty"`
	InputArtifactDigest   string                          `json:"input_artifact_digest,omitempty"`
	Objective             string                          `json:"objective,omitempty"`
	ContextInput          json.RawMessage                 `json:"context_input,omitempty"`
	CanonicalObjective    *testgenflow.AdmissionObjective `json:"canonical_objective,omitempty"`
	RequestedCapabilities []string                        `json:"requested_capabilities,omitempty"`
	RequiredReviewMode    string                          `json:"required_review_mode,omitempty"`
}

type TestGenerationResponse struct {
	Run                   testgenflow.Run                   `json:"run"`
	PipelineResults       testgenflow.PipelineResults       `json:"pipeline_results"`
	GenerationTaskResults testgenflow.GenerationTaskResults `json:"generation_task_results"`
}

func NewTestGenerationHandler(api *TestGenerationAPI) http.Handler {
	mux := http.NewServeMux()
	if api == nil {
		mux.HandleFunc("POST /test-generation-runs", unavailableTestGeneration)
		mux.HandleFunc("GET /test-generation-runs/{runID}", unavailableTestGeneration)
		return mux
	}
	api.Register(mux)
	return mux
}

func NewTestGenerationSimulationHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /development/simulations/test-generation", simulateTestGeneration)
	return mux
}

func simulateTestGeneration(w http.ResponseWriter, r *http.Request) {
	body, err := decodeJSONBody(w, r, 1024)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var input struct {
		Scenario testgensim.Scenario `json:"scenario"`
	}
	if err := decodeOneJSON(body, &input); err != nil || !validTestGenerationScenario(input.Scenario) {
		writeTestGenerationError(w, http.StatusBadRequest, "invalid_simulation_request")
		return
	}
	report, err := testgensim.Run(r.Context(), input.Scenario)
	if err != nil {
		writeTestGenerationError(w, http.StatusInternalServerError, "simulation_failed")
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func validTestGenerationScenario(scenario testgensim.Scenario) bool {
	switch scenario {
	case testgensim.ScenarioSuccess, testgensim.ScenarioRetry, testgensim.ScenarioNoChanges, testgensim.ScenarioUnknownResult:
		return true
	default:
		return false
	}
}

func (a *TestGenerationAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /test-generation-runs", a.createRun)
	mux.HandleFunc("GET /test-generation-runs/{runID}", a.getRun)
	if a.ProjectQualityPair != nil {
		mux.HandleFunc("POST /test-generation-runs/{runID}/quality-pair", a.projectQualityPair)
	}
	if a.Artifacts != nil && a.ValidateTestArtifact != nil {
		mux.HandleFunc("POST /test-generation-runs/{runID}/cancel", a.cancelRun)
		mux.HandleFunc("POST /test-artifacts", a.uploadTestArtifact)
		mux.HandleFunc("GET /artifacts/{digest}", a.getArtifact)
		if a.Operations != nil {
			mux.HandleFunc("GET /test-generation-runs/{runID}/operations", a.getOperations)
		}
		if a.Config.InputMode == testgenflow.InputModeModelGeneration && a.ApproveGeneratedCode != nil {
			mux.HandleFunc("POST /test-generation-runs/{runID}/reviews", a.reviewGeneration)
		}
		if a.Config.InputMode == testgenflow.InputModeModelGeneration && a.ReconcileGeneration != nil {
			mux.HandleFunc("POST /test-generation-runs/{runID}/reconcile", a.reconcileGeneration)
		}
	}
}

func (a *TestGenerationAPI) Ready() bool {
	if a == nil || a.Repository == nil || len(a.Config.BearerToken) < 24 || strings.ContainsAny(a.Config.BearerToken, "\x00\r\n") || a.Config.MaxAttempts < 1 || a.Config.MaxAttempts > testgenflow.DefaultMaxGenerationAttempts {
		return false
	}
	if a.ProjectQualityPair != nil && (a.Authenticator == nil || a.Authorizer == nil || a.Audit == nil) {
		return false
	}
	if p := a.Config.AdmissionPrincipal; p != (testgenflow.AdmissionPrincipal{}) && (!p.Valid() || a.Config.InputMode != testgenflow.InputModeModelGeneration) {
		return false
	}
	if a.Config.RequestPinnedSource && a.Config.InputMode != testgenflow.InputModeModelGeneration {
		return false
	}
	request := testgenflow.Request{
		RepositoryURL:  a.Config.RepositoryURL,
		Revision:       a.Config.PinnedRevision,
		BaseBranch:     a.Config.DefaultBaseBranch,
		Subdirectory:   a.Config.Subdirectory,
		ProfileID:      a.Config.ProfileID,
		ProfileVersion: a.Config.ProfileVersion,
		ProfileDigest:  a.Config.ProfileDigest,
		InputMode:      a.Config.InputMode,
		CompletionMode: a.Config.CompletionMode,
	}
	if a.Config.InputMode == testgenflow.InputModeArtifactInput {
		if a.Artifacts == nil || a.ValidateTestArtifact == nil {
			return false
		}
		request.InputArtifactDigest = "sha256:" + strings.Repeat("0", 64)
	}
	if a.Config.InputMode == testgenflow.InputModeModelGeneration {
		if a.Artifacts == nil || a.ValidateTestArtifact == nil || a.ApproveGeneratedCode == nil || !ValidReviewer(a.Config) {
			return false
		}
		request.Generation = &testgenflow.GenerationRequest{Objective: "configuration probe", ContextMode: a.Config.GenerationContextMode, ContextPaths: append([]string(nil), a.Config.GenerationContextPaths...), PolicyDigest: a.Config.GenerationPolicyDigest}
	}
	return request.Validate() == nil
}

func (a *TestGenerationAPI) createRun(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		writeTestGenerationError(w, http.StatusServiceUnavailable, "test_generation_unconfigured")
		return
	}
	if !a.authenticate(w, r) {
		return
	}
	body, err := decodeJSONBody(w, r, maxTestGenerationRequestBytes)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var input StartTestGenerationRequest
	if err := decodeOneJSON(body, &input); err != nil {
		writeTestGenerationError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if input.RequiredReviewMode != "" {
		if input.RequiredReviewMode != "manual" && input.RequiredReviewMode != "automatic" {
			writeTestGenerationError(w, http.StatusBadRequest, "invalid_required_review_mode")
			return
		}
		if a.Config.InputMode != testgenflow.InputModeModelGeneration || input.RequiredReviewMode != a.Config.ReviewGateMode {
			writeTestGenerationError(w, http.StatusConflict, "required_review_mode_mismatch")
			return
		}
	}
	idempotencyKey, err := requiredIdempotencyKey(r)
	if err != nil {
		writeTestGenerationError(w, http.StatusBadRequest, "invalid_idempotency_key")
		return
	}
	baseBranch := input.BaseBranch
	if baseBranch == "" {
		baseBranch = a.Config.DefaultBaseBranch
	}
	subdirectory := input.Subdirectory
	if subdirectory == "" {
		subdirectory = a.Config.Subdirectory
	}
	request := testgenflow.Request{
		RepositoryURL:       a.Config.RepositoryURL,
		Revision:            a.Config.PinnedRevision,
		BaseBranch:          baseBranch,
		IssueIID:            input.IssueIID,
		Subdirectory:        subdirectory,
		ProfileID:           a.Config.ProfileID,
		ProfileVersion:      a.Config.ProfileVersion,
		ProfileDigest:       a.Config.ProfileDigest,
		VerifyCommit:        input.VerifyCommit,
		InputMode:           a.Config.InputMode,
		CompletionMode:      a.Config.CompletionMode,
		InputArtifactDigest: input.InputArtifactDigest,
	}
	if a.Config.RequestPinnedSource {
		if input.Revision == "" {
			writeTestGenerationError(w, http.StatusBadRequest, "revision_required")
			return
		}
		request.Revision = input.Revision
	} else if input.Revision != "" {
		writeTestGenerationError(w, http.StatusBadRequest, "unsupported_revision_option")
		return
	}
	if a.Config.InputMode == testgenflow.InputModeModelGeneration {
		if input.InputArtifactDigest != "" || input.VerifyCommit || baseBranch != a.Config.DefaultBaseBranch || subdirectory != a.Config.Subdirectory {
			writeTestGenerationError(w, http.StatusBadRequest, "unsupported_model_generation_options")
			return
		}
		objective := input.Objective
		if principal := a.Config.AdmissionPrincipal; principal.Valid() {
			if input.CanonicalObjective == nil || input.Objective != "" {
				writeTestGenerationError(w, http.StatusBadRequest, "canonical_objective_required")
				return
			}
			objective = input.CanonicalObjective.Statement
			request.Admission = &testgenflow.AdmissionBinding{Principal: principal, Objective: *input.CanonicalObjective, Capabilities: input.RequestedCapabilities}
		} else if input.CanonicalObjective != nil || input.RequestedCapabilities != nil {
			writeTestGenerationError(w, http.StatusBadRequest, "canonical_admission_unconfigured")
			return
		}
		request.Generation = &testgenflow.GenerationRequest{Objective: objective, ContextMode: a.Config.GenerationContextMode, ContextPaths: append([]string(nil), a.Config.GenerationContextPaths...), ContextInput: bytes.Clone(input.ContextInput), PolicyDigest: a.Config.GenerationPolicyDigest}
	} else if input.CanonicalObjective != nil || input.RequestedCapabilities != nil {
		writeTestGenerationError(w, http.StatusBadRequest, "canonical_admission_unconfigured")
		return
	} else if input.Objective != "" || len(input.ContextInput) != 0 {
		writeTestGenerationError(w, http.StatusBadRequest, "objective_requires_model_generation_mode")
		return
	}
	if a.Config.InputMode == testgenflow.InputModeArtifactInput {
		if input.VerifyCommit || baseBranch != a.Config.DefaultBaseBranch || subdirectory != a.Config.Subdirectory {
			writeTestGenerationError(w, http.StatusBadRequest, "unsupported_execution_options")
			return
		}
		data, err := a.Artifacts.Get(r.Context(), input.InputArtifactDigest, a.testArtifactLimit())
		if err != nil || a.ValidateTestArtifact(data) != nil {
			writeTestGenerationError(w, http.StatusBadRequest, "invalid_input_artifact")
			return
		}
	}
	runID, err := testgenflow.NewRunID()
	if err != nil {
		writeTestGenerationError(w, http.StatusServiceUnavailable, "run_id_unavailable")
		return
	}
	run, err := testgenflow.NewRun(runID, idempotencyKey, request, a.Config.MaxAttempts, a.now())
	if err != nil {
		writeTestGenerationError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if request.Admission != nil && a.PlatformReadiness != nil {
		lookup, ok := a.Repository.(interface {
			GetRunByIdempotencyKey(context.Context, string) (testgenflow.Run, error)
		})
		if !ok {
			writeTestGenerationError(w, http.StatusServiceUnavailable, "run_store_unavailable")
			return
		}
		prior, err := lookup.GetRunByIdempotencyKey(r.Context(), idempotencyKey)
		if err == nil {
			if prior.RequestDigest != run.RequestDigest {
				writeTestGenerationError(w, http.StatusConflict, "idempotency_conflict")
				return
			}
			writeTestGenerationResponse(w, http.StatusOK, prior)
			return
		}
		if !errors.Is(err, testgenflow.ErrRunNotFound) {
			writeTestGenerationError(w, http.StatusServiceUnavailable, "run_store_unavailable")
			return
		}
		readiness, err := a.PlatformReadiness(r.Context())
		if err != nil {
			writeTestGenerationError(w, http.StatusServiceUnavailable, "readiness_unavailable")
			return
		}
		request.Admission.Readiness = &readiness
		run, err = testgenflow.NewRun(runID, idempotencyKey, request, a.Config.MaxAttempts, a.now())
		if err != nil {
			writeTestGenerationError(w, http.StatusServiceUnavailable, "readiness_unavailable")
			return
		}
	}
	stored, created, err := a.Repository.CreateRun(r.Context(), run)
	if err != nil {
		if errors.Is(err, testgenflow.ErrIdempotencyConflict) {
			writeTestGenerationError(w, http.StatusConflict, "idempotency_conflict")
			return
		}
		writeTestGenerationError(w, http.StatusServiceUnavailable, "run_store_unavailable")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/test-generation-runs/"+stored.RunID)
	}
	writeTestGenerationResponse(w, status, stored)
}

func (a *TestGenerationAPI) getRun(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		writeTestGenerationError(w, http.StatusServiceUnavailable, "test_generation_unconfigured")
		return
	}
	if !a.authenticate(w, r) {
		return
	}
	run, err := a.Repository.GetRun(r.Context(), r.PathValue("runID"))
	if errors.Is(err, testgenflow.ErrRunNotFound) {
		writeTestGenerationError(w, http.StatusNotFound, "run_not_found")
		return
	}
	if err != nil {
		writeTestGenerationError(w, http.StatusServiceUnavailable, "run_store_unavailable")
		return
	}
	writeTestGenerationResponse(w, http.StatusOK, run)
}

func (a *TestGenerationAPI) projectQualityPair(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() || a.ProjectQualityPair == nil {
		writeTestGenerationError(w, http.StatusServiceUnavailable, "test_generation_unconfigured")
		return
	}
	if !a.authenticate(w, r) {
		return
	}
	access := ExecutionAPI{Authenticator: a.Authenticator, Authorizer: a.Authorizer}
	principal, ok := access.authenticate(w, r)
	if !ok || !access.authorize(w, r, principal, PermissionEvaluateQuality, r.PathValue("runID")) {
		return
	}
	// Record authorization against the requested run before the lookup so a
	// missing run and a store outage fail the same way while auditing is down.
	requestDigest := digestBytes([]byte("atg.local_quality_pair_projection:1.0:" + r.PathValue("runID")))
	if err := a.Audit.RecordAuthorization(r.Context(), AuditEvent{
		Principal: principal, Permission: PermissionEvaluateQuality, Resource: r.PathValue("runID"),
		IdempotencyKey: "quality-pair:" + strings.TrimPrefix(requestDigest, "sha256:"),
		RequestDigest:  requestDigest, AuthorizedAt: a.now(),
	}); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "audit_unavailable", "authorization audit is unavailable")
		return
	}
	run, err := a.Repository.GetRun(r.Context(), r.PathValue("runID"))
	if errors.Is(err, testgenflow.ErrRunNotFound) {
		writeTestGenerationError(w, http.StatusNotFound, "run_not_found")
		return
	}
	if err != nil {
		writeTestGenerationError(w, http.StatusServiceUnavailable, "run_store_unavailable")
		return
	}
	pair, err := a.ProjectQualityPair(r.Context(), run)
	if errors.Is(err, execution.ErrResultNotReady) || errors.Is(err, testgenflow.ErrRevisionConflict) || errors.Is(err, execution.ErrIdempotencyConflict) {
		writeTestGenerationError(w, http.StatusConflict, "quality_pair_not_ready")
		return
	}
	if err != nil {
		slog.Error("completed run quality projection failed", "run_id", run.RunID, "error", err)
		writeTestGenerationError(w, http.StatusServiceUnavailable, "quality_pair_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		PairID      string `json:"pair_id"`
		RunRevision int64  `json:"run_revision"`
	}{pair.PairID, run.Revision})
}

func (a *TestGenerationAPI) authenticate(w http.ResponseWriter, r *http.Request) bool {
	values := r.Header.Values("Authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") {
		writeTestGenerationError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	token := strings.TrimPrefix(values[0], "Bearer ")
	if len(token) != len(a.Config.BearerToken) || subtle.ConstantTimeCompare([]byte(token), []byte(a.Config.BearerToken)) != 1 {
		writeTestGenerationError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	return true
}

func (a *TestGenerationAPI) now() time.Time {
	if a.Config.Now != nil {
		return a.Config.Now().UTC()
	}
	return time.Now().UTC()
}

func writeTestGenerationResponse(w http.ResponseWriter, status int, run testgenflow.Run) {
	pipelineResults, generationTaskResults := run.CompatibilityResults()
	writeJSON(w, status, TestGenerationResponse{
		Run:                   run,
		PipelineResults:       pipelineResults,
		GenerationTaskResults: generationTaskResults,
	})
}

func writeTestGenerationError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func unavailableTestGeneration(w http.ResponseWriter, _ *http.Request) {
	writeTestGenerationError(w, http.StatusServiceUnavailable, "test_generation_unconfigured")
}
