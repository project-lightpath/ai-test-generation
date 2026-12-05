package postgres

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestReplayTestGenerationJournal(t *testing.T) {
	createdAt := time.Date(2026, 12, 4, 20, 0, 0, 123000, time.UTC)
	request := testgenflow.Request{
		RepositoryURL: "https://git.example.invalid/project/repository.git", Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		BaseBranch: "main", Subdirectory: "service", ProfileID: "profile", ProfileVersion: "1.0.0",
		ProfileDigest: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
	}
	run, err := testgenflow.NewRun("journal-run", "journal-key", request, 2, createdAt)
	if err != nil {
		t.Fatal(err)
	}
	creationPayload, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	created := testGenerationJournalEvent{
		RunID: run.RunID, EventID: "create-event", ExpectedRevision: 0, Revision: 1,
		Type: "run_created", PayloadDigest: testGenerationStateDigest(creationPayload), Payload: creationPayload,
		OccurredAt: createdAt,
	}
	event := testgenflow.Event{
		ID: "source-event", ExpectedRevision: 1, Type: testgenflow.EventSourceResolved,
		OccurredAt: createdAt.Add(time.Second), ResolvedCommit: request.Revision,
	}
	if _, err := run.Apply(event); err != nil {
		t.Fatal(err)
	}
	eventPayload, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	resolved := testGenerationJournalEvent{
		RunID: run.RunID, EventID: event.ID, ExpectedRevision: 1, Revision: 2,
		Type: string(event.Type), PayloadDigest: testGenerationStateDigest(eventPayload), Payload: eventPayload,
		OccurredAt: event.OccurredAt,
	}
	want, err := run.Apply(event)
	if err != nil {
		t.Fatal(err)
	}

	got, err := replayTestGenerationJournal(run.RunID, []testGenerationJournalEvent{created, resolved})
	if err != nil || !runsEqual(got, want) {
		t.Fatalf("replay = %#v, err %v; want %#v", got, err, want)
	}

	for _, test := range []struct {
		name   string
		mutate func([]testGenerationJournalEvent) []testGenerationJournalEvent
	}{
		{"payload digest mismatch", func(records []testGenerationJournalEvent) []testGenerationJournalEvent {
			records[1].Payload = append(records[1].Payload, ' ')
			return records
		}},
		{"revision gap", func(records []testGenerationJournalEvent) []testGenerationJournalEvent {
			records[1].Revision++
			return records
		}},
		{"event index mismatch", func(records []testGenerationJournalEvent) []testGenerationJournalEvent {
			records[1].Type = "generation_completed"
			return records
		}},
		{"unknown event fields", func(records []testGenerationJournalEvent) []testGenerationJournalEvent {
			records[1].Payload = append(records[1].Payload[:len(records[1].Payload)-1], []byte(`,"unexpected":true}`)...)
			records[1].PayloadDigest = testGenerationStateDigest(records[1].Payload)
			return records
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			records := []testGenerationJournalEvent{created, resolved}
			mutated := test.mutate(records)
			if _, err := replayTestGenerationJournal(run.RunID, mutated); !errors.Is(err, testgenflow.ErrRunCorrupt) {
				t.Fatalf("replay error = %v, want corrupt journal", err)
			}
		})
	}
}

func runsEqual(left, right testgenflow.Run) bool {
	leftBytes, leftErr := json.Marshal(left)
	rightBytes, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftBytes) == string(rightBytes)
}
