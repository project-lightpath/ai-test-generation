package kubeauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type Config struct {
	Namespace, APIGroup, AuthorizationRef, Audience string
	RoleGroups                                      map[string]string
}

type Access struct {
	tokenReviews interface {
		Create(context.Context, *authenticationv1.TokenReview, metav1.CreateOptions) (*authenticationv1.TokenReview, error)
	}
	subjectReviews interface {
		Create(context.Context, *authorizationv1.SubjectAccessReview, metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error)
	}
	config Config
}

var _ httpapi.Authenticator = (*Access)(nil)
var _ httpapi.Authorizer = (*Access)(nil)

func New(client kubernetes.Interface, config Config) (*Access, error) {
	if client == nil || config.Namespace == "" || config.APIGroup == "" || config.AuthorizationRef == "" {
		return nil, errors.New("Kubernetes authentication requires a client, namespace, API group, and authorization reference")
	}
	for group, role := range config.RoleGroups {
		if strings.TrimSpace(group) != group || group == "" || strings.TrimSpace(role) != role || role == "" {
			return nil, errors.New("Kubernetes role group mappings must be nonempty identifiers")
		}
	}
	return &Access{tokenReviews: client.AuthenticationV1().TokenReviews(), subjectReviews: client.AuthorizationV1().SubjectAccessReviews(), config: config}, nil
}

func (a *Access) Authenticate(ctx context.Context, request *http.Request) (httpapi.Principal, error) {
	if a == nil || a.tokenReviews == nil {
		return httpapi.Principal{}, httpapi.ErrUnauthenticated
	}
	if request == nil {
		return httpapi.Principal{}, httpapi.ErrUnauthenticated
	}
	authorization := request.Header.Get("Authorization")
	scheme, token, ok := strings.Cut(authorization, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || len(token) > 8192 || strings.ContainsAny(token, " \t\r\n") {
		return httpapi.Principal{}, httpapi.ErrUnauthenticated
	}
	audiences := []string(nil)
	if a.config.Audience != "" {
		audiences = []string{a.config.Audience}
	}
	review, err := a.tokenReviews.Create(ctx, &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: audiences}}, metav1.CreateOptions{})
	if err != nil {
		return httpapi.Principal{}, fmt.Errorf("Kubernetes token review failed")
	}
	if review == nil || !review.Status.Authenticated || review.Status.User.Username == "" || review.Status.Error != "" {
		return httpapi.Principal{}, httpapi.ErrUnauthenticated
	}
	if a.config.Audience != "" && !slices.Contains(review.Status.Audiences, a.config.Audience) {
		return httpapi.Principal{}, httpapi.ErrUnauthenticated
	}
	groups := append([]string(nil), review.Status.User.Groups...)
	role := "authenticated"
	for _, group := range groups {
		if mapped := a.config.RoleGroups[group]; mapped != "" {
			role = mapped
			break
		}
	}
	extra := make(map[string][]string, len(review.Status.User.Extra))
	for key, values := range review.Status.User.Extra {
		extra[key] = append([]string(nil), values...)
	}
	return httpapi.Principal{
		Identity: execution.Identity{Kind: "kubernetes-user", ID: review.Status.User.Username, Version: review.Status.User.UID},
		Role:     role, AuthorizationRef: a.config.AuthorizationRef, AuthContext: &httpapi.AuthenticationContext{Groups: groups, Extra: extra},
	}, nil
}

func (a *Access) Authorize(ctx context.Context, principal httpapi.Principal, permission httpapi.Permission, resource string) error {
	if a == nil || a.subjectReviews == nil || principal.Identity.ID == "" {
		return errors.New("Kubernetes authorization is unavailable")
	}
	verb, apiResource, err := authorizationResource(permission)
	if err != nil {
		return err
	}
	name := ""
	if verb != "create" {
		name = resource
	}
	var groups []string
	var extras map[string][]string
	if principal.AuthContext != nil {
		groups = principal.AuthContext.Groups
		extras = principal.AuthContext.Extra
	}
	extra := make(map[string]authorizationv1.ExtraValue, len(extras))
	for key, values := range extras {
		extra[key] = authorizationv1.ExtraValue(append([]string(nil), values...))
	}
	review, err := a.subjectReviews.Create(ctx, &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User: principal.Identity.ID, UID: principal.Identity.Version, Groups: append([]string(nil), groups...), Extra: extra,
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: a.config.Namespace, Verb: verb, Group: a.config.APIGroup, Version: "v1", Resource: apiResource, Name: name,
		},
	}}, metav1.CreateOptions{})
	if err != nil {
		return errors.New("Kubernetes subject access review failed")
	}
	if review == nil || review.Status.EvaluationError != "" {
		return errors.New("Kubernetes subject access review was inconclusive")
	}
	if !review.Status.Allowed || review.Status.Denied {
		return httpapi.ErrForbidden
	}
	return nil
}

func authorizationResource(permission httpapi.Permission) (verb, resource string, err error) {
	switch permission {
	case httpapi.PermissionCreatePair:
		return "create", "executionpairs", nil
	case httpapi.PermissionReadPair:
		return "get", "executionpairs", nil
	case httpapi.PermissionReadTask:
		return "get", "executions", nil
	case httpapi.PermissionCancelPair:
		return "update", "executionpairs", nil
	case httpapi.PermissionEvaluateQuality:
		return "create", "qualityevaluations", nil
	default:
		return "", "", errors.New("unsupported execution permission")
	}
}
