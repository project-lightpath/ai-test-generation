package testgenflow

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const LocalGenerationCapability = "local-test-generation"

var contractIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)

// AdmissionPrincipal is resolved from the authenticated development credential,
// never from the submitted request. It represents one local service principal.
type AdmissionPrincipal struct {
	RequesterID      string `json:"requested_by"`
	TenantID         string `json:"tenant_id"`
	AuthorizationRef string `json:"authorization_ref"`
}

func (p AdmissionPrincipal) Valid() bool {
	return contractIDPattern.MatchString(p.RequesterID) && contractIDPattern.MatchString(p.TenantID) && contractIDPattern.MatchString(p.AuthorizationRef)
}

// AdmissionObjective is the supported non-VPE subset of atg.objective.
type AdmissionObjective struct {
	Contract     string   `json:"contract"`
	Version      string   `json:"version"`
	ID           string   `json:"objective_id"`
	Statement    string   `json:"statement"`
	Kind         string   `json:"kind"`
	Priority     string   `json:"priority"`
	Acceptance   []string `json:"acceptance"`
	EvidenceRefs []string `json:"evidence_refs"`
}

type AdmissionBinding struct {
	Principal    AdmissionPrincipal `json:"principal"`
	Objective    AdmissionObjective `json:"objective"`
	Capabilities []string           `json:"requested_capabilities"`
	Readiness    *PlatformReadiness `json:"readiness,omitempty"`
}

func (a AdmissionBinding) validate(request Request) error {
	o := a.Objective
	if request.InputMode != InputModeModelGeneration || request.Generation == nil || !a.Principal.Valid() ||
		o.Contract != "atg.objective" || o.Version != "1.0" || !contractIDPattern.MatchString(o.ID) || o.Statement != request.Generation.Objective ||
		!slices.Contains([]string{"regression", "behavior", "security", "compatibility", "coverage"}, o.Kind) ||
		!slices.Contains([]string{"low", "medium", "high", "critical"}, o.Priority) ||
		len(o.Acceptance) == 0 || len(o.Acceptance) > 16 || len(o.EvidenceRefs) != 0 || o.EvidenceRefs == nil ||
		len(a.Capabilities) == 0 || len(a.Capabilities) > 16 {
		return fmt.Errorf("%w: local admission binding is invalid", ErrInvalidRequest)
	}
	for _, criterion := range o.Acceptance {
		if strings.TrimSpace(criterion) == "" || len(criterion) > 1024 {
			return fmt.Errorf("%w: invalid admission objective acceptance criterion", ErrInvalidRequest)
		}
	}
	seen := make(map[string]bool, len(a.Capabilities))
	for _, capability := range a.Capabilities {
		if !contractIDPattern.MatchString(capability) || seen[capability] {
			return fmt.Errorf("%w: admission capabilities must be unique identifiers", ErrInvalidRequest)
		}
		seen[capability] = true
	}
	if a.Readiness != nil {
		return a.Readiness.validate()
	}
	return nil
}

func (a AdmissionBinding) blocked() bool {
	return (a.Readiness != nil && a.Readiness.blocks(a.Capabilities)) || !slices.Equal(a.Capabilities, []string{LocalGenerationCapability})
}

func (a AdmissionBinding) blockedReason() string {
	if a.Readiness != nil && a.Readiness.blocks(a.Capabilities) {
		return "platform readiness does not support this request"
	}
	return "a requested capability is not available in the local generation profile"
}

// CreationEventType distinguishes pre-dispatch admission from later stage
// failures while preserving the revision-one seed used by journal replay.
func (r Run) CreationEventType() string {
	if r.Request.Admission == nil {
		return "run_created"
	}
	if r.Request.Admission.blocked() {
		return "admission_blocked"
	}
	return "admit"
}

// Both documents and their immutable inputs are stored by the existing run
// journal. The canonical request digest and operational replay digest differ.
func (r Run) encodeAdmissionDocuments() (json.RawMessage, error) {
	a := r.Request.Admission
	sourcePayload, err := json.Marshal(struct {
		Objective AdmissionObjective `json:"objective"`
		Context   json.RawMessage    `json:"context_input,omitempty"`
	}{a.Objective, r.Request.Generation.ContextInput})
	if err != nil {
		return nil, err
	}
	sourceDigest := digest(sourcePayload)
	source := map[string]string{"kind": "operator-submission", "id": sourceDigest, "digest": sourceDigest}
	repositoryID := r.Request.RepositoryURL
	if !contractIDPattern.MatchString(repositoryID) {
		repositoryID = digest([]byte(repositoryID))
	}
	repository := map[string]string{"kind": "git-repository", "id": repositoryID, "version": r.Request.Revision}
	environment := map[string]string{"kind": "local-execution-profile", "id": r.Request.ProfileID, "version": r.Request.ProfileVersion, "digest": r.Request.ProfileDigest}
	requestID, admissionID := "request-"+r.RunID, "admission-"+r.RunID
	request := map[string]any{
		"contract": "atg.request", "version": "1.0", "mode": "full", "request_id": requestID, "run_id": r.RunID,
		"submitted_at": r.CreatedAt, "source": map[string]any{"identity": source, "locator": "urn:atg:submission:" + sourceDigest, "content_digest": sourceDigest},
		"repository": repository, "environment": environment, "objective_ids": []string{a.Objective.ID},
		"issue_iid":    r.Request.IssueIID,
		"requested_by": a.Principal.RequesterID, "tenant_id": a.Principal.TenantID, "authorization_ref": a.Principal.AuthorizationRef,
		"requested_capabilities": a.Capabilities,
	}
	requestBytes, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	checks := []admissionCheck{
		{Name: "local-service-principal", Category: "policy", Status: "pass", Required: true, CheckedAt: r.CreatedAt},
		{Name: "pinned-repository-binding", Category: "repository", Status: "pass", Required: true, CheckedAt: r.CreatedAt},
	}
	for _, capability := range a.Capabilities {
		status := "fail"
		if capability == LocalGenerationCapability {
			status = "pass"
		}
		checks = append(checks, admissionCheck{Name: "requested-capability", Category: "self_verification", Status: status, Required: true, Capability: capability, CheckedAt: r.CreatedAt})
	}
	identities := map[string]any{
		"source": source, "repository": repository, "environment": environment,
		"tenant":        map[string]string{"kind": "tenant", "id": a.Principal.TenantID},
		"authorization": map[string]string{"kind": "local-authorization", "id": a.Principal.AuthorizationRef},
	}
	limitations := []map[string]string{{"code": "no-vpe-policy", "description": "No VPE/VEX policy was evaluated.", "severity": "info"}}
	result := map[string]any{
		"contract": "atg.run_admission", "version": "1.0", "admission_id": admissionID, "request_id": requestID, "run_id": r.RunID,
		"evaluated_at": r.CreatedAt, "request_digest": digest(requestBytes), "checks": checks, "identities": identities, "limitations": limitations,
		"status": "admitted", "admitted_capabilities": a.Capabilities,
	}
	documents := map[string]any{"request": request, "objective": a.Objective, "result": result}
	if a.Readiness != nil {
		status := "pass"
		if a.Readiness.blocks(a.Capabilities) {
			status = "fail"
		}
		checks = append(checks, admissionCheck{Name: "platform-readiness", Category: "self_verification", Status: status, Required: true, CheckedAt: a.Readiness.EvaluatedAt})
		result["checks"] = checks
		result["platform_readiness_id"] = a.Readiness.ID
		documents["readiness"] = a.Readiness
	}
	if a.blocked() {
		reason := a.blockedReason()
		result["status"], result["reason"] = "blocked", reason
		delete(result, "admitted_capabilities")
		documents["terminal"] = map[string]any{
			"contract": "atg.run_terminal", "version": "1.0", "terminal_id": "terminal-" + r.RunID, "admission_id": admissionID,
			"request_id": requestID, "run_id": r.RunID, "status": "blocked", "reason": reason,
			"request_digest": result["request_digest"], "checks": checks, "identities": identities, "limitations": limitations,
		}
	}
	return json.Marshal(documents)
}

type admissionCheck struct {
	Name       string    `json:"name"`
	Category   string    `json:"category"`
	Status     string    `json:"status"`
	Required   bool      `json:"required_check"`
	Capability string    `json:"capability,omitempty"`
	CheckedAt  time.Time `json:"checked_at"`
}
