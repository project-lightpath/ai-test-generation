package kubejob

import (
	"fmt"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// PreparationJob renders a standalone Job that only stages approved tests. The
// caller supplies a fresh, attempt-exclusive PVC writable under the worker SCC,
// and enforces network access to only the approved source and artifact endpoints.
// The Job neither runs test commands nor produces execution evidence.
func PreparationJob(config Config, request provider.SubmitRequest, executionImage, workspaceClaim string) (*batchv1.Job, error) {
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	if request.KnownJob.ID != "" || !pinnedImage.MatchString(executionImage) || workspaceClaim == "" || len(validation.IsDNS1123Subdomain(workspaceClaim)) != 0 {
		return nil, fmt.Errorf("%w: preparation requires a new dispatch, pinned execution image and workspace claim", provider.ErrInvalidSubmission)
	}
	job, err := (&Verifier{config: config}).job(request)
	if err != nil {
		return nil, err
	}
	job.Name = "atg-prep-" + strings.TrimPrefix(job.Name, "atg-inputs-")
	job.TypeMeta.APIVersion, job.TypeMeta.Kind = "batch/v1", "Job"
	job.Spec.Template.Labels = map[string]string{"atg.lightpath.io/preparation-job": job.Name}
	job.Spec.ActiveDeadlineSeconds = new(int64(150))
	pod := &job.Spec.Template.Spec
	pod.EnableServiceLinks = new(false)
	const workspace = "/work"
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "workspace", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: workspaceClaim},
	}})
	container := &pod.Containers[0]
	container.Name = "prepare-workspace"
	container.Args = append(container.Args, "-prepare-workspace", workspace)
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "workspace", MountPath: workspace})
	_, digest, _ := strings.Cut(executionImage, "@")
	container.Env = append(container.Env, corev1.EnvVar{Name: "ATG_WORKER_EXECUTION_IMAGE_DIGEST", Value: digest})
	container.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")},
	}
	return job, nil
}
