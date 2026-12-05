package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/admission"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/planning"
)

const (
	PermissionCreatePlan   Permission = "plan:create"
	PermissionReadPlan     Permission = "plan:read"
	PermissionReviewPlan   Permission = "plan:review"
	PermissionFeedbackPlan Permission = "plan:feedback"
)

type PlanningAPI struct {
	Service       *planning.Service
	Tenants       admission.TenantResolver
	Authenticator Authenticator
	Authorizer    Authorizer
	Audit         AuditRecorder
	Clock         func() time.Time
}

func (a *PlanningAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /plans", a.submit)
	mux.HandleFunc("GET /plans/{planID}", a.get)
	mux.HandleFunc("POST /plans/{planID}/decisions", a.decide)
	mux.HandleFunc("POST /plans/{planID}/feedback", a.feedback)
}

func (a *PlanningAPI) Ready() bool {
	return a != nil && a.Service != nil && a.Service.Store != nil && a.Service.Analysis != nil && a.Tenants != nil &&
		a.Authenticator != nil && a.Authorizer != nil && a.Audit != nil
}

func (a *PlanningAPI) submit(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		planningUnavailable(w, r)
		return
	}
	body, err := decodeJSONBody(w, r, maxExecutionRequestBytes)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var plan planning.Plan
	if decodeOneJSON(body, &plan) != nil || planning.ValidatePlanJSON(body, plan) != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_plan", "document does not match the atg.plan v1 contract")
		return
	}
	key, err := requiredIdempotencyKey(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "a valid Idempotency-Key header is required")
		return
	}
	principal, tenantID, ok := a.authenticateAndResolveTenant(w, r)
	if !ok {
		return
	}
	if !a.authorize(w, r, principal, PermissionCreatePlan, tenantID) {
		return
	}
	requestDigest := planningRequestDigest(plan, principal)
	if !a.audit(w, r, principal, PermissionCreatePlan, tenantID, key, requestDigest) {
		return
	}
	record, created, err := a.Service.Submit(r.Context(), tenantID, key, requestDigest, planningPrincipal(principal), plan)
	if err != nil {
		a.writePlanningError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/plans/"+url.PathEscape(record.Plan.PlanID))
	}
	writeJSON(w, status, record)
}

func (a *PlanningAPI) get(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		planningUnavailable(w, r)
		return
	}
	principal, tenantID, ok := a.authenticateAndResolveTenant(w, r)
	if !ok {
		return
	}
	resource := tenantID + "/" + r.PathValue("planID")
	if !a.authorize(w, r, principal, PermissionReadPlan, resource) || !a.audit(w, r, principal, PermissionReadPlan, resource, "", "") {
		return
	}
	record, err := a.Service.Get(r.Context(), tenantID, r.PathValue("planID"))
	if err != nil {
		a.writePlanningError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, record)
}

func (a *PlanningAPI) decide(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		planningUnavailable(w, r)
		return
	}
	body, err := decodeJSONBody(w, r, 32<<10)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var input struct {
		ExpectedRevision int64  `json:"expected_revision"`
		CheckpointID     string `json:"checkpoint_id"`
		DecisionID       string `json:"decision_id"`
		Decision         string `json:"decision"`
		Rationale        string `json:"rationale,omitempty"`
	}
	if decodeOneJSON(body, &input) != nil || input.ExpectedRevision < 1 || (input.Decision != "approved" && input.Decision != "rejected") || len(input.Rationale) > 2048 {
		writeAPIError(w, http.StatusBadRequest, "invalid_plan_decision", "decision must bind a current checkpoint")
		return
	}
	principal, tenantID, ok := a.authenticateAndResolveTenant(w, r)
	if !ok {
		return
	}
	resource := tenantID + "/" + r.PathValue("planID")
	if !a.authorize(w, r, principal, PermissionReviewPlan, resource) {
		return
	}
	requestDigest := requestDigest(body, principal)
	if !a.audit(w, r, principal, PermissionReviewPlan, resource, input.DecisionID, requestDigest) {
		return
	}
	record, err := a.Service.Decide(r.Context(), tenantID, r.PathValue("planID"), input.ExpectedRevision, input.CheckpointID, input.DecisionID,
		input.Decision, input.Rationale, planningPrincipal(principal))
	if err != nil {
		a.writePlanningError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, record)
}

func (a *PlanningAPI) feedback(w http.ResponseWriter, r *http.Request) {
	if !a.Ready() {
		planningUnavailable(w, r)
		return
	}
	body, err := decodeJSONBody(w, r, 64<<10)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var input struct {
		ExpectedRevision int64           `json:"expected_revision"`
		Feedback         json.RawMessage `json:"feedback"`
	}
	var feedback planning.Feedback
	if decodeOneJSON(body, &input) != nil || input.ExpectedRevision < 1 || decodeOneJSON(input.Feedback, &feedback) != nil ||
		planning.ValidateFeedbackJSON(input.Feedback, feedback) != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_plan_feedback", "feedback envelope does not match the atg.feedback v1 contract")
		return
	}
	principal, tenantID, ok := a.authenticateAndResolveTenant(w, r)
	if !ok {
		return
	}
	resource := tenantID + "/" + r.PathValue("planID")
	if !a.authorize(w, r, principal, PermissionFeedbackPlan, resource) {
		return
	}
	requestDigest := requestDigest(body, principal)
	if !a.audit(w, r, principal, PermissionFeedbackPlan, resource, feedback.FeedbackID, requestDigest) {
		return
	}
	record, created, err := a.Service.Feedback(r.Context(), tenantID, r.PathValue("planID"), input.ExpectedRevision, feedback, planningPrincipal(principal))
	if err != nil {
		a.writePlanningError(w, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	w.Header().Set("Location", "/plans/"+url.PathEscape(record.Plan.PlanID))
	writeJSON(w, status, record)
}

func (a *PlanningAPI) authenticateAndResolveTenant(w http.ResponseWriter, r *http.Request) (Principal, string, bool) {
	principal, err := a.Authenticator.Authenticate(r.Context(), r)
	if errors.Is(err, ErrUnauthenticated) {
		writeAPIError(w, http.StatusUnauthorized, "unauthenticated", "authentication is required")
		return Principal{}, "", false
	}
	if err != nil || !validPrincipal(principal) {
		writeAPIError(w, http.StatusServiceUnavailable, "authentication_unavailable", "authentication is unavailable")
		return Principal{}, "", false
	}
	identity := admission.Identity{Kind: principal.Identity.Kind, ID: principal.Identity.ID, Version: principal.Identity.Version, Digest: principal.Identity.Digest}
	tenant, err := a.Tenants.ResolveTenant(r.Context(), admission.Principal{Identity: identity, AuthorizationRef: principal.AuthorizationRef})
	if err != nil || tenant.Kind != "tenant" || !apiIDPattern.MatchString(tenant.ID) {
		writeAPIError(w, http.StatusServiceUnavailable, "identity_unavailable", "trusted tenant identity is unavailable")
		return Principal{}, "", false
	}
	return principal, tenant.ID, true
}

func (a *PlanningAPI) authorize(w http.ResponseWriter, r *http.Request, principal Principal, permission Permission, resource string) bool {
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

func (a *PlanningAPI) audit(w http.ResponseWriter, r *http.Request, principal Principal, permission Permission, resource, key, digest string) bool {
	if err := a.Audit.RecordAuthorization(r.Context(), AuditEvent{Principal: principal, Permission: permission, Resource: resource,
		IdempotencyKey: key, RequestDigest: digest, AuthorizedAt: a.now()}); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "audit_unavailable", "authorization audit is unavailable")
		return false
	}
	return true
}

func (a *PlanningAPI) writePlanningError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, planning.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "plan was not found")
	case errors.Is(err, planning.ErrConflict), errors.Is(err, planning.ErrAnalysisNotReady), errors.Is(err, planning.ErrRunNotAdmitted):
		writeAPIError(w, http.StatusConflict, "planning_conflict", "plan lifecycle preconditions were not met")
	case errors.Is(err, planning.ErrAnalysisUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "planning_unavailable", "approved-analysis authority is unavailable")
	default:
		writeAPIError(w, http.StatusServiceUnavailable, "planning_unavailable", "planning store or analysis authority is unavailable")
	}
}

func (a *PlanningAPI) now() time.Time {
	if a.Clock != nil {
		return a.Clock().UTC()
	}
	return time.Now().UTC()
}

func planningPrincipal(principal Principal) planning.Principal {
	return planning.Principal{Identity: planning.Identity{Kind: principal.Identity.Kind, ID: principal.Identity.ID,
		Version: principal.Identity.Version, Digest: principal.Identity.Digest}, Role: principal.Role, AuthorizationRef: principal.AuthorizationRef}
}

func planningRequestDigest(plan planning.Plan, principal Principal) string {
	request := struct {
		Plan      planning.Plan `json:"plan"`
		Principal Principal     `json:"principal"`
	}{Plan: plan, Principal: principal}
	data, err := planning.CanonicalJSON(request)
	if err != nil {
		data, _ = json.Marshal(request)
	}
	return sha256Digest(data)
}

func requestDigest(body []byte, principal Principal) string {
	canonical, err := admission.CanonicalJSON(body)
	if err != nil {
		canonical = body
	}
	request := struct {
		Body      string    `json:"body"`
		Principal Principal `json:"principal"`
	}{Body: string(canonical), Principal: principal}
	data, err := planning.CanonicalJSON(request)
	if err != nil {
		data, _ = json.Marshal(request)
	}
	return sha256Digest(data)
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
