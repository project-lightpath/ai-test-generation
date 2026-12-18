package tekton

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestDynamicAPICreatesAndReadsNamespacedTaskRun(t *testing.T) {
	client := newFakeDynamicClient()
	client.PrependReactor("create", "taskruns", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		object.SetUID("taskrun-uid-1")
		object.SetResourceVersion("1")
		if err := client.Tracker().Create(taskRunsResource, object, "atg-test"); err != nil {
			return true, nil, err
		}
		return true, object, nil
	})
	api, err := NewDynamicAPI(client, "atg-test")
	if err != nil {
		t.Fatal(err)
	}
	expected, err := Render(validConfig(TaskRunKind, "atg-worker"), validRequest())
	if err != nil {
		t.Fatal(err)
	}
	created, err := api.CreateRun(context.Background(), expected)
	if err != nil {
		t.Fatal(err)
	}
	if created.Metadata.UID != "taskrun-uid-1" || created.Metadata.ResourceVersion != "1" || created.Spec == nil {
		t.Fatalf("created Tekton TaskRun = %#v", created)
	}
	got, err := api.GetRun(context.Background(), "atg-test", TaskRunKind, expected.Metadata.Name)
	if err != nil || got.Metadata.UID != created.Metadata.UID || got.Metadata.Annotations["atg-task-spec-digest"] != expected.Metadata.Annotations["atg-task-spec-digest"] {
		t.Fatalf("GetRun = %#v, %v", got, err)
	}
	if _, err := api.GetRun(context.Background(), "other-namespace", TaskRunKind, expected.Metadata.Name); !errors.Is(err, ErrInvalidResource) {
		t.Fatalf("cross-namespace GetRun error = %v", err)
	}
}

func TestDynamicAPIReadsTaskRunResults(t *testing.T) {
	client := newFakeDynamicClient()
	resource, err := Render(validConfig(TaskRunKind, "atg-worker"), validRequest())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(resource)
	if err != nil {
		t.Fatal(err)
	}
	var object unstructured.Unstructured
	if err := json.Unmarshal(encoded, &object.Object); err != nil {
		t.Fatal(err)
	}
	object.SetUID("taskrun-uid-results")
	object.SetResourceVersion("17")
	if err := unstructured.SetNestedSlice(object.Object, []any{
		map[string]any{"name": "commit", "value": "0123456789abcdef"},
	}, "status", "results"); err != nil {
		t.Fatal(err)
	}
	if err := client.Tracker().Create(taskRunsResource, &object, resource.Metadata.Namespace); err != nil {
		t.Fatal(err)
	}
	api, err := NewDynamicAPI(client, resource.Metadata.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	got, err := api.GetRun(context.Background(), resource.Metadata.Namespace, TaskRunKind, resource.Metadata.Name)
	if err != nil || got.Status == nil || len(got.Status.Results) != 1 || got.Status.Results[0] != (provider.TaskResult{Name: "commit", Value: "0123456789abcdef"}) {
		t.Fatalf("TaskRun status results = %#v, %v", got.Status, err)
	}
}

func TestDynamicAPICreatesListsAndDeletesNetworkPoliciesWithUIDAndResourceVersion(t *testing.T) {
	client := newFakeDynamicClient()
	client.PrependReactor("create", "networkpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		object.SetUID("policy-uid-1")
		object.SetResourceVersion("policy-rv-1")
		if err := client.Tracker().Create(networkPoliciesResource, object, "atg-test"); err != nil {
			return true, nil, err
		}
		return true, object, nil
	})
	var deleteOptions metav1.DeleteOptions
	client.PrependReactor("delete", "networkpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deleteAction := action.(k8stesting.DeleteAction)
		deleteOptions = deleteAction.GetDeleteOptions()
		if err := client.Tracker().Delete(networkPoliciesResource, "atg-test", deleteAction.GetName()); err != nil {
			return true, nil, err
		}
		return true, nil, nil
	})
	api, err := NewDynamicAPI(client, "atg-test")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := RenderNetworkPolicy(validConfig(TaskRunKind, "atg-worker"), validRequest())
	if err != nil {
		t.Fatal(err)
	}
	created, err := api.CreateNetworkPolicy(context.Background(), policy)
	if err != nil || created.UID != "policy-uid-1" || created.ResourceVersion != "policy-rv-1" {
		t.Fatalf("created policy = %#v, %v", created, err)
	}
	got, err := api.GetNetworkPolicy(context.Background(), policy.Name)
	if err != nil || got.UID != created.UID || got.Annotations["atg-networkpolicy-spec-sha256"] == "" {
		t.Fatalf("GetNetworkPolicy = %#v, %v", got, err)
	}
	listed, err := api.ListNetworkPolicies(context.Background())
	if err != nil || len(listed) != 1 || listed[0].UID != created.UID {
		t.Fatalf("ListNetworkPolicies = %#v, %v", listed, err)
	}
	stale := got.DeepCopy()
	stale.ResourceVersion = "stale-rv"
	if deleted, err := api.DeleteNetworkPolicy(context.Background(), stale); deleted || !errors.Is(err, provider.ErrAttemptConflict) {
		t.Fatalf("stale policy deletion = %t, %v", deleted, err)
	}
	deleted, err := api.DeleteNetworkPolicy(context.Background(), got)
	if err != nil || !deleted || deleteOptions.Preconditions == nil ||
		deleteOptions.Preconditions.UID == nil || *deleteOptions.Preconditions.UID != created.UID ||
		deleteOptions.Preconditions.ResourceVersion == nil || *deleteOptions.Preconditions.ResourceVersion != created.ResourceVersion {
		t.Fatalf("policy deletion = %t, %v options=%#v", deleted, err, deleteOptions)
	}
	if confirmed, err := api.ConfirmNetworkPolicyDeletion(context.Background(), got); err != nil || !confirmed {
		t.Fatalf("policy deletion confirmation = %t, %v", confirmed, err)
	}
}

func TestDynamicAPICreateNetworkPolicyPreservesUnknownOutcome(t *testing.T) {
	client := newFakeDynamicClient()
	client.PrependReactor("create", "networkpolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection reset after request")
	})
	api, err := NewDynamicAPI(client, "atg-test")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := RenderNetworkPolicy(validConfig(TaskRunKind, "atg-worker"), validRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.CreateNetworkPolicy(context.Background(), policy); !errors.Is(err, ErrPolicyCreateAckLost) {
		t.Fatalf("lost policy create acknowledgement = %v", err)
	}
}

func TestDynamicAPICreateDistinguishesDefiniteRejectionFromLostAcknowledgement(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{name: "already exists", err: apierrors.NewAlreadyExists(taskRunsResource.GroupResource(), "atg-taskrun"), want: ErrAlreadyExists},
		{name: "forbidden", err: apierrors.NewForbidden(taskRunsResource.GroupResource(), "atg-taskrun", errors.New("denied")), want: ErrForbidden},
		{name: "invalid", err: apierrors.NewInvalid(tektonGroupVersion.WithKind("TaskRun").GroupKind(), "atg-taskrun", nil), want: ErrInvalidResource},
		{name: "transport timeout", err: errors.New("connection reset after request"), want: ErrCreateAckLost},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := newFakeDynamicClient()
			client.PrependReactor("create", "taskruns", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, test.err
			})
			api, err := NewDynamicAPI(client, "atg-test")
			if err != nil {
				t.Fatal(err)
			}
			run, err := Render(validConfig(TaskRunKind, "atg-worker"), validRequest())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := api.CreateRun(context.Background(), run); !errors.Is(err, test.want) {
				t.Fatalf("CreateRun error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestDynamicAPIRequestsVersionedCancellationWithFreshUIDAndResourceVersion(t *testing.T) {
	tests := []struct {
		kind   RunKind
		name   string
		status string
	}{
		{kind: TaskRunKind, name: "atg-taskrun", status: "TaskRunCancelled"},
		{kind: PipelineRunKind, name: "atg-pipelinerun", status: "PipelineRunCancelled"},
	}
	for _, test := range tests {
		t.Run(string(test.kind), func(t *testing.T) {
			client := newFakeDynamicClient()
			seeded := seedRunObject(t, client, test.kind, test.name, "run-uid-1", "rv-1",
				map[string]any{"taskRef": map[string]any{"name": "worker"}}, map[string]string{"tekton.dev/test": "keep"},
				[]metav1.OwnerReference{{APIVersion: APIVersion, Kind: string(PipelineRunKind), Name: "parent", UID: types.UID("parent-uid"), Controller: boolPtr(true)}})
			run, err := resourceFromObject(seeded)
			if err != nil {
				t.Fatal(err)
			}
			api, err := NewDynamicAPI(client, "atg-test")
			if err != nil {
				t.Fatal(err)
			}
			updated, err := api.RequestCancellation(context.Background(), run)
			if err != nil {
				t.Fatal(err)
			}
			var spec map[string]any
			if err := json.Unmarshal(updated.Spec, &spec); err != nil {
				t.Fatal(err)
			}
			if spec["status"] != test.status || updated.Metadata.UID != run.Metadata.UID {
				t.Fatalf("cancellation update = %#v, spec %#v", updated.Metadata, spec)
			}
			persisted, err := client.Resource(resourceForTest(test.kind)).Namespace("atg-test").Get(context.Background(), test.name, metav1.GetOptions{})
			if err != nil || persisted.GetLabels()["tekton.dev/test"] != "keep" || len(persisted.GetOwnerReferences()) != 1 || string(persisted.GetOwnerReferences()[0].UID) != "parent-uid" {
				t.Fatalf("cancellation update lost existing metadata: object=%#v err=%v", persisted, err)
			}
			stale := run
			stale.Metadata.ResourceVersion = "stale-rv"
			if _, err := api.RequestCancellation(context.Background(), stale); !errors.Is(err, provider.ErrAttemptConflict) {
				t.Fatalf("stale cancellation error = %v", err)
			}
		})
	}
}

func TestDynamicAPIDeletionConfirmationWaitsForOwnedTaskRunAndPods(t *testing.T) {
	for _, kind := range []RunKind{TaskRunKind, PipelineRunKind} {
		t.Run(string(kind), func(t *testing.T) {
			client := newFakeDynamicClient()
			run := seedRun(t, client, kind, "atg-run", "run-uid-1", "rv-1", map[string]any{"taskRef": map[string]any{"name": "worker"}})
			api, err := NewDynamicAPI(client, "atg-test")
			if err != nil {
				t.Fatal(err)
			}
			if confirmed, err := api.ConfirmDeletion(context.Background(), run); err != nil || confirmed {
				t.Fatalf("existing run deletion confirmation = %t, %v", confirmed, err)
			}
			if err := client.Tracker().Delete(resourceForTest(kind), "atg-test", run.Metadata.Name); err != nil {
				t.Fatal(err)
			}

			var childTaskRun *unstructured.Unstructured
			podTaskRunName, podTaskRunUID := run.Metadata.Name, run.Metadata.UID
			podLabels := map[string]any{"tekton.dev/taskRun": podTaskRunName, "tekton.dev/taskRunUID": podTaskRunUID}
			if kind == PipelineRunKind {
				podTaskRunName, podTaskRunUID = "atg-child", "taskrun-uid-1"
				childTaskRun = seedRunObject(t, client, TaskRunKind, "atg-child", "taskrun-uid-1", "rv-1", map[string]any{"taskRef": map[string]any{"name": "worker"}}, map[string]string{
					"tekton.dev/pipelineRun":    run.Metadata.Name,
					"tekton.dev/pipelineRunUID": run.Metadata.UID,
				}, []metav1.OwnerReference{{APIVersion: APIVersion, Kind: string(PipelineRunKind), Name: run.Metadata.Name, UID: types.UID(run.Metadata.UID), Controller: boolPtr(true)}})
				podLabels = map[string]any{
					"tekton.dev/taskRun": podTaskRunName, "tekton.dev/taskRunUID": podTaskRunUID,
					"tekton.dev/pipelineRun": run.Metadata.Name, "tekton.dev/pipelineRunUID": run.Metadata.UID,
				}
			}
			pod := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Pod",
				"metadata": map[string]any{
					"name": "atg-run-pod", "namespace": "atg-test",
					"labels":          podLabels,
					"ownerReferences": []any{map[string]any{"apiVersion": APIVersion, "kind": string(TaskRunKind), "name": podTaskRunName, "uid": podTaskRunUID, "controller": true}},
				},
				"spec": map[string]any{"containers": []any{map[string]any{"name": "step-test", "image": "example.invalid/worker"}}},
			}}
			if err := client.Tracker().Create(podsResource, pod, "atg-test"); err != nil {
				t.Fatal(err)
			}
			if confirmed, err := api.ConfirmDeletion(context.Background(), run); err != nil || confirmed {
				t.Fatalf("owned workload deletion confirmation = %t, %v", confirmed, err)
			}
			if childTaskRun != nil {
				if err := client.Tracker().Delete(taskRunsResource, "atg-test", childTaskRun.GetName()); err != nil {
					t.Fatal(err)
				}
			}
			if err := client.Tracker().Delete(podsResource, "atg-test", pod.GetName()); err != nil {
				t.Fatal(err)
			}
			if confirmed, err := api.ConfirmDeletion(context.Background(), run); err != nil || !confirmed {
				t.Fatalf("fully deleted run confirmation = %t, %v", confirmed, err)
			}
		})
	}
}

func TestDynamicAPIDeleteUsesUIDAndResourceVersionPreconditions(t *testing.T) {
	client := newFakeDynamicClient()
	run := seedRun(t, client, TaskRunKind, "atg-run", "run-uid-1", "rv-1", map[string]any{"taskRef": map[string]any{"name": "worker"}})
	api, err := NewDynamicAPI(client, "atg-test")
	if err != nil {
		t.Fatal(err)
	}
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": "atg-run-pod", "namespace": "atg-test",
			"labels": map[string]any{"tekton.dev/taskRunUID": run.Metadata.UID},
			"ownerReferences": []any{map[string]any{
				"apiVersion": APIVersion, "kind": string(TaskRunKind), "name": run.Metadata.Name,
				"uid": run.Metadata.UID, "controller": true,
			}},
		},
		"spec": map[string]any{"containers": []any{map[string]any{"name": "step-test", "image": "example.invalid/worker"}}},
	}}
	if err := client.Tracker().Create(podsResource, pod, "atg-test"); err != nil {
		t.Fatal(err)
	}
	var options metav1.DeleteOptions
	var sawDelete bool
	client.PrependReactor("delete", "taskruns", func(action k8stesting.Action) (bool, runtime.Object, error) {
		options = action.(k8stesting.DeleteAction).GetDeleteOptions()
		sawDelete = true
		return false, nil, nil
	})
	confirmed, err := api.DeleteRun(context.Background(), run)
	if err != nil || confirmed {
		t.Fatalf("delete with a remaining Pod = %t, %v", confirmed, err)
	}
	if !sawDelete || options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != types.UID(run.Metadata.UID) ||
		options.Preconditions.ResourceVersion == nil || *options.Preconditions.ResourceVersion != run.Metadata.ResourceVersion ||
		options.PropagationPolicy == nil || *options.PropagationPolicy != metav1.DeletePropagationForeground {
		t.Fatalf("delete options lack UID/RV foreground preconditions: %#v", options)
	}
	if err := client.Tracker().Delete(podsResource, "atg-test", pod.GetName()); err != nil {
		t.Fatal(err)
	}
	confirmed, err = api.ConfirmDeletion(context.Background(), run)
	if err != nil || !confirmed {
		t.Fatalf("delete confirmation after owned Pod removal = %t, %v", confirmed, err)
	}
}

func seedRun(t *testing.T, client *dynamicfake.FakeDynamicClient, kind RunKind, name, uid, resourceVersion string, spec map[string]any) Resource {
	t.Helper()
	object := seedRunObject(t, client, kind, name, uid, resourceVersion, spec, nil, nil)
	run, err := resourceFromObject(object)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func seedRunObject(t *testing.T, client *dynamicfake.FakeDynamicClient, kind RunKind, name, uid, resourceVersion string, spec map[string]any, runLabels map[string]string, owners []metav1.OwnerReference) *unstructured.Unstructured {
	t.Helper()
	apiVersion := APIVersion
	if kind == "Pod" {
		apiVersion = "v1"
	}
	labels := map[string]any{}
	for key, value := range runLabels {
		labels[key] = value
	}
	ownerReferences := make([]any, 0, len(owners))
	for _, owner := range owners {
		ownerReferences = append(ownerReferences, map[string]any{
			"apiVersion": owner.APIVersion, "kind": owner.Kind, "name": owner.Name,
			"uid": string(owner.UID), "controller": owner.Controller != nil && *owner.Controller,
		})
	}
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": string(kind),
		"metadata": map[string]any{
			"name": name, "namespace": "atg-test", "uid": uid, "resourceVersion": resourceVersion,
			"labels": labels, "ownerReferences": ownerReferences,
		},
		"spec": spec,
	}}
	if err := client.Tracker().Create(resourceForTest(kind), object, "atg-test"); err != nil {
		t.Fatal(err)
	}
	return object
}

func resourceForTest(kind RunKind) schema.GroupVersionResource {
	switch kind {
	case TaskRunKind:
		return taskRunsResource
	case PipelineRunKind:
		return pipelineRunsResource
	default:
		return podsResource
	}
}

func boolPtr(value bool) *bool { return &value }

func newFakeDynamicClient() *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		taskRunsResource:        "TaskRunList",
		pipelineRunsResource:    "PipelineRunList",
		podsResource:            "PodList",
		networkPoliciesResource: "NetworkPolicyList",
	})
}
