package tekton

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

func TestRenderTaskRunAndPipelineRunAgainstPinnedV1Fixtures(t *testing.T) {
	tests := []struct {
		name           string
		kind           RunKind
		ref            string
		definitionKind string
		file           string
	}{
		{name: "taskrun", kind: TaskRunKind, ref: "atg-worker", definitionKind: "task", file: "taskrun-v1.spec.json"},
		{name: "pipelinerun", kind: PipelineRunKind, ref: "atg-worker-pipeline", definitionKind: "pipeline", file: "pipelinerun-v1.spec.json"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := validConfig(test.kind, test.ref)
			resource, err := Render(config, validRequest())
			if err != nil {
				t.Fatalf("render resource: %v", err)
			}
			fixture, err := os.ReadFile(filepath.Join("testdata", test.file))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			var expectedSpec, actualSpec any
			if err := json.Unmarshal(fixture, &expectedSpec); err != nil {
				t.Fatalf("decode fixture: %v", err)
			}
			if err := json.Unmarshal(resource.Spec, &actualSpec); err != nil {
				t.Fatalf("decode rendered spec: %v", err)
			}
			if !reflect.DeepEqual(actualSpec, expectedSpec) {
				t.Fatalf("rendered spec = %#v, want fixture %#v", actualSpec, expectedSpec)
			}
			if resource.APIVersion != APIVersion || resource.Kind != test.kind || resource.Metadata.Namespace != config.Namespace {
				t.Fatalf("resource identity = %#v", resource)
			}
			var rendered map[string]any
			if err := json.Unmarshal(resource.Spec, &rendered); err != nil {
				t.Fatal(err)
			}
			refKey := "taskRef"
			if test.kind == PipelineRunKind {
				refKey = "pipelineRef"
			}
			ref := rendered[refKey].(map[string]any)
			if ref["resolver"] != "bundles" {
				t.Fatalf("definition reference is not bundle-resolved: %#v", ref)
			}
			var podTemplate map[string]any
			if test.kind == PipelineRunKind {
				podTemplate = rendered["taskRunTemplate"].(map[string]any)["podTemplate"].(map[string]any)
			} else {
				podTemplate = rendered["podTemplate"].(map[string]any)
			}
			if podTemplate["automountServiceAccountToken"] != false ||
				!reflect.DeepEqual(podTemplate["nodeSelector"], map[string]any{"node-role.kubernetes.io/atg-worker": ""}) {
				t.Fatalf("worker PodTemplate is not isolated: %#v", podTemplate)
			}
			refParams := ref["params"].([]any)
			if len(refParams) != 3 || refParams[0].(map[string]any)["value"] != config.DefinitionBundle ||
				refParams[1].(map[string]any)["value"] != config.DefinitionName || refParams[2].(map[string]any)["value"] != test.definitionKind {
				t.Fatalf("definition bundle identity is not pinned: %#v", refParams)
			}
			if resource.Metadata.Annotations["atg-task-id"] != "task-1" || resource.Metadata.Annotations["atg-attempt-id"] != "attempt-1" || resource.Metadata.Annotations["atg-task-spec-digest"] != validRequest().TaskSpecDigest {
				t.Fatalf("submission identity annotations = %#v", resource.Metadata.Annotations)
			}
			for _, name := range config.PIDContainerNames {
				if got := resource.Metadata.Annotations["io.kubernetes.cri-o.UnifiedCgroup."+name]; got != "pids.max=256" {
					t.Fatalf("PID annotation for %q = %q", name, got)
				}
			}
			if resource.Metadata.Annotations["atg.lightpath.io/crio-worker-pids-v1"] != "enabled" {
				t.Fatal("CRI-O worker PID activation annotation missing from TaskRun metadata")
			}
			if strings.Contains(resource.Metadata.Name, validRequest().SubmissionToken) {
				t.Fatalf("resource name exposed raw submission token %q", resource.Metadata.Name)
			}
			first, err := Marshal(resource)
			if err != nil {
				t.Fatal(err)
			}
			repeated, err := Render(config, validRequest())
			if err != nil {
				t.Fatal(err)
			}
			second, err := Marshal(repeated)
			if err != nil || !bytes.Equal(first, second) {
				t.Fatalf("render is not deterministic: err=%v first=%s second=%s", err, first, second)
			}
		})
	}
}

func TestRenderRejectsUnsupportedOrUnsafeProviderConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config, *provider.SubmitRequest)
	}{
		{name: "native retry", mutate: func(config *Config, _ *provider.SubmitRequest) { config.NativeRetries = 1 }},
		{name: "unbounded workspace", mutate: func(config *Config, _ *provider.SubmitRequest) { config.WorkspaceSizeLimit = "" }},
		{name: "unpinned worker definition", mutate: func(config *Config, _ *provider.SubmitRequest) { config.DefinitionDigest = "" }},
		{name: "missing definition bundle", mutate: func(config *Config, _ *provider.SubmitRequest) { config.DefinitionBundle = "" }},
		{name: "mutable definition tag", mutate: func(config *Config, _ *provider.SubmitRequest) {
			config.DefinitionBundle = "quay.io/project-lightpath/atg-worker-bundle:latest"
		}},
		{name: "bundle digest mismatch", mutate: func(config *Config, _ *provider.SubmitRequest) {
			config.DefinitionBundle = "quay.io/project-lightpath/atg-worker-bundle@sha256:" + strings.Repeat("e", 64)
		}},
		{name: "missing worker node selector", mutate: func(config *Config, _ *provider.SubmitRequest) { config.WorkerNodeSelector = nil }},
		{name: "unbounded worker pid count", mutate: func(config *Config, _ *provider.SubmitRequest) { config.WorkerPIDsLimit = 0 }},
		{name: "missing Tekton prepare container", mutate: func(config *Config, _ *provider.SubmitRequest) { config.PIDContainerNames = []string{"step-checkout"} }},
		{name: "missing Tekton step container", mutate: func(config *Config, _ *provider.SubmitRequest) { config.PIDContainerNames = []string{"prepare"} }},
		{name: "duplicate Tekton container annotation", mutate: func(config *Config, _ *provider.SubmitRequest) {
			config.PIDContainerNames = append(config.PIDContainerNames, "step-checkout")
		}},
		{name: "unsupported Tekton container name", mutate: func(config *Config, _ *provider.SubmitRequest) {
			config.PIDContainerNames = append(config.PIDContainerNames, "sidecar-helper")
		}},
		{name: "invalid timeout", mutate: func(config *Config, _ *provider.SubmitRequest) { config.TimeoutSeconds = 0 }},
		{name: "unvalidated reference name", mutate: func(config *Config, _ *provider.SubmitRequest) { config.DefinitionName = "../worker" }},
		{name: "invalid task digest", mutate: func(_ *Config, request *provider.SubmitRequest) { request.TaskSpecDigest = "sha256:short" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config, request := validConfig(TaskRunKind, "atg-worker"), validRequest()
			test.mutate(&config, &request)
			if _, err := Render(config, request); err == nil {
				t.Fatal("invalid configuration or identity was accepted")
			}
		})
	}
}

func TestRunCancellationRequestedRecognizesTektonV1Values(t *testing.T) {
	for _, status := range []string{
		"TaskRunCancelled", "TaskRunCancelledByUser", "TaskRunStopped",
		"PipelineRunCancelled", "PipelineRunCancelledByUser", "PipelineRunStopped",
	} {
		spec, err := json.Marshal(map[string]string{"status": status})
		if err != nil {
			t.Fatal(err)
		}
		if !runCancellationRequested(spec) {
			t.Errorf("Tekton spec status %q was not recognized as cancellation", status)
		}
	}
	if runCancellationRequested([]byte(`{"status":"Running"}`)) || runCancellationRequested([]byte(`not-json`)) {
		t.Fatal("non-cancellation or malformed spec was recognized as cancellation")
	}
}

func TestRenderBindsDifferentAttemptsToDifferentResources(t *testing.T) {
	config := validConfig(TaskRunKind, "atg-worker")
	first, err := Render(config, validRequest())
	if err != nil {
		t.Fatal(err)
	}
	request := validRequest()
	request.AttemptID = "attempt-2"
	request.SubmissionToken = submissionFixture(request.AttemptID)
	second, err := Render(config, request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Metadata.Name == second.Metadata.Name || first.Metadata.Annotations["atg-attempt-id"] == second.Metadata.Annotations["atg-attempt-id"] {
		t.Fatalf("distinct attempt identity reused resource: first %#v second %#v", first.Metadata, second.Metadata)
	}
}

func TestRenderedSpecDigestCanonicalizesNestedObjectsWithoutRoundingNumbers(t *testing.T) {
	tests := []struct {
		name   string
		first  string
		second string
		equal  bool
	}{
		{name: "recursive key ordering", first: `{"nested":{"a":[{"x":1,"y":{"p":2,"q":3}}],"b":true}}`, second: `{"nested":{"b":true,"a":[{"y":{"q":3,"p":2},"x":1}]}}`, equal: true},
		{name: "cancellation field", first: `{"nested":{"a":1}}`, second: `{"status":"Cancelled","nested":{"a":1}}`, equal: true},
		{name: "nested cancellation field", first: `{"nested":{"status":"Running"}}`, second: `{"nested":{"status":"Cancelled"}}`},
		{name: "changed nested value", first: `{"nested":{"a":[{"x":1}]}}`, second: `{"nested":{"a":[{"x":2}]}}`},
		{name: "large integer precision", first: `{"nested":{"number":9007199254740992}}`, second: `{"nested":{"number":9007199254740993}}`},
		{name: "decimal precision", first: `{"nested":{"number":0.123456789012345678901}}`, second: `{"nested":{"number":0.123456789012345678902}}`},
		{name: "large exponent", first: `{"nested":{"number":1e1000,"other":null}}`, second: `{"nested":{"other":null,"number":1e1000}}`, equal: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first, second := renderedSpecDigest([]byte(test.first)), renderedSpecDigest([]byte(test.second))
			if first == "" || second == "" || (first == second) != test.equal {
				t.Fatalf("digests=%q,%q equal=%t, want equal=%t", first, second, first == second, test.equal)
			}
		})
	}
}

func TestRenderedSpecDigestRejectsDuplicateKeysAndMalformedJSON(t *testing.T) {
	for _, spec := range []string{
		`{"taskRef":{},"taskRef":{}}`,
		`{"nested":{"name":"first","name":"second"}}`,
		`{"nested":[{"name":"same","\u006eame":"same"}]}`,
		`{"status":"Cancelled","status":"Running","nested":{}}`,
		`{"nested":[1,2}`, `{"nested":{}`, `{} {}`, `null`, `[]`,
	} {
		t.Run(spec, func(t *testing.T) {
			if digest := renderedSpecDigest([]byte(spec)); digest != "" {
				t.Fatalf("ambiguous or invalid spec has digest %q", digest)
			}
			expected, err := Render(validConfig(TaskRunKind, "atg-worker"), validRequest())
			if err != nil {
				t.Fatal(err)
			}
			actual := expected
			actual.Metadata.UID, actual.Metadata.ResourceVersion = "uid-1", "rv-1"
			actual.Spec = json.RawMessage(spec)
			if err := VerifyResourceIdentity(expected, actual); err == nil {
				t.Fatal("ambiguous or invalid spec identity accepted")
			}
		})
	}
}

func validConfig(kind RunKind, definition string) Config {
	return Config{
		Kind: kind, Namespace: "atg-test", DefinitionName: definition,
		DefinitionBundle:   "quay.io/project-lightpath/atg-worker-bundle@" + testDigest("d"),
		DefinitionDigest:   testDigest("d"),
		ServiceAccountName: "atg-worker", WorkspaceName: "repository",
		WorkerNodeSelector: map[string]string{"node-role.kubernetes.io/atg-worker": ""},
		WorkerPIDsLimit:    256,
		PIDContainerNames:  []string{"prepare", "place-scripts", "step-checkout"},
		WorkspaceSizeLimit: "8Gi", TimeoutSeconds: 2700,
	}
}

func validRequest() provider.SubmitRequest {
	return provider.SubmitRequest{
		SubmissionToken: submissionFixture("attempt-1"), TaskID: "task-1", AttemptID: "attempt-1",
		TaskSpecDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ProfileID:      "spring-profile", ProfileVersion: "1.0.0",
		ProfileDigest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
}

// Submission tokens in renderer tests identify attempts; they do not authenticate to Tekton.
func submissionFixture(attemptID string) string { return "submission-" + attemptID }

func testDigest(char string) string { return "sha256:" + strings.Repeat(char, 64) }
