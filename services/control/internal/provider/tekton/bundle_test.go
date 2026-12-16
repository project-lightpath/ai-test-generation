package tekton

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

var sourceBundleDigestPattern = regexp.MustCompile(`^quay\.io/rh-ee-tstetson/atg-control@sha256:[a-f0-9]{64}$`)

func TestSourceCheckoutTaskMatchesPinnedBundle(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("test source path unavailable")
	}
	repositoryRoot := filepath.Clean(filepath.Join(filepath.Dir(sourceFile), "..", "..", "..", "..", ".."))
	taskBytes, err := os.ReadFile(filepath.Join(repositoryRoot, "workers", "tekton", "tasks", "atg-source-checkout.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var task sourceCheckoutTask
	if err := unmarshalYAML(taskBytes, &task); err != nil {
		t.Fatal(err)
	}
	if task.APIVersion != "tekton.dev/v1" || task.Kind != "Task" || task.Metadata.Name != "atg-source-checkout" ||
		len(task.Spec.Steps) != 1 || task.Spec.Steps[0].Name != "checkout" || task.Spec.Steps[0].Image != "$(params.gitInitImage)" ||
		!task.Spec.Steps[0].SecurityContext.RunAsNonRoot || task.Spec.Steps[0].SecurityContext.AllowPrivilegeEscalation ||
		!strings.Contains(task.Spec.Steps[0].Script, `test "$resolved" = "$ATG_SOURCE_REVISION"`) {
		t.Fatalf("source checkout Task contract is incomplete: %#v", task)
	}
	if !hasTaskParam(task, "url") || !hasTaskParam(task, "revision") || !hasTaskParam(task, "gitInitImage") ||
		!hasTaskWorkspace(task, "output") || !hasTaskResult(task, "commit") {
		t.Fatalf("source checkout Task inputs or outputs are incomplete: %#v", task.Spec)
	}

	lockBytes, err := os.ReadFile(filepath.Join(repositoryRoot, "workers", "tekton", "bundle.lock.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var lock sourceBundleLock
	if err := unmarshalYAML(lockBytes, &lock); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(taskBytes)
	if lock.Task != task.Metadata.Name || lock.TKNVersion != "0.47.1" || !sourceBundleDigestPattern.MatchString(lock.Bundle) ||
		lock.TaskSHA256 != "sha256:"+hex.EncodeToString(digest[:]) {
		t.Fatalf("bundle lock does not bind the checked-in Task: %#v", lock)
	}
}

func unmarshalYAML(raw []byte, target any) error {
	data, err := utilyaml.ToJSON(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func hasTaskParam(task sourceCheckoutTask, name string) bool {
	for _, param := range task.Spec.Params {
		if param.Name == name {
			return true
		}
	}
	return false
}

func hasTaskWorkspace(task sourceCheckoutTask, name string) bool {
	for _, workspace := range task.Spec.Workspaces {
		if workspace.Name == name {
			return true
		}
	}
	return false
}

func hasTaskResult(task sourceCheckoutTask, name string) bool {
	for _, result := range task.Spec.Results {
		if result.Name == name {
			return true
		}
	}
	return false
}

type sourceBundleLock struct {
	Bundle     string `json:"bundle"`
	Task       string `json:"task"`
	Tag        string `json:"tag"`
	TKNVersion string `json:"tkn_version"`
	TaskSHA256 string `json:"task_sha256"`
}

type sourceCheckoutTask struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Params []struct {
			Name string `json:"name"`
		} `json:"params"`
		Workspaces []struct {
			Name string `json:"name"`
		} `json:"workspaces"`
		Results []struct {
			Name string `json:"name"`
		} `json:"results"`
		Steps []struct {
			Name            string `json:"name"`
			Image           string `json:"image"`
			Script          string `json:"script"`
			SecurityContext struct {
				AllowPrivilegeEscalation bool `json:"allowPrivilegeEscalation"`
				RunAsNonRoot             bool `json:"runAsNonRoot"`
			} `json:"securityContext"`
		} `json:"steps"`
	} `json:"spec"`
}
