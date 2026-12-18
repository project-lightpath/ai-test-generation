package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider/kubeengine"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func generationConfigValues() map[string]string {
	return map[string]string{
		"ATG_TESTGEN_ENABLED":                       "true",
		"ATG_TESTGEN_ALLOW_MODEL_CALLS":             "true",
		"ATG_TESTGEN_PROFILE_FILE":                  "/etc/atg/profile.json",
		"ATG_TESTGEN_POLICY_FILE":                   "/etc/atg/policy.json",
		"ATG_TESTGEN_QUALITY_PROFILE_APPROVAL_FILE": "/etc/atg/profile-approval.json",
		"ATG_TESTGEN_BEARER_TOKEN":                  strings.Repeat("x", 32),
		"ATG_TESTGEN_GENERATION_IMAGE":              "quay.io/example/generation@sha256:" + strings.Repeat("a", 64),
		"ATG_TESTGEN_GENERATION_SERVICE_ACCOUNT":    "atg-generation-worker",
		"ATG_TESTGEN_MODEL_CREDENTIAL_SECRET":       "atg-model-credentials",
		"ATG_TESTGEN_MODEL_CREDENTIAL_KEY":          "credential",
		"ATG_TESTGEN_EXECUTION_IMAGE":               "quay.io/example/maven@sha256:" + strings.Repeat("b", 64),
		"ATG_TESTGEN_EXECUTION_SERVICE_ACCOUNT":     "atg-maven-worker",
		"ATG_TESTGEN_REVIEWER_ID":                   "atg-automatic-reviewer",
		"ATG_TESTGEN_REVIEWER_ROLE":                 "reviewer",
		"ATG_TESTGEN_REVIEW_AUTHORIZATION_REF":      "lab-review-policy-v1",
		"ATG_TESTGEN_REVIEW_GATE_MODE":              "automatic",
		"ATG_TESTGEN_CALLER_ID":                     "lab-verifier",
		"ATG_TESTGEN_CALLER_ROLE":                   "execution-operator",
		"ATG_TESTGEN_CALLER_AUTHORIZATION_REF":      "lab-verifier-policy-v1",
		"ATG_TESTGEN_ADMISSION_REQUESTER_ID":        "lab-demo-service",
		"ATG_TESTGEN_ADMISSION_TENANT_ID":           "lab-demo",
		"ATG_TESTGEN_ADMISSION_AUTHORIZATION_REF":   "lab-admission-policy-v1",
		"ATG_TESTGEN_EXECUTION_EGRESS_RULES_JSON":   `[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openshift-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]},{"to":[{"ipBlock":{"cidr":"198.51.100.0/24"}}],"ports":[{"protocol":"TCP","port":443}]}]`,
		"ATG_TESTGEN_MODEL_EGRESS_RULES_JSON":       `[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openshift-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]},{"to":[{"ipBlock":{"cidr":"203.0.113.0/24"}}],"ports":[{"protocol":"TCP","port":443}]}]`,
		"ATG_TESTGEN_EXECUTION_CPU_REQUEST":         "500m",
		"ATG_TESTGEN_GENERATION_CPU_REQUEST":        "250m",
		"ATG_TESTGEN_PID_LIMIT_MODE":                kubeengine.PIDLimitModeCRIOLab,
		"ATG_TESTGEN_WORKER_NODE_SELECTOR_JSON":     `{"node-role.kubernetes.io/atg-worker":""}`,
		"ATG_TESTGEN_EXECUTION_PIDS_LIMIT":          "256",
		"ATG_TESTGEN_GENERATION_PIDS_LIMIT":         "128",
	}
}

func TestProductionTestGenerationRequiresExplicitLiveAuthorization(t *testing.T) {
	if config, err := loadProductionTestGenerationConfig(func(string) string { return "" }); err != nil || config.enabled {
		t.Fatalf("disabled generation config = %#v, %v", config, err)
	}
	values := generationConfigValues()
	values["ATG_TESTGEN_ALLOW_MODEL_CALLS"] = "false"
	if _, err := loadProductionTestGenerationConfig(func(key string) string { return values[key] }); err == nil {
		t.Fatal("test-generation enablement authorized model calls implicitly")
	}
}

func TestLoadProductionTestGenerationConfigRequiresBoundedProfileAndEgress(t *testing.T) {
	values := generationConfigValues()
	config, err := loadProductionTestGenerationConfig(func(key string) string { return values[key] })
	if err != nil {
		t.Fatalf("load valid test-generation configuration: %v", err)
	}
	if !config.enabled || config.reviewGateMode != "automatic" || config.maxAttempts != 2 || len(config.generationEgress) != 2 || len(config.executionEgress) != 2 || config.executionCPURequest != "500m" || config.generationCPURequest != "250m" || config.pidLimitMode != kubeengine.PIDLimitModeCRIOLab || config.workerNodeSelector["node-role.kubernetes.io/atg-worker"] != "" || config.executionPIDsLimit != 256 || config.generationPIDsLimit != 128 {
		t.Fatalf("test-generation configuration not resolved: %#v", config)
	}
	delete(values, "ATG_TESTGEN_QUALITY_PROFILE_APPROVAL_FILE")
	config, err = loadProductionTestGenerationConfig(func(key string) string { return values[key] })
	if err != nil || config.qualityApproval {
		t.Fatalf("optional quality profile approval = %#v, %v", config, err)
	}
	values["ATG_TESTGEN_MODEL_EGRESS_RULES_JSON"] = `[{"to":[{"ipBlock":{"cidr":"0.0.0.0/0"}}],"ports":[{"protocol":"TCP","port":443}]}]`
	if _, err := loadProductionTestGenerationConfig(func(key string) string { return values[key] }); err == nil {
		t.Fatal("unrestricted model egress was accepted")
	}
	values = generationConfigValues()
	values["ATG_TESTGEN_REVIEW_GATE_MODE"] = "implicit"
	if _, err := loadProductionTestGenerationConfig(func(key string) string { return values[key] }); err == nil {
		t.Fatal("unsupported review mode was accepted")
	}
	values = generationConfigValues()
	delete(values, "ATG_TESTGEN_WORKER_NODE_SELECTOR_JSON")
	if _, err := loadProductionTestGenerationConfig(func(key string) string { return values[key] }); err == nil {
		t.Fatal("worker configuration without an enforced-node selector was accepted")
	}
	values = generationConfigValues()
	values["ATG_TESTGEN_WORKER_NODE_SELECTOR_JSON"] = `[]`
	if _, err := loadProductionTestGenerationConfig(func(key string) string { return values[key] }); err == nil {
		t.Fatal("non-map worker node selector was accepted")
	}
	values = generationConfigValues()
	values["ATG_TESTGEN_GENERATION_PIDS_LIMIT"] = "0"
	if _, err := loadProductionTestGenerationConfig(func(key string) string { return values[key] }); err == nil {
		t.Fatal("unbounded generation PID limit was accepted")
	}
}

func TestFirstCreditCheckProfileSupportsProductionGenerationContract(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	profile, err := localworker.LoadProfile(filepath.Join(root, "workers/java17-maven/profile-quality-credit-check-online.json"))
	if err != nil {
		t.Fatalf("load creditcheck profile: %v", err)
	}
	policy, err := agentworker.LoadPolicy(filepath.Join(root, "workers/generation/policy-pydantic.example.json"))
	if err != nil {
		t.Fatalf("load Pydantic policy: %v", err)
	}
	if profile.ExecutionPair == nil || profile.ContextDiscovery == nil || profile.GenerationAdapter != localworker.JavaJUnitGenerationAdapter ||
		policy.SchemaVersion != "2" || policy.Harness != "pydantic_ai" || len(policy.ContextPaths) != 0 {
		t.Fatalf("first scenario profile/policy do not match the lab composition: profile=%#v policy=%#v", profile, policy)
	}
	mode, err := generationContextMode(profile, policy)
	if err != nil || mode != testgenflow.ContextModeProfileDiscovery {
		t.Fatalf("creditcheck generation context mode = %q, %v", mode, err)
	}
	config, err := loadProductionTestGenerationConfig(func(key string) string { return generationConfigValues()[key] })
	if err != nil {
		t.Fatalf("load generation config for profile consistency check: %v", err)
	}
	config.profileFile = filepath.Join(root, "workers/java17-maven/profile-quality-credit-check-online.json")
	config.policyFile = filepath.Join(root, "workers/generation/policy-pydantic.example.json")
	config.executionPIDsLimit--
	if _, _, _, err := newProductionTestGeneration(t.Context(), func(string) string { return "" }, config, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched profile PID limit error = %v", err)
	}

	singleRevision, err := localworker.LoadProfile(filepath.Join(root, "workers/java17-maven/profile-unit-online.json"))
	if err != nil {
		t.Fatalf("load single-revision unit profile: %v", err)
	}
	if singleRevision.ExecutionPair != nil || singleRevision.GenerationAdapter != localworker.JavaJUnitGenerationAdapter {
		t.Fatalf("single-revision scenario profile is invalid: %#v", singleRevision)
	}
	mode, err = generationContextMode(singleRevision, policy)
	if err != nil || mode != testgenflow.ContextModeProfileDiscovery {
		t.Fatalf("single-revision generation context mode = %q, %v", mode, err)
	}
	mode, err = generationContextMode(localworker.Profile{}, agentworker.Policy{SchemaVersion: "1", ContextPaths: []string{"src/main/java/example/Service.java"}})
	if err != nil || mode != "" {
		t.Fatalf("policy-path generation context mode = %q, %v", mode, err)
	}
}
