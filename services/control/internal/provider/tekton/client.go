package tekton

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

var (
	tektonGroupVersion      = schema.GroupVersion{Group: "tekton.dev", Version: "v1"}
	taskRunsResource        = tektonGroupVersion.WithResource("taskruns")
	pipelineRunsResource    = tektonGroupVersion.WithResource("pipelineruns")
	podsResource            = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	networkPoliciesResource = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}
)

// DynamicAPI implements the namespaced Tekton API boundary. It does not create
// Task or Pipeline definitions; those are separately versioned deployment inputs.
type DynamicAPI struct {
	client    dynamic.Interface
	namespace string
}

func NewDynamicAPI(client dynamic.Interface, namespace string) (*DynamicAPI, error) {
	if client == nil || len(validation.IsDNS1123Label(namespace)) != 0 {
		return nil, errors.New("Tekton API requires a dynamic client and valid namespace")
	}
	return &DynamicAPI{client: client, namespace: namespace}, nil
}

func NewDynamicAPIForConfig(connection *rest.Config, namespace string) (*DynamicAPI, error) {
	if connection == nil || connection.Host == "" {
		return nil, errors.New("Tekton API requires an explicit Kubernetes API host")
	}
	client, err := dynamic.NewForConfig(connection)
	if err != nil {
		return nil, fmt.Errorf("create Tekton dynamic client: %w", err)
	}
	return NewDynamicAPI(client, namespace)
}

func (a *DynamicAPI) CreateRun(ctx context.Context, run Resource) (Resource, error) {
	resource, err := a.resourceInterface(run.Metadata.Namespace, run.Kind, run.Metadata.Name)
	if err != nil || run.APIVersion != APIVersion || len(run.Spec) == 0 || !json.Valid(run.Spec) ||
		run.Metadata.UID != "" || run.Metadata.ResourceVersion != "" || run.Status != nil {
		return Resource{}, ErrInvalidResource
	}
	encoded, err := json.Marshal(run)
	if err != nil {
		return Resource{}, ErrInvalidResource
	}
	object := &unstructured.Unstructured{}
	if err := json.Unmarshal(encoded, &object.Object); err != nil {
		return Resource{}, ErrInvalidResource
	}
	created, err := resource.Create(ctx, object, metav1.CreateOptions{})
	if err != nil {
		switch {
		case apierrors.IsAlreadyExists(err):
			return Resource{}, ErrAlreadyExists
		case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
			return Resource{}, ErrForbidden
		case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
			return Resource{}, ErrInvalidResource
		default:
			// A transport failure after POST cannot establish whether the API server
			// persisted the run. Preserve that ambiguity for provider reconciliation.
			return Resource{}, fmt.Errorf("%w: %v", ErrCreateAckLost, err)
		}
	}
	return resourceFromObject(created)
}

func (a *DynamicAPI) GetRun(ctx context.Context, namespace string, kind RunKind, name string) (Resource, error) {
	resource, err := a.resourceInterface(namespace, kind, name)
	if err != nil {
		return Resource{}, err
	}
	object, err := resource.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Resource{}, ErrNotFound
	}
	if err != nil {
		return Resource{}, err
	}
	return resourceFromObject(object)
}

func (a *DynamicAPI) RequestCancellation(ctx context.Context, expected Resource) (Resource, error) {
	resource, err := a.resourceInterface(expected.Metadata.Namespace, expected.Kind, expected.Metadata.Name)
	if err != nil {
		return Resource{}, err
	}
	if expected.Metadata.UID == "" || expected.Metadata.ResourceVersion == "" {
		return Resource{}, provider.ErrAttemptConflict
	}
	current, err := resource.Get(ctx, expected.Metadata.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Resource{}, ErrNotFound
	}
	if err != nil {
		return Resource{}, err
	}
	if string(current.GetUID()) != expected.Metadata.UID || current.GetResourceVersion() != expected.Metadata.ResourceVersion {
		return Resource{}, provider.ErrAttemptConflict
	}
	currentRun, err := resourceFromObject(current)
	if err != nil {
		return Resource{}, err
	}
	if currentRun.Status != nil && currentRun.Status.CompletionTime != nil {
		return currentRun, nil
	}
	if runCancellationRequested(currentRun.Spec) {
		return currentRun, nil
	}
	status, err := cancellationSpecStatus(currentRun.Kind)
	if err != nil {
		return Resource{}, err
	}
	spec, found, err := unstructured.NestedMap(current.Object, "spec")
	if err != nil || !found || spec == nil {
		return Resource{}, ErrInvalidResource
	}
	spec["status"] = status
	if err := unstructured.SetNestedMap(current.Object, spec, "spec"); err != nil {
		return Resource{}, ErrInvalidResource
	}
	updated, err := resource.Update(ctx, current, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) {
		return Resource{}, provider.ErrAttemptConflict
	}
	if apierrors.IsNotFound(err) {
		return Resource{}, ErrNotFound
	}
	if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
		return Resource{}, ErrForbidden
	}
	if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
		return Resource{}, ErrInvalidResource
	}
	if err != nil {
		return Resource{}, err
	}
	return resourceFromObject(updated)
}

func (a *DynamicAPI) DeleteRun(ctx context.Context, expected Resource) (bool, error) {
	resource, err := a.resourceInterface(expected.Metadata.Namespace, expected.Kind, expected.Metadata.Name)
	if err != nil {
		return false, err
	}
	if expected.Metadata.UID == "" || expected.Metadata.ResourceVersion == "" {
		return false, provider.ErrAttemptConflict
	}
	propagation := metav1.DeletePropagationForeground
	uid, resourceVersion := types.UID(expected.Metadata.UID), expected.Metadata.ResourceVersion
	err = resource.Delete(ctx, expected.Metadata.Name, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
		Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion},
	})
	if apierrors.IsNotFound(err) {
		return a.ConfirmDeletion(ctx, expected)
	}
	if apierrors.IsConflict(err) {
		return false, provider.ErrAttemptConflict
	}
	if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
		return false, ErrForbidden
	}
	if err != nil {
		return false, err
	}
	return a.ConfirmDeletion(ctx, expected)
}

func (a *DynamicAPI) ConfirmDeletion(ctx context.Context, expected Resource) (bool, error) {
	resource, err := a.resourceInterface(expected.Metadata.Namespace, expected.Kind, expected.Metadata.Name)
	if err != nil {
		return false, err
	}
	if expected.Metadata.UID == "" {
		return false, provider.ErrAttemptConflict
	}
	current, err := resource.Get(ctx, expected.Metadata.Name, metav1.GetOptions{})
	if err == nil {
		if string(current.GetUID()) != expected.Metadata.UID {
			return false, provider.ErrAttemptConflict
		}
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	owned, err := a.ownedWorkloadsExist(ctx, expected)
	if err != nil {
		return false, err
	}
	return !owned, nil
}

func (a *DynamicAPI) ownedWorkloadsExist(ctx context.Context, run Resource) (bool, error) {
	if run.Kind == PipelineRunKind {
		taskRuns, err := a.client.Resource(taskRunsResource).Namespace(a.namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		for i := range taskRuns.Items {
			item := &taskRuns.Items[i]
			if item.GetLabels()["tekton.dev/pipelineRun"] == run.Metadata.Name ||
				item.GetLabels()["tekton.dev/pipelineRunUID"] == run.Metadata.UID || hasOwnerUID(item, run.Metadata.UID) {
				return true, nil
			}
		}
	}

	pods, err := a.client.Resource(podsResource).Namespace(a.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	nameLabel, uidLabel := "tekton.dev/taskRun", "tekton.dev/taskRunUID"
	if run.Kind == PipelineRunKind {
		nameLabel, uidLabel = "tekton.dev/pipelineRun", "tekton.dev/pipelineRunUID"
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.GetLabels()[nameLabel] == run.Metadata.Name || pod.GetLabels()[uidLabel] == run.Metadata.UID || hasOwnerUID(pod, run.Metadata.UID) {
			return true, nil
		}
	}
	return false, nil
}

func hasOwnerUID(object *unstructured.Unstructured, uid string) bool {
	for _, owner := range object.GetOwnerReferences() {
		if string(owner.UID) == uid {
			return true
		}
	}
	return false
}

func cancellationSpecStatus(kind RunKind) (string, error) {
	switch kind {
	case TaskRunKind:
		return "TaskRunCancelled", nil
	case PipelineRunKind:
		return "PipelineRunCancelled", nil
	default:
		return "", ErrInvalidResource
	}
}

func (a *DynamicAPI) resourceInterface(namespace string, kind RunKind, name string) (dynamic.ResourceInterface, error) {
	if namespace != a.namespace || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return nil, ErrInvalidResource
	}
	resource, err := gvrForKind(kind)
	if err != nil {
		return nil, err
	}
	return a.client.Resource(resource).Namespace(namespace), nil
}

func gvrForKind(kind RunKind) (schema.GroupVersionResource, error) {
	switch kind {
	case TaskRunKind:
		return taskRunsResource, nil
	case PipelineRunKind:
		return pipelineRunsResource, nil
	default:
		return schema.GroupVersionResource{}, ErrInvalidResource
	}
}

func resourceFromObject(object *unstructured.Unstructured) (Resource, error) {
	if object == nil {
		return Resource{}, ErrInvalidResource
	}
	encoded, err := json.Marshal(object.Object)
	if err != nil {
		return Resource{}, ErrInvalidResource
	}
	var run Resource
	if err := json.Unmarshal(encoded, &run); err != nil || run.APIVersion != APIVersion ||
		(run.Kind != TaskRunKind && run.Kind != PipelineRunKind) || run.Metadata.Name == "" ||
		run.Metadata.Namespace == "" || run.Metadata.UID == "" || run.Metadata.ResourceVersion == "" {
		return Resource{}, ErrInvalidResource
	}
	return run, nil
}
