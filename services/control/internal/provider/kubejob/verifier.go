// Package kubejob supports input-verification and workspace-preparation Jobs.
package kubejob

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const bindingAnnotation = "atg.lightpath.io/dispatch-sha256"
const verifierContainer = "verify-inputs"
const requiredSCCAnnotation = "openshift.io/required-scc"

var pinnedImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$`)

// Jobs is the namespace-scoped batch API used by the verifier.
type Jobs interface {
	Create(context.Context, *batchv1.Job, metav1.CreateOptions) (*batchv1.Job, error)
	Get(context.Context, string, metav1.GetOptions) (*batchv1.Job, error)
	Delete(context.Context, string, metav1.DeleteOptions) error
}

type Config struct {
	Image, ServiceAccount, Endpoint, Bucket, Region string
	// Optional namespace-local references. The secret has AWS_ACCESS_KEY_ID
	// and AWS_SECRET_ACCESS_KEY keys; the ConfigMap has a ca.crt key.
	CredentialsSecret, CAConfigMap string
	// RequiredSCC pins OpenShift admission policy without affecting plain Kubernetes.
	RequiredSCC string
}

type Verifier struct {
	jobs   Jobs
	config Config
}

func NewVerifier(jobs Jobs, config Config) (*Verifier, error) {
	if jobs == nil {
		return nil, fmt.Errorf("verifier requires a Job client")
	}
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	return &Verifier{jobs: jobs, config: config}, nil
}

func validateConfig(config Config) error {
	if config.RequiredSCC != "" && len(validation.IsDNS1123Subdomain(config.RequiredSCC)) != 0 {
		return fmt.Errorf("invalid required OpenShift SCC name")
	}
	endpoint, err := url.Parse(config.Endpoint)
	if !pinnedImage.MatchString(config.Image) || config.ServiceAccount == "" || config.Bucket == "" || config.Region == "" ||
		err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		(endpoint.EscapedPath() != "" && endpoint.EscapedPath() != "/") || strings.ContainsAny(config.Endpoint+config.Bucket+config.Region, "$") {
		return fmt.Errorf("verifier requires a digest-pinned image, service account, and S3 configuration")
	}
	return nil
}

type Phase string

const (
	Pending         Phase = "pending"
	Running         Phase = "running"
	AwaitingReceipt Phase = "awaiting_receipt"
	Failed          Phase = "failed"
	OutcomeUnknown  Phase = "outcome_unknown"
)

func (v *Verifier) Submit(ctx context.Context, request provider.SubmitRequest) (provider.JobRef, error) {
	want, err := v.job(request)
	if err != nil {
		return provider.JobRef{}, err
	}
	var got *batchv1.Job
	if request.KnownJob.ID == "" {
		got, err = v.jobs.Create(ctx, want, metav1.CreateOptions{})
		if !apierrors.IsAlreadyExists(err) {
			if err != nil {
				return provider.JobRef{}, err
			}
			return matchJob(want, got, request.KnownJob)
		}
	}
	got, err = v.jobs.Get(ctx, want.Name, metav1.GetOptions{})
	if err != nil {
		return provider.JobRef{}, err
	}
	return matchJob(want, got, request.KnownJob)
}

// Observe never creates a Job. Completion is not proof of a verified receipt.
func (v *Verifier) Observe(ctx context.Context, request provider.SubmitRequest) (provider.JobRef, Phase, error) {
	want, err := v.job(request)
	if err != nil {
		return provider.JobRef{}, "", err
	}
	got, err := v.jobs.Get(ctx, want.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return request.KnownJob, OutcomeUnknown, nil
	}
	if err != nil {
		return provider.JobRef{}, "", err
	}
	ref, err := matchJob(want, got, request.KnownJob)
	if err != nil {
		return provider.JobRef{}, "", err
	}
	phase := Pending
	if got.Status.Active > 0 {
		phase = Running
	}
	for _, condition := range got.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobFailed:
			return ref, Failed, nil
		case batchv1.JobComplete:
			phase = AwaitingReceipt
		}
	}
	return ref, phase, nil
}

func (v *Verifier) job(request provider.SubmitRequest) (*batchv1.Job, error) {
	if err := request.ValidateForDispatch(); err != nil {
		return nil, err
	}
	request.KnownJob = provider.JobRef{}
	envelope, err := json.Marshal(request)
	if err != nil || len(envelope) > provider.MaxDispatchEnvelopeBytes || strings.Contains(string(envelope), "$(") || strings.Contains(string(envelope), "$$") {
		return nil, fmt.Errorf("%w: unsupported verifier envelope", provider.ErrInvalidSubmission)
	}
	name := fmt.Sprintf("atg-inputs-%x", sha256.Sum256([]byte(request.SubmissionToken)))[:63]
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{bindingAnnotation: fmt.Sprintf("%x", sha256.Sum256(envelope))}},
		Spec: batchv1.JobSpec{BackoffLimit: new(int32), Completions: new(int32(1)), Parallelism: new(int32(1)), ActiveDeadlineSeconds: new(int64(120)),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever, ServiceAccountName: v.config.ServiceAccount,
				AutomountServiceAccountToken: new(false),
				SecurityContext:              &corev1.PodSecurityContext{RunAsNonRoot: new(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
				Containers: []corev1.Container{{Name: verifierContainer, Image: v.config.Image, Args: []string{"-request-json", string(envelope), "-receipt-file", corev1.TerminationMessagePathDefault},
					TerminationMessagePath: corev1.TerminationMessagePathDefault, TerminationMessagePolicy: corev1.TerminationMessageReadFile,
					Env:             []corev1.EnvVar{{Name: "ATG_WORKER_S3_ENDPOINT", Value: v.config.Endpoint}, {Name: "ATG_WORKER_S3_BUCKET", Value: v.config.Bucket}, {Name: "AWS_REGION", Value: v.config.Region}},
					SecurityContext: &corev1.SecurityContext{ReadOnlyRootFilesystem: new(true), AllowPrivilegeEscalation: new(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
					Resources:       corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("32Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("64Mi")}},
				}},
			}},
		},
	}
	if v.config.RequiredSCC != "" {
		job.Spec.Template.Annotations = map[string]string{requiredSCCAnnotation: v.config.RequiredSCC}
	}
	pod := &job.Spec.Template.Spec
	container := &pod.Containers[0]
	if v.config.CredentialsSecret != "" {
		for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
			container.Env = append(container.Env, corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: v.config.CredentialsSecret}, Key: key,
			}}})
		}
	}
	if v.config.CAConfigMap != "" {
		const mount = "/etc/atg-s3-ca"
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: "s3-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: v.config.CAConfigMap}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
		}}})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "s3-ca", MountPath: mount, ReadOnly: true})
		container.Env = append(container.Env, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: mount + "/ca.crt"})
	}
	return job, nil
}

func matchJob(want, got *batchv1.Job, known provider.JobRef) (provider.JobRef, error) {
	if got == nil || got.UID == "" || got.Name != want.Name || got.Annotations[bindingAnnotation] != want.Annotations[bindingAnnotation] ||
		got.Spec.Template.Annotations[requiredSCCAnnotation] != want.Spec.Template.Annotations[requiredSCCAnnotation] ||
		len(got.Spec.Template.Spec.Containers) != 1 || got.Spec.Template.Spec.ServiceAccountName != want.Spec.Template.Spec.ServiceAccountName {
		return provider.JobRef{}, provider.ErrAttemptConflict
	}
	a, b := got.Spec.Template.Spec.Containers[0], want.Spec.Template.Spec.Containers[0]
	if a.Name != b.Name || a.Image != b.Image || len(a.Command) != 0 || !slices.Equal(a.Args, b.Args) ||
		a.TerminationMessagePath != b.TerminationMessagePath || a.TerminationMessagePolicy != b.TerminationMessagePolicy {
		return provider.JobRef{}, provider.ErrAttemptConflict
	}
	for _, expected := range b.Env {
		matches := 0
		for _, actual := range a.Env {
			if actual.Name == expected.Name {
				if actual.Value != expected.Value || !reflect.DeepEqual(actual.ValueFrom, expected.ValueFrom) {
					return provider.JobRef{}, provider.ErrAttemptConflict
				}
				matches++
			}
		}
		if matches != 1 {
			return provider.JobRef{}, provider.ErrAttemptConflict
		}
	}
	if len(b.VolumeMounts) != 0 {
		wantVolume := want.Spec.Template.Spec.Volumes[0].ConfigMap
		matches := 0
		for _, volume := range got.Spec.Template.Spec.Volumes {
			if volume.Name == "s3-ca" && volume.ConfigMap != nil && volume.ConfigMap.Name == wantVolume.Name && reflect.DeepEqual(volume.ConfigMap.Items, wantVolume.Items) {
				matches++
			}
		}
		if matches != 1 || !slices.ContainsFunc(a.VolumeMounts, func(m corev1.VolumeMount) bool { return reflect.DeepEqual(m, b.VolumeMounts[0]) }) {
			return provider.JobRef{}, provider.ErrAttemptConflict
		}
	}
	ref := provider.JobRef{ID: string(got.UID)}
	if known.ID != "" && ref != known {
		return provider.JobRef{}, provider.ErrAttemptConflict
	}
	return ref, nil
}
