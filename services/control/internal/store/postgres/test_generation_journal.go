package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type testGenerationJournalEvent struct {
	RunID            string
	EventID          string
	ExpectedRevision int64
	Revision         int64
	Type             string
	PayloadDigest    string
	Payload          []byte
	OccurredAt       time.Time
}

// RebuildTestGenerationRun verifies and replays the durable event journal,
// then compares its result with the retained snapshot in one consistent read.
func (s *Store) RebuildTestGenerationRun(ctx context.Context, runID string) (testgenflow.Run, error) {
	if s == nil || s.db == nil {
		return testgenflow.Run{}, fmt.Errorf("test-generation run store is unavailable")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return testgenflow.Run{}, fmt.Errorf("begin test-generation journal verification: %w", err)
	}
	defer tx.Rollback()

	snapshot, err := scanTestGenerationRun(tx.QueryRowContext(ctx, testGenerationRunSelect+` WHERE run_id = $1`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return testgenflow.Run{}, testgenflow.ErrRunNotFound
	}
	if err != nil {
		return testgenflow.Run{}, fmt.Errorf("read test-generation snapshot for journal verification: %w", err)
	}
	events, err := readTestGenerationJournal(ctx, tx, runID)
	if err != nil {
		return testgenflow.Run{}, err
	}
	rebuilt, err := replayTestGenerationJournal(runID, events)
	if err != nil {
		return testgenflow.Run{}, err
	}
	snapshotBytes, snapshotErr := json.Marshal(snapshot)
	rebuiltBytes, rebuiltErr := json.Marshal(rebuilt)
	if snapshotErr != nil || rebuiltErr != nil || !bytes.Equal(snapshotBytes, rebuiltBytes) {
		return testgenflow.Run{}, fmt.Errorf("%w: replayed journal differs from retained snapshot", testgenflow.ErrRunCorrupt)
	}
	if err := tx.Commit(); err != nil {
		return testgenflow.Run{}, fmt.Errorf("finish test-generation journal verification: %w", err)
	}
	return rebuilt, nil
}

func readTestGenerationJournal(ctx context.Context, tx *sql.Tx, runID string) ([]testGenerationJournalEvent, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT run_id, event_id, expected_revision, revision, event_type,
		       payload_digest, payload_bytes, occurred_at
		FROM development_test_generation_run_events
		WHERE run_id = $1
		ORDER BY revision`, runID)
	if err != nil {
		return nil, fmt.Errorf("read test-generation event journal: %w", err)
	}
	defer rows.Close()
	var events []testGenerationJournalEvent
	for rows.Next() {
		var event testGenerationJournalEvent
		if err := rows.Scan(&event.RunID, &event.EventID, &event.ExpectedRevision, &event.Revision,
			&event.Type, &event.PayloadDigest, &event.Payload, &event.OccurredAt); err != nil {
			return nil, fmt.Errorf("scan test-generation event journal: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate test-generation event journal: %w", err)
	}
	return events, nil
}

func replayTestGenerationJournal(runID string, events []testGenerationJournalEvent) (testgenflow.Run, error) {
	corrupt := func(reason string) (testgenflow.Run, error) {
		return testgenflow.Run{}, fmt.Errorf("%w: %s", testgenflow.ErrRunCorrupt, reason)
	}
	if runID == "" || len(events) == 0 {
		return corrupt("event journal is empty or has no run identity")
	}
	var run testgenflow.Run
	for index, record := range events {
		if record.RunID != runID || record.EventID == "" || record.Revision != int64(index+1) ||
			record.ExpectedRevision != int64(index) || testGenerationStateDigest(record.Payload) != record.PayloadDigest {
			return corrupt("event identity, revision, or payload digest is inconsistent")
		}
		if index == 0 {
			if record.Type != "run_created" || record.ExpectedRevision != 0 || record.Revision != 1 {
				return corrupt("journal does not begin with the run creation record")
			}
			if err := decodeJournalJSON(record.Payload, &run); err != nil || run.Validate() != nil ||
				run.RunID != runID || run.Revision != 1 || run.Status != testgenflow.StatusQueued ||
				run.Stage != testgenflow.StageSource || !run.CreatedAt.Equal(record.OccurredAt) || !run.UpdatedAt.Equal(record.OccurredAt) {
				return corrupt("run creation record is invalid")
			}
			continue
		}
		var event testgenflow.Event
		if err := decodeJournalJSON(record.Payload, &event); err != nil || event.ID != record.EventID ||
			string(event.Type) != record.Type || event.ExpectedRevision != record.ExpectedRevision ||
			!event.OccurredAt.UTC().Truncate(time.Microsecond).Equal(record.OccurredAt.UTC().Truncate(time.Microsecond)) {
			return corrupt("event payload does not match its journal index")
		}
		next, err := run.Apply(event)
		if err != nil || next.Revision != record.Revision {
			return corrupt("event cannot be applied to the preceding revision")
		}
		run = next
	}
	return run, nil
}

func decodeJournalJSON(payload []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("trailing JSON data")
	}
	return nil
}
