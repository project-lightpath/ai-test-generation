package kubejob

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

func TestMavenJobKindOneShot(t *testing.T) {
	if os.Getenv("ATG_TEST_KIND_MAVEN") != "1" {
		t.Skip("requires explicit disposable Kind Maven lane")
	}
	engine, image := os.Getenv("KIND_EXPERIMENTAL_PROVIDER"), os.Getenv("ATG_TEST_MAVEN_FIXTURE_IMAGE")
	if (engine != "podman" && engine != "docker") || image == "" {
		t.Fatal("Kind Maven lane requires a local fixture image and Podman or Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	archive, expected, subject := springFixtureArchive(t, ctx, "tar.gz")
	if len(archive) > 900<<10 {
		t.Fatal("Spring fixture exceeds ConfigMap smoke-test budget")
	}
	work := t.TempDir()
	name := "atg-maven-" + strings.ToLower(rand.Text()[:8])
	kubeconfig := filepath.Join(work, "kubeconfig")
	run := func(program string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, program, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", program, args, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() {
		c, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if out, err := exec.CommandContext(c, "kind", "delete", "cluster", "--name", name, "--kubeconfig", kubeconfig).CombinedOutput(); err != nil {
			t.Errorf("delete disposable Kind cluster: %v\n%s", err, out)
		}
	})
	t.Log(run("kind", "create", "cluster", "--name", name, "--kubeconfig", kubeconfig, "--wait", "90s"))
	imageArchive := filepath.Join(work, "maven.tar")
	run(engine, "save", "-o", imageArchive, image)
	run("kind", "load", "image-archive", "--name", name, imageArchive)
	node := name + "-control-plane"
	var pinned string
	for line := range strings.SplitSeq(run(engine, "exec", node, "ctr", "-n", "k8s.io", "images", "ls"), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == image && strings.HasPrefix(fields[2], "sha256:") {
			repository, _, _ := strings.Cut(image, ":")
			pinned = repository + "@" + fields[2]
			break
		}
	}
	if pinned == "" {
		t.Fatal("could not resolve locally loaded image manifest digest")
	}
	run(engine, "exec", node, "ctr", "-n", "k8s.io", "images", "tag", image, pinned)
	connection, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(connection)
	if err != nil {
		t.Fatal(err)
	}
	const namespace = "maven-fixture"
	core := client.CoreV1()
	if _, err := core.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, claim := range []string{"prepared", "results"} {
		if _, err := core.PersistentVolumeClaims(namespace).Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: claim}, Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := core.ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fixture"}, BinaryData: map[string][]byte{"fixture.tgz": archive}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pods := core.Pods(namespace)
	runFixturePod := func(name, claim, script string, readOnly bool, fixtureVolume bool) {
		t.Helper()
		container := corev1.Container{Name: name, Image: pinned, ImagePullPolicy: corev1.PullNever, Command: []string{"/bin/sh", "-ec", script},
			VolumeMounts:    []corev1.VolumeMount{{Name: "workspace", MountPath: "/volume", ReadOnly: readOnly}},
			SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}}
		volumes := []corev1.Volume{{Name: "workspace", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: readOnly}}}}
		if fixtureVolume {
			container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "fixture", MountPath: "/fixture", ReadOnly: true})
			volumes = append(volumes, corev1.Volume{Name: "fixture", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "fixture"}}}})
		}
		if _, err := pods.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: new(false), EnableServiceLinks: new(false), ActiveDeadlineSeconds: new(int64(60)),
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers:      []corev1.Container{container}, Volumes: volumes,
		}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := wait.PollUntilContextTimeout(ctx, time.Second, 75*time.Second, true, func(c context.Context) (bool, error) {
			pod, err := pods.Get(c, name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			if pod.Status.Phase == corev1.PodFailed {
				return false, fmt.Errorf("fixture Pod %s failed", name)
			}
			return pod.Status.Phase == corev1.PodSucceeded, nil
		}); err != nil {
			logs, _ := pods.GetLogs(name, &corev1.PodLogOptions{LimitBytes: new(int64(4096))}).DoRaw(ctx)
			t.Fatalf("fixture Pod %s: %v\n%s", name, err, logs)
		}
	}
	// Stage a known Git archive to emulate the preparation handoff. This test
	// does not rerun the S3-backed preparation Job or materialize generated tests.
	runFixturePod("stage-baseline", "prepared", "mkdir /volume/atg-checkout-123; tar -xzf /fixture/fixture.tgz -C /volume/atg-checkout-123", false, true)
	spec, _, request, taskBytes, profileBytes := kindMavenDispatch(t, pinned, expected, subject)
	job, policy, err := MavenJob(MavenConfig{Image: pinned, ServiceAccount: "default", PreparedClaim: "prepared", ResultsClaim: "results"}, request, taskBytes, profileBytes,
		provider.PreparedHandoff{Status: "workspace_prepared", AttemptID: request.AttemptID, TaskSpecDigest: request.TaskSpecDigest, MaterializedDigest: spec.Generation.Tests.Digest, Workspace: "/work/atg-checkout-123"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.NetworkingV1().NetworkPolicies(namespace).Create(ctx, policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	jobs := client.BatchV1().Jobs(namespace)
	created, err := jobs.Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	selector := batchv1.ControllerUidLabel + "=" + string(created.UID)
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 120*time.Second, true, func(c context.Context) (bool, error) {
		observed, err := jobs.Get(c, created.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if observed.UID != created.UID {
			return false, provider.ErrAttemptConflict
		}
		for _, condition := range observed.Status.Conditions {
			if condition.Status == corev1.ConditionTrue && condition.Type == batchv1.JobFailed {
				return false, fmt.Errorf("Maven Job failed: %s", condition.Reason)
			}
			if condition.Status == corev1.ConditionTrue && condition.Type == batchv1.JobComplete {
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		seen, _ := pods.List(ctx, metav1.ListOptions{LabelSelector: selector})
		if seen != nil && len(seen.Items) == 1 {
			logs, _ := pods.GetLogs(seen.Items[0].Name, &corev1.PodLogOptions{TailLines: new(int64(40))}).DoRaw(ctx)
			t.Logf("Maven diagnostic: %s", logs)
		}
		t.Fatal(err)
	}
	observed, err := jobs.Get(ctx, created.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	results, err := pods.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		t.Fatal(err)
	}
	if reader, err := OpenMavenReport(ctx, pods, pinned, "default", "", "results", springBaselineClass, 1); !errors.Is(err, report.ErrReportTooLarge) || reader != nil {
		t.Fatalf("oversized report read = %v, %v; want size error and no reader", reader, err)
	}
	evidence := filepath.Join(work, "evidence")
	if err := os.Mkdir(evidence, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := artifact.NewFileStore(evidence, 2*report.MaxReportBytes)
	if err != nil {
		t.Fatal(err)
	}
	request.KnownJob = provider.JobRef{ID: string(created.UID)}
	ref, err := RetainMavenEvidence(ctx, store, request, taskBytes, profileBytes, observed, results.Items, func(ctx context.Context, claim string) (io.ReadCloser, error) {
		return OpenMavenReport(ctx, pods, pinned, "default", "", claim, springBaselineClass, report.MaxReportBytes)
	})
	if err != nil || ref.Digest == "" {
		_ = store.Close()
		t.Fatalf("persist Maven evidence before cleanup: %v, %v", ref, err)
	}
	content, err := store.Get(ctx, ref.Digest, ref.SizeBytes)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Delete(ctx, created.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &created.UID}, PropagationPolicy: new(metav1.DeletePropagationForeground)}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 30*time.Second, true, func(c context.Context) (bool, error) {
		_, err := jobs.Get(c, created.Name, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			return false, err
		}
		owned, err := pods.List(c, metav1.ListOptions{LabelSelector: selector})
		return err == nil && len(owned.Items) == 0, err
	}); err != nil {
		t.Fatalf("confirm Maven Job and Pod cleanup: %v", err)
	}
	reopened, err := artifact.NewFileStore(evidence, 2*report.MaxReportBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if recovered, err := reopened.Get(ctx, ref.Digest, ref.SizeBytes); err != nil || !bytes.Equal(recovered, content) {
		t.Fatalf("readback after Job cleanup: %v", err)
	}
	t.Logf("Maven Job UID %s: pinned baseline %s, %d tests passed, retained evidence %s", created.UID, subject.Source.Identity.ID, len(expected), ref.Digest)
}

func kindMavenDispatch(t *testing.T, pinned string, expected []string, subject execution.Subject) (execution.TaskSpec, execution.ExecutionProfile, provider.SubmitRequest, []byte, []byte) {
	t.Helper()
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(os.Getenv("ATG_TEST_REPOSITORY_ASSETS"), "contracts", "examples", name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	encode := func(value any) []byte {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	spec, err := execution.DecodeTaskSpec(read("execution-task-spec.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile execution.ExecutionProfile
	if err := json.Unmarshal(read("execution-profile-test.json"), &profile); err != nil {
		t.Fatal(err)
	}
	_, profile.WorkerImage.Digest, _ = strings.Cut(pinned, "@")
	profile.SourcePolicy.Repository = subject.Source.Locator
	profile.Commands[0].Argv = []string{"mvn", "-o", "-B", "-ntp", "-Dtest=" + springBaselineClass, "-Dsurefire.failIfNoSpecifiedTests=true", "clean", "test"}
	profile.Commands[0].EnvironmentNames = nil
	profile.TestSelection.Selector = springBaselineClass
	profile.TestSelection.ReportMediaType = report.JUnitMediaType
	profile.TestSelection.MinimumTestCount = len(expected)
	profileBytes := encode(profile)
	spec.ExpectedTestIDs = expected
	spec.Subject = subject
	spec.Profile.Artifact.Digest = artifact.Digest(profileBytes)
	spec.Profile.Artifact.SizeBytes = int64(len(profileBytes))
	spec.ProfileApproval.ApprovedProfileDigest = spec.Profile.Artifact.Digest
	taskBytes := encode(spec)
	_, request := verifierFixture()
	request.TaskID, request.ProfileID, request.ProfileVersion = spec.TaskSpecID, spec.Profile.ProfileID, spec.Profile.ProfileVersion
	request.TaskSpecDigest, request.ProfileDigest = artifact.Digest(taskBytes), spec.Profile.Artifact.Digest
	request.TaskSpecArtifact.Digest, request.TaskSpecArtifact.SizeBytes = request.TaskSpecDigest, int64(len(taskBytes))
	request.ProfileArtifact.Digest, request.ProfileArtifact.SizeBytes = request.ProfileDigest, int64(len(profileBytes))
	return spec, profile, request, taskBytes, profileBytes
}
