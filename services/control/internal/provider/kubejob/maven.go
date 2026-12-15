package kubejob

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

var (
	preparedPath  = regexp.MustCompile(`^/work/(atg-checkout-[0-9]+)$`)
	surefireClass = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)
)

type MavenConfig struct {
	Image, ServiceAccount, RequiredSCC string
	PreparedClaim, ResultsClaim        string
}

// MavenJob renders the narrow offline Surefire lane. The caller must supply a
// validated preparation handoff and two attempt-exclusive claims, install the
// returned policy before creating the Job, and verify its namespace has no
// other policies granting this Pod network access. It does not submit or
// reconcile the Job. The pinned image must include cached Maven dependencies.
func MavenJob(config MavenConfig, request provider.SubmitRequest, taskBytes, profileBytes []byte, handoff provider.PreparedHandoff) (*batchv1.Job, *networkingv1.NetworkPolicy, error) {
	reject := func(reason string) (*batchv1.Job, *networkingv1.NetworkPolicy, error) {
		return nil, nil, fmt.Errorf("%w: %s", provider.ErrInvalidSubmission, reason)
	}
	if err := request.ValidateForDispatch(); err != nil {
		return nil, nil, err
	}
	path := preparedPath.FindStringSubmatch(handoff.Workspace)
	if request.KnownJob.ID != "" || path == nil || !pinnedImage.MatchString(config.Image) ||
		config.PreparedClaim == config.ResultsClaim || len(validation.IsDNS1123Subdomain(config.PreparedClaim)) != 0 ||
		len(validation.IsDNS1123Subdomain(config.ResultsClaim)) != 0 || len(validation.IsDNS1123Subdomain(config.ServiceAccount)) != 0 ||
		(config.RequiredSCC != "" && len(validation.IsDNS1123Subdomain(config.RequiredSCC)) != 0) {
		return reject("execution requires a new dispatch, pinned image, prepared workspace and distinct claims")
	}
	spec, profile, err := decodeMavenInputs(request, taskBytes, profileBytes)
	if err != nil {
		return nil, nil, err
	}
	if handoff.Status != "workspace_prepared" || handoff.AttemptID != request.AttemptID || handoff.TaskSpecDigest != request.TaskSpecDigest || handoff.MaterializedDigest != spec.Generation.Tests.Digest {
		return reject("workspace handoff differs from approved attempt")
	}
	_, imageDigest, _ := strings.Cut(config.Image, "@")
	selection := profile.TestSelection
	if profile.WorkerImage.Kind != "oci-image" || profile.WorkerImage.Digest != imageDigest || profile.Target.Language != "java" || profile.Target.BuildTool.Kind != "maven" ||
		profile.NetworkPolicy.Mode != "disabled" || profile.CredentialPolicy.WorkloadCredentials != "none" || profile.ApplicationLifecycle != nil ||
		!surefireClass.MatchString(selection.Selector) || selection.ReportMediaType != report.JUnitMediaType || len(profile.Commands) != 1 {
		return reject("profile does not match the offline Maven lane")
	}
	command := profile.Commands[0]
	want := []string{"mvn", "-o", "-B", "-ntp", "-Dtest=" + selection.Selector, "-Dsurefire.failIfNoSpecifiedTests=true", "clean", "test"}
	if command.CommandID != selection.CommandID || command.WorkingDirectory != "workspace" || len(command.EnvironmentNames) != 0 || !slices.Equal(command.Argv, want) || int64(command.TimeoutSeconds) > profile.Limits.WallTimeoutSeconds {
		return reject("unsupported Maven command, working directory, environment, or timeout")
	}
	name := mavenJobName(request)
	labels := map[string]string{"atg.lightpath.io/maven-job": name}
	limits := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(profile.Limits.CPUMillis, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(profile.Limits.MemoryBytes, resource.BinarySI),
	}
	job := &batchv1.Job{
		TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"}, ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{bindingAnnotation: mavenDispatchDigest(request)}},
		Spec: batchv1.JobSpec{BackoffLimit: new(int32), Completions: new(int32(1)), Parallelism: new(int32(1)), ActiveDeadlineSeconds: new(int64(command.TimeoutSeconds)), Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
				ServiceAccountName: config.ServiceAccount, AutomountServiceAccountToken: new(false), EnableServiceLinks: new(false), RestartPolicy: corev1.RestartPolicyNever,
				SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
				Containers: []corev1.Container{{Name: "maven", Image: config.Image, Command: []string{"/bin/sh", "-ec"}, Args: append([]string{mavenScript, "atg-maven"}, want...),
					SecurityContext: &corev1.SecurityContext{ReadOnlyRootFilesystem: new(true), AllowPrivilegeEscalation: new(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
					Resources:       corev1.ResourceRequirements{Requests: limits.DeepCopy(), Limits: limits},
					VolumeMounts:    []corev1.VolumeMount{{Name: "prepared", MountPath: "/prepared", SubPath: path[1], ReadOnly: true}, {Name: "results", MountPath: "/results"}, {Name: "tmp", MountPath: "/tmp"}},
				}},
				Volumes: []corev1.Volume{
					{Name: "prepared", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: config.PreparedClaim, ReadOnly: true}}},
					{Name: "results", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: config.ResultsClaim}}},
					{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: resource.NewQuantity(64<<20, resource.BinarySI)}}},
				},
			},
		}},
	}
	if config.RequiredSCC != "" {
		job.Spec.Template.Annotations = map[string]string{requiredSCCAnnotation: config.RequiredSCC}
	}
	policy := &networkingv1.NetworkPolicy{TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}, ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{bindingAnnotation: mavenDispatchDigest(request)}},
		Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: labels}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}}}
	return job, policy, nil
}

func mavenJobName(request provider.SubmitRequest) string {
	return fmt.Sprintf("atg-maven-%x", sha256.Sum256([]byte(request.SubmissionToken)))[:63]
}

func decodeMavenInputs(request provider.SubmitRequest, taskBytes, profileBytes []byte) (execution.TaskSpec, execution.ExecutionProfile, error) {
	if int64(len(taskBytes)) != request.TaskSpecArtifact.SizeBytes || execution.DigestTaskSpec(taskBytes) != request.TaskSpecDigest ||
		(request.ProfileArtifact.SizeBytes > 0 && int64(len(profileBytes)) != request.ProfileArtifact.SizeBytes) {
		return execution.TaskSpec{}, execution.ExecutionProfile{}, fmt.Errorf("%w: task or profile bytes differ from dispatch", provider.ErrInvalidSubmission)
	}
	spec, err := execution.DecodeTaskSpec(taskBytes)
	if err != nil {
		return execution.TaskSpec{}, execution.ExecutionProfile{}, err
	}
	if spec.TaskSpecID != request.TaskID || spec.Profile.Artifact.Digest != request.ProfileDigest || spec.Profile.ProfileID != request.ProfileID || spec.Profile.ProfileVersion != request.ProfileVersion {
		return execution.TaskSpec{}, execution.ExecutionProfile{}, fmt.Errorf("%w: task or profile identity differs from dispatch", provider.ErrInvalidSubmission)
	}
	profile, err := execution.DecodeBoundProfile(spec, profileBytes)
	return spec, profile, err
}

const mavenScript = `umask 077
mkdir /results/workspace /results/home /results/m2
cp -R /prepared/. /results/workspace/
cp -R /opt/atg/maven-repository/. /results/m2/
cd /results/workspace
exec env -i PATH="$PATH" JAVA_HOME="$JAVA_HOME" HOME=/results/home "$@" -Dmaven.repo.local=/results/m2 -Duser.home=/results/home`
