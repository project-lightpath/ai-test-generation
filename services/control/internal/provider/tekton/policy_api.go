package tekton

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
)

func (a *DynamicAPI) CreateNetworkPolicy(ctx context.Context, policy *networkingv1.NetworkPolicy) (*networkingv1.NetworkPolicy, error) {
	resource, err := a.networkPolicyResource(policy)
	if err != nil {
		return nil, err
	}
	if policy.UID != "" || policy.ResourceVersion != "" {
		return nil, ErrInvalidResource
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		return nil, ErrInvalidResource
	}
	object := &unstructured.Unstructured{}
	if err := json.Unmarshal(encoded, &object.Object); err != nil {
		return nil, ErrInvalidResource
	}
	created, err := resource.Create(ctx, object, metav1.CreateOptions{})
	if err != nil {
		switch {
		case apierrors.IsAlreadyExists(err), apierrors.IsNotFound(err), apierrors.IsForbidden(err), apierrors.IsUnauthorized(err), apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
			return nil, classifyNetworkPolicyError(err)
		default:
			return nil, fmt.Errorf("%w: %v", ErrPolicyCreateAckLost, err)
		}
	}
	return networkPolicyFromObject(created)
}

func (a *DynamicAPI) GetNetworkPolicy(ctx context.Context, name string) (*networkingv1.NetworkPolicy, error) {
	resource, err := a.networkPolicyResource(&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.namespace}})
	if err != nil {
		return nil, err
	}
	object, err := resource.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return networkPolicyFromObject(object)
}

func (a *DynamicAPI) ListNetworkPolicies(ctx context.Context) ([]networkingv1.NetworkPolicy, error) {
	list, err := a.client.Resource(networkPoliciesResource).Namespace(a.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	policies := make([]networkingv1.NetworkPolicy, 0, len(list.Items))
	for index := range list.Items {
		policy, err := networkPolicyFromObject(&list.Items[index])
		if err != nil {
			return nil, err
		}
		policies = append(policies, *policy)
	}
	return policies, nil
}

func (a *DynamicAPI) DeleteNetworkPolicy(ctx context.Context, expected *networkingv1.NetworkPolicy) (bool, error) {
	resource, err := a.networkPolicyResource(expected)
	if err != nil {
		return false, err
	}
	if expected.UID == "" || expected.ResourceVersion == "" {
		return false, provider.ErrAttemptConflict
	}
	current, err := resource.Get(ctx, expected.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return a.ConfirmNetworkPolicyDeletion(ctx, expected)
	}
	if err != nil {
		return false, err
	}
	if current.GetUID() != expected.UID || current.GetResourceVersion() != expected.ResourceVersion {
		return false, provider.ErrAttemptConflict
	}
	propagation := metav1.DeletePropagationForeground
	uid, resourceVersion := expected.UID, expected.ResourceVersion
	err = resource.Delete(ctx, expected.Name, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
		Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion},
	})
	if apierrors.IsNotFound(err) {
		return a.ConfirmNetworkPolicyDeletion(ctx, expected)
	}
	if apierrors.IsConflict(err) {
		return false, provider.ErrAttemptConflict
	}
	if err != nil {
		return false, classifyNetworkPolicyError(err)
	}
	return a.ConfirmNetworkPolicyDeletion(ctx, expected)
}

func (a *DynamicAPI) ConfirmNetworkPolicyDeletion(ctx context.Context, expected *networkingv1.NetworkPolicy) (bool, error) {
	resource, err := a.networkPolicyResource(expected)
	if err != nil {
		return false, err
	}
	if expected.UID == "" {
		return false, provider.ErrAttemptConflict
	}
	current, err := resource.Get(ctx, expected.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if current.GetUID() != expected.UID {
		return false, provider.ErrAttemptConflict
	}
	return false, nil
}

func (a *DynamicAPI) networkPolicyResource(policy *networkingv1.NetworkPolicy) (dynamic.ResourceInterface, error) {
	if policy == nil || policy.Namespace != a.namespace || len(validation.IsDNS1123Subdomain(policy.Name)) != 0 ||
		policy.APIVersion != "" && policy.APIVersion != "networking.k8s.io/v1" ||
		policy.Kind != "" && policy.Kind != "NetworkPolicy" {
		return nil, ErrInvalidResource
	}
	return a.client.Resource(networkPoliciesResource).Namespace(a.namespace), nil
}

func networkPolicyFromObject(object *unstructured.Unstructured) (*networkingv1.NetworkPolicy, error) {
	if object == nil {
		return nil, ErrInvalidResource
	}
	encoded, err := json.Marshal(object.Object)
	if err != nil {
		return nil, ErrInvalidResource
	}
	var policy networkingv1.NetworkPolicy
	if err := json.Unmarshal(encoded, &policy); err != nil || policy.APIVersion != "networking.k8s.io/v1" ||
		policy.Kind != "NetworkPolicy" || policy.Name == "" || policy.Namespace == "" || policy.UID == "" || policy.ResourceVersion == "" {
		return nil, ErrInvalidResource
	}
	return &policy, nil
}

func classifyNetworkPolicyError(err error) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsAlreadyExists(err):
		return ErrAlreadyExists
	case apierrors.IsNotFound(err):
		return ErrNotFound
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return ErrForbidden
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return ErrInvalidResource
	case errors.Is(err, ErrAlreadyExists), errors.Is(err, ErrNotFound), errors.Is(err, ErrForbidden), errors.Is(err, ErrInvalidResource):
		return err
	default:
		return err
	}
}
