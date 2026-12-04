package javajunit

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
)

type Input = quality.Input
type Objective = quality.Objective
type CheckStatus = quality.CheckStatus

const (
	CheckPass         = quality.CheckPass
	CheckFail         = quality.CheckFail
	CheckInconclusive = quality.CheckInconclusive
)

func analyzerIdentity() execution.Identity { return (Adapter{}).Identity() }

func analysisStatus(input Input) CheckStatus {
	for _, check := range quality.Evaluate(input).Checks {
		if check.Name == "generated-test-quality" {
			return check.Status
		}
	}
	return quality.CheckNotRun
}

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

func TestJavaAnalyzerAttributesDirectTargetAssertionWithNamedLoopbackHandler(t *testing.T) {
	source := `package com.redhat.lightwell.service;
import com.redhat.lightwell.model.Customer; import com.redhat.lightwell.repository.CustomerRepository;
import com.sun.net.httpserver.HttpExchange; import com.sun.net.httpserver.HttpHandler; import com.sun.net.httpserver.HttpServer;
import org.junit.jupiter.api.Test; import java.io.IOException; import java.io.OutputStream; import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets; import java.util.Optional;
import static org.junit.jupiter.api.Assertions.assertEquals; import static org.mockito.Mockito.mock; import static org.mockito.Mockito.when;
class CreditCheckServicePerformCreditCheckTest {
 static volatile String capturedUri;
 static class CaptureHandler implements HttpHandler { public void handle(HttpExchange exchange) throws IOException {
  capturedUri=exchange.getRequestURI().toString(); byte[] body="999".getBytes(StandardCharsets.UTF_8);
  exchange.sendResponseHeaders(200,body.length); try(OutputStream os=exchange.getResponseBody()){os.write(body);}
 } }
 @Test void encodesCustomerQueryBeforeCallingBureau() throws Exception {
  HttpServer server=HttpServer.create(new InetSocketAddress("127.0.0.1",0),0);
  server.createContext("/credit",new CaptureHandler()); server.start();
  CustomerRepository repository=mock(CustomerRepository.class); AuditService audit=mock(AuditService.class);
  Customer customer=new Customer("Grace","Hopper","grace@example.com","555-0101");
  when(repository.findById(1L)).thenReturn(Optional.of(customer));
  CreditCheckService service=new CreditCheckService(repository,audit,"http://127.0.0.1:"+server.getAddress().getPort()+"/credit");
  assertEquals(999,service.performCreditCheck(1L).getScore()); server.stop(0);
  assertEquals("/credit?name=Grace+Hopper&email=grace%40example.com",capturedUri);
 }
}`
	base := []byte(`{"src/test/java/com/redhat/lightwell/service/OldTest.java":"package com.redhat.lightwell.service; class OldTest {}"}`)
	tests := []byte(`{"src/test/java/com/redhat/lightwell/service/CreditCheckServicePerformCreditCheckTest.java":` + mustJSONString(t, source) + `}`)
	analysis, err := AnalyzeJavaArtifacts(tests, base, analyzerIdentity(), digest(tests), digest(base))
	if err != nil || analysis.Unsupported != "" || len(analysis.Tests) != 1 {
		t.Fatalf("analysis=%+v err=%v", analysis, err)
	}
	fact := analysis.Tests[0]
	if !fact.AssertionAnalysisComplete || fact.TargetAnalysisComplete || !slices.Contains(fact.Assertions[0].TargetCalls, "com.redhat.lightwell.service.CreditCheckService#performCreditCheck") {
		t.Fatalf("loopback test assertion did not bind directly to target: %+v", fact)
	}
	input := Input{
		Generation: quality.Generation{Tests: execution.Artifact{Digest: digest(tests)}, BaselineTests: execution.Artifact{Digest: digest(base)}},
		Plan:       quality.Plan{Objectives: []Objective{{Ref: "credit-query", Disposition: "planned", TestIDs: []string{fact.ID}, TargetSymbols: []string{"com.redhat.lightwell.service.CreditCheckService#performCreditCheck"}}}},
		Analysis:   analysis,
	}
	if got := analysisStatus(input); got != CheckPass {
		t.Fatalf("resolved target assertion was rejected due to unrelated fixture calls: %s", got)
	}
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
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
		Plan: quality.Plan{Objectives: []Objective{{
			Disposition: "planned", TestIDs: []string{"sample.CounterTest#readsCounter"}, TargetSymbols: []string{"sample.Counter#value"},
		}}},
		Generation: quality.Generation{Tests: execution.Artifact{Digest: testsDigest}, BaselineTests: execution.Artifact{Digest: baselineDigest}},
		Analysis:   AnalyzeJava([]SourceFile{file}, analyzerIdentity(), testsDigest, baselineDigest),
	}
}

func TestJavaAnalyzerAcceptsJUnitMessageOverloads(t *testing.T) {
	for _, tc := range []struct {
		name, imports, body string
		complete            bool
	}{
		{"junit5 assertTrue message last", "import static org.junit.jupiter.api.Assertions.*;", `assertTrue(counter.value() > 0, "message: " + label);`, true},
		{"junit5 assertEquals message last", "import static org.junit.jupiter.api.Assertions.*;", `assertEquals(1, counter.value(), "message");`, true},
		{"junit4 assertTrue message first", "import static org.junit.Assert.*;", `assertTrue("message", counter.value() > 0);`, true},
		{"junit4 assertEquals message first", "import static org.junit.Assert.*;", `assertEquals("message", 1, counter.value());`, true},
		{"unsupported arity", "import static org.junit.jupiter.api.Assertions.*;", `assertTrue(counter.value() > 0, label, label);`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := "package sample; " + tc.imports + " class CounterTest { private Counter counter; private String label; @Test void readsCounter() { " + tc.body + " } }"
			input := javaAnalyzerInput("", "", "", "")
			input.Analysis = AnalyzeJava([]SourceFile{{Path: "tests/CounterTest.java", Content: []byte(source)}}, analyzerIdentity(), input.Generation.Tests.Digest, input.Generation.BaselineTests.Digest)
			fact := input.Analysis.Tests[0]
			if fact.AssertionAnalysisComplete != tc.complete {
				t.Fatalf("assertion analysis complete = %t, want %t; facts = %+v", fact.AssertionAnalysisComplete, tc.complete, fact)
			}
			if tc.complete && fact.AssertionCount != 1 {
				t.Fatalf("assertion count = %d, want 1", fact.AssertionCount)
			}
		})
	}
}

func TestJavaAnalyzerTreatsSameFileHelperCallsAsKnown(t *testing.T) {
	helper := `package sample; import static org.junit.jupiter.api.Assertions.*;
class CounterTest {
	private Counter counter;
	@Test void readsCounter() { assertTrue(isPositive(counter.value())); }
	private boolean isPositive(int value) { return value > 0; }
}`
	unknown := `package sample; import static org.junit.jupiter.api.Assertions.*;
class CounterTest {
	private Counter counter;
	@Test void readsCounter() { assertTrue(unknownStatic(counter.value())); }
}`
	for _, tc := range []struct {
		name, source string
		complete     bool
		want         CheckStatus
	}{
		{"same-file helper", helper, true, CheckPass},
		{"undeclared static call", unknown, false, CheckInconclusive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := javaAnalyzerInput("", "", "", "")
			input.Analysis = AnalyzeJava([]SourceFile{{Path: "tests/CounterTest.java", Content: []byte(tc.source)}}, analyzerIdentity(), input.Generation.Tests.Digest, input.Generation.BaselineTests.Digest)
			fact := input.Analysis.Tests[0]
			if fact.AssertionAnalysisComplete != tc.complete {
				t.Fatalf("assertion analysis complete = %t, want %t; facts = %+v", fact.AssertionAnalysisComplete, tc.complete, fact)
			}
			if got := analysisStatus(input); got != tc.want {
				t.Fatalf("status = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestJavaAnalyzerNestedTargetNames(t *testing.T) {
	for _, tc := range []struct {
		name, imports, body, target string
		want                        CheckStatus
	}{
		// Without declaration evidence the boundary between an enclosing type
		// and a member inherited from a superclass cannot be located, so
		// binary-spelled targets stay inconclusive and source spelling passes.
		{"same package nested", "import sample.Outer;", `assertEquals(1, new Outer.Inner().value());`, "sample.Outer$Inner#value", CheckInconclusive},
		{"source spelled nested", "import sample.Outer;", `assertEquals(1, new Outer.Inner().value());`, "sample.Outer.Inner#value", CheckPass},
		{"imported outer", "import other.Outer;", `assertEquals(1, new Outer.Inner().value());`, "other.Outer$Inner#value", CheckInconclusive},
		{"imported outer source spelling", "import other.Outer;", `assertEquals(1, new Outer.Inner().value());`, "other.Outer.Inner#value", CheckPass},
		{"imported subpackage outer", "import sample.sub.Outer;", `assertEquals(1, new Outer.Inner().value());`, "sample.sub.Outer$Inner#value", CheckInconclusive},
		{"imported subpackage outer source spelling", "import sample.sub.Outer;", `assertEquals(1, new Outer.Inner().value());`, "sample.sub.Outer.Inner#value", CheckPass},
		{"imported subpackage type", "import sample.sub.Counter;", `assertEquals(1, new Counter().value());`, "sample.sub.Counter#value", CheckPass},
		{"imported uppercase subpackage type", "import sample.Sub.Counter;", `assertEquals(1, new Counter().value());`, "sample.Sub.Counter#value", CheckPass},
		{"imported uppercase subpackage not nesting", "import sample.Sub.Counter;", `assertEquals(1, new Counter().value());`, "sample.Sub$Counter#value", CheckInconclusive},
		{"ambiguous imported outer source spelling", "import sample.Sub.Counter;", `assertEquals(1, new Counter.Inner().value());`, "sample.Sub.Counter.Inner#value", CheckPass},
		{"ambiguous imported outer not hybrid binary", "import sample.Sub.Counter;", `assertEquals(1, new Counter.Inner().value());`, "sample.Sub.Counter$Inner#value", CheckInconclusive},
		{"imported nested outer not hybrid binary", "import other.Outer.Inner;", `assertEquals(1, new Inner.Deep().value());`, "other.Outer.Inner$Deep#value", CheckInconclusive},
		{"qualified nested", "import sample.Outer;", `assertEquals(1, new sample.Outer.Inner().value());`, "sample.Outer$Inner#value", CheckInconclusive},
		{"qualified nested source spelling", "import sample.Outer;", `assertEquals(1, new sample.Outer.Inner().value());`, "sample.Outer.Inner#value", CheckPass},
		// Declaration evidence in the file grounds the binary nested name.
		{"declared outer", "class Outer { static class Inner {} }", `assertEquals(1, new Outer.Inner().value());`, "sample.Outer$Inner#value", CheckPass},
		{"declared outer source spelling", "class Outer { static class Inner {} }", `assertEquals(1, new Outer.Inner().value());`, "sample.Outer.Inner#value", CheckPass},
		{"declared qualified outer", "class Outer { static class Inner {} }", `assertEquals(1, new sample.Outer.Inner().value());`, "sample.Outer$Inner#value", CheckPass},
		{"declared deep nesting", "class A { class B { class C {} } }", `assertEquals(1, new A.B.C().value());`, "sample.A$B$C#value", CheckPass},
		{"declared deep nesting source spelling", "class A { class B { class C {} } }", `assertEquals(1, new A.B.C().value());`, "sample.A.B.C#value", CheckPass},
		{"nested variable type", "import other.Outer;", `Outer.Inner counter = new Outer.Inner(); assertEquals(1, counter.value());`, "other.Outer$Inner#value", CheckInconclusive},
		{"nested variable type source spelling", "import other.Outer;", `Outer.Inner counter = new Outer.Inner(); assertEquals(1, counter.value());`, "other.Outer.Inner#value", CheckPass},
		{"unrelated nested method", "import sample.Outer;", `assertEquals(1, new Outer.Inner().other());`, "sample.Outer$Inner#value", CheckFail},
		{"unrelated nested type", "import sample.Outer;", `assertEquals(1, new Outer.Other().value());`, "sample.Outer$Inner#value", CheckFail},
		{"literal dollar type", "", `assertEquals(1, new Outer$Inner().value());`, "sample.Outer$Inner#value", CheckInconclusive},
		{"imported dollar type", "import other.Outer$Inner;", `assertEquals(1, new Outer$Inner().value());`, "other.Outer$Inner#value", CheckInconclusive},
		{"ambiguous nested import", "import other.Outer.Inner;", `assertEquals(1, new Inner().value());`, "other.Outer$Inner#value", CheckInconclusive},
		{"ambiguous nested import source spelling", "import other.Outer.Inner;", `assertEquals(1, new Inner().value());`, "other.Outer.Inner#value", CheckPass},
		{"unresolved relative nesting", "", `assertEquals(1, new Outer.Inner().value());`, "sample.Outer$Inner#value", CheckInconclusive},
		{"static import is not a type boundary", "import static other.Outer.Counter;", `assertEquals(1, new Counter().value());`, "sample.Counter#value", CheckInconclusive},
		{"literal dollar method", "import sample.Outer;", `assertEquals(1, new Outer.Inner().get$value());`, "sample.Outer$Inner#get$value", CheckInconclusive},
		{"literal dollar method source spelling", "import sample.Outer;", `assertEquals(1, new Outer.Inner().get$value());`, "sample.Outer.Inner#get$value", CheckPass},
		{"declared dollar method", "class Outer { static class Inner {} }", `assertEquals(1, new Outer.Inner().get$value());`, "sample.Outer$Inner#get$value", CheckPass},
		{"dollar method is not a separator", "import sample.Outer;", `assertEquals(1, new Outer.Inner().get$value());`, "sample.Outer$Inner#get.value", CheckFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := javaAnalyzerInput("", tc.body, "", "")
			if tc.imports != "" {
				source := `package sample; ` + tc.imports + ` import static org.junit.jupiter.api.Assertions.*; class CounterTest { @Test void readsCounter() { ` + tc.body + ` } }`
				input.Analysis = AnalyzeJava([]SourceFile{{Path: "tests/CounterTest.java", Content: []byte(source)}}, analyzerIdentity(), input.Generation.Tests.Digest, input.Generation.BaselineTests.Digest)
			}
			input.Plan.Objectives[0].TargetSymbols = []string{tc.target}
			if got := analysisStatus(input); got != tc.want {
				t.Fatalf("status = %s, want %s; analysis = %+v", got, tc.want, input.Analysis)
			}
			if tc.want == CheckPass && !slices.Contains(input.Analysis.Tests[0].Assertions[0].TargetCalls, tc.target) {
				t.Fatalf("assertion did not retain canonical target %q: %+v", tc.target, input.Analysis)
			}
		})
	}
}

func TestJavaAnalyzerPreservesQualifiedPackageSegments(t *testing.T) {
	for _, tc := range []struct {
		name, members, body, actual, falseTarget string
		falseStatus                              CheckStatus
	}{
		{"subpackage constructor", "", `assertEquals(1, new sample.sub.Counter().value());`, "sample.sub.Counter#value", "sample.sub$Counter#value", CheckFail},
		{"uppercase subpackage constructor", "", `assertEquals(1, new sample.Sub.Counter().value());`, "sample.Sub.Counter#value", "sample.Sub$Counter#value", CheckInconclusive},
		{"unresolved qualified nesting", "", `assertEquals(1, new sample.Outer.Inner().value());`, "sample.Outer.Inner#value", "sample.Outer$Inner#value", CheckInconclusive},
		{"subpackage variable", "", `sample.sub.Counter counter = new sample.sub.Counter(); assertEquals(1, counter.value());`, "sample.sub.Counter#value", "sample.sub$Counter#value", CheckFail},
		{"uppercase subpackage variable", "", `sample.Sub.Counter counter = new sample.Sub.Counter(); assertEquals(1, counter.value());`, "sample.Sub.Counter#value", "sample.Sub$Counter#value", CheckInconclusive},
		{"subpackage field", `sample.sub.Counter counter;`, `assertEquals(1, counter.value());`, "sample.sub.Counter#value", "sample.sub$Counter#value", CheckFail},
		{"subpackage dollar method", "", `assertEquals(1, new sample.sub.Counter().get$value());`, "sample.sub.Counter#get$value", "sample.sub$Counter#get$value", CheckFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := javaAnalyzerInput(tc.members, tc.body, "", "")
			if input.Analysis.Unsupported != "" || len(input.Analysis.Tests) != 1 || len(input.Analysis.Tests[0].Assertions) != 1 {
				t.Fatalf("analysis = %+v", input.Analysis)
			}
			fact := input.Analysis.Tests[0]
			if !slices.Equal(fact.TargetCalls, []string{tc.actual}) || !slices.Equal(fact.Assertions[0].TargetCalls, []string{tc.actual}) {
				t.Fatalf("qualified target was rewritten or aliased: %+v", fact)
			}
			input.Plan.Objectives[0].TargetSymbols = []string{tc.actual}
			if got := analysisStatus(input); got != CheckPass {
				t.Fatalf("actual qualified target status = %s, want pass", got)
			}
			input.Plan.Objectives[0].TargetSymbols = []string{tc.falseTarget}
			if got := analysisStatus(input); got != tc.falseStatus {
				t.Fatalf("fabricated dollar target status = %s, want %s", got, tc.falseStatus)
			}
		})
	}
}

func TestJavaExpressionNormalizationPreservesLiteralsAndTokens(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		equal       bool
	}{
		{`counter . value ( )`, `counter.value()`, true},
		{`"a b"`, `"ab"`, false},
		{`"a,b"`, `"ab"`, false},
		{`"a \" b"`, `"a\"b"`, false},
		{`"a \\ b"`, `"a\\b"`, false},
		{`' '`, `'\t'`, false},
		{"\"\"\"\na b\n\"\"\"", "\"\"\"\nab\n\"\"\"", false},
		{`a + + b`, `a ++ b`, false},
		{`new Counter()`, `newCounter()`, false},
	} {
		if got := normalizeJavaExpr(tc.left) == normalizeJavaExpr(tc.right); got != tc.equal {
			t.Errorf("normalize(%q) == normalize(%q): %v, want %v", tc.left, tc.right, got, tc.equal)
		}
	}
}

func TestJavaAnalyzerTrivialAssertionsPreserveLiteralContents(t *testing.T) {
	for _, tc := range []struct {
		args string
		want int
	}{
		{`"a b", "ab"`, 0},
		{`"a b", "a b"`, 1},
		{`"a,b", "ab"`, 0},
		{`"a,b", "a,b"`, 1},
		{`"a b" /* same literal */, "a b"`, 1},
		{`"a) b", "a)b"`, 0},
		{`"a \" b", "a\"b"`, 0},
		{`' ', '\t'`, 0},
		{"\"\"\"\na b\n\"\"\", \"\"\"\nab\n\"\"\"", 0},
		{`new Counter().value(), new Counter() . value ( )`, 1},
	} {
		t.Run(tc.args, func(t *testing.T) {
			input := javaAnalyzerInput("", "assertEquals("+tc.args+");", "", "")
			if input.Analysis.Unsupported != "" || len(input.Analysis.Tests) != 1 {
				t.Fatalf("analysis = %+v", input.Analysis)
			}
			fact := input.Analysis.Tests[0]
			if fact.TrivialAssertions != tc.want || fact.AssertionCount != 1 || !fact.AssertionAnalysisComplete {
				t.Fatalf("literal classification = %+v, want %d trivial assertion", fact, tc.want)
			}
			if args := splitJavaArgs(tc.args); len(args) != 2 || strings.TrimSpace(args[0]) == "" {
				t.Fatalf("literal-safe arguments = %q", args)
			}
		})
	}
	for _, body := range []string{`assertNotNull("a b");`, `assertTrue(true /* constant */);`} {
		input := javaAnalyzerInput("", body, "", "")
		if fact := input.Analysis.Tests[0]; fact.TrivialAssertions != 1 {
			t.Fatalf("constant assertion was not trivial: %s: %+v", body, fact)
		}
	}
}
