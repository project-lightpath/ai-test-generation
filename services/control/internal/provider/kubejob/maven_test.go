package kubejob

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMavenJobAndEvidence(t *testing.T) {
	assets := filepath.Join("..", "..", "..", "..", "..", "contracts", "examples")
	data, err := os.ReadFile(filepath.Join(assets, "execution-task-spec.json"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := execution.DecodeTaskSpec(data)
	if err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(assets, "execution-profile-test.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile execution.ExecutionProfile
	if err := json.Unmarshal(data, &profile); err != nil {
		t.Fatal(err)
	}
	profile.TestSelection.ReportMediaType = "application/xml"
	profile.Commands[0].Argv = []string{"mvn", "-o", "-B", "-ntp", "-Dtest=SmokeTest", "-Dsurefire.failIfNoSpecifiedTests=true", "clean", "test"}
	profile.Commands[0].EnvironmentNames = nil
	spec.ExpectedTestIDs = []string{"fixture.SmokeTest#works"}
	config := MavenConfig{Image: "example.invalid/maven@" + profile.WorkerImage.Digest, ServiceAccount: "maven", RequiredSCC: "restricted-v2", PreparedClaim: "inputs", ResultsClaim: "results"}
	_, template := verifierFixture()
	const passing = `<testsuite><testcase classname="fixture.SmokeTest" name="works"/></testsuite>`
	render := func(profile execution.ExecutionProfile, config MavenConfig, workspace string, mutate ...func(*provider.PreparedHandoff)) error {
		t.Helper()
		input, request := spec, template
		profileBytes, err := json.Marshal(profile)
		if err != nil {
			t.Fatal(err)
		}
		input.Profile.Artifact.Digest = artifact.Digest(profileBytes)
		input.Profile.Artifact.SizeBytes = int64(len(profileBytes))
		input.ProfileApproval.ApprovedProfileDigest = input.Profile.Artifact.Digest
		taskBytes, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		request.TaskID, request.ProfileID, request.ProfileVersion = input.TaskSpecID, input.Profile.ProfileID, input.Profile.ProfileVersion
		request.TaskSpecDigest, request.ProfileDigest = artifact.Digest(taskBytes), input.Profile.Artifact.Digest
		request.TaskSpecArtifact.Digest, request.TaskSpecArtifact.SizeBytes = request.TaskSpecDigest, int64(len(taskBytes))
		request.ProfileArtifact.Digest, request.ProfileArtifact.SizeBytes = request.ProfileDigest, int64(len(profileBytes))
		handoff := provider.PreparedHandoff{
			Status: "workspace_prepared", AttemptID: request.AttemptID, TaskSpecDigest: request.TaskSpecDigest,
			Workspace: workspace, MaterializedDigest: input.Generation.Tests.Digest,
		}
		for _, change := range mutate {
			change(&handoff)
		}
		job, policy, err := MavenJob(config, request, taskBytes, profileBytes, handoff)
		if err != nil {
			return err
		}
		pod := job.Spec.Template.Spec
		c := pod.Containers[0]
		if len(pod.Containers) != 1 || len(pod.InitContainers) != 0 || *pod.AutomountServiceAccountToken || *pod.EnableServiceLinks ||
			len(c.Env) != 0 || len(c.EnvFrom) != 0 || !c.VolumeMounts[0].ReadOnly || c.VolumeMounts[0].SubPath != "atg-checkout-123" ||
			pod.Volumes[1].PersistentVolumeClaim.ClaimName != "results" || *job.Spec.BackoffLimit != 0 || *job.Spec.ActiveDeadlineSeconds != 300 ||
			job.Spec.Template.Annotations[requiredSCCAnnotation] != "restricted-v2" || c.Image != config.Image {
			t.Fatal("incorrect Maven Job isolation or launch binding")
		}
		if len(policy.Spec.PolicyTypes) != 2 || len(policy.Spec.Egress) != 0 || len(policy.Spec.Ingress) != 0 ||
			policy.Spec.PodSelector.MatchLabels["atg.lightpath.io/maven-job"] != job.Spec.Template.Labels["atg.lightpath.io/maven-job"] {
			t.Fatal("missing Job-specific deny-all policy")
		}
		job.UID, job.Namespace = "job-uid", "fixture"
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		request.KnownJob.ID = string(job.UID)
		finished := corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod-uid", Namespace: job.Namespace, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: new(true),
		}}}, Spec: pod, Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "maven", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
		}}}}
		t.Run("checkpoint retry and recovery", func(t *testing.T) {
			request := request
			request.KnownJob.ID = "logical-attempt-job"
			mavenJobUID := string(job.UID)
			files, err := artifact.NewFileStore(t.TempDir(), 4096)
			if err != nil {
				t.Fatal(err)
			}
			defer files.Close()
			jobs := &fakeJobs{job: job}
			client := &Client{Verifier: &Verifier{jobs: jobs}, pods: podListFunc(func(options metav1.ListOptions) (*corev1.PodList, error) {
				if options.LabelSelector != batchv1.ControllerUidLabel+"="+mavenJobUID {
					t.Fatalf("selector = %q, want the physical Maven Job UID", options.LabelSelector)
				}
				return &corev1.PodList{Items: []corev1.Pod{finished}}, nil
			})}
			ledger := &mavenLedgerStub{writeErr: errors.New("ledger unavailable")}
			reads := 0
			open := func(context.Context, string) (io.ReadCloser, error) {
				reads++
				return io.NopCloser(strings.NewReader(passing)), nil
			}
			if got, err := client.CheckpointMavenEvidence(t.Context(), ledger, files, request, mavenJobUID, taskBytes, profileBytes, open); !errors.Is(err, ledger.writeErr) || got != (artifact.Ref{}) {
				t.Fatalf("failed checkpoint returned %v, %v", got, err)
			}
			ledger.writeErr = nil
			retained, err := client.CheckpointMavenEvidence(t.Context(), ledger, files, request, mavenJobUID, taskBytes, profileBytes, open)
			if err != nil || retained.Digest == "" || reads != 2 {
				t.Fatalf("checkpoint retry returned %v, %v (reads=%d)", retained, err, reads)
			}
			jobs.job = nil
			gets := jobs.gets
			if got, err := client.CheckpointMavenEvidence(t.Context(), ledger, files, request, mavenJobUID, taskBytes, profileBytes, open); err != nil || got != retained || jobs.gets != gets || reads != 2 || jobs.deletes != 0 {
				t.Fatalf("checkpoint recovery returned %v, %v; gets=%d, reads=%d, deletes=%d", got, err, jobs.gets-gets, reads, jobs.deletes)
			}
		})
		for _, tc := range []struct {
			name         string
			mutate       func(*batchv1.Job, *corev1.Pod)
			read, retain bool
		}{
			{name: "bound report", read: true, retain: true},
			{name: "replacement Job", mutate: func(j *batchv1.Job, _ *corev1.Pod) { j.UID = "other" }},
			{name: "wrong Pod owner", mutate: func(_ *batchv1.Job, p *corev1.Pod) { p.OwnerReferences[0].UID = "other" }},
			{name: "incomplete Job", mutate: func(j *batchv1.Job, _ *corev1.Pod) { j.Status.Conditions = nil }},
			{name: "wrong results claim", mutate: func(_ *batchv1.Job, p *corev1.Pod) { p.Spec.Volumes[1].PersistentVolumeClaim.ClaimName = "other" }},
			{name: "failed persistence", read: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				observed, candidate := job.DeepCopy(), finished.DeepCopy()
				if tc.mutate != nil {
					tc.mutate(observed, candidate)
				}
				files, err := artifact.NewFileStore(t.TempDir(), 4096)
				if err != nil {
					t.Fatal(err)
				}
				defer files.Close()
				var store artifact.Store = files
				writeErr := errors.New("storage unavailable")
				if tc.read && !tc.retain {
					store = failingReceiptStore{Store: files, err: writeErr}
				}
				read := false
				ref, err := RetainMavenEvidence(t.Context(), store, request, taskBytes, profileBytes, observed, []corev1.Pod{*candidate}, func(_ context.Context, claim string) (io.ReadCloser, error) {
					read = true
					if claim != config.ResultsClaim {
						t.Fatalf("unexpected claim %q", claim)
					}
					return io.NopCloser(strings.NewReader(passing)), nil
				})
				if read != tc.read || (err == nil) != tc.retain || (ref != (artifact.Ref{})) != tc.retain || tc.read && !tc.retain && !errors.Is(err, writeErr) {
					t.Fatalf("retention = %v, %v, read=%t; want retained=%t read=%t", ref, err, read, tc.retain, tc.read)
				}
			})
		}
		return nil
	}
	if err := render(profile, config, "/work/atg-checkout-123"); err != nil {
		t.Fatal(err)
	}
	if err := render(profile, config, "/work/../other"); !errors.Is(err, provider.ErrInvalidSubmission) {
		t.Fatalf("unbound workspace: %v", err)
	}
	if err := render(profile, config, "/work/atg-checkout-123", func(h *provider.PreparedHandoff) { h.AttemptID = "different-attempt" }); !errors.Is(err, provider.ErrInvalidSubmission) {
		t.Fatalf("wrong handoff attempt: %v", err)
	}
	mutable := config
	mutable.Image = "example.invalid/maven:latest"
	if err := render(profile, mutable, "/work/atg-checkout-123"); !errors.Is(err, provider.ErrInvalidSubmission) {
		t.Fatalf("mutable image: %v", err)
	}
	online := profile
	online.NetworkPolicy = execution.ProfileNetworkPolicy{Mode: "allowlist", AllowedHosts: []string{"repo.example.invalid"}}
	if err := render(online, config, "/work/atg-checkout-123"); !errors.Is(err, provider.ErrInvalidSubmission) {
		t.Fatalf("online profile: %v", err)
	}
	for _, tc := range []struct {
		name, xml string
		exit      int32
		pass      bool
	}{
		{"passing", passing, 0, true}, {"no report", "", 0, false}, {"nonzero exit", passing, 1, false},
		{"wrong test", strings.ReplaceAll(passing, "works", "different"), 0, false},
		{"skipped", strings.ReplaceAll(passing, `name="works"/>`, `name="works"><skipped/></testcase>`), 0, false},
		{"failed", strings.ReplaceAll(passing, `name="works"/>`, `name="works"><failure/></testcase>`), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := VerifyMavenReport(spec, profile, tc.exit, []byte(tc.xml))
			if (err == nil) != tc.pass || tc.pass && (len(got.ExecutedTestIDs) != 1 || got.ExecutedTestIDs[0] != "fixture.SmokeTest#works") {
				t.Fatalf("report=%+v error=%v; want pass=%t", got, err, tc.pass)
			}
		})
	}
}

type mavenLedgerStub struct {
	ref      artifact.Ref
	writeErr error
}

func (l *mavenLedgerStub) MavenEvidence(context.Context, provider.SubmitRequest, string) (artifact.Ref, error) {
	return l.ref, nil
}

func (l *mavenLedgerStub) RecordMavenEvidence(_ context.Context, _ provider.SubmitRequest, _ string, ref artifact.Ref) error {
	if l.writeErr == nil {
		l.ref = ref
	}
	return l.writeErr
}
