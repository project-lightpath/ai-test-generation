package kubeauth

import (
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestTokenReviewPrincipalAndSubjectAccessReview(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		request := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		if request.Spec.Token != "credential-that-must-not-be-stored" || len(request.Spec.Audiences) != 1 || request.Spec.Audiences[0] != "atg-api" {
			t.Fatal("TokenReview did not receive the expected bounded bearer token and audience")
		}
		return true, &authenticationv1.TokenReview{Status: authenticationv1.TokenReviewStatus{
			Authenticated: true, Audiences: []string{"atg-api"}, User: authenticationv1.UserInfo{
				Username: "alice", UID: "user-uid", Groups: []string{"atg-testers"}, Extra: map[string]authenticationv1.ExtraValue{"scopes": {"user:full"}},
			},
		}}, nil
	})
	client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		request := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		attributes := request.Spec.ResourceAttributes
		if request.Spec.User != "alice" || request.Spec.UID != "user-uid" || len(request.Spec.Groups) != 1 ||
			request.Spec.Groups[0] != "atg-testers" || string(request.Spec.Extra["scopes"][0]) != "user:full" ||
			attributes.Namespace != "atg-standalone" || attributes.Group != "execution.atg.lightpath.io" ||
			attributes.Resource != "executionpairs" || attributes.Verb != "create" || attributes.Name != "" {
			t.Fatalf("unexpected SubjectAccessReview: %#v", request.Spec)
		}
		return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
	access, err := New(client, Config{
		Namespace: "atg-standalone", APIGroup: "execution.atg.lightpath.io", AuthorizationRef: "atg-execution-rbac-v1",
		Audience: "atg-api", RoleGroups: map[string]string{"atg-testers": "execution-operator"},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "/execution-pairs", nil)
	request.Header.Set("Authorization", "Bearer credential-that-must-not-be-stored")
	principal, err := access.Authenticate(t.Context(), request)
	if err != nil || principal.Identity.ID != "alice" || principal.Identity.Version != "user-uid" ||
		principal.Role != "execution-operator" || principal.AuthorizationRef != "atg-execution-rbac-v1" {
		t.Fatalf("Authenticate() = %#v, %v", principal, err)
	}
	if err := access.Authorize(t.Context(), principal, httpapi.PermissionCreatePair, "run-1"); err != nil {
		t.Fatalf("Authorize() = %v", err)
	}
}

func TestTokenReviewAndAuthorizationFailClosed(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "tokenreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authenticationv1.TokenReview{Status: authenticationv1.TokenReviewStatus{Authenticated: false}}, nil
	})
	access, err := New(client, Config{Namespace: "atg", APIGroup: "execution.atg.lightpath.io", AuthorizationRef: "policy-v1"})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "/execution-pairs", nil)
	request.Header.Set("Authorization", "Bearer invalid")
	if _, err := access.Authenticate(t.Context(), request); !errors.Is(err, httpapi.ErrUnauthenticated) {
		t.Fatalf("unauthenticated TokenReview = %v", err)
	}
	request.Header.Set("Authorization", "Basic invalid")
	if _, err := access.Authenticate(t.Context(), request); !errors.Is(err, httpapi.ErrUnauthenticated) {
		t.Fatalf("unsupported authorization scheme = %v", err)
	}
	principal := httpapi.Principal{Identity: httpapiPrincipalIdentity("alice"), AuthContext: &httpapi.AuthenticationContext{Groups: []string{"atg-testers"}}}
	client.PrependReactor("create", "subjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: false, Denied: true}}, nil
	})
	if err := access.Authorize(t.Context(), principal, httpapi.PermissionReadPair, "pair-1"); !errors.Is(err, httpapi.ErrForbidden) {
		t.Fatalf("denied SubjectAccessReview = %v", err)
	}
}

func httpapiPrincipalIdentity(id string) execution.Identity {
	return execution.Identity{Kind: "kubernetes-user", ID: id}
}
