package javajunit

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestApprovedQualityCoverageBindsPlanCodeAndExactSourcePath(t *testing.T) {
	const path = "src/test/java/sample/CounterTest.java"
	const id = "sample.CounterTest#countsItems"
	const target = "sample.Counter#size"
	testRef := artifact.Digest([]byte("reviewed tests"))
	for _, tc := range []string{"approved", "different attempt", "swapped plan", "no code authorization", "wrong mapping", "ambiguous path", "extra method"} {
		t.Run(tc, func(t *testing.T) {
			now := time.Now()
			approval := testgenflow.GenerationReview{Action: "approve", Attempt: 1, ReviewerID: "reviewer", ReviewerRole: "reviewer", AuthorizationRef: "local-approval", DecidedAt: now}
			planReview, codeReview := approval, approval
			planReview.Stage, planReview.ArtifactRef, planReview.DecisionID, planReview.CheckpointID = "plan", "plan-ref", "plan-decision", "plan-checkpoint"
			codeReview.Stage, codeReview.ApprovedTestArtifactDigest, codeReview.DecisionID, codeReview.CheckpointID = "code", testRef, "code-decision", "code-checkpoint"
			codeReview.ExpectedTestIDs = []string{id}
			scenario := Scenario{TestPath: path, TestIDs: []string{id}, TargetSymbols: []string{target}, ExpectedOutcomes: map[string]string{"base": "fail", "candidate": "pass"}}
			plan := Plan{Summary: "verify item count", Scenarios: []Scenario{scenario}}
			const source = `package sample; class CounterTest { @Test void countsItems() {} `
			tests := localworker.TestArtifact{ExpectedTestIDs: []string{id}, Files: []localworker.TestFile{{Path: path, Content: source + `}`}}}
			switch tc {
			case "different attempt":
				codeReview.Attempt = 2
			case "swapped plan":
				planReview.ArtifactRef = "other-plan"
			case "no code authorization":
				codeReview.AuthorizationRef = ""
			case "wrong mapping":
				plan.Scenarios[0].TestPath = "unapproved/CounterTest.java"
			case "ambiguous path":
				plan.Scenarios = append(plan.Scenarios, scenario)
			case "extra method":
				tests.Files[0].Content = source + `@Test void otherTest() {} }`
			}
			got, err := approvedQualityCoverage([]testgenflow.GenerationReview{planReview, codeReview}, 1, "plan-ref", testRef, plan, tests)
			if tc != "approved" {
				if err == nil || len(got) != 0 {
					t.Fatalf("incorrect approval was accepted: %+v, %v", got, err)
				}
				return
			}
			want := quality.ExpectedOutcome{TestID: id, Base: "fail", Candidate: "pass"}
			if err != nil || len(got) != 1 || len(got[0].ExpectedOutcomes) != 1 || got[0].ExpectedOutcomes[0] != want || len(got[0].TargetSymbols) != 1 || got[0].TargetSymbols[0] != target {
				t.Fatalf("coverage=%+v err=%v", got, err)
			}
		})
	}
}

func TestApprovedQualityCoverageEnforcesCanonicalFileBound(t *testing.T) {
	for _, count := range []int{1, 10, 11, 32} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f := newQualityDocumentFixture(t)
			plan := Plan{Summary: "bounded canonical materialization"}
			tests := localworker.TestArtifact{SchemaVersion: "1"}
			for i := 0; i < count; i++ {
				class := fmt.Sprintf("Counter%02dTest", i)
				path, id := "src/test/java/sample/"+class+".java", "sample."+class+"#countsItems"
				tests.Files = append(tests.Files, localworker.TestFile{Path: path, Content: "package sample; class " + class + " { @Test void countsItems() {} }\n"})
				tests.ExpectedTestIDs = append(tests.ExpectedTestIDs, id)
				plan.Scenarios = append(plan.Scenarios, Scenario{TestPath: path, TestIDs: []string{id}, TargetSymbols: []string{"sample.Counter#value"}, ExpectedOutcomes: map[string]string{"base": "fail", "candidate": "pass"}})
			}
			decoded, err := localworker.DecodeTestArtifact(mustMarshal(t, tests))
			// The decoder keeps the historical execution-lane bound so
			// already-admitted artifacts still decode after an upgrade.
			if err != nil {
				t.Fatalf("test artifact decoding left the execution lane: %v", err)
			}
			if count > 10 {
				decoded = tests // Defense in depth for a caller bypassing artifact admission.
			}
			f.reviews[1].ExpectedTestIDs = decoded.ExpectedTestIDs
			got, err := approvedQualityCoverage(f.reviews, f.work.Attempt, f.materialization.PlanRef, f.work.TestArtifactDigest, plan, decoded)
			if count > 10 {
				if err == nil || !strings.Contains(err.Error(), "canonical generation file bound") || len(got) != 0 {
					t.Fatalf("oversized canonical inventory accepted: objectives=%+v err=%v", got, err)
				}
			} else if err != nil || len(got) != count {
				t.Fatalf("bounded inventory rejected: objectives=%+v err=%v", got, err)
			}
		})
	}
}
