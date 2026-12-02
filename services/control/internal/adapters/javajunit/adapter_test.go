package javajunit

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
)

func TestPlanValidationPreservesJavaJUnitQualityMappings(t *testing.T) {
	const source = "src/main/java/example/Account.java"
	const content = "package example; class Account { int balance() { return 0; } }\n"
	task := agentworker.Task{Phase: "plan"}
	task.Source.Files = []agentworker.SourceFile{{Path: source, Content: content, Digest: artifact.Digest([]byte(content))}}
	plan := func(scenarios ...string) []byte {
		return []byte(`{"summary":"Test balance","limitations":[],"scenarios":[` + strings.Join(scenarios, ",") + `]}`)
	}
	scenario := func(name, extra string) string {
		return `{"name":` + quoted(name) + `,"source_paths":[` + quoted(source) + `],"test_path":"src/test/java/example/AccountTest.java","behavior":"Initial balance","oracle":"Assert zero"` + extra + `}`
	}
	const ids = `,"test_ids":["example.AccountTest#zero","example.AccountTest#empty"]`
	const targets = `,"target_symbols":["example.Account#balance"]`
	const outcomes = `,"expected_outcomes":{"base":"fail","candidate":"pass"}`
	mapped := scenario("zero balance", ids+targets+outcomes)
	codec := Adapter{}
	for _, raw := range [][]byte{
		plan(scenario("legacy", "")),
		plan(scenario("legacy", `,"expected_outcomes":{"base":"any"}`)),
		plan(mapped, scenario("alternate", `,"test_ids":["example.AccountTest#alternate"]`+targets+outcomes)),
	} {
		if _, err := codec.ValidatePhaseOutput(task, raw); err != nil {
			t.Fatalf("valid plan rejected: %v", err)
		}
	}
	var mappedPlan, unmappedPlan Plan
	if err := json.Unmarshal(plan(mapped), &mappedPlan); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(plan(scenario("zero balance", outcomes)), &unmappedPlan); err != nil {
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
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := codec.ValidatePhaseOutput(task, plan(scenario("zero balance", extra))); err == nil {
				t.Fatal("invalid scenario accepted")
			}
		})
	}
	if _, err := codec.ValidatePhaseOutput(task, plan(mapped, scenario("alternate", ids+targets+outcomes))); err == nil {
		t.Fatal("the same test ID was accepted in multiple scenarios")
	}
	if _, err := codec.ValidatePhaseOutput(task, plan(scenario("bad source", `,"source_paths":["README.md"]`))); err == nil {
		t.Fatal("plan citation to unsupplied source was accepted")
	}
	badDigest := task
	badDigest.Source.Files = append([]agentworker.SourceFile(nil), task.Source.Files...)
	badDigest.Source.Files[0].Digest = artifact.Digest([]byte("different source"))
	if _, err := codec.ValidatePhaseOutput(badDigest, plan(scenario("bad digest", ""))); err == nil {
		t.Fatal("plan accepted source context with a mismatched digest")
	}
}

func TestCodeValidationAndApprovedArtifactUseHumanIdentities(t *testing.T) {
	const path = "src/test/java/example/AccountTest.java"
	task := agentworker.Task{Phase: "code", Prior: agentworker.Prior{Plan: json.RawMessage(`{"summary":"plan","limitations":[],"scenarios":[{"name":"balance","source_paths":["pom.xml"],"test_path":"` + path + `","behavior":"balance","oracle":"zero"}]}`)}}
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

func quoted(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}
