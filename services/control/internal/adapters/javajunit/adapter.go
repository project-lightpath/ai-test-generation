package javajunit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type Adapter struct{}

func (Adapter) AdapterID() string { return localworker.JavaJUnitGenerationAdapter }

func (Adapter) ValidateTestArtifact(raw []byte) error {
	_, err := localworker.DecodeTestArtifact(raw)
	return err
}

type Scenario struct {
	Name             string            `json:"name"`
	SourcePaths      []string          `json:"source_paths"`
	TestPath         string            `json:"test_path"`
	Behavior         string            `json:"behavior"`
	Oracle           string            `json:"oracle"`
	TestLevel        string            `json:"test_level,omitempty"`
	TestIDs          []string          `json:"test_ids,omitempty"`
	TargetSymbols    []string          `json:"target_symbols,omitempty"`
	ExpectedOutcomes map[string]string `json:"expected_outcomes,omitempty"`
}

func (s *Scenario) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, key := range []string{"test_ids", "target_symbols", "expected_outcomes"} {
		if bytes.Equal(fields[key], []byte("null")) {
			return fmt.Errorf("null plan scenario mapping field")
		}
	}
	type scenario Scenario
	return json.Unmarshal(raw, (*scenario)(s))
}

type Plan struct {
	Summary     string     `json:"summary"`
	Scenarios   []Scenario `json:"scenarios"`
	Limitations []string   `json:"limitations"`
}

type unimplementedScenario struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type codeOutput struct {
	Summary                string                  `json:"summary"`
	Files                  []localworker.TestFile  `json:"files"`
	SuggestedTestIDs       []string                `json:"suggested_test_ids"`
	UnimplementedScenarios []unimplementedScenario `json:"unimplemented_scenarios,omitempty"`
	Limitations            []string                `json:"limitations"`
}

var testPathPattern = regexp.MustCompile(`^src/test/java/(?:[A-Za-z_][A-Za-z0-9_]*/)*[A-Za-z_][A-Za-z0-9_]*Test\.java$`)
var suggestedIDPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_.$]*#[A-Za-z_$][A-Za-z0-9_$]*$`)
var planTestIDPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)+#[A-Za-z_][A-Za-z_]*$`)
var targetSymbolPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)+#[A-Za-z_$][A-Za-z0-9_$]*$`)

func text(value string) bool {
	return strings.TrimSpace(value) != "" && len(value) <= 16384 && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func texts(values []string) bool {
	if values == nil || len(values) > 128 {
		return false
	}
	for _, value := range values {
		if !text(value) {
			return false
		}
	}
	return true
}

func (Adapter) ValidatePhaseOutput(task agentworker.Task, raw []byte) ([]string, error) {
	switch task.Phase {
	case "plan":
		return nil, validatePlan(task, raw)
	case "code":
		return validateCode(task, raw)
	default:
		return nil, fmt.Errorf("Java/JUnit adapter does not validate phase %q", task.Phase)
	}
}

func validatePlan(task agentworker.Task, raw []byte) error {
	var plan Plan
	if agentworker.DecodeStrictJSON(raw, &plan) != nil || !text(plan.Summary) || len(plan.Scenarios) < 1 || len(plan.Scenarios) > 128 || !texts(plan.Limitations) {
		return fmt.Errorf("invalid plan output")
	}
	files := map[string]bool{}
	for _, file := range task.Source.Files {
		if artifact.Digest([]byte(file.Content)) != file.Digest {
			return fmt.Errorf("source file digest mismatch")
		}
		files[file.Path] = true
	}
	seen := map[string]bool{}
	assignedTestIDs := map[string]bool{}
	for _, scenario := range plan.Scenarios {
		if !text(scenario.Name) || !text(scenario.Behavior) || !text(scenario.Oracle) || !testPathPattern.MatchString(scenario.TestPath) || len(scenario.SourcePaths) < 1 || len(scenario.SourcePaths) > 128 || seen[scenario.Name] {
			return fmt.Errorf("invalid plan scenario")
		}
		seen[scenario.Name] = true
		for subject, outcome := range scenario.ExpectedOutcomes {
			if (subject != "base" && subject != "candidate") || (outcome != "pass" && outcome != "fail" && outcome != "any") {
				return fmt.Errorf("invalid plan expected outcome")
			}
		}
		if scenario.TestIDs != nil || scenario.TargetSymbols != nil {
			if len(scenario.TestIDs) < 1 || len(scenario.TestIDs) > 128 || len(scenario.TargetSymbols) < 1 || len(scenario.TargetSymbols) > 128 || len(scenario.ExpectedOutcomes) != 2 {
				return fmt.Errorf("incomplete or unbounded plan scenario quality mapping")
			}
			for _, id := range scenario.TestIDs {
				if len(id) > 512 || !planTestIDPattern.MatchString(id) || assignedTestIDs[id] {
					return fmt.Errorf("invalid or duplicate plan test identity")
				}
				assignedTestIDs[id] = true
			}
			targets := map[string]bool{}
			for _, symbol := range scenario.TargetSymbols {
				if len(symbol) > 512 || !targetSymbolPattern.MatchString(symbol) || targets[symbol] {
					return fmt.Errorf("invalid or duplicate plan target symbol")
				}
				targets[symbol] = true
			}
		}
		paths := map[string]bool{}
		for _, sourcePath := range scenario.SourcePaths {
			if !files[sourcePath] || paths[sourcePath] {
				return fmt.Errorf("plan references unsupplied or duplicate source")
			}
			paths[sourcePath] = true
		}
	}
	return nil
}

func validateCode(task agentworker.Task, raw []byte) ([]string, error) {
	var code codeOutput
	if agentworker.DecodeStrictJSON(raw, &code) != nil || !text(code.Summary) || len(code.Files) < 1 || len(code.Files) > 32 || code.SuggestedTestIDs == nil || len(code.SuggestedTestIDs) > 128 || !texts(code.Limitations) {
		return nil, fmt.Errorf("invalid code output")
	}
	for _, file := range task.Source.Files {
		if artifact.Digest([]byte(file.Content)) != file.Digest {
			return nil, fmt.Errorf("source file digest mismatch")
		}
	}
	var plan Plan
	if agentworker.DecodeStrictJSON(task.Prior.Plan, &plan) != nil || len(plan.Scenarios) == 0 {
		return nil, fmt.Errorf("code requires validated prior plan")
	}
	allowed := map[string]bool{}
	for _, scenario := range plan.Scenarios {
		allowed[scenario.TestPath] = true
	}
	seen := map[string]bool{}
	paths := make([]string, 0, len(code.Files))
	for _, file := range code.Files {
		if !testPathPattern.MatchString(file.Path) || !allowed[file.Path] || seen[file.Path] || len(file.Content) == 0 || len(file.Content) > 128*1024 || strings.ContainsRune(file.Content, 0) || !strings.HasSuffix(file.Content, "\n") {
			return nil, fmt.Errorf("code must contain only unique planned bounded test files")
		}
		seen[file.Path] = true
		paths = append(paths, file.Path)
	}
	seen = map[string]bool{}
	for _, id := range code.SuggestedTestIDs {
		if !suggestedIDPattern.MatchString(id) || seen[id] {
			return nil, fmt.Errorf("invalid suggested test identity")
		}
		seen[id] = true
	}
	slices.Sort(paths)
	return paths, nil
}

func (Adapter) SuggestedTestIDs(ctx context.Context, worker agentworker.PhaseOutputReader, ref string) ([]string, error) {
	retained, err := worker.ReadPhaseOutput(ctx, ref)
	if err != nil {
		return nil, err
	}
	if retained.Task.Phase != "code" {
		return nil, fmt.Errorf("completed code output is required")
	}
	var code codeOutput
	if err := agentworker.DecodeStrictJSON(retained.Result.Output, &code); err != nil || len(code.SuggestedTestIDs) == 0 {
		return nil, fmt.Errorf("code output has no suggested test identities")
	}
	return slices.Clone(code.SuggestedTestIDs), nil
}

func (Adapter) ReadApprovedPlan(ctx context.Context, worker agentworker.PhaseOutputReader, ref string, work testgenflow.WorkRequest) (Plan, error) {
	var plan Plan
	retained, err := worker.ReadPhaseOutput(ctx, ref)
	if err != nil {
		return plan, err
	}
	task := retained.Task
	if task.Phase != "plan" || task.RunID != work.RunID || task.Attempt != work.Attempt || task.ProfileDigest != work.Request.ProfileDigest || task.Source.Commit != work.ResolvedCommit || work.Request.Generation == nil || task.PolicyDigest != work.Request.Generation.PolicyDigest {
		return plan, fmt.Errorf("retained plan does not match this run and attempt")
	}
	if err := agentworker.DecodeStrictJSON(retained.Result.Output, &plan); err != nil {
		return plan, err
	}
	return plan, nil
}

// ReadCodeArtifact applies only independently reviewed IDs; model-suggested IDs
// are intentionally ignored when constructing the localworker artifact.
func (Adapter) ReadCodeArtifact(ctx context.Context, worker agentworker.PhaseOutputReader, ref string, independentlyApprovedIDs []string) ([]byte, error) {
	retained, err := worker.ReadPhaseOutput(ctx, ref)
	if err != nil {
		return nil, err
	}
	if retained.Task.Phase != "code" || len(independentlyApprovedIDs) == 0 {
		return nil, fmt.Errorf("completed reviewed code and independent IDs are required")
	}
	var code codeOutput
	if err := agentworker.DecodeStrictJSON(retained.Result.Output, &code); err != nil {
		return nil, err
	}
	return approvedArtifact(code, independentlyApprovedIDs)
}

func approvedArtifact(code codeOutput, independentlyApprovedIDs []string) ([]byte, error) {
	if len(independentlyApprovedIDs) == 0 {
		return nil, fmt.Errorf("independent test identities are required")
	}
	artifact := localworker.TestArtifact{SchemaVersion: "1", Files: code.Files, ExpectedTestIDs: slices.Clone(independentlyApprovedIDs)}
	raw, err := json.Marshal(artifact)
	if err != nil {
		return nil, err
	}
	if _, err := localworker.DecodeTestArtifact(raw); err != nil {
		return nil, err
	}
	return raw, nil
}
