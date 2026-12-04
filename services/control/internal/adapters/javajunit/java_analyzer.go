package javajunit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
)

type Analysis = quality.Analysis
type AssertionFact = quality.AssertionFact
type TestFact = quality.TestFact

type SourceFile struct {
	Path    string
	Content []byte
	Base    []byte
}

func AnalysisInputDigest(testsDigest, baselineDigest string) string {
	return quality.AnalysisInputDigest(testsDigest, baselineDigest)
}

func validIdentity(identity execution.Identity) bool {
	return identity.Kind != "" && identity.ID != "" && identity.Version != "" && validDigest(identity.Digest)
}

func validDigest(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil
}

func digest(value []byte) string { return artifact.Digest(value) }

func compactIDs(values []string) []string {
	result := slices.Clone(values)
	slices.Sort(result)
	return slices.Compact(result)
}

var (
	javaPackageRE    = regexp.MustCompile(`\bpackage\s+([A-Za-z_$][A-Za-z0-9_$.]*)\s*;`)
	javaImportRE     = regexp.MustCompile(`\bimport\s+(static\s+)?([A-Za-z_$][A-Za-z0-9_$.]*\*?)\s*;`)
	javaTypeRE       = regexp.MustCompile(`\b(?:class|interface|enum|record)\s+([A-Za-z_$][A-Za-z0-9_$]*)[^{};]*\{`)
	javaTestRE       = regexp.MustCompile(`@(?:[A-Za-z_$][A-Za-z0-9_$]*\s*\.\s*)*(Test|ParameterizedTest|RepeatedTest|TestFactory|TestTemplate)\b`)
	javaAnnotRE      = regexp.MustCompile(`@(?:[A-Za-z_$][A-Za-z0-9_$]*\s*\.\s*)*[A-Za-z_$][A-Za-z0-9_$]*`)
	javaMethodRE     = regexp.MustCompile(`(?s)([A-Za-z_$][A-Za-z0-9_$]*)\s*\(([^{}]*)\)\s*(?:throws\s+[A-Za-z_$][A-Za-z0-9_$.]*(?:\s*,\s*[A-Za-z_$][A-Za-z0-9_$.]*)*)?\s*$`)
	javaIdentRE      = regexp.MustCompile(`[A-Za-z_$][A-Za-z0-9_$]*`)
	javaCallRE       = regexp.MustCompile(`\b([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	javaFileMethodRE = regexp.MustCompile(`(?m)^[ \t]*(?:[A-Za-z_$][\w$.<>\[\],\s]*?\s+)?([A-Za-z_$][\w$]*)\s*\([^;()]*\)\s*(?:throws\s+[\w$.,\s]+)?\{`)

	junit5Owner      = "org.junit.jupiter.api.Assertions"
	junit4Owner      = "org.junit.Assert"
	assertJOwner     = "org.assertj.core.api.Assertions"
	javaAssertRE     = regexp.MustCompile(`\b(assert[A-Za-z0-9_$]*)\s*\(`)
	javaAssertStmtRE = regexp.MustCompile(`\bassert\b\s*([^;]+);`)
	javaQualifierRE  = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)*\.$`)
	javaFluentCallRE = regexp.MustCompile(`^\s*\.\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	javaNumberRE     = regexp.MustCompile(`^(?:0[xX][0-9A-Fa-f]+|[0-9]+(?:\.[0-9]+)?[fFdDlL]?)$`)
	javaReceiverRE   = regexp.MustCompile(`((?:[A-Za-z_$][A-Za-z0-9_$]*\s*\.\s*)*[A-Za-z_$][A-Za-z0-9_$]*)\s*\.\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	javaNewCallRE    = regexp.MustCompile(`new\s+([A-Za-z_$][A-Za-z0-9_$.]*)\s*\([^()]*\)\s*\.\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	javaVariableRE   = regexp.MustCompile(`\b(?:final\s+)?([A-Za-z_$][A-Za-z0-9_$.]*(?:<[^<>;=]+>)?(?:\[\])?)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:=|;)`)
	javaFieldRE      = regexp.MustCompile(`\b([A-Za-z_$][A-Za-z0-9_$.]*(?:<[^<>;=]+>)?(?:\[\])?)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:=|;)`)
)

var (
	javaControlFlowRE   = regexp.MustCompile(`\b(?:if|else|for|while|do|switch|case|default|try|catch|finally|return|throw|break|continue|yield|synchronized)\b|\?|&&|\|\||::|\)\s*\{|\b(?:class|interface|enum|record)\s+[A-Za-z_$]|\b(?:assume[A-Z][A-Za-z0-9_$]*|abort|fail)\s*\(`)
	javaLambdaRE        = regexp.MustCompile(`^\(\s*\)\s*->\s*`)
	javaClassLiteralRE  = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(?:\s*\.\s*[A-Za-z_$][A-Za-z0-9_$]*)*\s*\.\s*class$`)
	javaUnicodeEscapeRE = regexp.MustCompile(`\\u+[0-9a-fA-F]{4}`)
)

type sourceMethod struct {
	fact TestFact
}

type javaTypeScope struct {
	start int
	end   int
	name  string
}

// javaFieldType is a resolved variable or field type. grounded reports whether
// nested-type boundaries in the declared type name are backed by declaration
// evidence; an ungrounded name preserves its source spelling only.
type javaFieldType struct {
	typeName string
	grounded bool
}

type javaLocalVariable struct {
	name     string
	resolved javaFieldType
	declared int
	scopeEnd int
}

// AnalyzeJavaArtifacts decodes the materialized test and baseline file maps
// used by the execution materializer, then analyzes their exact contents.
func AnalyzeJavaArtifacts(testsBytes, baselineBytes []byte, identity execution.Identity, testsDigest, baselineDigest string) (Analysis, error) {
	const maxSourceArtifact = 10_000_000
	if len(testsBytes) == 0 || len(testsBytes) > maxSourceArtifact || len(baselineBytes) == 0 || len(baselineBytes) > maxSourceArtifact {
		return Analysis{}, fmt.Errorf("test source artifacts are empty or oversized")
	}
	tests, err := decodeSourceMap(testsBytes)
	if err != nil {
		return Analysis{}, fmt.Errorf("decode materialized tests: %w", err)
	}
	baseline, err := decodeSourceMap(baselineBytes)
	if err != nil {
		return Analysis{}, fmt.Errorf("decode baseline tests: %w", err)
	}
	paths := make(map[string]struct{}, len(tests)+len(baseline))
	for name := range tests {
		paths[name] = struct{}{}
	}
	for name := range baseline {
		paths[name] = struct{}{}
	}
	ordered := make([]string, 0, len(paths))
	for name := range paths {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	files := make([]SourceFile, 0, len(ordered))
	for _, name := range ordered {
		files = append(files, SourceFile{Path: name, Content: []byte(tests[name]), Base: []byte(baseline[name])})
	}
	return AnalyzeJava(files, identity, testsDigest, baselineDigest), nil
}

func decodeSourceMap(data []byte) (map[string]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("source map must be a JSON object")
	}
	values := map[string]string{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyToken.(string)
		if !ok || !safeTestPath(key) {
			return nil, fmt.Errorf("source path is invalid")
		}
		if _, duplicate := values[key]; duplicate {
			return nil, fmt.Errorf("duplicate source path")
		}
		var content *string
		if err := decoder.Decode(&content); err != nil || content == nil {
			return nil, fmt.Errorf("source content must be a string")
		}
		values[key] = *content
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, fmt.Errorf("source map is incomplete")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("source map has trailing data")
	}
	return values, nil
}

func safeTestPath(value string) bool {
	if path.Clean(value) != value || strings.Contains(value, "\\") {
		return false
	}
	if !strings.HasPrefix(value, "src/test/") && !strings.HasPrefix(value, "tests/") {
		return false
	}
	for _, extension := range []string{".java", ".py", ".kt", ".ts", ".js", ".go"} {
		if strings.HasSuffix(strings.ToLower(value), extension) {
			return true
		}
	}
	return false
}

// AnalyzeJava is the first bounded language analyzer. It returns structural
// facts only; the quality evaluator remains the sole decision authority.
func AnalyzeJava(files []SourceFile, identity execution.Identity, testsDigest, baselineDigest string) Analysis {
	analysis := Analysis{Identity: identity, InputDigest: AnalysisInputDigest(testsDigest, baselineDigest)}
	if !validIdentity(identity) || !validDigest(testsDigest) || !validDigest(baselineDigest) {
		analysis.Unsupported = "analyzer identity or source artifact digest is incomplete"
		return analysis
	}
	if len(files) == 0 {
		analysis.NoTests = true
		return analysis
	}
	seenPaths := map[string]struct{}{}
	changedPaths := map[string]struct{}{}
	var current, previous []sourceMethod
	for _, file := range files {
		if file.Path == "" {
			analysis.Unsupported = "test source path is empty"
			return analysis
		}
		if _, duplicate := seenPaths[file.Path]; duplicate {
			analysis.Unsupported = "test source paths are duplicated"
			return analysis
		}
		seenPaths[file.Path] = struct{}{}
		if javaFingerprint(string(file.Content)) != javaFingerprint(string(file.Base)) {
			changedPaths[file.Path] = struct{}{}
		}
		if !strings.HasSuffix(strings.ToLower(file.Path), ".java") {
			analysis.Unsupported = "Java analyzer received an unsupported source language"
			return analysis
		}
		parsed, err := parseJavaTests(file.Path, string(file.Content))
		if err != nil {
			analysis.Unsupported = err.Error()
			return analysis
		}
		current = append(current, parsed...)
		if len(file.Base) > 0 {
			baseTests, err := parseJavaTests(file.Path, string(file.Base))
			if err != nil {
				analysis.Unsupported = "baseline source: " + err.Error()
				return analysis
			}
			previous = append(previous, baseTests...)
		}
	}
	if len(current) == 0 {
		analysis.NoTests = true
		return analysis
	}
	previousByID := make(map[string]TestFact, len(previous))
	for _, method := range previous {
		if _, duplicate := previousByID[method.fact.ID]; duplicate {
			analysis.Unsupported = "baseline contains ambiguous duplicate test identities"
			return analysis
		}
		previousByID[method.fact.ID] = method.fact
	}
	currentByID := make(map[string]struct{}, len(current))
	for _, method := range current {
		if _, duplicate := currentByID[method.fact.ID]; duplicate {
			analysis.Unsupported = "generated source contains ambiguous duplicate test identities"
			return analysis
		}
		currentByID[method.fact.ID] = struct{}{}
		if old, exists := previousByID[method.fact.ID]; exists {
			method.fact.HadPreviousTest = true
			method.fact.PreviousAssertions = old.AssertionCount
			method.fact.PreviousTrivial = old.TrivialAssertions
			method.fact.PreviousStrong = old.StrongAssertions
			method.fact.PreviousFingerprint = old.Fingerprint
			method.fact.PreviousAssertionFacts = old.Assertions
			method.fact.PreviousTargetCalls = old.TargetCalls
			method.fact.PreviousAssertionAnalysisComplete = old.AssertionAnalysisComplete
			method.fact.PreviousTargetAnalysisComplete = old.TargetAnalysisComplete
			// Without cross-file resolution, another changed source could redefine an operand.
			otherChanges := len(changedPaths)
			if _, changed := changedPaths[method.fact.Path]; changed {
				otherChanges--
			}
			if otherChanges > 0 && old.AssertionCount > 0 {
				method.fact.AssertionAnalysisComplete = false
			}
		}
		analysis.Tests = append(analysis.Tests, method.fact)
	}
	for id, old := range previousByID {
		if _, exists := currentByID[id]; !exists && old.AssertionCount > 0 {
			analysis.RemovedTests = append(analysis.RemovedTests, old)
		}
	}
	sort.Slice(analysis.Tests, func(i, j int) bool { return analysis.Tests[i].ID < analysis.Tests[j].ID })
	sort.Slice(analysis.RemovedTests, func(i, j int) bool { return analysis.RemovedTests[i].ID < analysis.RemovedTests[j].ID })
	return analysis
}

func parseJavaTests(path, source string) ([]sourceMethod, error) {
	// Java translates Unicode escapes before lexing, including within comments.
	if javaUnicodeEscapeRE.MatchString(source) {
		return nil, fmt.Errorf("unsupported Java Unicode escape in %s", path)
	}
	code, err := maskJavaNonCode(source)
	if err != nil {
		return nil, err
	}
	packageName := ""
	if match := javaPackageRE.FindStringSubmatch(code); len(match) == 2 {
		packageName = match[1]
	}
	imports := map[string]string{}
	for _, match := range javaImportRE.FindAllStringSubmatch(code, -1) {
		staticImport := strings.TrimSpace(match[1]) == "static"
		importName := match[2]
		if strings.HasSuffix(importName, ".*") {
			key := "*"
			if staticImport {
				key = "@static:*"
			}
			imports[key] = strings.TrimSuffix(importName, ".*")
			continue
		}
		parts := strings.Split(importName, ".")
		imports[parts[len(parts)-1]] = importName
		if !staticImport {
			imports["@type:"+parts[len(parts)-1]] = importName
		}
	}
	var scopes []javaTypeScope
	for _, match := range javaTypeRE.FindAllStringSubmatchIndex(code, -1) {
		opening := match[1] - 1
		end := matchingJavaBrace(code, opening)
		if end < 0 {
			return nil, fmt.Errorf("unbalanced type body in %s", path)
		}
		scopes = append(scopes, javaTypeScope{start: opening, end: end, name: code[match[2]:match[3]]})
	}
	for _, scope := range scopes {
		if slices.ContainsFunc(scopes, func(outer javaTypeScope) bool {
			return outer.start < scope.start && scope.end < outer.end
		}) {
			continue
		}
		qualified := scope.name
		if packageName != "" {
			qualified = packageName + "." + qualified
		}
		imports["@type:"+scope.name] = qualified
	}
	// Declaration evidence: a chain of type declarations in this file grounds
	// the binary nested name of every declared member type. Keys are
	// source-spelled chains; values are the corresponding binary names.
	declared := map[string]string{}
	for _, scope := range scopes {
		var enclosing []javaTypeScope
		for _, outer := range scopes {
			if outer.start < scope.start && scope.end < outer.end {
				enclosing = append(enclosing, outer)
			}
		}
		if len(enclosing) == 0 {
			continue
		}
		sort.Slice(enclosing, func(i, j int) bool { return enclosing[i].start < enclosing[j].start })
		names := make([]string, 0, len(enclosing)+1)
		for _, outer := range enclosing {
			names = append(names, outer.name)
		}
		names = append(names, scope.name)
		binary := names[0]
		for _, name := range names[1:] {
			binary += "$" + name
		}
		dotted := strings.Join(names, ".")
		if packageName != "" {
			dotted, binary = packageName+"."+dotted, packageName+"."+binary
		}
		declared[dotted] = binary
	}
	// Same-file helper methods are fully visible to the analyzer: an
	// unqualified call to one is a known local transfer, not an unresolved
	// target interaction. Their bodies are not attributed to the caller's
	// assertion scope, so a helper-mediated target stays unproven.
	localMethods := map[string]bool{}
	for _, match := range javaFileMethodRE.FindAllStringSubmatch(code, -1) {
		localMethods[match[1]] = true
	}
	var methods []sourceMethod
	var declarations []string
	var contextParts []string
	contextStart := 0
	fieldsByType := make(map[int]map[string]javaFieldType)
	for _, annotation := range javaTestRE.FindAllStringSubmatchIndex(code, -1) {
		if code[annotation[2]:annotation[3]] != "Test" {
			return nil, fmt.Errorf("unsupported Java test annotation in %s", path)
		}
		opening := javaTestBodyOpening(code, annotation[1])
		if opening < 0 {
			return nil, fmt.Errorf("could not identify test method body in %s", path)
		}
		signature := stripJavaAnnotations(code[annotation[1]:opening])
		method := javaMethodRE.FindStringSubmatch(signature)
		if len(method) != 3 {
			return nil, fmt.Errorf("could not identify test method declaration in %s", path)
		}
		end := matchingJavaBrace(code, opening)
		if end < 0 {
			return nil, fmt.Errorf("unbalanced test method body in %s", path)
		}
		var enclosing []javaTypeScope
		annotationStart := annotation[0]
		for _, scope := range scopes {
			if scope.start < annotationStart && annotationStart < scope.end {
				enclosing = append(enclosing, scope)
			}
		}
		sort.Slice(enclosing, func(i, j int) bool { return enclosing[i].start < enclosing[j].start })
		typeNames := make([]string, 0, len(enclosing))
		for _, scope := range enclosing {
			typeNames = append(typeNames, scope.name)
		}
		if len(typeNames) == 0 {
			return nil, fmt.Errorf("test method in %s is not enclosed by a supported type", path)
		}
		qualifiedType := strings.Join(typeNames, ".")
		if packageName != "" {
			qualifiedType = packageName + "." + qualifiedType
		}
		bodyStart := opening + 1
		if annotationStart < contextStart {
			return nil, fmt.Errorf("unsupported nested test method in %s", path)
		}
		declarationStart := contextStart + strings.LastIndexAny(code[contextStart:annotationStart], ";{}") + 1
		contextParts = append(contextParts, source[contextStart:declarationStart])
		declarations = append(declarations, javaFingerprint(source[declarationStart:bodyStart]))
		contextStart = end
		body := code[bodyStart : end-1]
		scope := enclosing[len(enclosing)-1]
		fields, found := fieldsByType[scope.start]
		if !found {
			fields = javaFieldTypes(code[scope.start+1:scope.end-1], packageName, imports, declared)
			fieldsByType[scope.start] = fields
		}
		facts := summarizeJavaTest(qualifiedType+"#"+method[1], path, body, source[bodyStart:end-1], packageName, imports, declared, fields, localMethods)
		methods = append(methods, sourceMethod{fact: facts})
	}
	if len(methods) > 0 {
		// Include imports, fields, and helpers, but not other test declarations or
		// bodies, so independent test methods can be added without changing setup.
		fileContext := javaFingerprint(strings.Join(append(contextParts, source[contextStart:]), "\n"))
		for i := range methods {
			context := fileContext + ":" + declarations[i]
			for j := range methods[i].fact.Assertions {
				assertion := &methods[i].fact.Assertions[j]
				assertion.ContextDigest = javaFingerprint(context + ":" + assertion.ContextDigest)
			}
		}
	}
	return methods, nil
}

func summarizeJavaTest(id, path, body, originalBody, packageName string, imports, declared map[string]string, fields map[string]javaFieldType, localMethods map[string]bool) TestFact {
	assertions := 0
	trivial := 0
	strong := 0
	// Do not infer reachability from matches in arbitrary Java control flow.
	assertionAnalysisComplete := !javaControlFlowRE.MatchString(body)
	invokedLambdas := map[int]struct{}{}
	var assertionFacts []AssertionFact
	locals := javaLocalVariables(body, packageName, imports, declared)
	statements := javaAssertStmtRE.FindAllStringSubmatchIndex(body, -1)
	if len(statements) > 0 {
		// Java's language assert may be disabled at runtime.
		assertionAnalysisComplete = false
	}
	statementIndex := 0
	for _, match := range javaAssertRE.FindAllStringSubmatchIndex(body, -1) {
		for statementIndex < len(statements) && statements[statementIndex][1] <= match[0] {
			statementIndex++
		}
		if statementIndex < len(statements) && statements[statementIndex][0] <= match[0] {
			continue
		}
		name := body[match[2]:match[3]]
		opening := match[1] - 1
		args, end := javaCallArguments(body, opening)
		owner := javaAssertionOwner(name, body[:match[0]], imports, fields, locals, match[0])
		if end < 0 || owner == "" {
			assertionAnalysisComplete = false
			continue
		}
		assertionEnd := end
		if name == "assertThat" {
			var terminal bool
			assertionEnd, terminal = javaAssertJChain(body, end)
			if !terminal {
				assertionAnalysisComplete = false
				continue
			}
		}
		arguments := splitJavaArgs(args)
		argumentIndexes, supportedArity := assertionTargetArgumentIndexes(name, owner, len(arguments))
		if !supportedArity {
			assertionAnalysisComplete = false
			continue
		}
		assertions++
		if trivialJavaCall(name, originalBody[opening+1:end-1]) {
			trivial++
		} else if name == "assertThat" || strongJavaCall(name, args) {
			strong++
		}
		var targetCalls []string
		for i, cursor := 0, 0; i < len(arguments); i++ {
			argument := arguments[i]
			start := cursor + strings.Index(args[cursor:], argument)
			cursor = start + len(argument)
			if name == "assertThrows" && i == 1 {
				lambda := directJavaThrowsLambda(body, owner, match[0], end, arguments[0], argument)
				if lambda < 0 {
					assertionAnalysisComplete = false
				} else {
					invokedLambdas[opening+1+start+lambda] = struct{}{}
				}
			}
			if !slices.Contains(argumentIndexes, i) {
				continue
			}
			analysis := javaTargetCalls(argument, opening+1+start, packageName, imports, fields, locals, declared, localMethods)
			if !analysis.complete {
				assertionAnalysisComplete = false
			}
			targetCalls = append(targetCalls, analysis.calls...)
		}
		targetCalls = compactIDs(targetCalls)
		exceptionType := expectedExceptionType(name, args, packageName, imports, declared)
		if name == "assertThrows" && exceptionType == "" {
			assertionAnalysisComplete = false
		}
		assertionFacts = append(assertionFacts, AssertionFact{
			API: name, ExpectedExceptionType: exceptionType,
			TargetCalls: targetCalls, ExpressionDigest: javaFingerprint(owner + ":" + originalBody[match[2]:assertionEnd]),
			ContextDigest: javaFingerprint(originalBody[:match[0]]),
		})
	}
	for suffix := body; ; {
		i := strings.Index(suffix, "->")
		if i < 0 {
			break
		}
		if _, invoked := invokedLambdas[len(body)-len(suffix)+i]; !invoked {
			assertionAnalysisComplete = false
			break
		}
		suffix = suffix[i+2:]
	}
	for _, match := range statements {
		condition, ok := javaAssertCondition(body[match[2]:match[3]])
		if !ok {
			assertionAnalysisComplete = false
			continue
		}
		assertions++
		if trivialJavaStatement(condition) {
			trivial++
		} else if strongJavaStatement(condition) {
			strong++
		}
		assertionAnalysis := javaTargetCalls(condition, match[2], packageName, imports, fields, locals, declared, localMethods)
		assertionAnalysisComplete = assertionAnalysisComplete && assertionAnalysis.complete
		assertionFacts = append(assertionFacts, AssertionFact{API: "assert", TargetCalls: assertionAnalysis.calls,
			ExpressionDigest: javaFingerprint(originalBody[match[2] : match[2]+len(condition)]),
			ContextDigest:    javaFingerprint(originalBody[:match[0]])})
	}
	fingerprint := javaFingerprint(originalBody)
	symbols := map[string]struct{}{}
	keywords := map[string]struct{}{"assert": {}, "new": {}, "return": {}, "throw": {}, "if": {}, "else": {}, "try": {}, "catch": {}, "finally": {}, "true": {}, "false": {}, "null": {}, "this": {}, "super": {}, "var": {}, "instanceof": {}, "for": {}, "while": {}, "switch": {}, "synchronized": {}}
	for _, match := range javaCallRE.FindAllStringSubmatch(body, -1) {
		name := match[1]
		if _, keyword := keywords[name]; !keyword && name != "L" && !strings.HasPrefix(name, "assert") {
			symbols[name] = struct{}{}
		}
	}
	for _, match := range regexp.MustCompile(`\bnew\s+([A-Za-z_$][A-Za-z0-9_$]*)`).FindAllStringSubmatch(body, -1) {
		symbols[match[1]] = struct{}{}
	}
	for _, symbol := range javaIdentRE.FindAllString(body, -1) {
		if strings.HasPrefix(symbol, "is") || strings.HasPrefix(symbol, "has") || strings.HasPrefix(symbol, "contains") {
			symbols[symbol] = struct{}{}
		}
	}
	orderedSymbols := make([]string, 0, len(symbols))
	for symbol := range symbols {
		orderedSymbols = append(orderedSymbols, symbol)
	}
	sort.Strings(orderedSymbols)
	targetAnalysis := javaTargetCalls(body, 0, packageName, imports, fields, locals, declared, localMethods)
	return TestFact{
		ID: id, Path: path, Fingerprint: fingerprint, AssertionAnalysisComplete: assertionAnalysisComplete,
		AssertionCount: assertions, TrivialAssertions: trivial, StrongAssertions: strong, Symbols: orderedSymbols,
		Assertions: assertionFacts, TargetCalls: targetAnalysis.calls,
		TargetAnalysisComplete: targetAnalysis.complete && targetAnalysis.grounded,
	}
}

// Only a standalone JUnit assertThrows with a direct single-call expression
// lambda has known invocation semantics in this analyzer.
func directJavaThrowsLambda(body, owner string, assertionStart, assertionEnd int, expected, executable string) int {
	if owner != "org.junit.jupiter.api.Assertions" && owner != "org.junit.Assert" || !javaClassLiteralRE.MatchString(expected) {
		return -1
	}
	prefix := body[strings.LastIndexByte(body[:assertionStart], ';')+1 : assertionStart]
	if qualifier := normalizeJavaExpr(prefix); qualifier != "" && !javaQualifierRE.MatchString(qualifier) {
		return -1
	}
	if !strings.HasPrefix(strings.TrimSpace(body[assertionEnd:]), ";") {
		return -1
	}
	lambda := javaLambdaRE.FindString(executable)
	if lambda == "" {
		return -1
	}
	expression := executable[len(lambda):]
	for _, callRE := range []*regexp.Regexp{javaNewCallRE, javaReceiverRE} {
		if call := callRE.FindStringIndex(expression); call != nil && call[0] == 0 {
			if _, end := javaCallArguments(expression, call[1]-1); end == len(expression) {
				return strings.Index(lambda, "->")
			}
		}
	}
	return -1
}

func javaAssertionOwner(name, prefix string, imports map[string]string, fields map[string]javaFieldType, locals []javaLocalVariable, position int) string {
	owner := ""
	prefix = strings.TrimRightFunc(prefix, unicode.IsSpace)
	if strings.HasSuffix(prefix, ".") {
		start := len(prefix) - 1
		for start > 0 {
			prefixBeforeDot := strings.TrimRightFunc(prefix[:start], unicode.IsSpace)
			start = len(prefixBeforeDot)
			for start > 0 && isJavaIdentPart(prefix[start-1]) {
				start--
			}
			beforeIdent := strings.TrimRightFunc(prefix[:start], unicode.IsSpace)
			if len(prefixBeforeDot) == start || !strings.HasSuffix(beforeIdent, ".") {
				break
			}
			start = len(beforeIdent) - 1
		}
		qualifier := normalizeJavaExpr(prefix[start:])
		if !javaQualifierRE.MatchString(qualifier) {
			return ""
		}
		receiver := strings.TrimSuffix(qualifier, ".")
		first, _, _ := strings.Cut(receiver, ".")
		if _, local := localJavaTypeAt(first, position, locals); local {
			return ""
		}
		if _, field := fields[first]; field {
			return ""
		}
		if imported, ok := imports[receiver]; ok {
			owner = imported
		} else {
			owner = receiver
		}
	} else if imported, ok := imports[name]; ok && strings.HasSuffix(imported, "."+name) {
		owner = strings.TrimSuffix(imported, "."+name)
	} else {
		owner = imports["@static:*"]
	}
	if name == "assertThat" && owner == assertJOwner {
		return owner
	}
	if !slices.Contains([]string{
		"assertEquals", "assertNotEquals", "assertTrue", "assertFalse", "assertNull", "assertNotNull",
		"assertSame", "assertNotSame", "assertArrayEquals", "assertIterableEquals", "assertLinesMatch",
		"assertThrows", "assertDoesNotThrow", "assertTimeout", "assertTimeoutPreemptively",
	}, name) {
		return ""
	}
	if owner == junit5Owner || owner == junit4Owner {
		return owner
	}
	return ""
}

// assertionTargetArgumentIndexes returns the assertion arguments that carry
// target evidence. JUnit 5 places an optional trailing message after the
// tested values; JUnit 4 places it first. The message argument is never a
// target-evidence argument.
func assertionTargetArgumentIndexes(name, owner string, count int) ([]int, bool) {
	lower := strings.ToLower(name)
	messageLast := owner == junit5Owner
	switch lower {
	case "assertthat", "asserttrue", "assertfalse", "assertnull", "assertnotnull", "assertdoesnotthrow":
		switch count {
		case 1:
			return []int{0}, true
		case 2:
			if messageLast {
				return []int{0}, true
			}
			return []int{1}, true
		}
	case "assertthrows", "asserttimeout", "asserttimeoutpreemptively":
		switch count {
		case 2:
			return []int{1}, true
		case 3:
			if messageLast {
				return []int{1}, true
			}
		}
	case "assertequals", "assertnotequals", "assertsame", "assertnotsame", "assertarrayequals", "assertiterableequals", "assertlinesmatch":
		switch count {
		case 2:
			return []int{0, 1}, true
		case 3:
			if messageLast {
				return []int{0, 1}, true
			}
			return []int{1, 2}, true
		}
	}
	return nil, false
}

func expectedExceptionType(name, args, packageName string, imports, declared map[string]string) string {
	if name != "assertThrows" {
		return ""
	}
	values := splitJavaArgs(args)
	if len(values) != 2 {
		return ""
	}
	classLiteral := normalizeJavaExpr(values[0])
	className, ok := strings.CutSuffix(classLiteral, ".class")
	if !ok {
		return ""
	}
	if resolved, _ := resolveJavaType(className, packageName, imports, declared); resolved != "" {
		return resolved
	}
	return className
}

func javaFieldTypes(body, packageName string, imports, declared map[string]string) map[string]javaFieldType {
	fields := map[string]javaFieldType{}
	for _, match := range javaFieldRE.FindAllStringSubmatchIndex(body, -1) {
		if javaBraceDepth(body, match[0]) != 0 {
			continue
		}
		typeName, grounded := resolveJavaType(body[match[2]:match[3]], packageName, imports, declared)
		fields[body[match[4]:match[5]]] = javaFieldType{typeName: typeName, grounded: grounded}
	}
	return fields
}

// javaTargetAnalysis records the target calls found in one expression.
// complete reports whether every receiver resolved to a type identity;
// grounded reports whether every recorded nested-type boundary is backed by
// declaration evidence. An ungrounded call keeps its source spelling, so
// binary-spelled plan targets cannot be confirmed or refuted.
type javaTargetAnalysis struct {
	calls    []string
	complete bool
	grounded bool
}

func javaTargetCalls(body string, offset int, packageName string, imports map[string]string, fields map[string]javaFieldType, locals []javaLocalVariable, declared map[string]string, localMethods map[string]bool) javaTargetAnalysis {
	calls := map[string]struct{}{}
	complete := true
	grounded := true
	record := func(resolved javaFieldType, method string) {
		if resolved.typeName == "" {
			complete = false
			return
		}
		calls[resolved.typeName+"#"+method] = struct{}{}
		if !resolved.grounded {
			grounded = false
		}
	}
	for _, match := range javaNewCallRE.FindAllStringSubmatchIndex(body, -1) {
		typeName, typeGrounded := resolveJavaType(body[match[2]:match[3]], packageName, imports, declared)
		record(javaFieldType{typeName: typeName, grounded: typeGrounded}, body[match[4]:match[5]])
	}
	for _, match := range javaReceiverRE.FindAllStringSubmatchIndex(body, -1) {
		// A qualified constructor is handled above, not a static method call.
		if strings.HasSuffix(strings.TrimSpace(body[:match[0]]), "new") {
			continue
		}
		receiver, method := normalizeJavaExpr(body[match[2]:match[3]]), body[match[4]:match[5]]
		if strings.HasPrefix(receiver, "this.") {
			fieldName := strings.TrimPrefix(receiver, "this.")
			if strings.Contains(fieldName, ".") {
				complete = false
				continue
			}
			if fieldType, ok := fields[fieldName]; ok {
				record(fieldType, method)
			} else {
				complete = false
			}
			continue
		}
		if resolved, ok := localJavaTypeAt(receiver, offset+match[2], locals); ok {
			record(resolved, method)
			continue
		}
		if fieldType, ok := fields[receiver]; ok {
			record(fieldType, method)
			continue
		}
		if strings.Contains(receiver, ".") && strings.ToLower(receiver[:1]) == receiver[:1] {
			if javaAssertionOwner(method, body[:match[4]], imports, fields, locals, offset+match[4]) == "" {
				complete = false
			}
			continue
		}
		if isJavaTypeName(receiver) {
			typeName, typeGrounded := resolveJavaType(receiver, packageName, imports, declared)
			record(javaFieldType{typeName: typeName, grounded: typeGrounded}, method)
			continue
		}
		complete = false
	}
	for _, match := range javaCallRE.FindAllStringSubmatchIndex(body, -1) {
		name := body[match[2]:match[3]]
		if strings.HasPrefix(name, "assert") || slices.Contains([]string{"if", "for", "while", "switch", "catch", "synchronized", "new"}, name) {
			continue
		}
		prefix := strings.TrimSpace(body[:match[0]])
		if strings.HasSuffix(prefix, ".") || strings.HasSuffix(prefix, "new") {
			continue
		}
		// An unqualified call to a method declared in this file is a known
		// local transfer; unknown static or instance calls stay unresolved.
		if localMethods[name] {
			continue
		}
		complete = false
	}
	result := make([]string, 0, len(calls))
	for call := range calls {
		result = append(result, call)
		// Retain source-spelled plans as well as binary-spelled nested targets.
		// resolveJavaType excludes literal-dollar ambiguity; method names are exact.
		typeName, method, _ := strings.Cut(call, "#")
		if strings.Contains(typeName, "$") {
			result = append(result, strings.ReplaceAll(typeName, "$", ".")+"#"+method)
		}
	}
	sort.Strings(result)
	return javaTargetAnalysis{calls: result, complete: complete, grounded: grounded}
}

// resolveJavaType resolves a source-spelled type reference. The second return
// reports whether nested-type boundaries are grounded by declaration evidence
// in this file: an ungrounded result preserves the source spelling because the
// boundary between an enclosing type and a member inherited from a superclass
// cannot be located from spelling alone.
func resolveJavaType(name, packageName string, imports, declared map[string]string) (string, bool) {
	// A dollar in a source identifier is not evidence of a nested type. Without
	// a symbol table it can collide with a binary nested name, so abstain.
	if strings.Contains(name, "$") || strings.Contains(packageName, "$") {
		return "", false
	}
	root, suffix, nested := strings.Cut(name, ".")
	if resolved, ok := imports["@type:"+root]; ok {
		if strings.Contains(resolved, "$") {
			return "", false
		}
		if !nested {
			return resolved, javaBoundaryGrounded(resolved)
		}
		return nestedJavaType(resolved, suffix, declared)
	}
	if _, imported := imports[root]; imported {
		return "", false // Static imports do not establish a type boundary.
	}
	if _, wildcard := imports["*"]; wildcard {
		return "", false
	}
	if strings.Contains(name, ".") {
		// Only suffixes of a known imported or declared type are nested.
		// A package prefix (even an uppercase one) does not locate that boundary.
		knownType := ""
		for key, resolved := range imports {
			if strings.HasPrefix(key, "@type:") && !strings.Contains(resolved, "$") &&
				strings.HasPrefix(name, resolved+".") && len(resolved) > len(knownType) {
				knownType = resolved
			}
		}
		if knownType != "" {
			return nestedJavaType(knownType, strings.TrimPrefix(name, knownType+"."), declared)
		}
		if isJavaTypeName(root) {
			return "", false
		}
		return name, javaBoundaryGrounded(name)
	}
	if packageName != "" && isJavaTypeName(name) {
		return packageName + "." + name, true
	}
	return "", false
}

// javaBoundaryGrounded reports whether every segment before the final type
// name is package-like. Java permits uppercase packages and lowercase classes,
// so a type-like interior segment leaves the package/type boundary — and with
// it any binary nested interpretation — unconfirmed without declaration
// evidence.
func javaBoundaryGrounded(name string) bool {
	lastDot := strings.LastIndexByte(name, '.')
	if lastDot < 0 {
		return true
	}
	for _, segment := range strings.Split(name[:lastDot], ".") {
		if isJavaTypeName(segment) {
			return false
		}
	}
	return true
}

// nestedJavaType resolves a qualified nested reference against declaration
// evidence. A chain of type declarations in this file grounds the binary
// nested name; anything else keeps the source spelling and reports the
// boundary as ambiguous so binary-spelled targets stay inconclusive.
func nestedJavaType(outer, suffix string, declared map[string]string) (string, bool) {
	if binary, ok := declared[outer+"."+suffix]; ok {
		return binary, true
	}
	return outer + "." + suffix, false
}

func javaLocalVariables(body, packageName string, imports, declared map[string]string) []javaLocalVariable {
	scopes := javaBraceRanges(body)
	var variables []javaLocalVariable
	for _, match := range javaVariableRE.FindAllStringSubmatchIndex(body, -1) {
		declaration := match[0]
		scopeEnd := len(body)
		smallestScope := len(body) + 1
		for _, scope := range scopes {
			if scope.start < declaration && declaration < scope.end && scope.end-scope.start < smallestScope {
				scopeEnd = scope.end
				smallestScope = scope.end - scope.start
			}
		}
		typeName, grounded := resolveJavaType(body[match[2]:match[3]], packageName, imports, declared)
		variables = append(variables, javaLocalVariable{
			name: body[match[4]:match[5]], resolved: javaFieldType{typeName: typeName, grounded: grounded},
			declared: declaration, scopeEnd: scopeEnd,
		})
	}
	return variables
}

func localJavaTypeAt(name string, position int, variables []javaLocalVariable) (javaFieldType, bool) {
	var latest *javaLocalVariable
	for i := range variables {
		variable := &variables[i]
		if variable.name == name && variable.declared < position && position < variable.scopeEnd && (latest == nil || variable.declared > latest.declared) {
			latest = variable
		}
	}
	if latest == nil {
		return javaFieldType{}, false
	}
	return latest.resolved, true
}

type javaBlockRange struct{ start, end int }

func javaBraceRanges(body string) []javaBlockRange {
	var stack []int
	var scopes []javaBlockRange
	for position, value := range body {
		switch value {
		case '{':
			stack = append(stack, position)
		case '}':
			if len(stack) > 0 {
				opening := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				scopes = append(scopes, javaBlockRange{start: opening, end: position + 1})
			}
		}
	}
	return scopes
}

func javaBraceDepth(body string, position int) int {
	depth := 0
	for i := 0; i < position && i < len(body); i++ {
		switch body[i] {
		case '{':
			depth++
		case '}':
			depth--
		}
	}
	return depth
}

func isJavaTypeName(value string) bool {
	return len(value) > 0 && value[0] >= 'A' && value[0] <= 'Z'
}

func javaFingerprint(source string) string {
	var tokens []string
	for i := 0; i < len(source); {
		if unicode.IsSpace(rune(source[i])) {
			i++
			continue
		}
		if i+1 < len(source) && source[i] == '/' && source[i+1] == '/' {
			i += 2
			for i < len(source) && source[i] != '\n' && source[i] != '\r' {
				i++
			}
			continue
		}
		if i+1 < len(source) && source[i] == '/' && source[i+1] == '*' {
			i += 2
			for i+1 < len(source) && !(source[i] == '*' && source[i+1] == '/') {
				i++
			}
			i += 2
			continue
		}
		if source[i] == '\'' || source[i] == '"' {
			quote := source[i]
			start := i
			delimiter := 1
			if quote == '"' && strings.HasPrefix(source[i:], `"""`) {
				delimiter = 3
			}
			i += delimiter
			for i < len(source) {
				if source[i] == '\\' {
					i += 2
					continue
				}
				if i+delimiter <= len(source) && allQuoteBytes([]byte(source[i:i+delimiter]), quote) {
					i += delimiter
					break
				}
				i++
			}
			literal := sha256.Sum256([]byte(source[start:i]))
			tokens = append(tokens, fmt.Sprintf("literal:%x", literal[:]))
			continue
		}
		if isJavaIdentStart(source[i]) {
			start := i
			i++
			for i < len(source) && isJavaIdentPart(source[i]) {
				i++
			}
			tokens = append(tokens, source[start:i])
			continue
		}
		if source[i] >= '0' && source[i] <= '9' {
			start := i
			i++
			for i < len(source) && ((source[i] >= '0' && source[i] <= '9') || source[i] == '.' || source[i] >= 'a' && source[i] <= 'f' || source[i] >= 'A' && source[i] <= 'F') {
				i++
			}
			tokens = append(tokens, source[start:i])
			continue
		}
		if i+1 < len(source) && slices.Contains([]string{"==", "!=", "<=", ">=", "&&", "||", "++", "--", "->", "::"}, source[i:i+2]) {
			tokens = append(tokens, source[i:i+2])
			i += 2
			continue
		}
		tokens = append(tokens, source[i:i+1])
		i++
	}
	hash := sha256.Sum256([]byte(strings.Join(tokens, "\x1f")))
	return fmt.Sprintf("sha256:%x", hash[:])
}

func isJavaIdentStart(value byte) bool {
	return value == '_' || value == '$' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

func isJavaIdentPart(value byte) bool {
	return isJavaIdentStart(value) || value >= '0' && value <= '9'
}

func maskJavaNonCode(source string) (string, error) {
	result := []byte(source)
	for i := 0; i < len(result); {
		if result[i] == '/' && i+1 < len(result) && result[i+1] == '/' {
			for i < len(result) && result[i] != '\n' && result[i] != '\r' {
				result[i] = ' '
				i++
			}
			continue
		}
		if result[i] == '/' && i+1 < len(result) && result[i+1] == '*' {
			start := i
			i += 2
			for i+1 < len(result) && !(result[i] == '*' && result[i+1] == '/') {
				i++
			}
			if i+1 >= len(result) {
				return "", fmt.Errorf("unterminated comment")
			}
			i += 2
			maskBytes(result, start, i)
			continue
		}
		quote := result[i]
		textBlock := quote == '"' && i+2 < len(result) && result[i+1] == '"' && result[i+2] == '"'
		if quote == '"' || quote == '\'' {
			start := i
			delimiter := 1
			if textBlock {
				delimiter = 3
			}
			i += delimiter
			closed := false
			for i < len(result) {
				if result[i] == '\\' {
					i += 2
					continue
				}
				if i+delimiter <= len(result) && allQuoteBytes(result[i:i+delimiter], quote) {
					i += delimiter
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", fmt.Errorf("unterminated Java literal")
			}
			maskBytes(result, start, i)
			result[start] = 'L'
			continue
		}
		i++
	}
	return string(result), nil
}

func maskBytes(values []byte, start, end int) {
	for i := start; i < end; i++ {
		if values[i] != '\n' && values[i] != '\r' {
			values[i] = ' '
		}
	}
}

func allQuoteBytes(values []byte, quote byte) bool {
	for _, value := range values {
		if value != quote {
			return false
		}
	}
	return true
}

func matchingJavaBrace(source string, opening int) int {
	if opening < 0 || opening >= len(source) || source[opening] != '{' {
		return -1
	}
	depth := 1
	for i := opening + 1; i < len(source); i++ {
		switch source[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

func javaTestBodyOpening(source string, start int) int {
	parens, brackets, nested := 0, 0, 0
	for i := start; i < len(source); i++ {
		switch source[i] {
		case '(':
			parens++
		case ')':
			if parens > 0 {
				parens--
			}
		case '[':
			brackets++
		case ']':
			if brackets > 0 {
				brackets--
			}
		case '{':
			if parens == 0 && brackets == 0 && nested == 0 {
				return i
			}
			nested++
		case '}':
			if nested > 0 {
				nested--
			}
		}
	}
	return -1
}

func stripJavaAnnotations(signature string) string {
	for _, match := range javaAnnotRE.FindAllStringIndex(signature, -1) {
		start, end := match[0], match[1]
		for end < len(signature) && unicode.IsSpace(rune(signature[end])) {
			end++
		}
		if end < len(signature) && signature[end] == '(' {
			_, callEnd := javaCallArguments(signature, end)
			if callEnd < 0 {
				continue
			}
			end = callEnd
		}
		masked := []byte(signature)
		for i := start; i < end; i++ {
			if masked[i] != '\n' && masked[i] != '\r' {
				masked[i] = ' '
			}
		}
		signature = string(masked)
	}
	return signature
}

func javaCallArguments(source string, opening int) (string, int) {
	if opening < 0 || opening >= len(source) || source[opening] != '(' {
		return "", -1
	}
	depth := 1
	for i := opening + 1; i < len(source); i++ {
		switch source[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return source[opening+1 : i], i + 1
			}
		}
	}
	return "", -1
}

func splitJavaArgs(args string) []string {
	code, err := maskJavaNonCode(args)
	if err != nil {
		return nil
	}
	var result []string
	start, parens, braces, brackets := 0, 0, 0, 0
	for i, char := range code {
		switch char {
		case '(':
			parens++
		case ')':
			parens--
		case '{':
			braces++
		case '}':
			braces--
		case '[':
			brackets++
		case ']':
			brackets--
		case ',':
			if parens == 0 && braces == 0 && brackets == 0 {
				result = append(result, strings.TrimSpace(args[start:i]))
				start = i + 1
			}
		}
	}
	if strings.TrimSpace(args[start:]) != "" {
		result = append(result, strings.TrimSpace(args[start:]))
	}
	return result
}

func trivialJavaCall(name, args string) bool {
	values := splitJavaArgs(args)
	code, err := maskJavaNonCode(args)
	if err != nil {
		return false
	}
	maskedValues := splitJavaArgs(code)
	method := strings.ToLower(name)
	switch {
	case strings.HasSuffix(method, "asserttrue"), strings.HasSuffix(method, "assertfalse"):
		return len(maskedValues) > 0 && (maskedValues[len(maskedValues)-1] == "true" || maskedValues[len(maskedValues)-1] == "false")
	case strings.HasSuffix(method, "assertequals"), strings.HasSuffix(method, "assertnotequals"):
		return len(values) >= 2 && javaFingerprint(values[len(values)-2]) == javaFingerprint(values[len(values)-1])
	case strings.HasSuffix(method, "assertnull"), strings.HasSuffix(method, "assertnotnull"):
		return len(maskedValues) > 0 && isJavaLiteral(maskedValues[len(maskedValues)-1])
	case strings.HasSuffix(method, "assertthat"):
		return len(maskedValues) > 0 && isJavaLiteral(maskedValues[0])
	}
	return false
}

func strongJavaCall(name, args string) bool {
	method := strings.ToLower(name)
	if strings.HasSuffix(method, "assertequals") || strings.HasSuffix(method, "assertnotequals") || strings.HasSuffix(method, "assertarrayequals") || strings.HasSuffix(method, "assertthrows") || strings.HasSuffix(method, "assertdoesnotthrow") || strings.HasSuffix(method, "assertin") || strings.HasSuffix(method, "assertnotin") {
		return true
	}
	if strings.HasSuffix(method, "asserttrue") || strings.HasSuffix(method, "assertfalse") {
		lower := strings.ToLower(args)
		if strings.Contains(lower, "== null") || strings.Contains(lower, "!= null") || strings.Contains(lower, "null ==") || strings.Contains(lower, "null !=") {
			return false
		}
		return strings.ContainsAny(args, "<>=") || strings.Contains(args, ".equals(") || regexp.MustCompile(`\b(?:is|has|contains|can)[A-Z][A-Za-z0-9_$]*\s*\(`).MatchString(args)
	}
	return false
}

func javaAssertJChain(source string, after int) (int, bool) {
	terminal := false
	for after < len(source) {
		suffix := source[after:]
		match := javaFluentCallRE.FindStringSubmatchIndex(suffix)
		if len(match) < 4 {
			break
		}
		method := suffix[match[2]:match[3]]
		_, end := javaCallArguments(suffix, match[1]-1)
		if end < 0 {
			return after, false
		}
		lower := strings.ToLower(method)
		if strings.HasPrefix(lower, "is") || strings.HasPrefix(lower, "has") || strings.HasPrefix(lower, "contains") || strings.HasPrefix(lower, "doesnot") || lower == "startswith" || lower == "endswith" || lower == "matches" || lower == "satisfies" {
			terminal = true
		}
		after += end
	}
	return after, terminal
}

func javaAssertCondition(expression string) (string, bool) {
	depth := 0
	for i := 0; i < len(expression); i++ {
		switch expression[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth < 0 {
				return "", false
			}
		case '?':
			if depth == 0 {
				return "", false
			}
		case ':':
			if i+1 < len(expression) && expression[i+1] == ':' {
				i++
				continue
			}
			if depth == 0 {
				return expression[:i], strings.TrimSpace(expression[:i]) != ""
			}
		}
	}
	return expression, depth == 0 && strings.TrimSpace(expression) != ""
}

func trivialJavaStatement(expression string) bool {
	expression = strings.TrimSpace(expression)
	if expression == "true" || expression == "false" {
		return true
	}
	parts := strings.Split(expression, "==")
	return len(parts) == 2 && normalizeJavaExpr(parts[0]) == normalizeJavaExpr(parts[1])
}

func strongJavaStatement(expression string) bool {
	lower := strings.ToLower(expression)
	if strings.Contains(lower, "== null") || strings.Contains(lower, "!= null") || strings.Contains(lower, "null ==") || strings.Contains(lower, "null !=") {
		return false
	}
	return strings.ContainsAny(expression, "<>=") || strings.Contains(expression, ".equals(") || regexp.MustCompile(`\b(?:is|has|contains|can)[A-Z][A-Za-z0-9_$]*\s*\(`).MatchString(expression)
}

func normalizeJavaExpr(value string) string {
	var result strings.Builder
	for i := 0; i < len(value); {
		if value[i] == '\'' || value[i] == '"' {
			start, quote, delimiter := i, value[i], 1
			if strings.HasPrefix(value[i:], `"""`) {
				delimiter = 3
			}
			i += delimiter
			for i < len(value) {
				if value[i] == '\\' {
					i = min(i+2, len(value))
					continue
				}
				if i+delimiter <= len(value) && allQuoteBytes([]byte(value[i:i+delimiter]), quote) {
					i += delimiter
					break
				}
				i++
			}
			result.WriteString(value[start:i])
			continue
		}
		if unicode.IsSpace(rune(value[i])) {
			start := i
			for i < len(value) && unicode.IsSpace(rune(value[i])) {
				i++
			}
			if start > 0 && i < len(value) {
				left, right := value[start-1], value[i]
				if isJavaIdentPart(left) && isJavaIdentPart(right) || strings.ContainsRune("+-<>=!&|*/", rune(left)) && strings.ContainsRune("+-<>=!&|*/", rune(right)) {
					result.WriteByte(' ')
				}
			}
			continue
		}
		result.WriteByte(value[i])
		i++
	}
	return result.String()
}

func isJavaLiteral(value string) bool {
	value = strings.TrimSpace(value)
	if value == "null" || value == "true" || value == "false" || value == "L" {
		return true
	}
	return javaNumberRE.MatchString(value)
}
