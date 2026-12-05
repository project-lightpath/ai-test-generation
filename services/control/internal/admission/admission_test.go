package admission

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type memoryStore struct {
	mu       sync.Mutex
	key      string
	digest   string
	request  []byte
	result   Result
	terminal *Terminal
	event    Event
	created  int
}

func (s *memoryStore) GetAdmission(_ context.Context, key string) (Result, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result, s.key == key, nil
}

func (s *memoryStore) RecordAdmission(_ context.Context, key, digest string, request []byte, result Result, terminal *Terminal, event Event) (Result, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key != "" {
		if s.key != key {
			return Result{}, false, errors.New("unexpected key")
		}
		if s.digest != digest {
			return Result{}, false, ErrIdempotencyConflict
		}
		return s.result, false, nil
	}
	s.key, s.digest, s.request, s.result, s.terminal, s.event = key, digest, append([]byte(nil), request...), result, terminal, event
	s.created++
	return result, true, nil
}

type tenantResolver struct {
	tenant Identity
	err    error
}

func (r tenantResolver) ResolveTenant(context.Context, Principal) (Identity, error) {
	return r.tenant, r.err
}

type sourceResolver struct {
	authority SourceAuthority
	err       error
}

func (r sourceResolver) ResolveSourceRepository(context.Context, Principal, Request) (SourceAuthority, error) {
	return r.authority, r.err
}

type capabilityChecker struct{ checks map[string]Check }

func (c capabilityChecker) CheckCapability(_ context.Context, _ Principal, _ Request, capability string) (Check, error) {
	return c.checks[capability], nil
}

func testRequest() Request {
	return Request{Contract: "atg.request", Version: "1.0", RequestID: "request-1", RunID: "run-1", SubmittedAt: "2026-12-04T00:00:00Z",
		Source: Source{Identity: Identity{Kind: "source", ID: "body-source"}, Locator: "source-ref"}, Repository: Identity{Kind: "repository", ID: "body-repo"},
		RequestedBy: "user-1", Mode: "analyze", RequestedCapabilities: []string{"cap-a"}}
}

func testService(store *memoryStore) *Service {
	return &Service{Store: store, Tenants: tenantResolver{tenant: Identity{Kind: "tenant", ID: "tenant-trusted"}},
		Sources:      sourceResolver{authority: SourceAuthority{Source: Identity{Kind: "source", ID: "body-source"}, Repository: Identity{Kind: "repository", ID: "body-repo"}}},
		Capabilities: capabilityChecker{checks: map[string]Check{"cap-a": {RequiredCheck: true, Status: "pass"}}},
		Now:          func() time.Time { return time.Date(2026, 12, 4, 1, 2, 3, 0, time.UTC) }}
}

func TestAdmitRequiredOptionalAndTrustedIdentities(t *testing.T) {
	store := &memoryStore{}
	service := testService(store)
	service.Capabilities = capabilityChecker{checks: map[string]Check{"cap-a": {RequiredCheck: false, Status: "fail", Detail: "optional capability absent"}}}
	request := testRequest()
	payload, _ := json.Marshal(request)
	result, created, err := service.Admit(context.Background(), Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}, "key-1", request, payload)
	if err != nil || !created {
		t.Fatalf("Admit() = %#v, %v, %v", result, created, err)
	}
	if result.Status != "admitted" || result.Checks[3].RequiredCheck || len(result.AdmittedCapabilities) != 0 || result.Identities.Source.ID != "body-source" || result.Identities.Repository.ID != "body-repo" || result.Identities.Tenant.ID != "tenant-trusted" || result.Identities.Authorization.ID != "auth-trusted" || result.Checks[0].Component.ID != "user-1" {
		t.Fatalf("trusted/optional admission result = %#v", result)
	}
	service.Sources = nil
	store = &memoryStore{}
	service.Store = store
	result, _, err = service.Admit(context.Background(), Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}, "key-2", request, payload)
	if err != nil || result.Status != "blocked" || store.terminal == nil || store.event.EventType != "admission_blocked" {
		t.Fatalf("missing resolver should durably block, result=%#v terminal=%#v event=%#v err=%v", result, store.terminal, store.event, err)
	}
	if result.Checks[1].Status != "not_run" || result.Checks[2].Status != "not_run" || result.AdmittedCapabilities != nil {
		t.Fatalf("missing resolver checks = %#v", result.Checks)
	}
	store = &memoryStore{}
	service = testService(store)
	service.Capabilities = capabilityChecker{checks: map[string]Check{"cap-a": {RequiredCheck: true, Status: "fail", Detail: "capability denied"}}}
	result, _, err = service.Admit(context.Background(), Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}, "key-3", request, payload)
	if err != nil || result.Status != "blocked" || result.Reason != "capability denied" {
		t.Fatalf("required capability failure should block: result=%#v err=%v", result, err)
	}
	store = &memoryStore{}
	service = testService(store)
	service.Capabilities = nil
	result, _, err = service.Admit(context.Background(), Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}, "key-4", request, payload)
	if err != nil || result.Status != "blocked" || result.Checks[3].Status != "not_run" || !result.Checks[3].RequiredCheck {
		t.Fatalf("missing capability checker should yield required not_run: result=%#v err=%v", result, err)
	}
	store = &memoryStore{}
	service = testService(store)
	service.Capabilities = nil
	requestWithoutCapabilities := testRequest()
	requestWithoutCapabilities.RequestedCapabilities = nil
	requestPayload, _ := json.Marshal(requestWithoutCapabilities)
	result, _, err = service.Admit(context.Background(), Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}, "key-5", requestWithoutCapabilities, requestPayload)
	if err != nil || result.Status != "blocked" {
		t.Fatalf("missing capability checker without requested capabilities must still block: result=%#v err=%v", result, err)
	}
}

func TestAdmissionDigestBindsTrustedIdentityAndSourceResolutionMustMatchClaims(t *testing.T) {
	request := testRequest()
	request.TenantID, request.AuthorizationRef = "", ""
	payload, _ := json.Marshal(request)
	principal := Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}
	tenant := Identity{Kind: "tenant", ID: "tenant-trusted"}
	firstDigest, _, err := RequestDigest(request, payload, principal, tenant)
	if err != nil {
		t.Fatal(err)
	}
	otherTenantDigest, _, err := RequestDigest(request, payload, principal, Identity{Kind: "tenant", ID: "tenant-other"})
	if err != nil {
		t.Fatal(err)
	}
	otherAuthorityDigest, _, err := RequestDigest(request, payload, Principal{Identity: principal.Identity, AuthorizationRef: "auth-other"}, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if firstDigest == otherTenantDigest || firstDigest == otherAuthorityDigest {
		t.Fatal("request digest did not bind trusted tenant and authorization")
	}

	store := &memoryStore{}
	service := testService(store)
	service.Tenants = tenantResolver{tenant: tenant}
	service.Sources = sourceResolver{authority: SourceAuthority{
		Source: Identity{Kind: "source", ID: "different-source"}, Repository: Identity{Kind: "repository", ID: "body-repo"},
	}}
	result, _, err := service.Admit(context.Background(), principal, "key", request, payload)
	if err != nil || result.Status != "blocked" || result.Checks[1].Status != "fail" || result.Identities.Source.ID != "different-source" {
		t.Fatalf("mismatched resolved source was not blocked: result=%#v err=%v", result, err)
	}
}

func TestAdmittedCapabilitiesIncludesOnlyPassingChecks(t *testing.T) {
	store := &memoryStore{}
	service := testService(store)
	service.Capabilities = capabilityChecker{checks: map[string]Check{
		"cap-fail": {Status: "fail", Detail: "optional capability absent"},
		"cap-pass": {Status: "pass"},
	}}
	request := testRequest()
	request.RequestedCapabilities = []string{"cap-pass", "cap-fail"}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := service.Admit(context.Background(), Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}, "key", request, payload)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "admitted" || len(result.AdmittedCapabilities) != 1 || result.AdmittedCapabilities[0] != "cap-pass" {
		t.Fatalf("admitted capabilities = %#v, status = %q", result.AdmittedCapabilities, result.Status)
	}
}

func TestValidateRequestJSONAcceptsEmptyArraysButRejectsNull(t *testing.T) {
	request := testRequest()
	request.ObjectiveIDs = []string{}
	request.Constraints = []string{}
	request.RequestedCapabilities = []string{}
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	withEmptyArrays := strings.TrimSuffix(string(payload), "}") + `,"objective_ids":[],"constraints":[],"requested_capabilities":[]}`
	if err := ValidateRequestJSON(request, []byte(withEmptyArrays)); err != nil {
		t.Fatalf("valid empty arrays were rejected: %v", err)
	}
	withNull := strings.TrimSuffix(string(payload), "}") + `,"requested_capabilities":null}`
	if err := ValidateRequestJSON(request, []byte(withNull)); err == nil {
		t.Fatal("explicit null was accepted for an array field")
	}
}

func TestAdmissionStoresNormalizedRequestAndBoundsDerivedIDs(t *testing.T) {
	store := &memoryStore{}
	service := testService(store)
	request := testRequest()
	request.RequestID = strings.Repeat("r", 256)
	request.TenantID, request.AuthorizationRef = "", ""
	service.Sources = nil
	payload, _ := json.Marshal(request)
	result, _, err := service.Admit(context.Background(), Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}, "key", request, payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.AdmissionID) > 256 || store.terminal == nil || len(store.terminal.TerminalID) > 256 || len(store.event.EventID) > 256 {
		t.Fatalf("derived contract IDs exceed the schema bound: result=%#v terminal=%#v event=%#v", result, store.terminal, store.event)
	}
	var normalized Request
	if err := json.Unmarshal(store.request, &normalized); err != nil {
		t.Fatal(err)
	}
	if normalized.TenantID != "tenant-trusted" || normalized.AuthorizationRef != "auth-trusted" || normalized.RequestedBy != "user-1" {
		t.Fatalf("persisted request did not bind trusted identity: %#v", normalized)
	}
}

func TestAdmitFailsClosedOnMissingIdentityAndBodyMismatch(t *testing.T) {
	request := testRequest()
	payload, _ := json.Marshal(request)
	for _, test := range []struct {
		name      string
		principal Principal
		tenant    string
		authRef   string
		resolver  TenantResolver
	}{
		{name: "requester", principal: Principal{Identity: Identity{ID: "other"}, AuthorizationRef: "auth-trusted"}},
		{name: "tenant", principal: Principal{Identity: Identity{ID: "user-1"}, AuthorizationRef: "auth-trusted"}, tenant: "tenant-body"},
		{name: "authorization", principal: Principal{Identity: Identity{ID: "user-1"}, AuthorizationRef: "auth-trusted"}, authRef: "auth-body"},
		{name: "resolver absent", principal: Principal{Identity: Identity{ID: "user-1"}, AuthorizationRef: "auth-trusted"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &memoryStore{}
			service := testService(store)
			if test.resolver == nil && test.name == "resolver absent" {
				service.Tenants = nil
			}
			if test.tenant != "" {
				service.Tenants = tenantResolver{tenant: Identity{Kind: "tenant", ID: "tenant-trusted"}}
				request.TenantID = "tenant-body"
			} else {
				request.TenantID = ""
			}
			if test.authRef != "" {
				request.AuthorizationRef = test.authRef
			} else {
				request.AuthorizationRef = ""
			}
			if _, _, err := service.Admit(context.Background(), test.principal, "key", request, payload); err == nil {
				t.Fatal("Admit() unexpectedly succeeded")
			}
			if store.created != 0 {
				t.Fatalf("invalid identity persisted %d admissions", store.created)
			}
		})
	}
}

func TestSameKeyReplayAndChangedPayloadConflict(t *testing.T) {
	store := &memoryStore{}
	service := testService(store)
	principal := Principal{Identity: Identity{Kind: "user", ID: "user-1"}, AuthorizationRef: "auth-trusted"}
	request := testRequest()
	payload, _ := json.Marshal(request)
	first, created, err := service.Admit(context.Background(), principal, "key-1", request, payload)
	if err != nil || !created {
		t.Fatalf("first admission: %v", err)
	}
	replay, created, err := service.Admit(context.Background(), principal, "key-1", request, payload)
	if err != nil || created || replay.AdmissionID != first.AdmissionID || store.created != 1 {
		t.Fatalf("replay = %#v, %v, %v", replay, created, err)
	}
	request.Source.Locator = "changed-source"
	changed, _ := json.Marshal(request)
	if _, _, err := service.Admit(context.Background(), principal, "key-1", request, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed payload error = %v", err)
	}
	request = testRequest()
	request.TenantID, request.AuthorizationRef = "", ""
	changed, _ = json.Marshal(request)
	service.Tenants = tenantResolver{tenant: Identity{Kind: "tenant", ID: "tenant-other"}}
	if _, _, err := service.Admit(context.Background(), principal, "key-1", request, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("cross-tenant replay error = %v", err)
	}
}
