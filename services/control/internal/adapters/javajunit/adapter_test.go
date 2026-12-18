package javajunit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestPlanBindsExactReviewedFindingAndOracle(t *testing.T) {
	const path = "src/main/java/example/Account.java"
	const content = "class Account {}\n"
	task := agentworker.Task{Phase: "plan"}
	task.Source.ComparisonMode = "single_revision"
	task.Source.FindingBinding = true
	task.Source.Files = []agentworker.SourceFile{{Path: path, Content: content, Digest: artifact.Digest([]byte(content))}}
	task.Prior.Analysis = json.RawMessage(`{"outcome":"actionable","finding":{"id":"initial-balance","expected_behavior_basis":"attributable","expected_behavior":"Expect zero"}}`)
	raw := `{"finding_id":"initial-balance","summary":"Balance","limitations":[],"scenarios":[{"name":"zero","source_paths":["` + path + `"],"test_path":"src/test/java/example/AccountTest.java","behavior":"Initial balance","oracle":"Expect zero"}]}`
	codec := Adapter{}
	if _, err := codec.ValidatePhaseOutput(task, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []string{strings.Replace(raw, "initial-balance", "other", 1), strings.Replace(raw, `"finding_id":"initial-balance",`, "", 1), strings.Replace(raw, "Expect zero", "Expect one", 1)} {
		if _, err := codec.ValidatePhaseOutput(task, []byte(changed)); err == nil {
			t.Fatalf("accepted altered binding: %s", changed)
		}
	}
}

func TestPlanValidationPreservesJavaJUnitQualityMappings(t *testing.T) {
	const source = "src/main/java/example/Account.java"
	const content = "package example; class Account { int balance() { return 0; } }\n"
	task := agentworker.Task{Phase: "plan"}
	task.Source.Files = []agentworker.SourceFile{{Path: source, Content: content, Digest: artifact.Digest([]byte(content))}}
	plan := func(scenarios ...string) []byte {
		return []byte(`{"summary":"Test balance","limitations":[],"scenarios":[` + strings.Join(scenarios, ",") + `]}`)
	}
	scenario := func(name, path, extra string) string {
		return `{"name":` + quoted(name) + `,"source_paths":[` + quoted(source) + `],"test_path":` + quoted(path) + `,"behavior":"Initial balance","oracle":"Assert zero"` + extra + `}`
	}
	const accountPath = "src/test/java/example/AccountTest.java"
	const alternatePath = "src/test/java/example/AlternateTest.java"
	const ids = `,"test_ids":["example.AccountTest#zero","example.AccountTest#empty"]`
	const targets = `,"target_symbols":["example.Account#balance"]`
	const outcomes = `,"expected_outcomes":{"base":"fail","candidate":"pass"}`
	const unconstrained = `,"expected_outcomes":{"base":"any","candidate":"pass"}`
	mapped := scenario("zero balance", accountPath, ids+targets+outcomes)
	codec := Adapter{}
	task.Source.ComparisonMode = "differential"
	if _, err := codec.ValidatePhaseOutput(task, plan(mapped)); err != nil {
		t.Fatalf("paired regression mapping rejected: %v", err)
	}
	task.Source.ComparisonMode = "single_revision"
	if _, err := codec.ValidatePhaseOutput(task, plan(mapped)); err == nil {
		t.Fatal("single revision accepted a candidate outcome")
	}
	if _, err := codec.ValidatePhaseOutput(task, plan(scenario("single", accountPath, ids+targets+`,"expected_outcomes":{"base":"pass"}`))); err != nil {
		t.Fatalf("single-revision mapping rejected: %v", err)
	}
	task.Source.ComparisonMode = ""
	for _, raw := range [][]byte{
		plan(scenario("legacy", accountPath, "")),
		plan(scenario("legacy", accountPath, `,"expected_outcomes":{"base":"any"}`)),
		plan(scenario("not yet selected", accountPath, ids+targets+unconstrained)),
		plan(mapped, scenario("alternate", alternatePath, `,"test_ids":["example.AccountTest#alternate"]`+targets+outcomes)),
		plan(scenario("digits", accountPath, `,"test_ids":["example.Account2Test#test1"]`+targets+outcomes)),
	} {
		if _, err := codec.ValidatePhaseOutput(task, raw); err != nil {
			t.Fatalf("valid plan rejected: %v", err)
		}
	}
	var mappedPlan, unmappedPlan Plan
	if err := json.Unmarshal(plan(mapped), &mappedPlan); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(plan(scenario("zero balance", accountPath, outcomes)), &unmappedPlan); err != nil {
		t.Fatal(err)
	}
	if len(mappedPlan.Scenarios[0].TestIDs) != 2 || len(mappedPlan.Scenarios[0].TargetSymbols) != 1 || len(unmappedPlan.Scenarios[0].TestIDs) != 0 {
		t.Fatal("Java/JUnit plan decoding lost quality mappings")
	}
	for name, extra := range map[string]string{
		"missing targets":    ids + outcomes,
		"missing IDs":        targets + outcomes,
		"missing outcomes":   ids + targets,
		"missing subject":    ids + targets + `,"expected_outcomes":{"base":"fail"}`,
		"unknown subject":    `,"expected_outcomes":{"other":"pass"}`,
		"invalid outcome":    `,"expected_outcomes":{"base":"maybe"}`,
		"duplicate subject":  ids + targets + `,"expected_outcomes":{"base":"fail","base":"pass","candidate":"pass"}`,
		"null outcomes":      `,"expected_outcomes":null`,
		"null IDs":           `,"test_ids":null`,
		"null targets":       `,"target_symbols":null`,
		"empty IDs":          `,"test_ids":[]` + targets + outcomes,
		"empty targets":      ids + `,"target_symbols":[]` + outcomes,
		"wrong type":         `,"test_ids":"example.AccountTest#zero"` + targets + outcomes,
		"unqualified ID":     `,"test_ids":["AccountTest#zero"]` + targets + outcomes,
		"unqualified target": ids + `,"target_symbols":["Account#balance"]` + outcomes,
		"target signature":   ids + `,"target_symbols":["example.Account#balance()"]` + outcomes,
		"duplicate IDs":      `,"test_ids":["example.AccountTest#zero","example.AccountTest#zero"]` + targets + outcomes,
		"duplicate targets":  ids + `,"target_symbols":["example.Account#balance","example.Account#balance"]` + outcomes,
		"digit-first method": `,"test_ids":["example.AccountTest#1test"]` + targets + outcomes,
		"unknown level":      `,"test_level":"system"`,
		"null level":         `,"test_level":null`,
		"empty level":        `,"test_level":""`,
		"unknown field":      `,"unsupported":"value"`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := codec.ValidatePhaseOutput(task, plan(scenario("zero balance", accountPath, extra))); err == nil {
				t.Fatal("invalid scenario accepted")
			}
		})
	}
	if _, err := codec.ValidatePhaseOutput(task, plan(mapped, scenario("alternate", alternatePath, ids+targets+outcomes))); err == nil {
		t.Fatal("the same test ID was accepted in multiple scenarios")
	}
	if _, err := codec.ValidatePhaseOutput(task, plan(scenario("zero balance", accountPath, ""), scenario("second", accountPath, ""))); err == nil {
		t.Fatal("two scenarios sharing a test path were accepted")
	}
	if _, err := codec.ValidatePhaseOutput(task, plan(scenario("bad source", accountPath, `,"source_paths":["README.md"]`))); err == nil {
		t.Fatal("plan citation to unsupplied source was accepted")
	}
	badDigest := task
	badDigest.Source.Files = append([]agentworker.SourceFile(nil), task.Source.Files...)
	badDigest.Source.Files[0].Digest = artifact.Digest([]byte("different source"))
	if _, err := codec.ValidatePhaseOutput(badDigest, plan(scenario("bad digest", accountPath, ""))); err == nil {
		t.Fatal("plan accepted source context with a mismatched digest")
	}
}

type retainedPlanOutput struct {
	agentworker.RetainedPhaseOutput
}

func (p retainedPlanOutput) ReadPhaseOutput(context.Context, string) (agentworker.RetainedPhaseOutput, error) {
	return p.RetainedPhaseOutput, nil
}

func TestReadApprovedPlanRequiresConcreteOutcomesOnlyForSelectedQualityMappings(t *testing.T) {
	const mappedPath = "src/test/java/example/AccountTest.java"
	const unmappedPath = "src/test/java/example/LegacyTest.java"
	plan := retainedPlanOutput{agentworker.RetainedPhaseOutput{
		Task: agentworker.Task{Phase: "plan", RunID: "run-1", Attempt: 1, ProfileDigest: "profile", PolicyDigest: "policy"},
		Result: agentworker.Result{Output: json.RawMessage(`{"scenarios":[
			{"test_path":"` + mappedPath + `","test_ids":["example.AccountTest#zero"],"target_symbols":["example.Account#balance"],"expected_outcomes":{"base":"any","candidate":"pass"}},
			{"test_path":"` + unmappedPath + `","expected_outcomes":{"base":"any"}}
		]}`)},
	}}
	work := testgenflow.WorkRequest{RunID: "run-1", Attempt: 1, Request: testgenflow.Request{
		ProfileDigest: "profile", Generation: &testgenflow.GenerationRequest{PolicyDigest: "policy"},
	}}
	for _, paths := range [][]string{nil, {unmappedPath}, {mappedPath}} {
		work.ChangedTestPaths = paths
		decoded, err := (Adapter{}).ReadApprovedPlan(t.Context(), plan, "plan-ref", work)
		if len(paths) > 0 && paths[0] == mappedPath {
			if err == nil || !strings.Contains(err.Error(), "concrete pass or fail") {
				t.Fatalf("selected mapping accepted any: %v", err)
			}
		} else if err != nil || len(decoded.Scenarios) != 2 || decoded.Scenarios[0].ExpectedOutcomes["base"] != "any" {
			t.Fatalf("paths %v: unselected mapping was not preserved: %+v, %v", paths, decoded, err)
		}
	}
}

func TestCodeValidationAndApprovedArtifactUseHumanIdentities(t *testing.T) {
	const path = "src/test/java/example/AccountTest.java"
	task := agentworker.Task{Phase: "code", Prior: agentworker.Prior{Plan: json.RawMessage(`{"summary":"plan","limitations":[],"scenarios":[{"name":"balance","source_paths":["pom.xml"],"test_path":"` + path + `","behavior":"balance","oracle":"zero"}]}`)}}
	task.Source.Files = []agentworker.SourceFile{{Path: "pom.xml", Content: "<project/>\n", Digest: artifact.Digest([]byte("<project/>\n"))}}
	code := codeOutput{Summary: "Proposed test", Files: []localworker.TestFile{{Path: path, Content: "package example;\nclass AccountTest { void zero() {} }\n"}}, SuggestedTestIDs: []string{"example.AccountTest#modelSuggested"}, Limitations: []string{}}
	raw, err := json.Marshal(code)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := (Adapter{}).ValidatePhaseOutput(task, raw)
	if err != nil || len(paths) != 1 || paths[0] != path {
		t.Fatalf("valid code output rejected: paths=%v err=%v", paths, err)
	}
	approved, err := approvedArtifact(code, []string{"example.AccountTest#reviewed"})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := localworker.DecodeTestArtifact(approved)
	if err != nil || len(decoded.ExpectedTestIDs) != 1 || decoded.ExpectedTestIDs[0] != "example.AccountTest#reviewed" || strings.Contains(string(approved), "modelSuggested") {
		t.Fatalf("artifact did not preserve independent review identity: %+v %v", decoded, err)
	}
	if _, err := approvedArtifact(code, nil); err == nil {
		t.Fatal("model suggestion substituted for human-approved identity")
	}
	for name, mutate := range map[string]func(*codeOutput){
		"unplanned path":          func(c *codeOutput) { c.Files[0].Path = "src/test/java/example/OtherTest.java" },
		"production path":         func(c *codeOutput) { c.Files[0].Path = "src/main/java/example/Account.java" },
		"missing newline":         func(c *codeOutput) { c.Files[0].Content = "package example;" },
		"duplicate identity hint": func(c *codeOutput) { c.SuggestedTestIDs = append(c.SuggestedTestIDs, c.SuggestedTestIDs[0]) },
		"unqualified hint":        func(c *codeOutput) { c.SuggestedTestIDs = []string{"AccountTest#test1"} },
		"dollar hint":             func(c *codeOutput) { c.SuggestedTestIDs = []string{"example.Account$Test#test1"} },
		"empty class segment":     func(c *codeOutput) { c.SuggestedTestIDs = []string{"example..AccountTest#test1"} },
		"oversized hint":          func(c *codeOutput) { c.SuggestedTestIDs = []string{"example.AccountTest#" + strings.Repeat("a", 513)} },
		"oversized summary":       func(c *codeOutput) { c.Summary = strings.Repeat("x", maxCodeSummaryChars+1) },
		"oversized file content":  func(c *codeOutput) { c.Files[0].Content = strings.Repeat("x", maxCodeFileBytes) + "\n" },
		"too many suggested IDs": func(c *codeOutput) {
			c.SuggestedTestIDs = make([]string, maxCodeTestIDs+1)
			for i := range c.SuggestedTestIDs {
				c.SuggestedTestIDs[i] = fmt.Sprintf("example.AccountTest#test%d", i)
			}
		},
		"too many limitations": func(c *codeOutput) {
			c.Limitations = make([]string, maxCodeLimitations+1)
			for i := range c.Limitations {
				c.Limitations[i] = "scope"
			}
		},
		"too many unimplemented scenarios": func(c *codeOutput) {
			c.UnimplementedScenarios = make([]unimplementedScenario, maxUnimplementedScenarios+1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := code
			changed.Files = append([]localworker.TestFile(nil), code.Files...)
			changed.SuggestedTestIDs = append([]string(nil), code.SuggestedTestIDs...)
			mutate(&changed)
			changedRaw, _ := json.Marshal(changed)
			if _, err := (Adapter{}).ValidatePhaseOutput(task, changedRaw); err == nil {
				t.Fatal("invalid Java/JUnit code output accepted")
			}
		})
	}
}

func TestCodeRejectsExplicitNullScenarioGaps(t *testing.T) {
	task := agentworker.Task{Phase: "code", Prior: agentworker.Prior{Plan: json.RawMessage(`{"summary":"plan","limitations":[],"scenarios":[{"name":"unit","source_paths":["pom.xml"],"test_path":"src/test/java/example/AccountTest.java","behavior":"balance","oracle":"zero"}]}`)}}
	task.Source.Files = []agentworker.SourceFile{{Path: "pom.xml", Content: "<project/>\n", Digest: artifact.Digest([]byte("<project/>\n"))}}
	raw := []byte(`{"summary":"code","limitations":[],"files":[{"path":"src/test/java/example/AccountTest.java","content":"class AccountTest {}\n"}],"suggested_test_ids":[],"unimplemented_scenarios":null}`)
	if _, err := (Adapter{}).ValidatePhaseOutput(task, raw); err == nil {
		t.Fatal("explicit null unimplemented_scenarios was accepted")
	}
	withoutNull := bytes.Replace(raw, []byte(`,"unimplemented_scenarios":null`), nil, 1)
	if _, err := (Adapter{}).ValidatePhaseOutput(task, withoutNull); err != nil {
		t.Fatalf("omitted optional unimplemented_scenarios was rejected: %v", err)
	}
}

func TestPlanLevelsAndCodeScenarioAccountingAgree(t *testing.T) {
	task := agentworker.Task{Phase: "plan"}
	task.Source.Files = []agentworker.SourceFile{{Path: "pom.xml", Content: "<project/>\n", Digest: artifact.Digest([]byte("<project/>\n"))}}
	unit := Scenario{Name: "unit", SourcePaths: []string{"pom.xml"}, TestPath: "src/test/java/example/AccountTest.java", Behavior: "balance", Oracle: "zero"}
	plan := Plan{Summary: "plan", Limitations: []string{}, Scenarios: []Scenario{unit}}
	for _, level := range []string{"", "unit", "integration", "functional", "end_to_end"} {
		for _, testPath := range []string{unit.TestPath, "src/test/java/example/AccountIT.java", "tests/api/check.yaml", "../outside", "tests/../outside", "/tmp/OutsideTest.java", "tests//check.yaml", strings.Repeat("a", 241)} {
			t.Run(level+":"+testPath, func(t *testing.T) {
				candidate := plan
				scenario := unit
				scenario.TestLevel, scenario.TestPath = level, testPath
				candidate.Scenarios = []Scenario{scenario}
				raw, _ := json.Marshal(candidate)
				_, err := (Adapter{}).ValidatePhaseOutput(task, raw)
				want := testPath == unit.TestPath || level != "" && level != "unit" && (testPath == "src/test/java/example/AccountIT.java" || testPath == "tests/api/check.yaml")
				if (err == nil) != want {
					t.Fatalf("level=%q path=%q accepted=%t want=%t err=%v", level, testPath, err == nil, want, err)
				}
			})
		}
	}
	nonUnit := Scenario{Name: "api", SourcePaths: []string{"pom.xml"}, TestPath: "src/test/java/example/AccountApiTest.java", TestLevel: "integration", Behavior: "endpoint", Oracle: "HTTP 200"}
	plan.Scenarios = append(plan.Scenarios, nonUnit)
	task.Phase = "code"
	task.Prior.Plan, _ = json.Marshal(plan)
	code := codeOutput{Summary: "unit implementation", Limitations: []string{}, Files: []localworker.TestFile{{Path: unit.TestPath, Content: "class AccountTest {}\n"}}, SuggestedTestIDs: []string{"example.AccountTest#test1"}, UnimplementedScenarios: []unimplementedScenario{{Name: "api", Reason: "unit-only execution profile"}}}
	for name, mutate := range map[string]func(*codeOutput){
		"valid mixed plan": func(c *codeOutput) {},
		"missing gap":      func(c *codeOutput) { c.UnimplementedScenarios = nil },
		"unknown gap":      func(c *codeOutput) { c.UnimplementedScenarios[0].Name = "unknown" },
		"duplicate gap": func(c *codeOutput) {
			c.UnimplementedScenarios = append(c.UnimplementedScenarios, c.UnimplementedScenarios[0])
		},
		"empty reason":           func(c *codeOutput) { c.UnimplementedScenarios[0].Reason = " " },
		"nonunit implementation": func(c *codeOutput) { c.Files[0].Path = nonUnit.TestPath },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := code
			candidate.Files = append([]localworker.TestFile(nil), code.Files...)
			candidate.UnimplementedScenarios = append([]unimplementedScenario(nil), code.UnimplementedScenarios...)
			mutate(&candidate)
			raw, _ := json.Marshal(candidate)
			_, err := (Adapter{}).ValidatePhaseOutput(task, raw)
			if (err == nil) != (name == "valid mixed plan") {
				t.Fatalf("unexpected code validation: %v", err)
			}
		})
	}
	task.Source.Files = append(task.Source.Files, agentworker.SourceFile{Path: unit.TestPath, Content: code.Files[0].Content, Digest: artifact.Digest([]byte(code.Files[0].Content))})
	raw, _ := json.Marshal(code)
	if _, err := (Adapter{}).ValidatePhaseOutput(task, raw); err == nil {
		t.Fatal("code overwrote a source-context file")
	}
}

func TestCodeAndArtifactAdmissionUseCanonicalFileBound(t *testing.T) {
	for _, count := range []int{0, 1, 2, 3, 4} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			task := agentworker.Task{Phase: "code"}
			task.Source.Files = []agentworker.SourceFile{{Path: "pom.xml", Content: "<project/>\n", Digest: artifact.Digest([]byte("<project/>\n"))}}
			plan := Plan{Summary: "plan", Limitations: []string{}, Scenarios: []Scenario{}}
			code := codeOutput{Summary: "new unit tests", Limitations: []string{}, SuggestedTestIDs: []string{}}
			for i := range count {
				name := fmt.Sprintf("Generated%dTest", i)
				path := "src/test/java/example/" + name + ".java"
				plan.Scenarios = append(plan.Scenarios, Scenario{Name: name, SourcePaths: []string{"pom.xml"}, TestPath: path, Behavior: "balance", Oracle: "zero"})
				code.Files = append(code.Files, localworker.TestFile{Path: path, Content: "class " + name + " {}\n"})
				code.SuggestedTestIDs = append(code.SuggestedTestIDs, "example."+name+"#test1")
			}
			task.Prior.Plan, _ = json.Marshal(plan)
			raw, _ := json.Marshal(code)
			_, err := (Adapter{}).ValidatePhaseOutput(task, raw)
			validCode := count >= 1 && count <= maxCodeFiles
			if (err == nil) != validCode {
				t.Fatalf("Code admission for %d files: %v", count, err)
			}
			_, err = approvedArtifact(code, code.SuggestedTestIDs)
			validArtifact := count >= 1 && count <= localworker.MaxGeneratedTestFiles
			if (err == nil) != validArtifact {
				t.Fatalf("reviewed artifact admission for %d files: %v", count, err)
			}
		})
	}
}

func quoted(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}
