package kubejob

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
)

func TestClientUsesNamespacedJobAndReceiptAPIs(t *testing.T) {
	config, request := verifierFixture()
	want := request.ExpectedInputReceipt()
	message, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	const jobsPath = "/apis/batch/v1/namespaces/verification/jobs"
	const podsPath = "/api/v1/namespaces/verification/pods"
	var mu sync.Mutex
	var job batchv1.Job
	var launches, podLists int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			http.Error(w, "missing client token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", runtime.ContentTypeJSON)
		var response any
		switch {
		case r.Method == http.MethodPost && r.URL.Path == jobsPath:
			if launches != 0 {
				status := apierrors.NewAlreadyExists(jobResource, job.Name).ErrStatus
				status.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
				w.WriteHeader(http.StatusConflict)
				response = status
				break
			}
			if err := json.NewDecoder(r.Body).Decode(&job); err != nil || job.Name == "" || job.Kind != "Job" || job.APIVersion != "batch/v1" {
				t.Errorf("create payload is not a batch/v1 Job: %v", err)
				http.Error(w, "invalid Job payload", http.StatusBadRequest)
				return
			}
			launches++
			job.UID = "kube-uid"
			w.WriteHeader(http.StatusCreated)
			response = job
		case r.Method == http.MethodGet && launches == 1 && r.URL.Path == jobsPath+"/"+job.Name:
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			response = job
		case r.Method == http.MethodGet && r.URL.Path == podsPath && r.URL.Query().Get("labelSelector") == batchv1.ControllerUidLabel+"=kube-uid":
			podLists++
			response = corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: new(true)}}},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
					Name: verifierContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(message)}},
				}}},
			}}}
		default:
			t.Errorf("unexpected Kubernetes API request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("write Kubernetes response: %v", err)
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	connection := &rest.Config{Host: server.URL, BearerToken: "fixture-token", TLSClientConfig: rest.TLSClientConfig{CAData: ca}, ContentConfig: rest.ContentConfig{ContentType: runtime.ContentTypeJSON}}
	client, err := NewClient(connection, "verification", config)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := client.Submit(t.Context(), request)
	if err != nil || ref.ID != "kube-uid" {
		t.Fatalf("submit: %v, %v", ref, err)
	}
	restarted, err := NewClient(connection, "verification", config)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := restarted.Submit(t.Context(), request); err != nil || again != ref {
		t.Fatalf("redelivery: %v, %v; want %v", again, err, ref)
	}
	request.KnownJob = ref
	if got, err := restarted.CollectReceipt(t.Context(), request); err != nil || got == nil || *got != want {
		t.Fatalf("collect receipt: %v, %v; want %+v", got, err, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if launches != 1 || podLists != 1 {
		t.Fatalf("launches=%d pod lists=%d; want one each", launches, podLists)
	}
}
