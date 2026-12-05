package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/admission"
)

const PermissionCreateAdmission Permission = "run_admission:create"
const PermissionReadAdmission Permission = "run_admission:read"

var admissionDigestPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+:[A-Fa-f0-9]{8,}$`)

var errAdmissionAuditUnavailable = errors.New("admission authorization audit is unavailable")

// AdmissionAPI is deliberately separate from the local test-generation dispatcher.
type AdmissionAPI struct {
	Service       *admission.Service
	Authenticator Authenticator
	Authorizer    Authorizer
	Audit         AuditRecorder
	Clock         func() time.Time
}

func (a *AdmissionAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /admissions", a.create)
	mux.HandleFunc("GET /admissions/{key}", a.get)
}

func (a *AdmissionAPI) Ready() bool {
	return a != nil && a.Service != nil && a.Service.Store != nil && a.Service.Tenants != nil &&
		a.Authenticator != nil && a.Authorizer != nil && a.Audit != nil
}

func (a *AdmissionAPI) create(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		unavailable(w, r)
		return
	}
	body, err := decodeJSONBody(w, r, maxExecutionRequestBytes)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var request admission.Request
	if err := decodeOneJSON(body, &request); err != nil || !validAdmissionRequest(request) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "request does not match the atg.request v1 contract")
		return
	}
	if err := admission.ValidateRequestJSON(request, body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "request does not match the atg.request v1 contract")
		return
	}
	key, err := requiredIdempotencyKey(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "a valid Idempotency-Key header is required")
		return
	}
	principal, ok := a.admissionAuthenticate(w, r)
	if !ok {
		return
	}
	trustedPrincipal := admissionPrincipal(principal)
	tenant, err := a.Service.ResolveTenant(r.Context(), trustedPrincipal)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "identity_unavailable", "trusted admission identity is unavailable")
		return
	}
	if !a.admissionAuthorize(w, r, principal, PermissionCreateAdmission, tenant.ID) {
		return
	}
	canonical, err := admission.CanonicalJSON(body)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "request JSON is invalid")
		return
	}
	result, created, err := a.Service.AdmitTrusted(r.Context(), trustedPrincipal, tenant, key, request, canonical, func(digest string) error {
		if err := a.Audit.RecordAuthorization(r.Context(), AuditEvent{
			Principal: principal, Permission: PermissionCreateAdmission, Resource: tenant.ID,
			IdempotencyKey: key, RequestDigest: digest, AuthorizedAt: a.now(),
		}); err != nil {
			return errAdmissionAuditUnavailable
		}
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, errAdmissionAuditUnavailable):
			writeAPIError(w, http.StatusServiceUnavailable, "audit_unavailable", "authorization audit is unavailable")
		case errors.Is(err, admission.ErrIdempotencyConflict):
			writeAPIError(w, http.StatusConflict, "idempotency_conflict", "idempotency key is bound to a different request")
		case errors.Is(err, admission.ErrIdentityMismatch):
			writeAPIError(w, http.StatusUnprocessableEntity, "identity_mismatch", "request identity does not match trusted identity")
		case errors.Is(err, admission.ErrTrustedIdentityUnavailable):
			writeAPIError(w, http.StatusServiceUnavailable, "identity_unavailable", "trusted admission identity is unavailable")
		default:
			writeAPIError(w, http.StatusServiceUnavailable, "admission_unavailable", "admission service is unavailable")
		}
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/admissions/"+url.PathEscape(key))
	}
	writeJSON(w, status, result)
}

func (a *AdmissionAPI) get(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		unavailable(w, r)
		return
	}
	key := r.PathValue("key")
	principal, ok := a.admissionAuthenticate(w, r)
	if !ok {
		return
	}
	trustedPrincipal := admissionPrincipal(principal)
	tenant, err := a.Service.ResolveTenant(r.Context(), trustedPrincipal)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "identity_unavailable", "trusted admission identity is unavailable")
		return
	}
	if !a.admissionAuthorize(w, r, principal, PermissionReadAdmission, tenant.ID) {
		return
	}
	if err := a.Audit.RecordAuthorization(r.Context(), AuditEvent{Principal: principal, Permission: PermissionReadAdmission, Resource: tenant.ID, AuthorizedAt: a.now()}); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "audit_unavailable", "authorization audit is unavailable")
		return
	}
	result, found, err := a.Service.Store.GetAdmission(r.Context(), key)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "admission_unavailable", "admission store is unavailable")
		return
	}
	if !found {
		writeAPIError(w, http.StatusNotFound, "not_found", "admission was not found")
		return
	}
	if result.Identities.Tenant == nil || result.Identities.Tenant.ID != tenant.ID {
		writeAPIError(w, http.StatusNotFound, "not_found", "admission was not found")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func admissionPrincipal(principal Principal) admission.Principal {
	return admission.Principal{
		Identity:         admission.Identity{Kind: principal.Identity.Kind, ID: principal.Identity.ID, Version: principal.Identity.Version, Digest: principal.Identity.Digest},
		AuthorizationRef: principal.AuthorizationRef,
	}
}

func (a *AdmissionAPI) admissionAuthenticate(w http.ResponseWriter, r *http.Request) (Principal, bool) {
	principal, err := a.Authenticator.Authenticate(r.Context(), r)
	if errors.Is(err, ErrUnauthenticated) {
		writeAPIError(w, http.StatusUnauthorized, "unauthenticated", "authentication is required")
		return Principal{}, false
	}
	if err != nil || !validPrincipal(principal) {
		writeAPIError(w, http.StatusServiceUnavailable, "authentication_unavailable", "authentication is unavailable")
		return Principal{}, false
	}
	return principal, true
}

func (a *AdmissionAPI) admissionAuthorize(w http.ResponseWriter, r *http.Request, principal Principal, permission Permission, resource string) bool {
	err := a.Authorizer.Authorize(r.Context(), principal, permission, resource)
	if errors.Is(err, ErrForbidden) {
		writeAPIError(w, http.StatusForbidden, "forbidden", "operation is not authorized")
		return false
	}
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "authorization_unavailable", "authorization is unavailable")
		return false
	}
	return true
}

func (a *AdmissionAPI) now() time.Time {
	if a.Clock != nil {
		return a.Clock().UTC()
	}
	return time.Now().UTC()
}

func validAdmissionRequest(r admission.Request) bool {
	if r.Contract != "atg.request" || r.Version != "1.0" || !apiIDPattern.MatchString(r.RequestID) || !apiIDPattern.MatchString(r.RunID) ||
		!apiIDPattern.MatchString(r.RequestedBy) || !validAdmissionIdentity(r.Source.Identity) || r.Source.Locator == "" ||
		!validAdmissionIdentity(r.Repository) || r.SubmittedAt == "" {
		return false
	}
	if _, err := time.Parse(time.RFC3339, r.SubmittedAt); err != nil {
		return false
	}
	if r.Source.RetrievedAt != "" {
		if _, err := time.Parse(time.RFC3339, r.Source.RetrievedAt); err != nil {
			return false
		}
	}
	if r.Source.ContentDigest != "" && !admissionDigestPattern.MatchString(r.Source.ContentDigest) {
		return false
	}
	if r.PolicyDecision != nil && !validAdmissionIdentity(*r.PolicyDecision) {
		return false
	}
	if r.Environment != nil && !validAdmissionIdentity(*r.Environment) {
		return false
	}
	if r.Mode != "" && r.Mode != "analyze" && r.Mode != "full" {
		return false
	}
	if r.Mode != "analyze" && len(r.ObjectiveIDs) == 0 {
		return false
	}
	for _, id := range r.ObjectiveIDs {
		if !apiIDPattern.MatchString(id) {
			return false
		}
	}
	for _, id := range r.RequestedCapabilities {
		if !apiIDPattern.MatchString(id) {
			return false
		}
	}
	if duplicateStrings(r.ObjectiveIDs) || duplicateStrings(r.RequestedCapabilities) {
		return false
	}
	if r.TenantID != "" && !apiIDPattern.MatchString(r.TenantID) {
		return false
	}
	if r.AuthorizationRef != "" && !apiIDPattern.MatchString(r.AuthorizationRef) {
		return false
	}
	return true
}

func validAdmissionIdentity(identity admission.Identity) bool {
	return identity.Kind != "" && apiIDPattern.MatchString(identity.ID) &&
		(identity.Digest == "" || admissionDigestPattern.MatchString(identity.Digest))
}

func duplicateStrings(values []string) bool {
	copyOf := append([]string(nil), values...)
	sort.Strings(copyOf)
	for i := 1; i < len(copyOf); i++ {
		if copyOf[i] == copyOf[i-1] {
			return true
		}
	}
	return false
}
