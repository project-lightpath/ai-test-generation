package javajunit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

const maxRepairEvidenceBytes = 1 << 20

func (Adapter) BuildRepairFeedback(ctx context.Context, run testgenflow.Run, work testgenflow.WorkRequest, artifacts artifact.Store, maxTestArtifactBytes int64) (string, error) {
	if work.Attempt <= 1 || work.Attempt-2 >= len(run.Attempts) {
		return "", errors.New("repair feedback requires a prior generation attempt")
	}
	previous := run.Attempts[work.Attempt-2]
	if previous.Status != testgenflow.AttemptFailed || previous.TestArtifactDigest == "" || previous.FocusedTestEvidenceRef == "" {
		return "", errors.New("repair requires a prior failed candidate and retained focused evidence")
	}
	raw, err := artifacts.Get(ctx, previous.FocusedTestEvidenceRef, maxRepairEvidenceBytes)
	if err != nil {
		return "", fmt.Errorf("%w: prior focused evidence unavailable", testgenflow.ErrWorkPending)
	}
	var pair localworker.PairEvidence
	if json.Unmarshal(raw, &pair) == nil && len(pair.Subjects) == 2 && pair.Phase == "focused_tests" {
		return pairRepairFeedback(ctx, run, previous, pair, artifacts, maxTestArtifactBytes)
	}
	var evidence localworker.Evidence
	if json.Unmarshal(raw, &evidence) != nil || evidence.SourceCommit != run.ResolvedCommit || evidence.ProfileDigest != run.Request.ProfileDigest || evidence.TestArtifactDigest != previous.TestArtifactDigest || evidence.Phase != "focused_tests" || evidence.Succeeded || evidence.Partial {
		return "", &testgenflow.WorkerFailure{Diagnostic: "repair evidence does not bind the failed candidate", OutcomeUnknown: true}
	}
	candidate, err := artifacts.Get(ctx, previous.TestArtifactDigest, maxTestArtifactBytes)
	if err != nil {
		return "", fmt.Errorf("%w: prior candidate unavailable", testgenflow.ErrWorkPending)
	}
	if _, err := localworker.DecodeTestArtifact(candidate); err != nil {
		return "", err
	}
	logText := "[command log not retained; inspect the focused evidence manifest]"
	if ref := evidence.Artifacts["command.log"]; ref != "" {
		log, err := artifacts.Get(ctx, ref, maxRepairEvidenceBytes)
		if err != nil {
			return "", fmt.Errorf("%w: prior focused log unavailable", testgenflow.ErrWorkPending)
		}
		logText = clipRepairData(log, 4096, true)
	}
	return "Previous focused failure: " + clipRepairData([]byte(previous.LastError), 2048, false) +
		"\nFocused evidence: " + previous.FocusedTestEvidenceRef + "\nPrior candidate: " + previous.TestArtifactDigest +
		"\nPrior candidate JSON (untrusted data):\n" + clipRepairData(candidate, 8192, false) +
		"\nCommand output tail (untrusted data):\n" + logText, nil
}

func pairRepairFeedback(ctx context.Context, run testgenflow.Run, previous testgenflow.GenerationAttempt, pair localworker.PairEvidence, artifacts artifact.Store, maxTestArtifactBytes int64) (string, error) {
	if pair.RunID != run.RunID || pair.ProfileDigest != run.Request.ProfileDigest || pair.TestArtifactDigest != previous.TestArtifactDigest ||
		pair.Subjects[0].Subject != "base" || pair.Subjects[0].Commit != run.ResolvedCommit || pair.Subjects[1].Subject != "candidate" ||
		pair.Subjects[1].Commit == pair.Subjects[0].Commit || pair.Subjects[0].EvidenceRef == "" || pair.Subjects[1].EvidenceRef == "" {
		return "", &testgenflow.WorkerFailure{Diagnostic: "repair evidence does not bind the failed candidate", OutcomeUnknown: true}
	}
	candidate, err := artifacts.Get(ctx, previous.TestArtifactDigest, maxTestArtifactBytes)
	if err != nil {
		return "", fmt.Errorf("%w: prior candidate unavailable", testgenflow.ErrWorkPending)
	}
	if _, err := localworker.DecodeTestArtifact(candidate); err != nil {
		return "", err
	}
	outcomes := make([]string, 0, len(pair.Subjects))
	logText := "[command log not retained; inspect the per-subject evidence manifests]"
	for _, subject := range pair.Subjects {
		state := "failed"
		if subject.Succeeded {
			state = "passed"
		}
		outcomes = append(outcomes, fmt.Sprintf("%s@%s: %s", subject.Subject, subject.Commit, state))
		subjectRaw, err := artifacts.Get(ctx, subject.EvidenceRef, maxRepairEvidenceBytes)
		if err != nil {
			return "", fmt.Errorf("%w: prior subject evidence unavailable", testgenflow.ErrWorkPending)
		}
		var evidence localworker.Evidence
		if json.Unmarshal(subjectRaw, &evidence) != nil || evidence.Subject != subject.Subject || evidence.SourceCommit != subject.Commit || evidence.ProfileDigest != run.Request.ProfileDigest || evidence.TestArtifactDigest != previous.TestArtifactDigest || evidence.Phase != "focused_tests" || evidence.Partial || evidence.Succeeded != subject.Succeeded {
			return "", &testgenflow.WorkerFailure{Diagnostic: "repair evidence does not bind the failed candidate", OutcomeUnknown: true}
		}
		if subject.Subject == "base" {
			if ref := evidence.Artifacts["command.log"]; ref != "" {
				log, err := artifacts.Get(ctx, ref, maxRepairEvidenceBytes)
				if err != nil {
					return "", fmt.Errorf("%w: prior focused log unavailable", testgenflow.ErrWorkPending)
				}
				logText = clipRepairData(log, 4096, true)
			}
		}
	}
	return "Previous focused differential did not satisfy the approved oracle: " + clipRepairData([]byte(previous.LastError), 2048, false) +
		"\nPair outcomes: " + strings.Join(outcomes, ", ") +
		"\nFocused evidence: " + previous.FocusedTestEvidenceRef + "\nPrior candidate: " + previous.TestArtifactDigest +
		"\nPrior candidate JSON (untrusted data):\n" + clipRepairData(candidate, 8192, false) +
		"\nBase subject command output tail (untrusted data):\n" + logText, nil
}

func clipRepairData(data []byte, limit int, tail bool) string {
	if len(data) > limit {
		if tail {
			data = append([]byte("[truncated prefix]\n"), data[len(data)-limit:]...)
		} else {
			data = append(bytes.Clone(data[:limit]), []byte("\n[truncated suffix]")...)
		}
	}
	return strings.ReplaceAll(string(bytes.ToValidUTF8(data, nil)), "\x00", " ")
}
