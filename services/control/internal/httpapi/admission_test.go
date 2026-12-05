package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/admission"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
)

type admissionAuth struct {
	principal Principal
	err       error
}

func (a *admissionAuth) Authenticate(context.Context, *http.Request) (Principal, error) {
	return a.principal, a.err
}

type admissionAuthorizer struct {
	err        error
	permission Permission
	resource   string
}

func (a *admissionAuthorizer) Authorize(_ context.Context, _ Principal, permission Permission, resource string) error {
	a.permission, a.resource = permission, resource
	return a.err
}

type admissionAudit struct {
	err   error
	calls int
	event AuditEvent
}

func (a *admissionAudit) RecordAuthorization(_ context.Context, event AuditEvent) error {
	a.calls++
	a.event = event
	return a.err
}

type admissionMemoryStore struct {
	key, digest string
	request     []byte
	result      admission.Result
	created     int
}

func (s *admissionMemoryStore) GetAdmission(_ context.Context, key string) (admission.Result, bool, error) {
	return s.result, key == s.key && s.key != "", nil
}
func (s *admissionMemoryStore) RecordAdmission(_ context.Context, key, digest string, request []byte, result admission.Result, _ *admission.Terminal, _ admission.Event) (admission.Result, bool, error) {
	if s.key != "" {
		if s.key != key || s.digest != digest {
			return admission.Result{}, false, admission.ErrIdempotencyConflict
		}
		return s.result, false, nil
	}
	s.key, s.digest, s.request, s.result, s.created = key, digest, append([]byte(nil), request...), result, 1
	return result, true, nil
}

type admissionTenant struct{ id string }

func (t admissionTenant) ResolveTenant(context.Context, admission.Principal) (admission.Identity, error) {
	if t.id == "" {
		t.id = "tenant-1"
	}
	return admission.Identity{Kind: "tenant", ID: t.id}, nil
}

func newAdmissionHandler() (*AdmissionAPI, *admissionMemoryStore, *admissionAuth, *admissionAuthorizer, *admissionAudit) {
	store := &admissionMemoryStore{}
	auth := &admissionAuth{principal: Principal{Identity: execution.Identity{Kind: "user", ID: "user-1"}, Role: "operator", AuthorizationRef: "auth-1"}}
	authorizer, audit := &admissionAuthorizer{}, &admissionAudit{}
	service := &admission.Service{Store: store, Tenants: admissionTenant{id: "tenant-1"}, Now: func() time.Time { return time.Date(2026, 12, 4, 1, 2, 3, 0, time.UTC) }}
	api := &AdmissionAPI{Service: service, Authenticator: auth, Authorizer: authorizer, Audit: audit, Clock: func() time.Time { return time.Date(2026, 12, 4, 1, 2, 3, 0, time.UTC) }}
	return api, store, auth, authorizer, audit
}

func validAdmissionBody() string {
	return `{"contract":"atg.request","version":"1.0","request_id":"req-1","run_id":"run-1","submitted_at":"2026-12-04T00:00:00Z","source":{"identity":{"kind":"source","id":"untrusted-source"},"locator":"opaque-source-ref"},"repository":{"kind":"repository","id":"untrusted-repo"},"requested_by":"user-1","mode":"analyze","tenant_id":"tenant-1","authorization_ref":"auth-1"}`
}

func sendAdmission(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "admit-key-1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func TestAdmissionHTTPStrictShapeIdentityAndNoDispatch(t *testing.T) {
	tests := []struct {
		name, body string
		status     int
	}{
		{name: "unknown field", body: strings.TrimSuffix(validAdmissionBody(), "}") + `,"extra":true}`, status: http.StatusBadRequest},
		{name: "duplicate key", body: strings.Replace(validAdmissionBody(), `"run_id":"run-1"`, `"run_id":"run-1","run_id":"run-2"`, 1), status: http.StatusBadRequest},
		{name: "null optional array", body: strings.TrimSuffix(validAdmissionBody(), "}") + `,"requested_capabilities":null}`, status: http.StatusBadRequest},
		{name: "null optional identity", body: strings.TrimSuffix(validAdmissionBody(), "}") + `,"environment":null}`, status: http.StatusBadRequest},
		{name: "requester mismatch", body: strings.Replace(validAdmissionBody(), `"requested_by":"user-1"`, `"requested_by":"other"`, 1), status: http.StatusUnprocessableEntity},
		{name: "tenant mismatch", body: strings.Replace(validAdmissionBody(), `"tenant_id":"tenant-1"`, `"tenant_id":"other-tenant"`, 1), status: http.StatusUnprocessableEntity},
		{name: "authorization mismatch", body: strings.Replace(validAdmissionBody(), `"authorization_ref":"auth-1"`, `"authorization_ref":"other-auth"`, 1), status: http.StatusUnprocessableEntity},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			api, store, _, _, _ := newAdmissionHandler()
			mux := http.NewServeMux()
			api.Register(mux)
			response := sendAdmission(mux, http.MethodPost, "/admissions", test.body)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body)
			}
			if store.created != 0 {
				t.Fatalf("invalid request persisted %d admissions", store.created)
			}
		})
	}

	api, store, _, _, audit := newAdmissionHandler()
	mux := http.NewServeMux()
	api.Register(mux)
	response := sendAdmission(mux, http.MethodPost, "/admissions", validAdmissionBody())
	var result admission.Result
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusCreated || result.Status != "blocked" || store.created != 1 || audit.calls != 1 || result.Checks[1].Status != "not_run" {
		t.Fatalf("missing source resolver must persist blocked admission without dispatch: code=%d result=%#v persisted=%d audits=%d", response.Code, result, store.created, audit.calls)
	}
	if audit.event.RequestDigest != result.RequestDigest {
		t.Fatalf("audit request digest %q != persisted digest %q", audit.event.RequestDigest, result.RequestDigest)
	}
	if audit.event.Resource != "tenant-1" || authorizerResource(api) != "tenant-1" {
		t.Fatalf("authorization/audit were not scoped to trusted tenant: resource=%q audit=%q", authorizerResource(api), audit.event.Resource)
	}
	if result.Identities.Source != nil || result.Identities.Repository != nil || result.Identities.Tenant.ID != "tenant-1" || result.Identities.Authorization.ID != "auth-1" || result.Checks[0].Component.ID != "user-1" {
		t.Fatalf("persisted identities trusted unverified body data: %#v", result.Identities)
	}
	reformatted := strings.ReplaceAll(validAdmissionBody(), ",", ", ")
	replay := sendAdmission(mux, http.MethodPost, "/admissions", reformatted)
	if replay.Code != http.StatusOK || store.created != 1 {
		t.Fatalf("replay status/persistence = %d/%d", replay.Code, store.created)
	}
	changed := strings.Replace(validAdmissionBody(), `"locator":"opaque-source-ref"`, `"locator":"changed-ref"`, 1)
	conflict := sendAdmission(mux, http.MethodPost, "/admissions", changed)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("changed payload status = %d: %s", conflict.Code, conflict.Body)
	}
	read := sendAdmission(mux, http.MethodGet, "/admissions/admit-key-1", "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET replay status = %d: %s", read.Code, read.Body)
	}
	api.Service.Tenants = admissionTenant{id: "tenant-other"}
	tenantless := strings.Replace(validAdmissionBody(), `,"tenant_id":"tenant-1","authorization_ref":"auth-1"`, "", 1)
	crossTenantReplay := sendAdmission(mux, http.MethodPost, "/admissions", tenantless)
	if crossTenantReplay.Code != http.StatusConflict {
		t.Fatalf("same idempotency key from another tenant status = %d: %s", crossTenantReplay.Code, crossTenantReplay.Body)
	}
	crossTenantRead := sendAdmission(mux, http.MethodGet, "/admissions/admit-key-1", "")
	if crossTenantRead.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant GET status = %d: %s", crossTenantRead.Code, crossTenantRead.Body)
	}
}

func TestAdmissionHTTPAuthenticationAuthorizationAndAuditFailClosed(t *testing.T) {
	for _, test := range []struct {
		name                         string
		authErr, authorErr, auditErr error
		want                         int
	}{
		{name: "authentication", authErr: ErrUnauthenticated, want: http.StatusUnauthorized},
		{name: "authorization", authorErr: ErrForbidden, want: http.StatusForbidden},
		{name: "audit", auditErr: errors.New("audit unavailable"), want: http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			api, store, auth, authorizer, audit := newAdmissionHandler()
			auth.err, authorizer.err, audit.err = test.authErr, test.authorErr, test.auditErr
			mux := http.NewServeMux()
			api.Register(mux)
			response := sendAdmission(mux, http.MethodPost, "/admissions", validAdmissionBody())
			if response.Code != test.want || store.created != 0 {
				t.Fatalf("status/persisted = %d/%d: %s", response.Code, store.created, response.Body)
			}
		})
	}

	api, store, _, _, _ := newAdmissionHandler()
	api.Service.Tenants = nil
	if api.Ready() {
		t.Fatal("API reports ready without trusted tenant resolver")
	}
	mux := http.NewServeMux()
	api.Register(mux)
	response := sendAdmission(mux, http.MethodPost, "/admissions", validAdmissionBody())
	if response.Code != http.StatusServiceUnavailable || store.created != 0 {
		t.Fatalf("missing trusted resolver status/persistence = %d/%d", response.Code, store.created)
	}
}

func authorizerResource(api *AdmissionAPI) string {
	if authorizer, ok := api.Authorizer.(*admissionAuthorizer); ok {
		return authorizer.resource
	}
	return ""
}

func TestAdmissionHTTPAuthorizerReceivesCanonicalPermission(t *testing.T) {
	api, _, _, authorizer, audit := newAdmissionHandler()
	mux := http.NewServeMux()
	api.Register(mux)
	response := sendAdmission(mux, http.MethodPost, "/admissions", validAdmissionBody())
	if response.Code != http.StatusCreated || authorizer.permission != PermissionCreateAdmission || audit.event.Permission != PermissionCreateAdmission || audit.event.IdempotencyKey != "admit-key-1" {
		t.Fatalf("permission/audit = %q/%#v, response %d", authorizer.permission, audit.event, response.Code)
	}
}
