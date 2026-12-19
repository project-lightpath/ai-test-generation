package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/adapters/javajunit"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/application"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider/kubeengine"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider/kubejob"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/store/postgres"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

var kubernetesName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
var credentialKey = regexp.MustCompile(`^[A-Za-z0-9._-]{1,253}$`)

type productionTestGenerationConfig struct {
	enabled              bool
	profileFile          string
	policyFile           string
	qualityApprovalFile  string
	qualityApproval      bool
	bearerToken          string
	maxAttempts          int
	reviewTTL            time.Duration
	reviewerID           string
	reviewerRole         string
	reviewAuthorization  string
	reviewGateMode       string
	callerID             string
	callerRole           string
	callerAuthorization  string
	admissionPrincipal   testgenflow.AdmissionPrincipal
	generationImage      string
	generationService    string
	generationCredential string
	generationKey        string
	generationEgress     []networkingv1.NetworkPolicyEgressRule
	executionImage       string
	executionService     string
	executionEgress      []networkingv1.NetworkPolicyEgressRule
	executionCPURequest  string
	generationCPURequest string
	pidLimitMode         string
	workerNodeSelector   map[string]string
	executionPIDsLimit   int
	generationPIDsLimit  int
	requestPinnedSource  bool
	sourceCAConfigMap    string
	workerTTLSeconds     int32
}

func loadProductionTestGenerationConfig(getenv func(string) string) (productionTestGenerationConfig, error) {
	var config productionTestGenerationConfig
	enabled := getenv("ATG_TESTGEN_ENABLED")
	if enabled == "" || enabled == "false" {
		return config, nil
	}
	if enabled != "true" || getenv("ATG_TESTGEN_ALLOW_MODEL_CALLS") != "true" {
		return config, errors.New("test generation requires explicit enablement and model-call authorization")
	}
	config.enabled = true
	config.profileFile = getenv("ATG_TESTGEN_PROFILE_FILE")
	config.policyFile = getenv("ATG_TESTGEN_POLICY_FILE")
	config.qualityApprovalFile = getenv("ATG_TESTGEN_QUALITY_PROFILE_APPROVAL_FILE")
	config.qualityApproval = config.qualityApprovalFile != ""
	config.bearerToken = getenv("ATG_TESTGEN_BEARER_TOKEN")
	config.generationImage = getenv("ATG_TESTGEN_GENERATION_IMAGE")
	config.generationService = getenv("ATG_TESTGEN_GENERATION_SERVICE_ACCOUNT")
	config.generationCredential = getenv("ATG_TESTGEN_MODEL_CREDENTIAL_SECRET")
	config.generationKey = getenv("ATG_TESTGEN_MODEL_CREDENTIAL_KEY")
	config.executionImage = getenv("ATG_TESTGEN_EXECUTION_IMAGE")
	config.executionService = getenv("ATG_TESTGEN_EXECUTION_SERVICE_ACCOUNT")
	config.executionCPURequest = getenv("ATG_TESTGEN_EXECUTION_CPU_REQUEST")
	config.generationCPURequest = getenv("ATG_TESTGEN_GENERATION_CPU_REQUEST")
	config.pidLimitMode = getenv("ATG_TESTGEN_PID_LIMIT_MODE")
	var err error
	if raw := getenv("ATG_TESTGEN_WORKER_NODE_SELECTOR_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &config.workerNodeSelector); err != nil {
			return productionTestGenerationConfig{}, errors.New("ATG_TESTGEN_WORKER_NODE_SELECTOR_JSON must be a JSON label map")
		}
	}
	if config.executionCPURequest == "" {
		config.executionCPURequest = "500m"
	}
	if config.generationCPURequest == "" {
		config.generationCPURequest = "250m"
	}
	config.executionPIDsLimit, err = strconv.Atoi(getenv("ATG_TESTGEN_EXECUTION_PIDS_LIMIT"))
	if err != nil || config.executionPIDsLimit < 1 || config.executionPIDsLimit > 32768 {
		return productionTestGenerationConfig{}, errors.New("ATG_TESTGEN_EXECUTION_PIDS_LIMIT must be a bounded positive integer")
	}
	config.generationPIDsLimit, err = strconv.Atoi(getenv("ATG_TESTGEN_GENERATION_PIDS_LIMIT"))
	if err != nil || config.generationPIDsLimit < 1 || config.generationPIDsLimit > 32768 {
		return productionTestGenerationConfig{}, errors.New("ATG_TESTGEN_GENERATION_PIDS_LIMIT must be a bounded positive integer")
	}
	if config.profileFile == "" || config.policyFile == "" ||
		len(config.bearerToken) < 24 || strings.ContainsAny(config.bearerToken, "\x00\r\n") ||
		!kubernetesName.MatchString(config.generationService) || !kubernetesName.MatchString(config.executionService) ||
		!credentialKey.MatchString(config.generationKey) || !kubernetesName.MatchString(config.generationCredential) ||
		config.pidLimitMode != kubeengine.PIDLimitModeCRIOLab || len(config.workerNodeSelector) == 0 ||
		!productionImage.MatchString(config.generationImage) || !productionImage.MatchString(config.executionImage) {
		return productionTestGenerationConfig{}, errors.New("test-generation worker, profile, policy, credential, caller, or PID enforcement configuration is incomplete")
	}
	config.maxAttempts = 2
	if raw := getenv("ATG_TESTGEN_MAX_ATTEMPTS"); raw != "" {
		config.maxAttempts, err = strconv.Atoi(raw)
		if err != nil || config.maxAttempts < 1 || config.maxAttempts > testgenflow.DefaultMaxGenerationAttempts {
			return productionTestGenerationConfig{}, errors.New("ATG_TESTGEN_MAX_ATTEMPTS is outside the supported range")
		}
	}
	config.reviewTTL, err = durationSetting(getenv("ATG_TESTGEN_REVIEW_TTL"), time.Hour)
	if err != nil || config.reviewTTL < time.Minute || config.reviewTTL > 24*time.Hour {
		return productionTestGenerationConfig{}, errors.New("ATG_TESTGEN_REVIEW_TTL must be between one minute and one day")
	}
	config.reviewerID = getenv("ATG_TESTGEN_REVIEWER_ID")
	config.reviewerRole = getenv("ATG_TESTGEN_REVIEWER_ROLE")
	config.reviewAuthorization = getenv("ATG_TESTGEN_REVIEW_AUTHORIZATION_REF")
	config.reviewGateMode = getenv("ATG_TESTGEN_REVIEW_GATE_MODE")
	config.callerID = getenv("ATG_TESTGEN_CALLER_ID")
	config.callerRole = getenv("ATG_TESTGEN_CALLER_ROLE")
	config.callerAuthorization = getenv("ATG_TESTGEN_CALLER_AUTHORIZATION_REF")
	if config.reviewerID == "" || config.reviewerRole == "" || config.reviewAuthorization == "" ||
		config.callerID == "" || config.callerRole != "execution-operator" || config.callerAuthorization == "" ||
		(config.reviewGateMode != "automatic" && config.reviewGateMode != "manual") {
		return productionTestGenerationConfig{}, errors.New("test-generation caller/reviewer attribution or gate mode is incomplete")
	}
	config.admissionPrincipal = testgenflow.AdmissionPrincipal{
		RequesterID: getenv("ATG_TESTGEN_ADMISSION_REQUESTER_ID"), TenantID: getenv("ATG_TESTGEN_ADMISSION_TENANT_ID"),
		AuthorizationRef: getenv("ATG_TESTGEN_ADMISSION_AUTHORIZATION_REF"),
	}
	if !config.admissionPrincipal.Valid() {
		return productionTestGenerationConfig{}, errors.New("test-generation requires a complete admitted requester identity")
	}
	config.executionEgress, err = decodeProductionEgress(getenv("ATG_TESTGEN_EXECUTION_EGRESS_RULES_JSON"))
	if err != nil || kubejob.ValidatePreparationEgress(config.executionEgress) != nil {
		return productionTestGenerationConfig{}, errors.New("test-generation execution egress must be explicit and restricted")
	}
	config.generationEgress, err = decodeProductionEgress(getenv("ATG_TESTGEN_MODEL_EGRESS_RULES_JSON"))
	if err != nil || kubejob.ValidatePreparationEgress(config.generationEgress) != nil {
		return productionTestGenerationConfig{}, errors.New("test-generation model egress must be explicit and restricted")
	}
	switch getenv("ATG_TESTGEN_REQUEST_PINNED_SOURCE") {
	case "":
		config.requestPinnedSource = false
	case "true":
		config.requestPinnedSource = true
	default:
		return productionTestGenerationConfig{}, errors.New("ATG_TESTGEN_REQUEST_PINNED_SOURCE must be \"true\" when set")
	}
	config.sourceCAConfigMap = getenv("ATG_TESTGEN_SOURCE_CA_CONFIG_MAP")
	if config.sourceCAConfigMap != "" && !kubernetesName.MatchString(config.sourceCAConfigMap) {
		return productionTestGenerationConfig{}, errors.New("ATG_TESTGEN_SOURCE_CA_CONFIG_MAP must be a Kubernetes config map name")
	}
	switch raw := strings.TrimSpace(getenv("ATG_WORKER_TTL_SECONDS")); raw {
	case "":
		// Default: finished worker Jobs are reclaimed after one hour so test
		// runs do not accumulate dead pods; 0 disables the TTL explicitly.
		config.workerTTLSeconds = 3600
	default:
		parsed, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || parsed < 0 || (parsed > 0 && parsed < 60) {
			return productionTestGenerationConfig{}, errors.New("ATG_WORKER_TTL_SECONDS must be zero or at least 60")
		}
		config.workerTTLSeconds = int32(parsed)
	}
	return config, nil
}

func newProductionTestGeneration(ctx context.Context, getenv func(string) string, config productionTestGenerationConfig,
	database *postgres.Store, objects artifact.Store, connection *rest.Config, kubeClient kubernetes.Interface) (*application.Service, *httpapi.ExecutionAPI, string, error) {
	if !config.enabled {
		return nil, nil, "", nil
	}
	profile, err := localworker.LoadProfile(config.profileFile)
	if err != nil || profile.GenerationAdapter != localworker.JavaJUnitGenerationAdapter {
		return nil, nil, "", errors.New("test-generation profile is invalid or lacks the Java/JUnit contract")
	}
	if profile.Sandbox.PIDs != config.executionPIDsLimit {
		return nil, nil, "", errors.New("test-generation execution PID limit does not match the loaded profile")
	}
	policy, err := agentworker.LoadPolicy(config.policyFile)
	if err != nil {
		return nil, nil, "", errors.New("test-generation policy is invalid")
	}
	phaseAdapter := javajunit.Adapter{}
	contextMode, err := generationContextMode(profile, policy)
	if err != nil {
		return nil, nil, "", err
	}
	mavenRunner, err := kubeengine.New(kubeengine.Config{
		RESTConfig: connection, Client: kubeClient, Namespace: getenv("ATG_NAMESPACE"), ServiceAccount: config.executionService,
		Image: config.executionImage, WorkerLabel: profile.WorkerRecipe, RequiredSCC: getenv("ATG_REQUIRED_SCC"),
		Egress: config.executionEgress, PodPIDsLimit: profile.Sandbox.PIDs,
		PIDLimitMode: config.pidLimitMode, NodeSelector: config.workerNodeSelector, SourceCAConfigMap: config.sourceCAConfigMap,
		WorkerTTLSeconds: config.workerTTLSeconds,
		MaxMemory:        fmt.Sprintf("%dMi", profile.Sandbox.MemoryMiB), MaxCPU: strconv.Itoa(profile.Sandbox.CPUs), CPURequest: config.executionCPURequest,
		MaxWork: fmt.Sprintf("%dMi", profile.Sandbox.WorkspaceMiB), MaxTemp: fmt.Sprintf("%dMi", profile.Sandbox.TemporaryMiB),
	}, nil)
	if err != nil {
		return nil, nil, "", fmt.Errorf("configure Kubernetes Maven worker: %w", err)
	}
	if config.requestPinnedSource && profile.ExecutionPair != nil {
		return nil, nil, "", errors.New("request-pinned source requires a single-revision execution profile")
	}
	worker, err := localworker.New(localworker.Config{
		Engine: "kubernetes", Runner: mavenRunner.Run, Image: config.executionImage, Profile: profile, Artifacts: objects,
		RequestPinnedSource: config.requestPinnedSource,
	})
	if err != nil {
		return nil, nil, "", fmt.Errorf("configure test-generation execution worker: %w", err)
	}
	if err := worker.Ready(ctx); err != nil {
		return nil, nil, "", fmt.Errorf("test-generation execution worker probe failed: %w", err)
	}
	generationRunner, err := kubeengine.New(kubeengine.Config{
		RESTConfig: connection, Client: kubeClient, Namespace: getenv("ATG_NAMESPACE"), ServiceAccount: config.generationService,
		Image: config.generationImage, WorkerLabel: "generation-v8", WorkerHarness: policy.Harness, RequiredSCC: getenv("ATG_REQUIRED_SCC"),
		Egress: config.generationEgress, ModelCredentialSecret: config.generationCredential, ModelCredentialKey: config.generationKey,
		PIDLimitMode: config.pidLimitMode, NodeSelector: config.workerNodeSelector,
		PodPIDsLimit: config.generationPIDsLimit, MaxMemory: "1Gi", MaxCPU: "1", CPURequest: config.generationCPURequest, MaxWork: "64Mi", MaxTemp: "16Mi",
		WorkerTTLSeconds: config.workerTTLSeconds,
	}, nil)
	if err != nil {
		return nil, nil, "", fmt.Errorf("configure Kubernetes generation worker: %w", err)
	}
	generation, err := agentworker.New(agentworker.Config{
		Runner: generationRunner.Run, Image: config.generationImage, OutputAdapterID: profile.GenerationAdapter,
		Policy: policy, PhaseOutput: phaseAdapter, Artifacts: objects, SourceEvidence: worker.RunEvidence,
		CredentialMounted: true, AllowModelCalls: true, RequestPinnedSource: config.requestPinnedSource,
	})
	if err != nil {
		return nil, nil, "", fmt.Errorf("configure Kubernetes model worker: %w", err)
	}
	if err := generation.Ready(ctx); err != nil {
		return nil, nil, "", fmt.Errorf("test-generation model worker probe failed: %w", err)
	}
	qualityPrincipal := httpapi.Principal{
		Identity: execution.Identity{Kind: "service", ID: config.callerID},
		Role:     config.callerRole, AuthorizationRef: config.callerAuthorization,
	}
	qualityAPI := newStaticQualityAPI(database, objects, config.bearerToken, qualityPrincipal)
	var flow application.QualityFlowAdapter
	if config.qualityApproval {
		if profile.ExecutionPair == nil {
			return nil, nil, "", errors.New("a profile quality approval requires a differential execution pair")
		}
		qualityApproval, err := loadLocalQualityApproval(config.qualityApprovalFile, worker.ProfileDigest(), true, true)
		if err != nil {
			return nil, nil, "", fmt.Errorf("test-generation differential profile approval is invalid: %w", err)
		}
		if qualityApproval == nil {
			return nil, nil, "", errors.New("test-generation differential profile approval was not loaded")
		}
		flow, err = javajunit.NewQualityFlow(javajunit.QualityFlowConfig{
			Repository: database, Artifacts: objects, Worker: worker, Profile: profile, Generation: generation,
			PlanDecoder: phaseAdapter, ProfileApproval: *qualityApproval, ExecutionAPI: qualityAPI,
			MaxTestArtifactBytes: localworker.MaxTestArtifactBytes,
		})
		if err != nil {
			return nil, nil, "", fmt.Errorf("configure test-generation quality projection: %w", err)
		}
	}
	apiConfig := httpapi.TestGenerationConfig{
		BearerToken: config.bearerToken, RepositoryURL: profile.RepositoryURL, PinnedRevision: profile.Commit,
		RequestPinnedSource: config.requestPinnedSource,
		DefaultBaseBranch:   getenv("ATG_TESTGEN_BASE_BRANCH"), Subdirectory: profile.Subdirectory,
		ProfileID: profile.ID, ProfileVersion: profile.Version, ProfileDigest: worker.ProfileDigest(),
		MaxAttempts: config.maxAttempts, InputMode: testgenflow.InputModeModelGeneration,
		CompletionMode: testgenflow.CompletionModePatchOnly, GenerationPolicyDigest: generation.PolicyDigest(),
		GenerationContextMode: contextMode, ReviewerID: config.reviewerID, ReviewerRole: config.reviewerRole,
		ReviewAuthorizationRef: config.reviewAuthorization, ReviewGateMode: config.reviewGateMode,
		AdmissionPrincipal: config.admissionPrincipal,
	}
	if apiConfig.DefaultBaseBranch == "" {
		apiConfig.DefaultBaseBranch = "main"
	}
	service, err := application.New(application.Config{
		Repository: database, Worker: worker, Artifacts: objects, API: apiConfig,
		ValidateTestArtifact: phaseAdapter.ValidateTestArtifact, MaxTestArtifactBytes: localworker.MaxTestArtifactBytes,
		Generation: generation, GenerationAdapter: phaseAdapter, AllowModelCalls: true, ReviewTTL: config.reviewTTL,
		QualityAPI: qualityAPI, QualityFlow: flow,
	})
	if err != nil {
		return nil, nil, "", fmt.Errorf("compose test-generation application: %w", err)
	}
	return service, qualityAPI, config.bearerToken, nil
}

func generationContextMode(profile localworker.Profile, policy agentworker.Policy) (string, error) {
	if policy.SchemaVersion == "2" && profile.ContextDiscovery != nil && len(policy.ContextPaths) == 0 {
		return testgenflow.ContextModeProfileDiscovery, nil
	}
	if policy.SchemaVersion == "1" && profile.ContextDiscovery == nil && len(policy.ContextPaths) > 0 {
		return "", nil
	}
	return "", errors.New("test-generation policy and profile context modes do not match")
}
