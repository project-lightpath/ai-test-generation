package quality

import (
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
)

func TestJavaAnalyzerRequiresReachableAssertions(t *testing.T) {
	for _, test := range []struct {
		name, body string
		want       CheckStatus
	}{
		{"unreachable branch", `if (false) { assertEquals(1, new Counter().value()); }`, CheckInconclusive},
		{"early return", `if (true) return; assertEquals(1, new Counter().value());`, CheckInconclusive},
		{"early throw", `throw new IllegalStateException();`, CheckInconclusive},
		{"JVM-optional assertion", `assert new Counter().value() == 1; assertEquals(1, 1);`, CheckInconclusive},
		{"caught assertion", `try { assertEquals(1, new Counter().value()); } catch (AssertionError ignored) {}`, CheckInconclusive},
		{"uninvoked lambda", `Runnable pending = () -> assertEquals(1, new Counter().value());`, CheckInconclusive},
		{"escape changes comment boundary", `// comment \u000a if (true) return;` + "\n" + `assertEquals(1, new Counter().value());`, CheckInconclusive},
		{"short circuit", `assertTrue(true || new Counter().value() == 1);`, CheckInconclusive},
		{"conditional expression", `assertEquals(1, true ? 1 : new Counter().value());`, CheckInconclusive},
		{"anonymous method", `Runnable pending = new Runnable() { public void run() { assertEquals(1, new Counter().value()); } };`, CheckInconclusive},
		{"conditional assertThrows", `if (false) assertThrows(IllegalStateException.class, () -> new Counter().value());`, CheckInconclusive},
		{"indirect assertThrows", `assertThrows(IllegalStateException.class, new Counter().callback());`, CheckInconclusive},
		{"block assertThrows", `assertThrows(IllegalStateException.class, () -> { new Counter().value(); });`, CheckInconclusive},
		{"direct assertThrows", `assertThrows(IllegalStateException . class, ( ) -> new Counter().value());`, CheckPass},
		{"qualified assertThrows", `org.junit.jupiter.api.Assertions.assertThrows(IllegalStateException.class, () -> new Counter().value());`, CheckPass},
		{"straight line", `assertEquals(1, new Counter().value()); // if(false) return; () -> {}` + "\n", CheckPass},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := javaAnalyzerInput("", test.body, "", "")
			if got := analysisStatus(input); got != test.want {
				t.Fatalf("quality status = %q, want %q; analysis = %+v", got, test.want, input.Analysis)
			}
		})
	}
}

func TestJavaAnalyzerPreservationRequiresSameAssertionContext(t *testing.T) {
	const assertion = `assertEquals(expected, new Counter().value());`
	const literalAssertion = `assertEquals(1, new Counter().value());`
	for _, test := range []struct {
		name, before, after, baseMembers, members string
		want                                      CheckStatus
	}{
		{"changed local initializer", `int expected = 1; ` + assertion, `int expected = 2; ` + assertion, "", "", CheckInconclusive},
		{"changed local assignment", `int expected = 1; ` + assertion, `int expected = 1; expected = 2; ` + assertion, "", "", CheckInconclusive},
		{"changed field initializer", assertion, assertion, `int expected = 1;`, `int expected = 2;`, CheckInconclusive},
		{"changed fixture setup", assertion, assertion, `int expected; @BeforeEach void setup() { expected = 1; }`, `int expected; @BeforeEach void setup() { expected = 2; }`, CheckInconclusive},
		{"formatting and comments", `int expected = 1; ` + assertion, `int expected=/* note */1; ` + assertion, `int other = 3;`, `int /* note */ other=3;`, CheckPass},
		{"appended assertion", literalAssertion, literalAssertion + ` assertEquals("count", new Counter().label());`, "", "", CheckPass},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := javaAnalyzerInput(test.members, test.after, test.baseMembers, test.before)
			if got := analysisStatus(input); got != test.want {
				t.Fatalf("quality status = %q, want %q; analysis = %+v", got, test.want, input.Analysis)
			}
			if len(input.Analysis.Tests) != 1 {
				t.Fatalf("expected one test fact, got %+v", input.Analysis)
			}
			fact := input.Analysis.Tests[0]
			if len(fact.Assertions) == 0 || len(fact.PreviousAssertionFacts) == 0 || fact.Assertions[0].ExpressionDigest != fact.PreviousAssertionFacts[0].ExpressionDigest {
				t.Fatalf("expected matching assertion text despite setup edits; fact = %+v", fact)
			}
		})
	}
}

func TestJavaAnalyzerExistingUnplannedTestRequiresUnchangedSetup(t *testing.T) {
	const priorTest = `int expected = 1; @Test public void earlierCoverage() { assertEquals(expected, new Counter().value()); }`
	const plannedBody = `assertEquals(1, new Counter().value());`
	for _, test := range []struct {
		name, prior string
		want        CheckStatus
	}{
		{"independent test added", priorTest, CheckPass},
		{"field changed with same test body", `int expected = 2; @Test public void earlierCoverage() { assertEquals(expected, new Counter().value()); }`, CheckInconclusive},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := javaAnalyzerInput(test.prior, plannedBody, priorTest, "")
			if got := analysisStatus(input); got != test.want {
				t.Fatalf("quality status = %q, want %q; analysis = %+v", got, test.want, input.Analysis)
			}
		})
	}
}

func TestJavaAnalyzerAbstainsWhenAnotherSourceMayRedefineAnOperand(t *testing.T) {
	input := javaAnalyzerInput("", "", "", "")
	test := []byte(`package sample; import static org.junit.jupiter.api.Assertions.assertEquals;
		class CounterTest { @Test void readsCounter() { assertEquals(Fixture.expected, new Counter().value()); } }`)
	fixture := SourceFile{Path: "tests/Fixture.java", Base: []byte(`package sample; class Fixture { static int expected = 1; }`)}
	for _, tc := range []struct {
		content string
		want    CheckStatus
	}{
		{`package sample; class Fixture { static int expected=/* comment */1; }`, CheckPass},
		{`package sample; class Fixture { static int expected = 2; }`, CheckInconclusive},
	} {
		fixture.Content = []byte(tc.content)
		input.Analysis = AnalyzeJava([]SourceFile{{Path: "tests/CounterTest.java", Content: test, Base: test}, fixture}, analyzerIdentity(), input.Generation.Tests.Digest, input.Generation.BaselineTests.Digest)
		if got := analysisStatus(input); got != tc.want {
			t.Fatalf("quality status = %q, want %q; analysis = %+v", got, tc.want, input.Analysis)
		}
	}
}

func javaAnalyzerInput(members, body, baseMembers, baseBody string) Input {
	const prefix = `package sample;
		import org.junit.jupiter.api.BeforeEach;
		import org.junit.jupiter.api.Test;
		import static org.junit.jupiter.api.Assertions.*;
		class CounterTest { `
	source := func(members, body string) []byte {
		if body != "" {
			members += ` @Test void readsCounter() { ` + body + ` }`
		}
		return []byte(prefix + members + ` }`)
	}
	file := SourceFile{Path: "tests/CounterTest.java", Content: source(members, body)}
	if baseBody != "" || baseMembers != "" {
		file.Base = source(baseMembers, baseBody)
	}
	testsDigest, baselineDigest := digest(file.Content), digest(file.Base)
	return Input{
		Plan: Plan{Objectives: []Objective{{
			Disposition: "planned", TestIDs: []string{"sample.CounterTest#readsCounter"}, TargetSymbols: []string{"sample.Counter#value"},
		}}},
		Generation: Generation{Tests: execution.Artifact{Digest: testsDigest}, BaselineTests: execution.Artifact{Digest: baselineDigest}},
		Analysis:   AnalyzeJava([]SourceFile{file}, analyzerIdentity(), testsDigest, baselineDigest),
	}
}
