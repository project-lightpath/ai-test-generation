package kubejob

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestKubernetesProviderRunsPinnedPreparationAndOfflineMavenStages(t *testing.T) {
	fixture := newExecutionProviderFixture(t)
	ctx := t.Context()
	jobRef, err := fixture.provider.Submit(ctx, fixture.request)
	if err != nil || jobRef.ID == "" {
		t.Fatalf("Submit() = %#v, %v", jobRef, err)
	}
	fixture.request.KnownJob = jobRef
	if recovered, err := fixture.provider.Submit(ctx, fixture.request); err != nil || recovered != jobRef || fixture.api.jobCreates != 1 || fixture.api.claimCreates != 2 {
		t.Fatalf("idempotent Submit() = %#v, %v; jobs=%d claims=%d", recovered, err, fixture.api.jobCreates, fixture.api.claimCreates)
	}
	if len(fixture.api.policies) != 1 || len(fixture.api.policies[preparationPolicyName(fixture.request)].Spec.Egress) != 1 {
		t.Fatal("preparation egress was not constrained by its attempt-bound policy")
	}

	observation, err := fixture.provider.Observe(ctx, fixture.request)
	if err != nil || observation.Status != provider.StatusPending || observation.Job != jobRef {
		t.Fatalf("preparation pending observation = %#v, %v", observation, err)
	}
	stage, err := fixture.stages.GetExecutionStage(ctx, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	prepJob := fixture.api.jobs[preparationJobName(t, fixture.provider.config, fixture.request, stage.WorkspaceClaim)]
	prepJob.Status.Succeeded = 1
	prepJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	fixture.api.addSuccessfulPod(prepJob, "prepare-workspace")
	handoff, err := json.Marshal(provider.PreparedHandoff{
		Status: "workspace_prepared", AttemptID: fixture.request.AttemptID, TaskSpecDigest: fixture.request.TaskSpecDigest,
		Workspace: "/work/atg-checkout-123", MaterializedDigest: fixture.spec.Generation.Tests.Digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.api.pods[string(prepJob.UID)][0].Status.ContainerStatuses[0].State.Terminated.Message = string(handoff) + "\n"
	observation, err = fixture.provider.Observe(ctx, fixture.request)
	if err != nil || observation.Status != provider.StatusRunning {
		t.Fatalf("preparation-to-Maven observation = %#v, %v", observation, err)
	}
	stage, err = fixture.stages.GetExecutionStage(ctx, fixture.request)
	if err != nil || stage.State != "executing" || stage.MavenJob.ID == "" || stage.MavenPolicy.ID == "" || stage.PreparedHandoff == nil {
		t.Fatalf("durable Maven stage = %#v, %v", stage, err)
	}
	if len(fixture.api.policies) != 2 || len(fixture.api.jobs) != 2 {
		t.Fatalf("Maven stage resources: jobs=%d policies=%d", len(fixture.api.jobs), len(fixture.api.policies))
	}
	for _, policy := range fixture.api.policies {
		if policy.Name == mavenJobName(fixture.request) && (len(policy.Spec.Egress) != 0 || len(policy.Spec.Ingress) != 0) {
			t.Fatal("Maven NetworkPolicy is not default deny")
		}
	}

	mavenJob := fixture.api.jobs[mavenJobName(fixture.request)]
	mavenJob.Status.Succeeded = 1
	mavenJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	fixture.api.addSuccessfulPod(mavenJob, "maven")
	observation, err = fixture.provider.Observe(ctx, fixture.request)
	if err != nil || observation.Status != provider.StatusCompleted || !observation.TerminationConfirmed {
		t.Fatalf("Maven completion observation = %#v, %v", observation, err)
	}
	stage, err = fixture.stages.GetExecutionStage(ctx, fixture.request)
	if err != nil || stage.State != "completed" || stage.MavenJob.ID != string(mavenJob.UID) {
		t.Fatalf("completed stage did not preserve real Maven UID: %#v, %v", stage, err)
	}

	if err := fixture.provider.Cleanup(ctx, fixture.request); !errors.Is(err, ErrKubernetesCleanupPending) {
		t.Fatalf("cleanup without durable evidence = %v", err)
	}
	evidenceBytes := []byte(`{"durable":true}`)
	evidenceRef, err := fixture.store.Put(ctx, evidenceBytes)
	if err != nil {
		t.Fatal(err)
	}
	fixture.evidence.ref, fixture.evidence.jobUID = evidenceRef, stage.MavenJob.ID
	if err := fixture.provider.Cleanup(ctx, fixture.request); err != nil {
		t.Fatalf("evidence-gated cleanup: %v", err)
	}
	if len(fixture.api.jobs) != 0 || len(fixture.api.policies) != 0 || len(fixture.api.claims) != 0 {
		t.Fatalf("cleanup left Kubernetes resources: jobs=%d policies=%d claims=%d", len(fixture.api.jobs), len(fixture.api.policies), len(fixture.api.claims))
	}
	if err := fixture.provider.Cleanup(ctx, fixture.request); err != nil {
		t.Fatalf("cleanup replay: %v", err)
	}
}

func TestKubernetesProviderRejectsUnrestrictedPreparationEgress(t *testing.T) {
	fixture := newExecutionProviderFixture(t)
	fixture.config.PreparationEgress = []networkingv1.NetworkPolicyEgressRule{{
		To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}},
		Ports: []networkingv1.NetworkPolicyPort{{Port: ptrTo(intstr.FromInt32(443))}},
	}}
	if _, err := NewKubernetesProvider(fixture.api, fixture.stages, fixture.inputs, fixture.store, fixture.evidence, fixture.config, fixture.clock); err == nil {
		t.Fatal("unrestricted preparation egress was accepted")
	}
}

func TestKubernetesProviderRejectsAdditionalMavenEgressPolicy(t *testing.T) {
	fixture := newExecutionProviderFixture(t)
	jobRef, err := fixture.provider.Submit(t.Context(), fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	fixture.request.KnownJob = jobRef
	stage, err := fixture.stages.GetExecutionStage(t.Context(), fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	prep := fixture.api.jobs[preparationJobName(t, fixture.provider.config, fixture.request, stage.WorkspaceClaim)]
	prep.Status.Succeeded = 1
	prep.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	fixture.api.addSuccessfulPod(prep, "prepare-workspace")
	handoff, _ := json.Marshal(provider.PreparedHandoff{
		Status: "workspace_prepared", AttemptID: fixture.request.AttemptID, TaskSpecDigest: fixture.request.TaskSpecDigest,
		Workspace: "/work/atg-checkout-123", MaterializedDigest: fixture.spec.Generation.Tests.Digest,
	})
	fixture.api.pods[string(prep.UID)][0].Status.ContainerStatuses[0].State.Terminated.Message = string(handoff)
	if observation, err := fixture.provider.Observe(t.Context(), fixture.request); err != nil || observation.Status != provider.StatusRunning {
		t.Fatalf("launch Maven stage: %#v, %v", observation, err)
	}
	name := mavenJobName(fixture.request)
	fixture.api.policies["extra-egress"] = &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "extra-egress", UID: "extra-policy-uid"},
		Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"atg.lightpath.io/maven-job": name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: []networkingv1.NetworkPolicyEgressRule{{}}},
	}
	if _, err := fixture.provider.Observe(t.Context(), fixture.request); err == nil {
		t.Fatal("Maven execution proceeded with an additional egress-granting NetworkPolicy")
	}
}

type executionProviderFixture struct {
	provider *KubernetesProvider
	request  provider.SubmitRequest
	config   ExecutionProviderConfig
	spec     execution.TaskSpec
	api      *executionAPIFake
	stages   *executionStageFake
	inputs   *executionInputFake
	store    *artifact.FileStore
	evidence *executionEvidenceFake
	clock    *executionClockFake
}

func newExecutionProviderFixture(t *testing.T) *executionProviderFixture {
	t.Helper()
	assets := filepath.Join("..", "..", "..", "..", "..", "contracts", "examples")
	taskBytes, err := os.ReadFile(filepath.Join(assets, "execution-task-spec.json"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := execution.DecodeTaskSpec(taskBytes)
	if err != nil {
		t.Fatal(err)
	}
	profileBytes, err := os.ReadFile(filepath.Join(assets, "execution-profile-test.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile execution.ExecutionProfile
	if err := json.Unmarshal(profileBytes, &profile); err != nil {
		t.Fatal(err)
	}
	profile.TestSelection.ReportMediaType = report.JUnitMediaType
	profile.Commands[0].Argv = []string{"mvn", "-o", "-B", "-ntp", "-Dtest=SmokeTest", "-Dsurefire.failIfNoSpecifiedTests=true", "clean", "test"}
	profile.Commands[0].EnvironmentNames = nil
	spec.ExpectedTestIDs = []string{"fixture.SmokeTest#works"}
	spec.Subject.Source.Identity.ID = "0123456789abcdef0123456789abcdef01234567"
	profileBytes, err = json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	spec.Profile.Artifact.Digest, spec.Profile.Artifact.SizeBytes = artifact.Digest(profileBytes), int64(len(profileBytes))
	spec.ProfileApproval.ApprovedProfileDigest = spec.Profile.Artifact.Digest
	taskBytes, err = json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	_, request := verifierFixture()
	request.TaskID, request.ProfileID, request.ProfileVersion = spec.TaskSpecID, spec.Profile.ProfileID, spec.Profile.ProfileVersion
	request.TaskSpecDigest, request.ProfileDigest = artifact.Digest(taskBytes), spec.Profile.Artifact.Digest
	request.TaskSpecArtifact.Digest, request.TaskSpecArtifact.SizeBytes = request.TaskSpecDigest, int64(len(taskBytes))
	request.ProfileArtifact.Digest, request.ProfileArtifact.SizeBytes = request.ProfileDigest, int64(len(profileBytes))
	store, err := artifact.NewFileStore(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Put(t.Context(), taskBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(t.Context(), profileBytes); err != nil {
		t.Fatal(err)
	}
	inputs := &executionInputFake{store: store, refs: map[string]artifact.Reference{
		request.TaskSpecDigest: request.TaskSpecArtifact, request.ProfileDigest: request.ProfileArtifact,
	}}
	cidrs := []networkingv1.NetworkPolicyEgressRule{{
		To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "192.0.2.0/24"}}},
		Ports: []networkingv1.NetworkPolicyPort{{Port: ptrTo(intstr.FromInt32(443))}},
	}}
	api := newExecutionAPIFake("fixture")
	stages := &executionStageFake{}
	evidenceLedger := &executionEvidenceFake{}
	clock := &executionClockFake{now: time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)}
	config := ExecutionProviderConfig{
		Namespace: "fixture",
		Inputs: Config{Image: "example.invalid/inputs@sha256:" + strings.Repeat("d", 64), ServiceAccount: "prepare",
			Endpoint: "https://s3.example.invalid", Bucket: "artifacts", Region: "us-east-1", CredentialsSecret: "s3-credentials",
			CAConfigMap: "s3-ca", RequiredSCC: "restricted-v2"},
		Maven:        MavenConfig{Image: "example.invalid/maven@" + profile.WorkerImage.Digest, ServiceAccount: "maven", RequiredSCC: "restricted-v2"},
		StorageClass: "ceph-rbd", WorkspaceSize: "1Gi", ResultsSize: "1Gi", PreparationEgress: cidrs,
	}
	workload, err := NewKubernetesProvider(api, stages, inputs, store, evidenceLedger, config, clock)
	if err != nil {
		t.Fatal(err)
	}
	return &executionProviderFixture{provider: workload, request: request, config: config, spec: spec, api: api,
		stages: stages, inputs: inputs, store: store, evidence: evidenceLedger, clock: clock}
}

func preparationJobName(t *testing.T, config ExecutionProviderConfig, request provider.SubmitRequest, claim string) string {
	t.Helper()
	request.KnownJob = provider.JobRef{}
	job, err := PreparationJob(config.Inputs, request, config.Maven.Image, claim)
	if err != nil {
		t.Fatal(err)
	}
	return job.Name
}

type executionInputFake struct {
	store *artifact.FileStore
	refs  map[string]artifact.Reference
}

func (f *executionInputFake) Resolve(mediaType, digest string, size int64) (artifact.Reference, error) {
	ref, ok := f.refs[digest]
	if !ok || ref.MediaType != mediaType || ref.SizeBytes != size {
		return artifact.Reference{}, provider.ErrInvalidSubmission
	}
	return ref, nil
}

func (f *executionInputFake) Get(ctx context.Context, digest string, maxBytes int64) ([]byte, error) {
	return f.store.Get(ctx, digest, maxBytes)
}

type executionStageFake struct {
	record *provider.ExecutionStageRecord
}

func (f *executionStageFake) GetExecutionStage(_ context.Context, request provider.SubmitRequest) (provider.ExecutionStageRecord, error) {
	if f.record == nil {
		return provider.ExecutionStageRecord{}, provider.ErrStageNotFound
	}
	if err := f.record.ValidateFor(request); err != nil {
		return provider.ExecutionStageRecord{}, provider.ErrStageConflict
	}
	return *f.record, nil
}

func (f *executionStageFake) CreateExecutionStage(_ context.Context, request provider.SubmitRequest, record provider.ExecutionStageRecord) error {
	if f.record != nil {
		if reflect.DeepEqual(*f.record, record) {
			return nil
		}
		return provider.ErrStageConflict
	}
	if err := record.ValidateFor(request); err != nil {
		return err
	}
	f.record = &record
	return nil
}

func (f *executionStageFake) UpdateExecutionStage(_ context.Context, request provider.SubmitRequest, expected int64, next provider.ExecutionStageRecord) error {
	if f.record == nil {
		return provider.ErrStageNotFound
	}
	if next.Version == f.record.Version && reflect.DeepEqual(*f.record, next) {
		return nil
	}
	if f.record.Version != expected || !f.record.CanAdvanceTo(next) || next.ValidateFor(request) != nil {
		return provider.ErrStageConflict
	}
	f.record = &next
	return nil
}

type executionEvidenceFake struct {
	ref    artifact.Ref
	jobUID string
}

func (f *executionEvidenceFake) MavenEvidence(_ context.Context, request provider.SubmitRequest, jobUID string) (artifact.Ref, error) {
	if f.ref == (artifact.Ref{}) {
		return artifact.Ref{}, nil
	}
	if request.KnownJob.ID == "" || jobUID != f.jobUID {
		return artifact.Ref{}, provider.ErrAttemptConflict
	}
	return f.ref, nil
}

func (f *executionEvidenceFake) RecordMavenEvidence(_ context.Context, _ provider.SubmitRequest, jobUID string, ref artifact.Ref) error {
	if f.ref != (artifact.Ref{}) && (f.ref != ref || f.jobUID != jobUID) {
		return provider.ErrStageConflict
	}
	f.ref, f.jobUID = ref, jobUID
	return nil
}

type executionClockFake struct {
	now time.Time
}

func (f *executionClockFake) Now() time.Time { return f.now }

type executionAPIFake struct {
	namespace    string
	jobs         map[string]*batchv1.Job
	claims       map[string]*corev1.PersistentVolumeClaim
	policies     map[string]*networkingv1.NetworkPolicy
	pods         map[string][]corev1.Pod
	jobCreates   int
	claimCreates int
	uid          int
}

func newExecutionAPIFake(namespace string) *executionAPIFake {
	return &executionAPIFake{namespace: namespace, jobs: map[string]*batchv1.Job{}, claims: map[string]*corev1.PersistentVolumeClaim{},
		policies: map[string]*networkingv1.NetworkPolicy{}, pods: map[string][]corev1.Pod{}}
}

func (f *executionAPIFake) Namespace() string { return f.namespace }

func (f *executionAPIFake) CreateJob(_ context.Context, job *batchv1.Job) (*batchv1.Job, error) {
	if _, ok := f.jobs[job.Name]; ok {
		return nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "jobs"}, job.Name)
	}
	f.uid++
	created := job.DeepCopy()
	created.Namespace, created.UID, created.ResourceVersion = f.namespace, types.UID("job-uid-"+strings.TrimPrefix(job.Name, "atg-")), "1"
	f.jobs[job.Name] = created
	f.jobCreates++
	return created.DeepCopy(), nil
}

func (f *executionAPIFake) GetJob(_ context.Context, name string) (*batchv1.Job, error) {
	job := f.jobs[name]
	if job == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "jobs"}, name)
	}
	return job.DeepCopy(), nil
}

func (f *executionAPIFake) DeleteJob(_ context.Context, name string, uid types.UID, version string) error {
	job := f.jobs[name]
	if job == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "jobs"}, name)
	}
	if job.UID != uid || job.ResourceVersion != version {
		return apierrors.NewConflict(schema.GroupResource{Resource: "jobs"}, name, errors.New("precondition mismatch"))
	}
	delete(f.jobs, name)
	delete(f.pods, string(uid))
	return nil
}

func (f *executionAPIFake) CreateClaim(_ context.Context, claim *corev1.PersistentVolumeClaim) (*corev1.PersistentVolumeClaim, error) {
	if _, ok := f.claims[claim.Name]; ok {
		return nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "persistentvolumeclaims"}, claim.Name)
	}
	f.uid++
	created := claim.DeepCopy()
	created.Namespace, created.UID, created.ResourceVersion = f.namespace, types.UID("pvc-uid-"+claim.Name), "1"
	f.claims[claim.Name] = created
	f.claimCreates++
	return created.DeepCopy(), nil
}

func (f *executionAPIFake) GetClaim(_ context.Context, name string) (*corev1.PersistentVolumeClaim, error) {
	claim := f.claims[name]
	if claim == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumeclaims"}, name)
	}
	return claim.DeepCopy(), nil
}

func (f *executionAPIFake) DeleteClaim(_ context.Context, name string, uid types.UID, version string) error {
	claim := f.claims[name]
	if claim == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumeclaims"}, name)
	}
	if claim.UID != uid || claim.ResourceVersion != version {
		return apierrors.NewConflict(schema.GroupResource{Resource: "persistentvolumeclaims"}, name, errors.New("precondition mismatch"))
	}
	delete(f.claims, name)
	return nil
}

func (f *executionAPIFake) CreatePolicy(_ context.Context, policy *networkingv1.NetworkPolicy) (*networkingv1.NetworkPolicy, error) {
	if _, ok := f.policies[policy.Name]; ok {
		return nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "networkpolicies"}, policy.Name)
	}
	f.uid++
	created := policy.DeepCopy()
	created.Namespace, created.UID, created.ResourceVersion = f.namespace, types.UID("policy-uid-"+policy.Name), "1"
	f.policies[policy.Name] = created
	return created.DeepCopy(), nil
}

func (f *executionAPIFake) GetPolicy(_ context.Context, name string) (*networkingv1.NetworkPolicy, error) {
	policy := f.policies[name]
	if policy == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "networkpolicies"}, name)
	}
	return policy.DeepCopy(), nil
}

func (f *executionAPIFake) ListPolicies(context.Context) ([]networkingv1.NetworkPolicy, error) {
	policies := make([]networkingv1.NetworkPolicy, 0, len(f.policies))
	for _, policy := range f.policies {
		policies = append(policies, *policy.DeepCopy())
	}
	return policies, nil
}

func (f *executionAPIFake) DeletePolicy(_ context.Context, name string, uid types.UID, version string) error {
	policy := f.policies[name]
	if policy == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "networkpolicies"}, name)
	}
	if policy.UID != uid || policy.ResourceVersion != version {
		return apierrors.NewConflict(schema.GroupResource{Resource: "networkpolicies"}, name, errors.New("precondition mismatch"))
	}
	delete(f.policies, name)
	return nil
}

func (f *executionAPIFake) ListPodsForJob(_ context.Context, uid string) ([]corev1.Pod, error) {
	return append([]corev1.Pod(nil), f.pods[uid]...), nil
}

func TestPreparationHandoffRejectsMissingTerminationMessage(t *testing.T) {
	fixture := newExecutionProviderFixture(t)
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "prepare", UID: "prep-uid"}}
	fixture.api.addSuccessfulPod(job, "prepare-workspace")
	if _, err := fixture.provider.readPreparationHandoff(t.Context(), fixture.request, provider.ExecutionStageRecord{}, job); err == nil ||
		!strings.Contains(err.Error(), "termination message is unavailable") {
		t.Fatalf("successful Pod without a termination receipt: %v", err)
	}
}

func TestExecutionJobLabelsAllowOnlyBoundKubernetesDefaults(t *testing.T) {
	want := &batchv1.Job{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
		Labels: map[string]string{"atg.lightpath.io/maven-job": "maven"},
	}}}}
	got := want.DeepCopy()
	got.Name, got.UID = "maven", "maven-uid"
	labels := got.Spec.Template.Labels
	labels[batchv1.ControllerUidLabel], labels["controller-uid"] = string(got.UID), string(got.UID)
	labels[batchv1.JobNameLabel], labels["job-name"] = got.Name, got.Name
	if !matchExecutionJobLabels(want, got) {
		t.Fatal("rejected labels generated by Kubernetes for this Job")
	}
	labels[batchv1.ControllerUidLabel] = "different-uid"
	if matchExecutionJobLabels(want, got) {
		t.Fatal("accepted controller UID for a different Job")
	}
	labels[batchv1.ControllerUidLabel] = string(got.UID)
	labels["unexpected"] = "might-select-a-policy"
	if matchExecutionJobLabels(want, got) {
		t.Fatal("accepted an unexpected label")
	}
}

func (f *executionAPIFake) addSuccessfulPod(job *batchv1.Job, container string) {
	f.pods[string(job.UID)] = []corev1.Pod{{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-" + job.Name, UID: types.UID("pod-uid-" + job.Name), OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: ptrTo(true),
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: container, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
		}}},
	}}
}

func ptrTo[T any](value T) *T { return &value }
