package kubejob

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func verifierFixture() (Config, provider.SubmitRequest) {
	config := Config{Image: "example.invalid/verifier@sha256:" + strings.Repeat("a", 64), ServiceAccount: "verifier", Endpoint: "https://s3.example.invalid", Bucket: "artifacts", Region: "us-east-1"}
	task := artifact.Reference{URI: "s3://artifacts/task", Digest: "sha256:" + strings.Repeat("b", 64), MediaType: "application/json", SizeBytes: 100}
	profile := artifact.Reference{URI: "s3://artifacts/profile", Digest: "sha256:" + strings.Repeat("c", 64), MediaType: "application/vnd.atg.execution-profile+json", SizeBytes: 200}
	return config, provider.SubmitRequest{SubmissionToken: "token-1", AttemptID: "attempt-1", TaskID: "task-1", TaskSpecDigest: task.Digest,
		ProfileID: "profile-1", ProfileVersion: "1.0.0", ProfileDigest: profile.Digest, TaskSpecArtifact: task, ProfileArtifact: profile}
}

func TestVerifierRecoversLostAcknowledgementAndRejectsReplacement(t *testing.T) {
	ctx := context.Background()
	jobs := &fakeJobs{loseAck: true}
	config, request := verifierFixture()
	newVerifier := func() *Verifier {
		t.Helper()
		v, err := NewVerifier(jobs, config)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if _, err := newVerifier().Submit(ctx, request); !errors.Is(err, context.DeadlineExceeded) || jobs.creates != 1 {
		t.Fatalf("lost acknowledgement: %v, creates=%d", err, jobs.creates)
	}
	job := jobs.job
	pod := job.Spec.Template.Spec
	container := pod.Containers[0]
	var sent provider.SubmitRequest
	if len(container.Args) != 4 || container.Args[0] != "-request-json" || json.Unmarshal([]byte(container.Args[1]), &sent) != nil || sent != request || container.Image != config.Image ||
		container.Args[2] != "-receipt-file" || container.Args[3] != container.TerminationMessagePath || container.TerminationMessagePolicy != corev1.TerminationMessageReadFile {
		t.Fatalf("unexpected verifier invocation: %#v", container)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 || job.Spec.TTLSecondsAfterFinished != nil ||
		job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 120 || pod.RestartPolicy != corev1.RestartPolicyNever ||
		pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken || !*container.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatalf("unexpected Job lifecycle or isolation settings: %#v", job.Spec)
	}
	v := newVerifier()
	ref, phase, err := v.Observe(ctx, request)
	if err != nil || ref.ID != "uid-1" || phase != Pending || jobs.creates != 1 {
		t.Fatalf("restart observation = %v, %v, %v; creates=%d", ref, phase, err, jobs.creates)
	}
	if got, err := v.Submit(ctx, request); err != nil || got != ref || jobs.creates != 1 {
		t.Fatalf("redelivery = %v, %v; creates=%d", got, err, jobs.creates)
	}
	changed := request
	changed.ProfileArtifact.SizeBytes++
	if _, err := v.Submit(ctx, changed); !errors.Is(err, provider.ErrAttemptConflict) {
		t.Fatalf("reused token with different input = %v", err)
	}
	request.KnownJob = ref
	jobs.job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if got, phase, err := v.Observe(ctx, request); err != nil || got != ref || phase != AwaitingReceipt {
		t.Fatalf("Job complete = %v, %v, %v; want awaiting receipt", got, phase, err)
	}
	want := request.ExpectedInputReceipt()
	message, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	finishedPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: new(true),
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: verifierContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(message)}},
		}}},
	}
	for _, tc := range []struct {
		phase  Phase
		status batchv1.JobStatus
	}{
		{phase: Pending},
		{phase: Running, status: batchv1.JobStatus{Active: 1}},
		{phase: Failed, status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}},
	} {
		t.Run("no receipt lookup while "+string(tc.phase), func(t *testing.T) {
			previous := jobs.job.Status
			jobs.job.Status = tc.status
			defer func() { jobs.job.Status = previous }()
			got, err := v.CollectReceipt(ctx, podListFunc(func(metav1.ListOptions) (*corev1.PodList, error) {
				t.Error("listed Pods before successful Job completion")
				return &corev1.PodList{Items: []corev1.Pod{finishedPod}}, nil
			}), request)
			if got != nil || err != nil {
				t.Fatalf("receipt = %v, %v; want no receipt and no error", got, err)
			}
		})
	}
	t.Run("duplicate matching receipts", func(t *testing.T) {
		first, second := finishedPod.DeepCopy(), finishedPod.DeepCopy()
		first.Name, first.UID = "verifier-first", "pod-uid-1"
		second.Name, second.UID = "verifier-second", "pod-uid-2"
		got, err := v.CollectReceipt(ctx, podListFunc(func(metav1.ListOptions) (*corev1.PodList, error) {
			return &corev1.PodList{Items: []corev1.Pod{*first, *second}}, nil
		}), request)
		if got != nil || !errors.Is(err, ErrInvalidReceipt) {
			t.Fatalf("receipt = %v, %v; want no receipt and ErrInvalidReceipt", got, err)
		}
	})
	for _, tc := range []struct {
		name     string
		mutate   func(*corev1.Pod)
		verified bool
		err      error
	}{
		{name: "matching receipt", verified: true},
		{name: "no receipt", mutate: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Terminated.Message = "" }},
		{name: "different owner UID", mutate: func(p *corev1.Pod) { p.OwnerReferences[0].UID = "unrelated" }},
		{name: "wrong container", mutate: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Name = "other" }},
		{name: "nonzero exit", mutate: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1 }},
		{name: "wrong digest", mutate: func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].State.Terminated.Message = strings.ReplaceAll(string(message), request.ProfileDigest, request.TaskSpecDigest)
		}, err: ErrInvalidReceipt},
		{name: "trailing document", mutate: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Terminated.Message += " {}" }, err: ErrInvalidReceipt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := finishedPod.DeepCopy()
			if tc.mutate != nil {
				tc.mutate(candidate)
			}
			got, err := v.CollectReceipt(ctx, podListFunc(func(opts metav1.ListOptions) (*corev1.PodList, error) {
				if opts.LabelSelector != batchv1.ControllerUidLabel+"="+ref.ID {
					t.Fatalf("incorrect pod selector: %q", opts.LabelSelector)
				}
				return &corev1.PodList{Items: []corev1.Pod{*candidate}}, nil
			}), request)
			if !errors.Is(err, tc.err) || (got != nil) != tc.verified || got != nil && *got != want {
				t.Fatalf("receipt = %v, %v; want verified=%t error=%v", got, err, tc.verified, tc.err)
			}
		})
	}
	t.Run("receipt retained and recovered after Job removal", func(t *testing.T) {
		root := t.TempDir()
		store, err := artifact.NewFileStore(root, 4096)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		noReceipt := podListFunc(func(metav1.ListOptions) (*corev1.PodList, error) { return &corev1.PodList{}, nil })
		if got, err := v.RetainAndRequestCleanup(ctx, noReceipt, store, request); err != nil || got != (artifact.Ref{}) || jobs.deletes != 0 {
			t.Fatalf("retention without receipt = %v, %v; want no reference or deletion", got, err)
		}
		matching := podListFunc(func(metav1.ListOptions) (*corev1.PodList, error) {
			return &corev1.PodList{Items: []corev1.Pod{finishedPod}}, nil
		})
		fault := errors.New("store unavailable")
		if got, err := v.RetainAndRequestCleanup(ctx, matching, failingReceiptStore{Store: store, err: fault}, request); !errors.Is(err, fault) || got != (artifact.Ref{}) || jobs.deletes != 0 {
			t.Fatalf("failed write = %v, %v; want store error and no reference or deletion", got, err)
		}
		jobs.deleteErr = fault
		retained, err := v.RetainAndRequestCleanup(ctx, matching, store, request)
		if !errors.Is(err, fault) || retained.Digest == "" || jobs.deletes != 1 || jobs.job == nil {
			t.Fatalf("failed delete = %v, %v; want retained reference and Job left intact", retained, err)
		}
		jobs.deleteErr = nil
		if got, err := v.RetainAndRequestCleanup(ctx, matching, store, request); err != nil || got != retained || jobs.deletes != 2 || jobs.job != nil {
			t.Fatalf("retry cleanup = %v, %v; want %v and Job removed", got, err, retained)
		}
		content, err := store.Get(ctx, retained.Digest, retained.SizeBytes)
		var record struct {
			Version        int                   `json:"version"`
			JobUID         string                `json:"job_uid"`
			DispatchSHA256 string                `json:"dispatch_sha256"`
			Receipt        provider.InputReceipt `json:"receipt"`
		}
		if err != nil || json.Unmarshal(content, &record) != nil || record.Version != 1 || record.JobUID != ref.ID ||
			record.DispatchSHA256 != job.Annotations[bindingAnnotation] || record.Receipt != want {
			t.Fatalf("stored evidence = %s, %v; want receipt bound to Job and dispatch", content, err)
		}
		reopened, err := artifact.NewFileStore(root, 4096)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		defer func() { jobs.job = job }()
		noPodLookup := podListFunc(func(metav1.ListOptions) (*corev1.PodList, error) {
			t.Fatal("listed Pods after Job removal")
			return nil, nil
		})
		restarted := newVerifier()
		gets := jobs.gets
		if got, err := restarted.RetainReceipt(ctx, noPodLookup, reopened, request); err != nil || got != retained || jobs.creates != 1 || jobs.gets != gets {
			t.Fatalf("recover = %v, %v; want %v without Job lookup or relaunch (lookups=%d, launches=%d)", got, err, retained, jobs.gets-gets, jobs.creates)
		}
		wrongJob := request
		wrongJob.KnownJob.ID = "different-uid"
		if got, err := restarted.RetainReceipt(ctx, noPodLookup, reopened, wrongJob); err != nil || got != (artifact.Ref{}) {
			t.Fatalf("recover for different Job = %v, %v; want no reference", got, err)
		}
		wrongDispatch := request
		wrongDispatch.ProfileArtifact.SizeBytes++
		if got, err := restarted.RetainReceipt(ctx, noPodLookup, reopened, wrongDispatch); err != nil || got != (artifact.Ref{}) {
			t.Fatalf("recover for changed dispatch = %v, %v; want no reference", got, err)
		}
		if got, err := restarted.RetainAndRequestCleanup(ctx, noPodLookup, reopened, request); err != nil || got != retained {
			t.Fatalf("cleanup already absent Job = %v, %v; want %v", got, err, retained)
		}
		jobs.job = job.DeepCopy()
		jobs.job.UID = "replacement"
		if got, err := restarted.RetainAndRequestCleanup(ctx, noPodLookup, reopened, request); !apierrors.IsConflict(err) || got != retained || jobs.job == nil || jobs.job.UID != "replacement" {
			t.Fatalf("replacement cleanup = %v, %v; want evidence preserved and replacement untouched", got, err)
		}
	})
	jobs.job.UID = "replacement"
	if _, err := v.CollectReceipt(ctx, podListFunc(func(metav1.ListOptions) (*corev1.PodList, error) {
		t.Fatal("listed pods for replacement Job")
		return nil, nil
	}), request); !errors.Is(err, provider.ErrAttemptConflict) {
		t.Fatalf("replacement receipt collection = %v", err)
	}
	if _, _, err := v.Observe(ctx, request); !errors.Is(err, provider.ErrAttemptConflict) {
		t.Fatalf("replacement observation = %v", err)
	}
	jobs.job = nil
	if got, phase, err := v.Observe(ctx, request); err != nil || got != ref || phase != OutcomeUnknown || jobs.creates != 1 {
		t.Fatalf("missing Job = %v, %v, %v; creates=%d", got, phase, err, jobs.creates)
	}
	if _, err := v.Submit(ctx, request); !apierrors.IsNotFound(err) || jobs.creates != 1 {
		t.Fatalf("submit with missing known Job = %v; creates=%d", err, jobs.creates)
	}
}

func TestVerifierPinsOpenShiftSCCOnPodTemplate(t *testing.T) {
	config, request := verifierFixture()
	jobs := &fakeJobs{}
	config.RequiredSCC = "restricted-v2"
	v, err := NewVerifier(jobs, config)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := v.Submit(t.Context(), request)
	if err != nil || jobs.job == nil || jobs.job.Spec.Template.Annotations["openshift.io/required-scc"] != "restricted-v2" {
		t.Fatalf("submit did not set required SCC on the Pod template: %v", err)
	}
	request.KnownJob = ref
	delete(jobs.job.Spec.Template.Annotations, "openshift.io/required-scc")
	if _, _, err := v.Observe(t.Context(), request); !errors.Is(err, provider.ErrAttemptConflict) {
		t.Fatalf("observation with missing required SCC: %v; want attempt conflict", err)
	}
}

type failingReceiptStore struct {
	artifact.Store
	err error
}

func (s failingReceiptStore) Put(context.Context, []byte) (artifact.Ref, error) {
	return artifact.Ref{}, s.err
}

type podListFunc func(metav1.ListOptions) (*corev1.PodList, error)

func (f podListFunc) List(_ context.Context, opts metav1.ListOptions) (*corev1.PodList, error) {
	return f(opts)
}

type fakeJobs struct {
	job       *batchv1.Job
	creates   int
	gets      int
	deletes   int
	deleteErr error
	loseAck   bool
}

func (f *fakeJobs) Delete(_ context.Context, name string, opts metav1.DeleteOptions) error {
	f.deletes++
	if opts.Preconditions == nil || opts.Preconditions.UID == nil || opts.PropagationPolicy == nil || *opts.PropagationPolicy != metav1.DeletePropagationForeground {
		return apierrors.NewBadRequest("missing cleanup safeguards")
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if f.job == nil || f.job.Name != name {
		return apierrors.NewNotFound(jobResource, name)
	}
	if f.job.UID != *opts.Preconditions.UID {
		return apierrors.NewConflict(jobResource, name, errors.New("Job UID differs"))
	}
	f.job = nil
	return nil
}

var jobResource = schema.GroupResource{Group: "batch", Resource: "jobs"}

func (f *fakeJobs) Create(_ context.Context, job *batchv1.Job, _ metav1.CreateOptions) (*batchv1.Job, error) {
	if f.job != nil {
		return nil, apierrors.NewAlreadyExists(jobResource, job.Name)
	}
	f.creates++
	f.job = job.DeepCopy()
	f.job.UID = "uid-1"
	if f.loseAck {
		return nil, context.DeadlineExceeded
	}
	return f.job.DeepCopy(), nil
}

func (f *fakeJobs) Get(_ context.Context, name string, _ metav1.GetOptions) (*batchv1.Job, error) {
	f.gets++
	if f.job == nil || f.job.Name != name {
		return nil, apierrors.NewNotFound(jobResource, name)
	}
	return f.job.DeepCopy(), nil
}
