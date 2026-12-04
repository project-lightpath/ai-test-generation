package javajunit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestBuildRepairFeedbackBindsProfilePairAndCandidate(t *testing.T) {
	store, err := artifact.NewFileStore(t.TempDir(), 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	put := func(value any) string {
		t.Helper()
		var body []byte
		if raw, ok := value.([]byte); ok {
			body = raw
		} else {
			body, err = json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
		}
		ref, putErr := store.Put(context.Background(), body)
		if putErr != nil {
			t.Fatal(putErr)
		}
		return ref.Digest
	}
	profileDigest := artifact.Digest([]byte("profile"))
	baseCommit, candidateCommit := strings.Repeat("a", 40), strings.Repeat("b", 40)
	testArtifact := localworker.TestArtifact{
		SchemaVersion: "1", ExpectedTestIDs: []string{"org.example.ServiceTest#coversBehavior"},
		Files: []localworker.TestFile{{Path: "src/test/java/org/example/ServiceTest.java", Content: "package org.example; class ServiceTest { void coversBehavior() {} }\n"}},
	}
	testDigest := put(testArtifact)
	logRef := put([]byte("base subject command log tail"))
	baseEvidence := localworker.Evidence{
		SchemaVersion: "1", Subject: "base", SourceCommit: baseCommit, ProfileDigest: profileDigest,
		TestArtifactDigest: testDigest, Phase: "focused_tests", Succeeded: true,
		Artifacts: map[string]string{"command.log": logRef},
	}
	candidateEvidence := localworker.Evidence{
		SchemaVersion: "1", Subject: "candidate", SourceCommit: candidateCommit, ProfileDigest: profileDigest,
		TestArtifactDigest: testDigest, Phase: "focused_tests", Succeeded: true,
	}
	baseRef, candidateRef := put(baseEvidence), put(candidateEvidence)
	pair := localworker.PairEvidence{
		SchemaVersion: "1", Phase: "focused_tests", RunID: "run-1", ProfileDigest: profileDigest,
		TestArtifactDigest: testDigest, Succeeded: true,
		Subjects: []localworker.SubjectOutcome{
			{Subject: "base", Commit: baseCommit, Succeeded: true, EvidenceRef: baseRef},
			{Subject: "candidate", Commit: candidateCommit, Succeeded: true, EvidenceRef: candidateRef},
		},
	}
	pairRef := put(pair)
	run := testgenflow.Run{
		RunID: "run-1", Request: testgenflow.Request{ProfileDigest: profileDigest}, ResolvedCommit: baseCommit,
		Attempts: []testgenflow.GenerationAttempt{{
			Number: 1, Status: testgenflow.AttemptFailed, TestArtifactDigest: testDigest,
			FocusedTestEvidenceRef: pairRef, LastError: "differential did not match the approved oracle",
		}},
	}
	feedback, err := (Adapter{}).BuildRepairFeedback(context.Background(), run, testgenflow.WorkRequest{Attempt: 2}, store, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"did not satisfy the approved oracle", "base@" + baseCommit + ": passed", "candidate@" + candidateCommit + ": passed", testDigest, pairRef, "base subject command log tail"} {
		if !strings.Contains(feedback, want) {
			t.Fatalf("repair feedback lost %q: %s", want, feedback)
		}
	}
	pair.Subjects[0].Commit = candidateCommit
	badPairRef := put(pair)
	run.Attempts[0].FocusedTestEvidenceRef = badPairRef
	if _, err := (Adapter{}).BuildRepairFeedback(context.Background(), run, testgenflow.WorkRequest{Attempt: 2}, store, 1<<20); err == nil {
		t.Fatal("repair feedback accepted a base observation for a different commit")
	}
}
