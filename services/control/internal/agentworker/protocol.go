package agentworker

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
)

var providerRequestID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
var findingID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

const (
	maxAnalysisFacts        = 4
	maxAnalysisCitations    = 2
	maxAnalysisItems        = 4
	maxAnalysisTextBytes    = 1024
	maxAnalysisSummaryBytes = 2048
)

type Prior struct {
	AnalysisRef          string          `json:"analysis_ref,omitempty"`
	Analysis             json.RawMessage `json:"analysis,omitempty"`
	PlanRef              string          `json:"plan_ref,omitempty"`
	Plan                 json.RawMessage `json:"plan,omitempty"`
	PreviousCandidateRef string          `json:"previous_candidate_ref,omitempty"`
	RepairFeedback       string          `json:"repair_feedback,omitempty"`
}

type Task struct {
	SchemaVersion string          `json:"schema_version"`
	JobID         string          `json:"job_id"`
	RunID         string          `json:"run_id"`
	Attempt       int             `json:"attempt"`
	Phase         string          `json:"phase"`
	Objective     string          `json:"objective"`
	ContextInput  json.RawMessage `json:"context_input,omitempty"`
	ProfileDigest string          `json:"profile_digest"`
	PolicyDigest  string          `json:"policy_digest"`
	Harness       string          `json:"harness"`
	Model         Model           `json:"model"`
	Source        Source          `json:"source"`
	Prior         Prior           `json:"prior"`
	Limits        Limits          `json:"limits"`
}

type Usage struct {
	InputTokens  *int `json:"input_tokens"`
	OutputTokens *int `json:"output_tokens"`
	Requests     *int `json:"requests"`
}

type ProviderRequest struct {
	StartedAt           time.Time `json:"started_at"`
	ElapsedMS           *int32    `json:"elapsed_ms"`
	RequestBytes        *int32    `json:"request_bytes"`
	Outcome             string    `json:"outcome"`
	HTTPStatus          *int      `json:"http_status,omitempty"`
	RequestID           string    `json:"request_id,omitempty"`
	RequestIDHeader     string    `json:"request_id_header,omitempty"`
	ProviderErrorCode   string    `json:"provider_error_code,omitempty"`
	RetryAfterSeconds   *int      `json:"retry_after_seconds,omitempty"`
	ReturnedServiceTier string    `json:"returned_service_tier,omitempty"`
}

type CitationDiagnostic struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type DiagnosticDetails struct {
	InvalidCitations     []CitationDiagnostic `json:"invalid_citations,omitempty"`
	AvailableSourcePaths []string             `json:"available_source_paths,omitempty"`
}

type Result struct {
	SchemaVersion     string            `json:"schema_version"`
	JobID             string            `json:"job_id"`
	RunID             string            `json:"run_id"`
	Attempt           int               `json:"attempt"`
	Phase             string            `json:"phase"`
	RequestDigest     string            `json:"request_digest"`
	SourceCommit      string            `json:"source_commit"`
	ProfileDigest     string            `json:"profile_digest"`
	PolicyDigest      string            `json:"policy_digest"`
	Harness           string            `json:"harness"`
	Model             Model             `json:"model"`
	Status            string            `json:"status"`
	Output            json.RawMessage   `json:"output"`
	Usage             *Usage            `json:"usage"`
	ProviderRequests  []ProviderRequest `json:"provider_requests,omitempty"`
	Versions          map[string]string `json:"versions"`
	Diagnostic        string            `json:"diagnostic"`
	Retryable         bool              `json:"retryable"`
	DiagnosticDetails DiagnosticDetails `json:"diagnostic_details"`
	generatedPaths    []string
	analysisOutcome   string
}

// PhaseOutputCodec validates profile-specific Plan and Code payloads. Returned
// paths are generic repository-relative generated artifacts, not approvals.
type PhaseOutputCodec interface {
	AdapterID() string
	ValidatePhaseOutput(Task, []byte) ([]string, error)
}

type RetainedPhaseOutput struct {
	Evidence Evidence
	Task     Task
	Result   Result
}

type PhaseOutputReader interface {
	ReadPhaseOutput(context.Context, string) (RetainedPhaseOutput, error)
}

type Citation struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}
type Fact struct {
	Claim     string     `json:"claim"`
	Citations []Citation `json:"citations"`
}
type Analysis struct {
	Finding     *AnalysisFinding `json:"finding,omitempty"`
	Outcome     string           `json:"outcome,omitempty"`
	Summary     string           `json:"summary"`
	Facts       []Fact           `json:"facts"`
	Gaps        []string         `json:"gaps"`
	Limitations []string         `json:"limitations"`
}

type AnalysisFinding struct {
	ID                    string `json:"id"`
	Behavior              string `json:"behavior"`
	BehaviorFactRefs      []int  `json:"behavior_fact_refs"`
	ExpectedBehavior      string `json:"expected_behavior"`
	ExpectedBehaviorBasis string `json:"expected_behavior_basis"`
	ExpectedFactRefs      []int  `json:"expected_fact_refs"`
}

func text(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= 16384 && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
func textBytes(s string, maximum int) bool {
	return strings.TrimSpace(s) != "" && len(s) <= maximum && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
func texts(ss []string) bool {
	if ss == nil || len(ss) > 128 {
		return false
	}
	for _, s := range ss {
		if !text(s) {
			return false
		}
	}
	return true
}
func analysisTexts(ss []string) bool {
	if ss == nil || len(ss) > maxAnalysisItems {
		return false
	}
	for _, s := range ss {
		if !textBytes(s, maxAnalysisTextBytes) {
			return false
		}
	}
	return true
}

func validateResult(raw, taskRaw []byte, t Task, codec PhaseOutputCodec) (Result, error) {
	var r Result
	if len(raw) == 0 || len(raw) > t.Limits.MaxOutputBytes || strictJSON(raw, &r) != nil || !requiredJSON(raw, "schema_version", "job_id", "run_id", "attempt", "phase", "request_digest", "source_commit", "profile_digest", "policy_digest", "harness", "model", "status", "output", "usage", "versions", "diagnostic", "retryable", "diagnostic_details") {
		return r, fmt.Errorf("invalid bounded generation result JSON")
	}
	if r.SchemaVersion != "1" || r.JobID != t.JobID || r.RunID != t.RunID || r.Attempt != t.Attempt || r.Phase != t.Phase || r.RequestDigest != artifact.Digest(taskRaw) || r.SourceCommit != t.Source.Commit || r.ProfileDigest != t.ProfileDigest || r.PolicyDigest != t.PolicyDigest || r.Harness != t.Harness || r.Model != t.Model {
		return r, fmt.Errorf("generation result identity mismatch")
	}
	if !slices.Contains([]string{"completed", "blocked", "inconclusive", "failed"}, r.Status) || r.Usage == nil || len(r.Versions) < 1 || len(r.Versions) > 16 || len(r.Diagnostic) > 2048 || r.Retryable && r.Status != "inconclusive" {
		return r, fmt.Errorf("invalid generation result status/metadata")
	}
	if len(r.ProviderRequests) > t.Limits.MaxRequests {
		return r, fmt.Errorf("provider observations exceed request budget")
	}
	for _, observation := range r.ProviderRequests {
		_, offset := observation.StartedAt.Zone()
		if observation.StartedAt.IsZero() || offset != 0 || observation.ElapsedMS == nil || *observation.ElapsedMS < 0 ||
			observation.RequestBytes == nil || *observation.RequestBytes < 0 {
			return r, fmt.Errorf("invalid provider observation metadata")
		}
		switch observation.Outcome {
		case "http_response":
			if observation.HTTPStatus == nil || *observation.HTTPStatus < 100 || *observation.HTTPStatus > 599 ||
				(observation.RequestID != "" && !providerRequestID.MatchString(observation.RequestID)) {
				return r, fmt.Errorf("invalid provider HTTP observation")
			}
			if (observation.RequestIDHeader != "" && (observation.RequestID == "" || !slices.Contains([]string{"x-request-id", "x-correlation-id", "traceparent", "x-amzn-requestid", "cf-ray"}, observation.RequestIDHeader))) ||
				(observation.ProviderErrorCode != "" && (*observation.HTTPStatus < 400 || !slices.Contains([]string{"flex_unavailable", "rate_limit_exceeded", "insufficient_quota", "server_error", "service_unavailable", "gateway_timeout"}, observation.ProviderErrorCode))) ||
				(observation.RetryAfterSeconds != nil && (*observation.RetryAfterSeconds < 0 || *observation.RetryAfterSeconds > 86400)) ||
				(observation.ReturnedServiceTier != "" && !slices.Contains([]string{"auto", "default", "flex", "priority", "scale"}, observation.ReturnedServiceTier)) {
				return r, fmt.Errorf("invalid provider response metadata")
			}
		case "no_response", "transport_timeout", "connect_error":
			if observation.HTTPStatus != nil || observation.RequestID != "" || observation.RequestIDHeader != "" ||
				observation.ProviderErrorCode != "" || observation.RetryAfterSeconds != nil || observation.ReturnedServiceTier != "" {
				return r, fmt.Errorf("invalid provider transport observation")
			}
		default:
			return r, fmt.Errorf("invalid provider observation outcome")
		}
	}
	if len(r.DiagnosticDetails.InvalidCitations) > 32 || len(r.DiagnosticDetails.AvailableSourcePaths) > 128 {
		return r, fmt.Errorf("invalid diagnostic detail bounds")
	}
	for _, citation := range r.DiagnosticDetails.InvalidCitations {
		if len(citation.Path) > 240 || !safePath(citation.Path) && citation.Path != "<invalid-path>" || !slices.Contains([]string{"invalid_path", "not_in_context", "invalid_line_range", "line_range_out_of_bounds"}, citation.Reason) {
			return r, fmt.Errorf("invalid citation diagnostic detail")
		}
	}
	seenDiagnosticPaths := map[string]bool{}
	for _, path := range r.DiagnosticDetails.AvailableSourcePaths {
		if !safePath(path) || seenDiagnosticPaths[path] {
			return r, fmt.Errorf("invalid available source path diagnostic")
		}
		seenDiagnosticPaths[path] = true
	}
	detailsRaw, err := json.Marshal(r.DiagnosticDetails)
	if err != nil || len(detailsRaw) > 32*1024 {
		return r, fmt.Errorf("diagnostic details exceed bounds")
	}
	var outer map[string]json.RawMessage
	_ = json.Unmarshal(raw, &outer)
	if !requiredJSON(outer["usage"], "input_tokens", "output_tokens", "requests") {
		return r, fmt.Errorf("usage requires explicit nullable counters")
	}
	for key, value := range r.Versions {
		if key == "" || len(key) > 64 || value == "" || len(value) > 128 {
			return r, fmt.Errorf("invalid worker version metadata")
		}
	}
	for _, n := range []*int{r.Usage.InputTokens, r.Usage.OutputTokens, r.Usage.Requests} {
		if n != nil && *n < 0 {
			return r, fmt.Errorf("negative usage")
		}
	}
	if (r.Usage.Requests != nil && *r.Usage.Requests > t.Limits.MaxRequests) || (r.Usage.OutputTokens != nil && *r.Usage.OutputTokens > t.Limits.MaxOutputTokens) {
		return r, fmt.Errorf("generation exceeded policy budget")
	}
	if r.Status != "completed" {
		var empty map[string]json.RawMessage
		if strictJSON(r.Output, &empty) != nil || empty == nil || len(empty) != 0 {
			return r, fmt.Errorf("non-completed result must not supply usable output")
		}
		return r, nil
	}
	if t.Phase == "analyze" {
		outcome, err := validateAnalysisOutput(t, r.Output)
		if err != nil {
			return r, err
		}
		r.analysisOutcome = outcome
	} else {
		paths, err := codec.ValidatePhaseOutput(t, r.Output)
		if err != nil {
			return r, err
		}
		r.generatedPaths = slices.Clone(paths)
	}
	return r, nil
}

func validateAnalysisOutput(t Task, raw []byte) (string, error) {
	files := map[string]SourceFile{}
	for _, f := range t.Source.Files {
		if artifact.Digest([]byte(f.Content)) != f.Digest {
			return "", fmt.Errorf("source file digest mismatch")
		}
		files[f.Path] = f
	}
	var a Analysis
	if t.Phase != "analyze" || strictJSON(raw, &a) != nil || !textBytes(a.Summary, maxAnalysisSummaryBytes) || a.Facts == nil || len(a.Facts) > maxAnalysisFacts || !analysisTexts(a.Gaps) || !analysisTexts(a.Limitations) {
		return "", fmt.Errorf("invalid analysis output")
	}
	switch a.Outcome {
	case "":
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &fields)
		if t.Source.ComparisonMode != "" || fields["outcome"] != nil {
			return "", fmt.Errorf("analysis outcome required")
		}
	case "actionable":
		if len(a.Facts) == 0 {
			return "", fmt.Errorf("actionable analysis requires cited facts")
		}
	case "none_found", "incomplete", "needs_evidence":
		if len(a.Limitations) == 0 {
			return "", fmt.Errorf("non-actionable analysis requires limitations")
		}
	default:
		return "", fmt.Errorf("invalid analysis outcome")
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if f := a.Finding; f != nil {
		var findingFields map[string]json.RawMessage
		_ = json.Unmarshal(fields["finding"], &findingFields)
		if !t.Source.FindingBinding || !requiredJSON(fields["finding"], "id", "behavior", "behavior_fact_refs", "expected_behavior", "expected_behavior_basis", "expected_fact_refs") ||
			string(findingFields["expected_behavior"]) == "null" || !findingID.MatchString(f.ID) || !textBytes(f.Behavior, maxAnalysisTextBytes) || len(f.BehaviorFactRefs) == 0 ||
			!validFindingFactRefs(f.BehaviorFactRefs, len(a.Facts)) || !validFindingFactRefs(f.ExpectedFactRefs, len(a.Facts)) {
			return "", fmt.Errorf("invalid Analyze finding or evidence references")
		}
		switch {
		case a.Outcome == "actionable" && f.ExpectedBehaviorBasis == "attributable" && textBytes(f.ExpectedBehavior, maxAnalysisTextBytes) && len(f.ExpectedFactRefs) > 0:
		case a.Outcome == "needs_evidence" && f.ExpectedBehaviorBasis == "unresolved" && f.ExpectedBehavior == "" && len(f.ExpectedFactRefs) == 0:
		default:
			return "", fmt.Errorf("Analyze finding conflicts with its outcome or expected behavior basis")
		}
	} else if (t.Source.FindingBinding && a.Outcome == "actionable") || fields["finding"] != nil {
		return "", fmt.Errorf("Analyze finding is missing or null")
	}
	for _, f := range a.Facts {
		if !textBytes(f.Claim, maxAnalysisTextBytes) || len(f.Citations) < 1 || len(f.Citations) > maxAnalysisCitations {
			return "", fmt.Errorf("analysis facts require bounded citations")
		}
		for _, c := range f.Citations {
			src, ok := files[c.Path]
			lines := strings.Count(src.Content, "\n")
			if src.Content != "" && !strings.HasSuffix(src.Content, "\n") {
				lines++
			}
			if !ok || c.StartLine < 1 || c.EndLine < c.StartLine || c.EndLine > lines {
				return "", fmt.Errorf("analysis citation outside supplied context")
			}
		}
	}
	return a.Outcome, nil
}

func validFindingFactRefs(refs []int, facts int) bool {
	if refs == nil || len(refs) > facts {
		return false
	}
	seen := make(map[int]bool, len(refs))
	for _, ref := range refs {
		if ref < 1 || ref > facts || seen[ref] {
			return false
		}
		seen[ref] = true
	}
	return true
}
