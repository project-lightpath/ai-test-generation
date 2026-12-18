package executioncatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/materialization"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
)

func TestApprovedPairCatalogResolvesPinnedExecutionInputs(t *testing.T) {
	store := &catalogArtifactStore{objects: map[string][]byte{}}
	document, request, baseBytes, candidateBytes := newCatalogFixture(t, store)
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := New(t.Context(), raw, artifact.Digest(raw), store, store)
	if err != nil {
		t.Fatalf("load approved catalog: %v", err)
	}
	resolved, err := catalog.ResolvePair(t.Context(), httpapi.Principal{}, request)
	if err != nil || resolved.BaseSpec == nil || resolved.CandidateSpec == nil {
		t.Fatalf("ResolvePair() = %#v, %v", resolved, err)
	}
	base, err := execution.DecodeTaskSpec(resolved.BaseSpec)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := execution.DecodeTaskSpec(resolved.CandidateSpec)
	if err != nil {
		t.Fatal(err)
	}
	if base.TaskSpecID != "demo-task-base" || candidate.TaskSpecID != "demo-task-candidate" ||
		base.Generation.Manifest.URI == "" || base.Generation.Manifest.SizeBytes == 0 || base.Profile.Artifact.SizeBytes == 0 ||
		!strings.HasPrefix(base.Generation.Tests.URI, "s3://demo-artifacts/") {
		t.Fatalf("resolved task artifact references are not canonical: base=%#v candidate=%#v", base, candidate)
	}
	if len(baseBytes) == 0 || len(candidateBytes) == 0 {
		t.Fatal("catalog did not retain task specs")
	}
	if err := catalog.Check(t.Context(), candidate, provider.Identity{Kind: "kubernetes", ID: "test"}); err != nil {
		t.Fatalf("approved task admission: %v", err)
	}
	request.SelectionID = "different-selection"
	if _, err := catalog.ResolvePair(t.Context(), httpapi.Principal{}, request); !errors.Is(err, httpapi.ErrReferenceNotFound) {
		t.Fatalf("unregistered selection resolved: %v", err)
	}
}

func TestApprovedCatalogRequiresPinnedBytesAndGenerationClosure(t *testing.T) {
	store := &catalogArtifactStore{objects: map[string][]byte{}}
	document, _, _, _ := newCatalogFixture(t, store)
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), raw, "sha256:"+strings.Repeat("0", 64), store, store); err == nil {
		t.Fatal("catalog accepted an unpinned digest")
	}
	document.Entries[0].BaseTaskSpecDigest = "sha256:" + strings.Repeat("0", 64)
	changed, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), changed, artifact.Digest(changed), store, store); err == nil {
		t.Fatal("catalog accepted a task spec whose digest differs from its approved binding")
	}
}

func TestEmptyCatalogRequiresExplicitLabAuthorization(t *testing.T) {
	store := &catalogArtifactStore{objects: map[string][]byte{}}
	raw := []byte(`{"version":1,"entries":[]}`)
	digest := artifact.Digest(raw)
	if _, err := New(t.Context(), raw, digest, store, store); err == nil {
		t.Fatal("regular approved catalog accepted an empty entry list")
	}
	catalog, err := NewAllowEmpty(t.Context(), raw, digest, store, store)
	if err != nil {
		t.Fatalf("load explicit empty lab catalog: %v", err)
	}
	if _, err := catalog.ResolvePair(t.Context(), httpapi.Principal{}, httpapi.CreatePairRequest{RunID: "no-pair"}); !errors.Is(err, httpapi.ErrReferenceNotFound) {
		t.Fatalf("empty catalog resolved a direct execution pair: %v", err)
	}
	if err := catalog.Check(t.Context(), execution.TaskSpec{}, provider.Identity{Kind: "kubernetes", ID: "lab"}); err == nil {
		t.Fatal("empty catalog admitted an execution task")
	}
}

type catalogManifest struct {
	Contract                string                          `json:"contract"`
	Version                 string                          `json:"version"`
	GenerationID            string                          `json:"generation_id"`
	RunID                   string                          `json:"run_id"`
	PlanID                  string                          `json:"plan_id"`
	PlanRevision            int                             `json:"plan_revision"`
	PlanArtifactDigest      string                          `json:"plan_artifact_digest"`
	PlanCheckpointID        string                          `json:"plan_checkpoint_id"`
	PlanDecisionID          string                          `json:"plan_decision_id"`
	Base                    execution.Identity              `json:"base"`
	Candidate               execution.Identity              `json:"candidate"`
	PatchDigest             string                          `json:"patch_digest"`
	MaterializedTestDigest  string                          `json:"materialized_test_digest"`
	SubjectMaterializations []catalogSubjectMaterialization `json:"subject_materializations"`
	ChangedFiles            []string                        `json:"changed_files"`
	Status                  string                          `json:"status"`
	Attempts                []catalogGenerationAttempt      `json:"attempts"`
	Artifacts               []execution.Artifact            `json:"artifacts"`
	Handoff                 catalogHandoff                  `json:"materialization_handoff"`
}

type catalogSubjectMaterialization struct {
	Subject    execution.Identity `json:"subject"`
	TestDigest string             `json:"test_digest"`
}

type catalogGenerationAttempt struct {
	PatchArtifactID        string   `json:"patch_artifact_id"`
	MaterializedArtifactID string   `json:"materialized_artifact_id"`
	BaseArtifactID         string   `json:"base_artifact_id"`
	OutputDigest           string   `json:"output_digest"`
	ChangedFiles           []string `json:"changed_files"`
	Status                 string   `json:"status"`
}

type catalogHandoff struct {
	Status                 string                          `json:"status"`
	GenerationID           string                          `json:"generation_id"`
	RunID                  string                          `json:"run_id"`
	PlanID                 string                          `json:"plan_id"`
	PlanRevision           int                             `json:"plan_revision"`
	PlanArtifactDigest     string                          `json:"plan_artifact_digest"`
	PlanCheckpointID       string                          `json:"plan_checkpoint_id"`
	PlanDecisionID         string                          `json:"plan_decision_id"`
	Subjects               []catalogSubjectMaterialization `json:"subjects"`
	AllowedPaths           []string                        `json:"allowed_paths"`
	ChangedFiles           []string                        `json:"changed_files"`
	PatchDigest            string                          `json:"patch_digest"`
	MaterializedTestDigest string                          `json:"materialized_test_digest"`
	PatchArtifactID        string                          `json:"patch_artifact_id"`
	MaterializedArtifactID string                          `json:"materialized_artifact_id"`
	BaseArtifactID         string                          `json:"base_artifact_id"`
}

func newCatalogFixture(t *testing.T, store *catalogArtifactStore) (catalogDocument, httpapi.CreatePairRequest, []byte, []byte) {
	t.Helper()
	identity := execution.Identity{Kind: "source-tree", ID: "spring-tree", Version: "1", Digest: testDigest('1')}
	source := execution.Source{Identity: execution.Identity{Kind: "git-commit", ID: strings.Repeat("a", 40), Digest: testDigest('2')},
		Locator: "https://github.com/example/spring-fixture"}
	return buildCatalogFixture(t, store, execution.Subject{Source: source, Identity: identity}, fixtureProfile(source.Locator),
		"src/test/java/com/example/SmokeTest.java", "package com.example;\nimport org.junit.jupiter.api.Test;\nimport static org.junit.jupiter.api.Assertions.assertTrue;\nclass SmokeTest {\n@Test void reportsHealthy() { assertTrue(true); }\n}\n",
		"com.example.SmokeTest#reportsHealthy", time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC))
}

func buildCatalogFixture(t *testing.T, store *catalogArtifactStore, subject execution.Subject, profile execution.ExecutionProfile, path, content, testID string, created time.Time) (catalogDocument, httpapi.CreatePairRequest, []byte, []byte) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	patch := fmt.Appendf(nil, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n+%s\n", path, path, path, len(lines), strings.Join(lines, "\n+"))
	files := map[string]string{path: content}
	tests, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	baseFiles := []byte("{}")
	patchRef := store.put("patch", "text/x-diff", patch)
	testsRef := store.put("tests", "application/vnd.atg.materialized-tests+json", tests)
	baseRef := store.put("base-files", "application/vnd.atg.base-files+json", baseFiles)
	changedFiles, allowedPaths := []string{path}, []string{"src/test/java/"}
	patchDigest, testsDigest := patchRef.Digest, testsRef.Digest
	subjects := []catalogSubjectMaterialization{{Subject: subject.Identity, TestDigest: testsDigest}, {Subject: subject.Identity, TestDigest: testsDigest}}
	planDigest := testDigest('3')
	manifest := catalogManifest{
		Contract: "atg.generation", Version: "1.0", GenerationID: "demo-generation", RunID: "demo-run",
		PlanID: "demo-plan", PlanRevision: 1, PlanArtifactDigest: planDigest, PlanCheckpointID: "plan-checkpoint", PlanDecisionID: "plan-decision",
		Base: subject.Identity, Candidate: subject.Identity, PatchDigest: patchDigest, MaterializedTestDigest: testsDigest,
		SubjectMaterializations: subjects, ChangedFiles: changedFiles, Status: "verified",
		Attempts: []catalogGenerationAttempt{{PatchArtifactID: patchRef.ArtifactID, MaterializedArtifactID: testsRef.ArtifactID,
			BaseArtifactID: baseRef.ArtifactID, OutputDigest: patchDigest, ChangedFiles: changedFiles, Status: "verified"}},
		Artifacts: []execution.Artifact{patchRef, testsRef, baseRef},
		Handoff: catalogHandoff{
			Status: "ready", GenerationID: "demo-generation", RunID: "demo-run", PlanID: "demo-plan", PlanRevision: 1,
			PlanArtifactDigest: planDigest, PlanCheckpointID: "plan-checkpoint", PlanDecisionID: "plan-decision",
			Subjects: subjects, AllowedPaths: allowedPaths, ChangedFiles: changedFiles, PatchDigest: patchDigest,
			MaterializedTestDigest: testsDigest, PatchArtifactID: patchRef.ArtifactID, MaterializedArtifactID: testsRef.ArtifactID, BaseArtifactID: baseRef.ArtifactID,
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestRef := store.put("manifest", "application/vnd.atg.generation+json", manifestBytes)
	profileBytes, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	profileRef := store.put("profile", "application/vnd.atg.execution-profile+json", profileBytes)
	reviewer := execution.Reviewer{Identity: execution.Identity{Kind: "test-fixture", ID: "catalog-fixture-reviewer"}, Role: "test-reviewer", AuthorizationRef: "catalog-fixture-authorization"}
	makeSpec := func(id, role string) execution.TaskSpec {
		return execution.TaskSpec{
			Contract: "atg.execution_task_spec", Version: "1.0", TaskSpecID: id, RunID: "demo-run", ExpectedRunRevision: 1,
			PairID: "demo-pair", GenerationID: "demo-generation", SubjectRole: role, ComparisonMode: "same_subject_control",
			Subject:         subject,
			Generation:      execution.GenerationRefs{Manifest: manifestRef, Patch: patchRef, Tests: testsRef},
			CodeApproval:    execution.CodeApproval{CheckpointID: "code-checkpoint", DecisionID: "code-decision", Reviewer: reviewer, ReviewedGenerationDigest: manifestRef.Digest},
			Profile:         execution.ProfileRef{ProfileID: profile.ProfileID, ProfileVersion: profile.ProfileVersion, Artifact: profileRef},
			ProfileApproval: execution.ProfileApproval{DecisionID: "profile-decision", Reviewer: reviewer, ApprovedProfileDigest: profileRef.Digest},
			ExpectedTestIDs: []string{testID},
			RetryPolicy:     execution.RetryPolicy{PolicyID: "demo-retry", MaxAttempts: 1, DeadlineAt: created.Add(24 * time.Hour).Format(time.RFC3339)},
			CreatedAt:       created.Format(time.RFC3339),
		}
	}
	base, candidate := makeSpec("demo-task-base", "base"), makeSpec("demo-task-candidate", "candidate")
	baseBytes, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	candidateBytes, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	entry := catalogEntryJSON{
		RunID: "demo-run", ExpectedRunRevision: 1, GenerationID: "demo-generation", ProfileID: profile.ProfileID,
		ProfileVersion: profile.ProfileVersion, SelectionID: "demo-selection", ComparisonMode: "same_subject_control",
		BaseTaskSpec: baseBytes, BaseTaskSpecDigest: artifact.Digest(baseBytes), CandidateTaskSpec: candidateBytes,
		CandidateTaskSpecDigest: artifact.Digest(candidateBytes),
	}
	return catalogDocument{Version: 1, Entries: []catalogEntryJSON{entry}}, httpapi.CreatePairRequest{
		Contract: "atg.execution_pair_request", Version: "1.0",
		RunID: "demo-run", ExpectedRunRevision: 1, GenerationID: "demo-generation", ProfileID: profile.ProfileID,
		ProfileVersion: profile.ProfileVersion, SelectionID: "demo-selection", ComparisonMode: "same_subject_control",
	}, baseBytes, candidateBytes
}

func fixtureProfile(repository string) execution.ExecutionProfile {
	return execution.ExecutionProfile{
		Contract: "atg.execution_profile", Version: "1.0", ProfileID: "demo-spring-profile", ProfileVersion: "1.0.0",
		Application:  execution.Identity{Kind: "application", ID: "spring-fixture", Version: "1"},
		SourcePolicy: execution.ProfileSourcePolicy{Repository: repository, RevisionPolicy: "immutable", AllowedSourceRoots: []string{"src/main", "src/test"}},
		Target: execution.ProfileTarget{Language: "java", Framework: "spring-boot", FrameworkVersion: "3.3.0",
			Runtime: execution.Identity{Kind: "jdk", ID: "jdk", Version: "17"}, BuildTool: execution.Identity{Kind: "maven", ID: "maven", Version: "3.9.11"}},
		WorkerImage: execution.Identity{Kind: "oci-image", ID: "fixture-maven", Version: "1", Digest: "sha256:" + strings.Repeat("c", 64)},
		Commands: []execution.ProfileCommand{{CommandID: "unit-tests", Phase: "test", Argv: []string{"mvn", "-o", "-B", "-ntp", "-Dtest=SmokeTest", "-Dsurefire.failIfNoSpecifiedTests=true", "clean", "test"},
			WorkingDirectory: "workspace", TimeoutSeconds: 300}},
		TestSelection:    execution.ProfileTestSelection{CommandID: "unit-tests", Selector: "SmokeTest", ReportMediaType: report.JUnitMediaType, MinimumTestCount: 1},
		Limits:           execution.ProfileLimits{WallTimeoutSeconds: 600, CPUMillis: 2000, MemoryBytes: 1 << 30, MaxPIDs: 128, MaxOutputBytes: 1 << 20, MaxArtifactBytes: materialization.MaxJSONBytes},
		NetworkPolicy:    execution.ProfileNetworkPolicy{Mode: "disabled", AllowedHosts: []string{}},
		CredentialPolicy: execution.ProfileCredentialPolicy{WorkloadCredentials: "none", AcquisitionCredentialRefs: []string{}},
	}
}

type catalogArtifactStore struct {
	objects map[string][]byte
}

func (s *catalogArtifactStore) put(id, mediaType string, content []byte) execution.Artifact {
	digest := artifact.Digest(content)
	s.objects[digest] = append([]byte(nil), content...)
	return execution.Artifact{ArtifactID: id, MediaType: mediaType, Digest: digest, SizeBytes: int64(len(content))}
}

func (s *catalogArtifactStore) Put(_ context.Context, content []byte) (artifact.Ref, error) {
	digest := artifact.Digest(content)
	s.objects[digest] = append([]byte(nil), content...)
	return artifact.Ref{Digest: digest, SizeBytes: int64(len(content))}, nil
}

func (s *catalogArtifactStore) Get(_ context.Context, digest string, maxBytes int64) ([]byte, error) {
	content, ok := s.objects[digest]
	if !ok {
		return nil, errors.New("catalog artifact is missing")
	}
	if int64(len(content)) > maxBytes {
		return nil, artifact.ErrTooLarge
	}
	return append([]byte(nil), content...), nil
}

func (s *catalogArtifactStore) Publish(_ context.Context, mediaType string, content []byte) (artifact.Reference, error) {
	return s.Resolve(mediaType, artifact.Digest(content), int64(len(content)))
}

func (s *catalogArtifactStore) Resolve(mediaType, digest string, size int64) (artifact.Reference, error) {
	content, ok := s.objects[digest]
	if !ok || size != int64(len(content)) {
		return artifact.Reference{}, errors.New("catalog artifact reference is invalid")
	}
	return artifact.Reference{URI: fmt.Sprintf("s3://demo-artifacts/sha256/%s/%s", digest[7:9], digest[9:]), Digest: digest, MediaType: mediaType, SizeBytes: size}, nil
}

func testDigest(character byte) string { return "sha256:" + strings.Repeat(string(character), 64) }
