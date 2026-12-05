package admission

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"time"
)

var (
	ErrIdempotencyConflict        = errors.New("idempotency key is bound to a different request")
	ErrTrustedIdentityUnavailable = errors.New("trusted admission identity is unavailable")
	ErrIdentityMismatch           = errors.New("request identity does not match trusted identity")
)

var (
	identifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)
	digestPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]+:[A-Fa-f0-9]{8,}$`)
)

type Identity struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
}

type Source struct {
	Identity      Identity `json:"identity"`
	Locator       string   `json:"locator"`
	RetrievedAt   string   `json:"retrieved_at,omitempty"`
	ContentDigest string   `json:"content_digest,omitempty"`
}

// Request mirrors the closed atg.request v1 shape without adding VPE/VEX data.
type Request struct {
	Contract              string    `json:"contract"`
	Version               string    `json:"version"`
	RequestID             string    `json:"request_id"`
	RunID                 string    `json:"run_id"`
	SubmittedAt           string    `json:"submitted_at"`
	Source                Source    `json:"source"`
	Repository            Identity  `json:"repository"`
	PolicyDecision        *Identity `json:"policy_decision,omitempty"`
	ObjectiveIDs          []string  `json:"objective_ids,omitempty"`
	RequestedBy           string    `json:"requested_by"`
	Mode                  string    `json:"mode,omitempty"`
	Constraints           []string  `json:"constraints,omitempty"`
	RequestedCapabilities []string  `json:"requested_capabilities,omitempty"`
	TenantID              string    `json:"tenant_id,omitempty"`
	AuthorizationRef      string    `json:"authorization_ref,omitempty"`
	Environment           *Identity `json:"environment,omitempty"`
}

type Check struct {
	Name          string    `json:"name"`
	Category      string    `json:"category,omitempty"`
	RequiredCheck bool      `json:"required_check"`
	Status        string    `json:"status"`
	Detail        string    `json:"detail,omitempty"`
	EvidenceRefs  []string  `json:"evidence_refs,omitempty"`
	Capability    string    `json:"capability,omitempty"`
	CheckedAt     string    `json:"checked_at,omitempty"`
	Component     *Identity `json:"component,omitempty"`
}

type Identities struct {
	Source        *Identity `json:"source,omitempty"`
	Repository    *Identity `json:"repository,omitempty"`
	Decision      *Identity `json:"decision,omitempty"`
	Environment   *Identity `json:"environment,omitempty"`
	Tenant        *Identity `json:"tenant,omitempty"`
	Authorization *Identity `json:"authorization,omitempty"`
	Contract      *Identity `json:"contract,omitempty"`
}

type Result struct {
	Contract             string     `json:"contract"`
	Version              string     `json:"version"`
	AdmissionID          string     `json:"admission_id"`
	RequestID            string     `json:"request_id"`
	RunID                string     `json:"run_id"`
	EvaluatedAt          string     `json:"evaluated_at"`
	Checks               []Check    `json:"checks"`
	Status               string     `json:"status"`
	RequestDigest        string     `json:"request_digest"`
	Reason               string     `json:"reason,omitempty"`
	Identities           Identities `json:"identities"`
	AdmittedCapabilities []string   `json:"admitted_capabilities,omitempty"`
}

type Terminal struct {
	Contract      string     `json:"contract"`
	Version       string     `json:"version"`
	TerminalID    string     `json:"terminal_id"`
	RequestID     string     `json:"request_id"`
	RunID         string     `json:"run_id"`
	AdmissionID   string     `json:"admission_id"`
	Status        string     `json:"status"`
	Reason        string     `json:"reason"`
	RequestDigest string     `json:"request_digest"`
	Checks        []Check    `json:"checks"`
	Identities    Identities `json:"identities"`
}

type Event struct {
	Contract         string `json:"contract"`
	Version          string `json:"version"`
	EventID          string `json:"event_id"`
	RunID            string `json:"run_id"`
	EventType        string `json:"event_type"`
	ExpectedRevision int64  `json:"expected_revision"`
	OccurredAt       string `json:"occurred_at"`
	Reason           string `json:"reason,omitempty"`
}

type Principal struct {
	Identity         Identity
	AuthorizationRef string
}

type TenantResolver interface {
	ResolveTenant(context.Context, Principal) (Identity, error)
}

type SourceAuthority struct {
	Source        Identity
	Repository    Identity
	ContentDigest string
}

type SourceRepositoryResolver interface {
	ResolveSourceRepository(context.Context, Principal, Request) (SourceAuthority, error)
}

type CapabilityChecker interface {
	CheckCapability(context.Context, Principal, Request, string) (Check, error)
}

type Store interface {
	GetAdmission(context.Context, string) (Result, bool, error)
	RecordAdmission(context.Context, string, string, []byte, Result, *Terminal, Event) (Result, bool, error)
}

type Service struct {
	Store        Store
	Tenants      TenantResolver
	Sources      SourceRepositoryResolver
	Capabilities CapabilityChecker
	Now          func() time.Time
}

func (s *Service) Admit(ctx context.Context, principal Principal, key string, request Request, canonicalRequest []byte) (Result, bool, error) {
	tenant, err := s.ResolveTenant(ctx, principal)
	if err != nil {
		return Result{}, false, err
	}
	return s.AdmitTrusted(ctx, principal, tenant, key, request, canonicalRequest, nil)
}

func (s *Service) ResolveTenant(ctx context.Context, principal Principal) (Identity, error) {
	if s == nil || s.Tenants == nil || !validIdentity(principal.Identity) || !identifierPattern.MatchString(principal.AuthorizationRef) {
		return Identity{}, ErrTrustedIdentityUnavailable
	}
	tenant, err := s.Tenants.ResolveTenant(ctx, principal)
	if err != nil || tenant.Kind != "tenant" || !validIdentity(tenant) {
		return Identity{}, ErrTrustedIdentityUnavailable
	}
	return tenant, nil
}

// AdmitTrusted persists an admission after its caller has authorized against
// the trusted tenant. beforePersist audits the normalized request before any
// durable state is written.
func (s *Service) AdmitTrusted(ctx context.Context, principal Principal, tenant Identity, key string, request Request, canonicalRequest []byte, beforePersist func(string) error) (Result, bool, error) {
	if s == nil || s.Store == nil || !validIdentity(principal.Identity) || !identifierPattern.MatchString(principal.AuthorizationRef) || tenant.Kind != "tenant" || !validIdentity(tenant) {
		return Result{}, false, errors.New("trusted admission identity or store is unavailable")
	}
	if request.RequestedBy != principal.Identity.ID {
		return Result{}, false, ErrIdentityMismatch
	}
	if request.TenantID != "" && request.TenantID != tenant.ID {
		return Result{}, false, ErrIdentityMismatch
	}
	if request.AuthorizationRef != "" && request.AuthorizationRef != principal.AuthorizationRef {
		return Result{}, false, ErrIdentityMismatch
	}
	digest, normalizedRequest, err := RequestDigest(request, canonicalRequest, principal, tenant)
	if err != nil {
		return Result{}, false, err
	}
	if beforePersist != nil {
		if err := beforePersist(digest); err != nil {
			return Result{}, false, err
		}
	}
	prior, found, err := s.Store.GetAdmission(ctx, key)
	if err != nil {
		return Result{}, false, err
	}
	if found {
		if prior.RequestDigest != digest {
			return Result{}, false, ErrIdempotencyConflict
		}
		return prior, false, nil
	}
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	evaluated := now.Format(time.RFC3339Nano)
	identities := Identities{
		Contract:      &Identity{Kind: "atg.request", ID: "request-contract", Version: "1.0"},
		Decision:      request.PolicyDecision,
		Environment:   request.Environment,
		Tenant:        &tenant,
		Authorization: &Identity{Kind: "authorization", ID: principal.AuthorizationRef},
	}
	principalIdentity := principal.Identity
	checks := make([]Check, 0, 3+len(request.RequestedCapabilities))
	checks = append(checks, Check{Name: "authenticated-requester", Category: "self_verification", RequiredCheck: true,
		Status: "pass", Detail: "requested_by matches the authenticated principal", CheckedAt: evaluated, Component: &principalIdentity})
	if s.Sources == nil {
		checks = append(checks,
			Check{Name: "source-authority", Category: "source", RequiredCheck: true, Status: "not_run", Detail: "source authority resolver is unavailable", CheckedAt: evaluated},
			Check{Name: "repository-authority", Category: "repository", RequiredCheck: true, Status: "not_run", Detail: "repository authority resolver is unavailable", CheckedAt: evaluated},
		)
	} else {
		resolved, resolveErr := s.Sources.ResolveSourceRepository(ctx, principal, request)
		if resolveErr != nil || !validIdentity(resolved.Source) || !validIdentity(resolved.Repository) ||
			resolved.ContentDigest != "" && !digestPattern.MatchString(resolved.ContentDigest) {
			checks = append(checks,
				Check{Name: "source-authority", Category: "source", RequiredCheck: true, Status: "fail", Detail: "source authority could not be confirmed", CheckedAt: evaluated},
				Check{Name: "repository-authority", Category: "repository", RequiredCheck: true, Status: "fail", Detail: "repository authority could not be confirmed", CheckedAt: evaluated},
			)
		} else {
			identities.Source, identities.Repository = &resolved.Source, &resolved.Repository
			sourceMatches := identityClaimMatches(request.Source.Identity, resolved.Source) &&
				(request.Source.ContentDigest == "" || request.Source.ContentDigest == resolved.ContentDigest)
			repositoryMatches := identityClaimMatches(request.Repository, resolved.Repository)
			sourceStatus, repositoryStatus := "pass", "pass"
			sourceDetail, repositoryDetail := "", ""
			if !sourceMatches {
				sourceStatus, sourceDetail = "fail", "resolved source does not match the request claim"
			}
			if !repositoryMatches {
				repositoryStatus, repositoryDetail = "fail", "resolved repository does not match the request claim"
			}
			checks = append(checks,
				Check{Name: "source-authority", Category: "source", RequiredCheck: true, Status: sourceStatus, Detail: sourceDetail, CheckedAt: evaluated, Component: &resolved.Source},
				Check{Name: "repository-authority", Category: "repository", RequiredCheck: true, Status: repositoryStatus, Detail: repositoryDetail, CheckedAt: evaluated, Component: &resolved.Repository},
			)
		}
	}
	capabilities := append([]string(nil), request.RequestedCapabilities...)
	sort.Strings(capabilities)
	admittedCapabilities := make([]string, 0, len(capabilities))
	if s.Capabilities == nil {
		checks = append(checks, Check{Name: "capability-checker", Category: "policy", RequiredCheck: true,
			Status: "not_run", Detail: "capability checker is unavailable", CheckedAt: evaluated})
	}
	for _, capability := range capabilities {
		check := Check{Name: "capability:" + capability, Category: "policy", RequiredCheck: true, Status: "not_run", Capability: capability, Detail: "capability checker is unavailable", CheckedAt: evaluated}
		if s.Capabilities != nil {
			observed, checkErr := s.Capabilities.CheckCapability(ctx, principal, request, capability)
			if checkErr != nil {
				check.Status, check.Detail = "fail", "capability check failed safely"
			} else {
				observed.Name, observed.Capability = check.Name, capability
				if observed.Category == "" {
					observed.Category = "policy"
				}
				if observed.CheckedAt == "" {
					observed.CheckedAt = evaluated
				}
				if observed.Status != "pass" && observed.Status != "fail" && observed.Status != "warn" && observed.Status != "not_run" {
					observed.RequiredCheck, observed.Status, observed.Detail = true, "fail", "capability check returned an invalid result"
				}
				if !validCategory(observed.Category) {
					observed.RequiredCheck, observed.Status, observed.Category, observed.Detail = true, "fail", "policy", "capability check returned an invalid category"
				}
				if !validCheck(observed) {
					observed = Check{Name: check.Name, Category: "policy", RequiredCheck: true, Status: "fail", Capability: capability,
						Detail: "capability check returned an invalid result", CheckedAt: evaluated}
				}
				check = observed
			}
		}
		if check.Status == "pass" {
			admittedCapabilities = append(admittedCapabilities, capability)
		}
		checks = append(checks, check)
	}
	failures := make([]string, 0)
	for _, check := range checks {
		if check.RequiredCheck && (check.Status == "fail" || check.Status == "not_run") {
			detail := check.Detail
			if detail == "" {
				detail = check.Name
			}
			failures = append(failures, detail)
		}
	}
	status, eventType := "admitted", "admit"
	result := Result{Contract: "atg.run_admission", Version: "1.0", AdmissionID: derivedID("admission-", request.RequestID),
		RequestID: request.RequestID, RunID: request.RunID, EvaluatedAt: evaluated, Checks: checks,
		Status: status, RequestDigest: digest, Identities: identities}
	var terminal *Terminal
	if len(failures) > 0 {
		status, eventType = "blocked", "admission_blocked"
		result.Status, result.Reason = status, fmt.Sprint(failures[0])
		for _, failure := range failures[1:] {
			result.Reason += "; " + failure
		}
		terminal = &Terminal{Contract: "atg.run_terminal", Version: "1.0", TerminalID: derivedID("terminal-", result.AdmissionID),
			RequestID: request.RequestID, RunID: request.RunID, AdmissionID: result.AdmissionID, Status: status,
			Reason: result.Reason, RequestDigest: digest, Checks: checks, Identities: identities}
	} else {
		result.AdmittedCapabilities = admittedCapabilities
	}
	event := Event{Contract: "atg.run_event", Version: "1.0", EventID: derivedID("", result.AdmissionID+"-event"), RunID: request.RunID,
		EventType: eventType, ExpectedRevision: 0, OccurredAt: evaluated, Reason: result.Reason}
	return s.Store.RecordAdmission(ctx, key, digest, normalizedRequest, result, terminal, event)
}

// RequestDigest follows the admission envelope and binds trusted identity
// attributes into the normalized request, excluding the transport key.
func RequestDigest(request Request, canonicalRequest []byte, principal Principal, tenant Identity) (string, []byte, error) {
	canonicalPayload, err := CanonicalJSON(canonicalRequest)
	if err != nil {
		return "", nil, fmt.Errorf("canonicalize request for digest: %w", err)
	}
	if err := ValidateRequestJSON(request, canonicalRequest); err != nil {
		return "", nil, err
	}
	var normalized map[string]any
	if err := json.Unmarshal(canonicalPayload, &normalized); err != nil || normalized == nil {
		return "", nil, errors.New("canonical admission request must be a JSON object")
	}
	normalized["requested_by"] = principal.Identity.ID
	normalized["tenant_id"] = tenant.ID
	normalized["authorization_ref"] = principal.AuthorizationRef
	normalizedJSON, err := json.Marshal(normalized)
	if err != nil {
		return "", nil, fmt.Errorf("encode normalized admission request: %w", err)
	}
	canonicalNormalized, err := CanonicalJSON(normalizedJSON)
	if err != nil {
		return "", nil, fmt.Errorf("canonicalize normalized request: %w", err)
	}
	var payload any
	if err := json.Unmarshal(canonicalNormalized, &payload); err != nil {
		return "", nil, fmt.Errorf("decode normalized request for digest: %w", err)
	}
	digestPayload, err := json.Marshal(map[string]any{
		"request_id":             request.RequestID,
		"run_id":                 request.RunID,
		"submitted_at":           request.SubmittedAt,
		"requested_capabilities": append([]string{}, request.RequestedCapabilities...),
		"tenant_id":              tenant.ID,
		"authorization_ref":      principal.AuthorizationRef,
		"payload":                payload,
	})
	if err != nil {
		return "", nil, fmt.Errorf("encode admission digest input: %w", err)
	}
	digestBytes := sha256.Sum256(digestPayload)
	return "sha256:" + hex.EncodeToString(digestBytes[:]), canonicalNormalized, nil
}

// ValidateRequestJSON rejects values that Go's struct decoder would otherwise
// collapse into omitted fields, such as explicit null for an optional object.
func ValidateRequestJSON(request Request, raw []byte) error {
	requestJSON, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode decoded admission request: %w", err)
	}
	canonicalBody, err := CanonicalJSON(raw)
	if err != nil {
		return fmt.Errorf("canonicalize admission request: %w", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(canonicalBody, &decoded); err != nil || decoded == nil {
		return errors.New("admission request must be a JSON object")
	}
	for _, field := range []string{"objective_ids", "constraints", "requested_capabilities"} {
		if values, ok := decoded[field].([]any); ok && len(values) == 0 {
			delete(decoded, field)
		}
	}
	shapeJSON, err := json.Marshal(decoded)
	if err != nil {
		return fmt.Errorf("encode canonical request shape: %w", err)
	}
	canonicalShape, err := CanonicalJSON(shapeJSON)
	if err != nil {
		return fmt.Errorf("canonicalize request shape: %w", err)
	}
	canonicalTyped, err := CanonicalJSON(requestJSON)
	if err != nil {
		return fmt.Errorf("canonicalize decoded admission request: %w", err)
	}
	if !bytes.Equal(canonicalShape, canonicalTyped) {
		return errors.New("canonical request body does not match the decoded atg.request")
	}
	return nil
}

func validCategory(category string) bool {
	switch category {
	case "self_verification", "repository", "source", "toolchain", "model", "execution", "policy", "evidence", "signing":
		return true
	default:
		return false
	}
}

func validIdentity(identity Identity) bool {
	return identity.Kind != "" && identifierPattern.MatchString(identity.ID) &&
		(identity.Digest == "" || digestPattern.MatchString(identity.Digest))
}

func identityClaimMatches(claim, resolved Identity) bool {
	return claim.Kind == resolved.Kind && claim.ID == resolved.ID &&
		(claim.Version == "" || claim.Version == resolved.Version) &&
		(claim.Digest == "" || claim.Digest == resolved.Digest)
}

func derivedID(prefix, value string) string {
	candidate := prefix + value
	if len(candidate) <= 256 && identifierPattern.MatchString(candidate) {
		return candidate
	}
	digest := sha256.Sum256([]byte(value))
	return prefix + hex.EncodeToString(digest[:])
}

func validCheck(check Check) bool {
	if check.Name == "" || (check.Category != "" && !validCategory(check.Category)) ||
		(check.Status != "pass" && check.Status != "fail" && check.Status != "warn" && check.Status != "not_run") {
		return false
	}
	if check.CheckedAt != "" {
		if _, err := time.Parse(time.RFC3339, check.CheckedAt); err != nil {
			return false
		}
	}
	if check.Capability != "" && !identifierPattern.MatchString(check.Capability) {
		return false
	}
	for _, ref := range check.EvidenceRefs {
		if !identifierPattern.MatchString(ref) {
			return false
		}
	}
	return check.Component == nil || validIdentity(*check.Component)
}

// CanonicalJSON sorts object keys recursively via encoding/json's map encoder.
func CanonicalJSON(raw []byte) ([]byte, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("JSON has trailing values")
	}
	return json.Marshal(value)
}
