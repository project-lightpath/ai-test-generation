package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/adapters/javajunit"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/application"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/store/postgres"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type localRuntime struct {
	service   *application.Service
	store     *postgres.Store
	artifacts *artifact.FileStore
}

func newLocalRuntime(ctx context.Context, getenv func(string) string, logger *slog.Logger) (*localRuntime, error) {
	settings, err := loadGenerationSettings(getenv)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	for _, key := range []string{"ATG_DATABASE_URL", "ATG_ARTIFACT_ROOT", "ATG_LOCAL_PROFILE", "ATG_DEVELOPMENT_BEARER_TOKEN"} {
		if strings.TrimSpace(getenv(key)) == "" {
			return nil, fmt.Errorf("local-development requires %s", key)
		}
	}
	token := getenv("ATG_DEVELOPMENT_BEARER_TOKEN")
	if len(token) < 24 || strings.ContainsAny(token, "\x00\r\n") {
		return nil, errors.New("development bearer token must contain at least 24 characters and no line breaks")
	}
	admissionPrincipal := testgenflow.AdmissionPrincipal{
		RequesterID: getenv("ATG_LOCAL_ADMISSION_REQUESTER_ID"), TenantID: getenv("ATG_LOCAL_ADMISSION_TENANT_ID"),
		AuthorizationRef: getenv("ATG_LOCAL_ADMISSION_AUTHORIZATION_REF"),
	}
	if admissionPrincipal != (testgenflow.AdmissionPrincipal{}) && (!settings.enabled || !admissionPrincipal.Valid()) {
		return nil, errors.New("local canonical admission requires model-generation mode and all three valid ATG_LOCAL_ADMISSION identity settings")
	}
	profile, err := localworker.LoadProfile(getenv("ATG_LOCAL_PROFILE"))
	if err != nil {
		return nil, fmt.Errorf("load local development profile: %w", err)
	}
	var generationPolicy agentworker.Policy
	var generationContextMode string
	var generationContextPaths []string
	if settings.enabled {
		generationPolicy, err = agentworker.LoadPolicy(settings.policyFile)
		if err != nil {
			return nil, fmt.Errorf("load generation policy: %w", err)
		}
		switch {
		case profile.ContextDiscovery != nil && generationPolicy.SchemaVersion == "2" && len(generationPolicy.ContextPaths) == 0:
			generationContextMode = testgenflow.ContextModeProfileDiscovery
		case profile.ContextDiscovery == nil && generationPolicy.SchemaVersion == "1":
			generationContextPaths = slices.Clone(generationPolicy.ContextPaths)
		default:
			return nil, errors.New("generation policy context mode does not match the selected execution profile")
		}
		if strings.Contains(generationPolicy.Model.Endpoint, ".invalid") {
			return nil, errors.New("replace the example model endpoint before enabling external operations")
		}
	}
	files, err := artifact.NewFileStore(getenv("ATG_ARTIFACT_ROOT"), httpapi.MaxArtifactBytes)
	if err != nil {
		return nil, fmt.Errorf("open local development artifacts: %w", err)
	}
	worker, err := localworker.New(localworker.Config{Engine: getenv("ATG_LOCAL_ENGINE"), Image: getenv("ATG_LOCAL_IMAGE"), Profile: profile, Artifacts: files})
	if err == nil {
		err = worker.Ready(ctx)
	}
	if err != nil {
		files.Close()
		return nil, fmt.Errorf("local OCI worker is unavailable (build the shared worker image first): %w", err)
	}
	var generation application.GenerationWorker
	var generationAdapter application.GenerationOutputAdapter
	var generationWorker *agentworker.Worker
	var phaseAdapter javajunit.Adapter
	apiConfig := httpapi.TestGenerationConfig{
		BearerToken: token, RepositoryURL: profile.RepositoryURL, PinnedRevision: profile.Commit,
		DefaultBaseBranch: "main", Subdirectory: profile.Subdirectory, ProfileID: profile.ID,
		ProfileVersion: profile.Version, ProfileDigest: worker.ProfileDigest(), MaxAttempts: settings.attempts,
		InputMode: settings.mode, CompletionMode: testgenflow.CompletionModePatchOnly, AdmissionPrincipal: admissionPrincipal,
	}
	if settings.enabled {
		phaseAdapter = javajunit.Adapter{}
		if profile.GenerationAdapter != phaseAdapter.AdapterID() {
			files.Close()
			return nil, errors.New("generation requires the adapter selected by the approved execution profile")
		}
		generator, err := agentworker.New(agentworker.Config{Engine: getenv("ATG_LOCAL_ENGINE"), Image: settings.image, OutputAdapterID: profile.GenerationAdapter, Policy: generationPolicy, PhaseOutput: phaseAdapter, Artifacts: files, SourceEvidence: worker.RunEvidence, CredentialFile: settings.credentialFile, AllowModelCalls: true})
		if err == nil {
			err = generator.Ready(ctx)
		}
		if err != nil {
			files.Close()
			return nil, fmt.Errorf("generation worker is unavailable; external verification is required: %w", err)
		}
		generation = generator
		generationWorker = generator
		generationAdapter = phaseAdapter
		apiConfig.GenerationPolicyDigest = generator.PolicyDigest()
		apiConfig.GenerationContextMode = generationContextMode
		apiConfig.GenerationContextPaths = generationContextPaths
		apiConfig.ReviewerID = settings.reviewer.ReviewerID
		apiConfig.ReviewerRole = settings.reviewer.ReviewerRole
		apiConfig.ReviewAuthorizationRef = settings.reviewer.ReviewAuthorizationRef
		apiConfig.ReviewGateMode = settings.reviewer.ReviewGateMode
	}
	store, err := postgres.Open(ctx, getenv("ATG_DATABASE_URL"))
	if err != nil {
		files.Close()
		return nil, errors.New("local PostgreSQL is unavailable; check ATG_DATABASE_URL and database migrations")
	}
	qualityApproval, err := loadLocalQualityApproval(getenv("ATG_LOCAL_QUALITY_PROFILE_APPROVAL"), worker.ProfileDigest(), settings.enabled, profile.ExecutionPair != nil)
	if err != nil {
		store.Close()
		files.Close()
		return nil, err
	}
	qualityAPI := newLocalQualityAPI(store, files, token)
	var qualityFlow application.QualityFlowAdapter
	if qualityApproval != nil {
		flow, flowErr := javajunit.NewQualityFlow(javajunit.QualityFlowConfig{
			Repository: store, Artifacts: files, Worker: worker, Profile: profile, Generation: generationWorker,
			PlanDecoder: phaseAdapter, ProfileApproval: *qualityApproval, ExecutionAPI: qualityAPI,
			MaxTestArtifactBytes: localworker.MaxTestArtifactBytes,
		})
		if flowErr != nil {
			store.Close()
			files.Close()
			return nil, flowErr
		}
		qualityFlow = flow
	}
	service, err := application.New(application.Config{
		Repository: store, Worker: worker, Artifacts: files, Logger: logger,
		MaxTestArtifactBytes: localworker.MaxTestArtifactBytes,
		ValidateTestArtifact: javajunit.Adapter{}.ValidateTestArtifact,
		API:                  apiConfig, Generation: generation, GenerationAdapter: generationAdapter, AllowModelCalls: settings.enabled, ReviewTTL: settings.reviewTTL,
		QualityAPI: qualityAPI, QualityFlow: qualityFlow,
	})
	if err != nil {
		store.Close()
		files.Close()
		return nil, err
	}
	if err := service.Ready(ctx); err != nil {
		store.Close()
		files.Close()
		return nil, fmt.Errorf("local execution dependencies are not ready: %w", err)
	}
	logger.Info("local development execution configured", "profile_id", profile.ID, "profile_digest", worker.ProfileDigest(), "live_generation", settings.enabled, "publication", "patch_only")
	return &localRuntime{service: service, store: store, artifacts: files}, nil
}

func loadLocalQualityApproval(filename, profileDigest string, generationEnabled, hasExecutionPair bool) (*execution.ProfileApproval, error) {
	if filename == "" {
		return nil, nil
	}
	// Categories are deliberately bounded: paths, document values, and raw I/O
	// or decoding errors can contain credentials and must not reach startup logs.
	file, err := os.Open(filename)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("local quality approval: file missing")
	}
	if err != nil {
		return nil, errors.New("local quality approval: read failed")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 8193))
	if err != nil {
		return nil, errors.New("local quality approval: read failed")
	}
	if len(raw) > 8192 {
		return nil, errors.New("local quality approval: size limit exceeded")
	}
	var admission execution.ProfileApproval
	if err := json.Unmarshal(raw, &admission); err != nil {
		return nil, errors.New("local quality approval: decode failed")
	}
	if !generationEnabled {
		return nil, errors.New("local quality approval: model generation required")
	}
	if !hasExecutionPair {
		return nil, errors.New("local quality approval: differential profile required")
	}
	if admission.ApprovedProfileDigest != profileDigest {
		return nil, errors.New("local quality approval: profile digest mismatch")
	}
	if admission.DecisionID == "" || admission.Reviewer.Identity.ID == "" || admission.Reviewer.Role == "" || admission.Reviewer.AuthorizationRef == "" {
		return nil, errors.New("local quality approval: attribution missing")
	}
	return &admission, nil
}

func (r *localRuntime) Close() {
	r.store.Close()
	r.artifacts.Close()
}
