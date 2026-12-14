package kubejob

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

func TestPreparationJobPinsImagesAndUsesAttemptWorkspace(t *testing.T) {
	config, request := verifierFixture()
	config.RequiredSCC, config.CredentialsSecret, config.CAConfigMap = "restricted-v2", "read-inputs", "s3-ca"
	digest := "sha256:" + strings.Repeat("e", 64)
	executionImage := "example.invalid/maven@" + digest
	job, err := PreparationJob(config, request, executionImage, "attempt-workspace")
	if err != nil {
		t.Fatal(err)
	}
	if job.APIVersion != "batch/v1" || job.Kind != "Job" || !strings.HasPrefix(job.Name, "atg-prep-") ||
		job.Spec.Template.Annotations[requiredSCCAnnotation] != "restricted-v2" || *job.Spec.BackoffLimit != 0 || job.Spec.TTLSecondsAfterFinished != nil {
		t.Fatalf("unexpected preparation metadata or lifecycle: %+v", job)
	}
	pod := job.Spec.Template.Spec
	if len(pod.Containers) != 1 || len(pod.InitContainers) != 0 || *pod.AutomountServiceAccountToken || *pod.EnableServiceLinks || pod.ServiceAccountName != config.ServiceAccount {
		t.Fatalf("unexpected Pod: %+v", pod)
	}
	container := pod.Containers[0]
	if container.Name != "prepare-workspace" || container.Image != config.Image || !*container.SecurityContext.ReadOnlyRootFilesystem || len(container.Args) != 6 ||
		container.Args[4] != "-prepare-workspace" || container.Args[5] != "/work" {
		t.Fatalf("unexpected preparation command or image: %+v", container)
	}
	var sent provider.SubmitRequest
	if err := json.Unmarshal([]byte(container.Args[1]), &sent); err != nil || sent != request {
		t.Fatalf("dispatch differs: %+v, %v", sent, err)
	}
	if len(pod.Volumes) != 2 || pod.Volumes[1].PersistentVolumeClaim == nil || pod.Volumes[1].PersistentVolumeClaim.ClaimName != "attempt-workspace" ||
		len(container.VolumeMounts) != 2 || container.VolumeMounts[1].Name != "workspace" || container.VolumeMounts[1].MountPath != "/work" {
		t.Fatal("missing attempt PVC binding")
	}
	env := container.Env[len(container.Env)-1]
	if env.Name != "ATG_WORKER_EXECUTION_IMAGE_DIGEST" || env.Value != digest {
		t.Fatalf("execution image binding = %+v", env)
	}
	if _, err := PreparationJob(config, request, "example.invalid/maven:latest", "attempt-workspace"); !errors.Is(err, provider.ErrInvalidSubmission) {
		t.Fatalf("mutable execution image accepted: %v", err)
	}
	if _, err := PreparationJob(config, request, executionImage, "../other"); !errors.Is(err, provider.ErrInvalidSubmission) {
		t.Fatalf("invalid PVC name accepted: %v", err)
	}
}
