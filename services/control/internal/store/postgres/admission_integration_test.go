package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/admission"
)

func TestCanonicalAdmissionPersistenceConcurrencyReplayAndRestart(t *testing.T) {
	store := integrationStore(t)
	now := time.Now().UTC().UnixNano()
	key, runID, requestID := fmt.Sprintf("admission-%d", now), fmt.Sprintf("run-%d", now), fmt.Sprintf("request-%d", now)
	digest := "sha256:" + fmt.Sprintf("%064x", now)
	request := admission.Request{
		Contract: "atg.request", Version: "1.0", RequestID: requestID, RunID: runID,
		SubmittedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Source:      admission.Source{Identity: admission.Identity{Kind: "source", ID: "source-1"}, Locator: "source-ref"},
		Repository:  admission.Identity{Kind: "repository", ID: "repo-1"}, RequestedBy: "user-1", Mode: "analyze",
		TenantID: "tenant-1", AuthorizationRef: "auth-1",
	}
	requestJSON, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	identities := admission.Identities{Tenant: &admission.Identity{Kind: "tenant", ID: "tenant-1"}, Authorization: &admission.Identity{Kind: "authorization", ID: "auth-1"}}
	result := admission.Result{Contract: "atg.run_admission", Version: "1.0", AdmissionID: "admission-" + requestID,
		RequestID: requestID, RunID: runID, EvaluatedAt: time.Now().UTC().Format(time.RFC3339Nano), Status: "blocked", RequestDigest: digest,
		Reason: "required source check not run", Checks: []admission.Check{{Name: "source", RequiredCheck: true, Status: "not_run"}}, Identities: identities}
	terminal := &admission.Terminal{Contract: "atg.run_terminal", Version: "1.0", TerminalID: "terminal-" + result.AdmissionID,
		RequestID: requestID, RunID: runID, AdmissionID: result.AdmissionID, Status: "blocked", Reason: result.Reason,
		RequestDigest: digest, Checks: result.Checks, Identities: identities}
	event := admission.Event{Contract: "atg.run_event", Version: "1.0", EventID: result.AdmissionID + "-event", RunID: runID,
		EventType: "admission_blocked", ExpectedRevision: 0, OccurredAt: result.EvaluatedAt, Reason: result.Reason}
	t.Cleanup(func() {
		if _, err := store.db.ExecContext(context.Background(), `DELETE FROM atg_canonical_admissions WHERE idempotency_key = $1`, key); err != nil {
			t.Errorf("delete admission test row: %v", err)
		}
	})

	const workers = 12
	var created atomic.Int32
	var failures atomic.Int32
	var group sync.WaitGroup
	for i := 0; i < workers; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			stored, fresh, err := store.RecordAdmission(context.Background(), key, digest, requestJSON, result, terminal, event)
			if err != nil || stored.AdmissionID != result.AdmissionID {
				failures.Add(1)
				return
			}
			if fresh {
				created.Add(1)
			}
		}()
	}
	group.Wait()
	if failures.Load() != 0 || created.Load() != 1 {
		t.Fatalf("concurrent persistence failures/creations = %d/%d", failures.Load(), created.Load())
	}
	changedDigest := "sha256:" + fmt.Sprintf("%064x", now+1)
	changedRequest := request
	changedRequest.Source.Locator = "changed-source-ref"
	changedRequestJSON, err := json.Marshal(changedRequest)
	if err != nil {
		t.Fatal(err)
	}
	changedResult, changedTerminal := result, *terminal
	changedResult.RequestDigest, changedTerminal.RequestDigest = changedDigest, changedDigest
	if _, _, err := store.RecordAdmission(context.Background(), key, changedDigest, changedRequestJSON, changedResult, &changedTerminal, event); !errors.Is(err, admission.ErrIdempotencyConflict) {
		t.Fatalf("changed digest conflict = %v", err)
	}
	if _, _, err := store.RecordAdmission(context.Background(), key+"-other", changedDigest, changedRequestJSON, changedResult, &changedTerminal, event); !errors.Is(err, admission.ErrIdempotencyConflict) {
		t.Fatalf("reused request ID conflict = %v", err)
	}

	restarted, err := Open(context.Background(), os.Getenv("ATG_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer restarted.Close()
	prior, found, err := restarted.GetAdmission(context.Background(), key)
	if err != nil || !found || prior.AdmissionID != result.AdmissionID {
		t.Fatalf("replayed admission after restart = %#v, found=%v, err=%v", prior, found, err)
	}
	var requestJSONAfterRestart, terminalJSON, eventJSON []byte
	if err := restarted.db.QueryRowContext(context.Background(), `SELECT request_json, terminal_json, event_json FROM atg_canonical_admissions WHERE idempotency_key=$1`, key).Scan(&requestJSONAfterRestart, &terminalJSON, &eventJSON); err != nil {
		t.Fatalf("load atomic terminal and event: %v", err)
	}
	var persistedRequest admission.Request
	if err := json.Unmarshal(requestJSONAfterRestart, &persistedRequest); err != nil {
		t.Fatal(err)
	}
	if persistedRequest.TenantID != "tenant-1" || persistedRequest.AuthorizationRef != "auth-1" || len(terminalJSON) == 0 || len(eventJSON) == 0 {
		t.Fatalf("durable normalized request/terminal/event missing: %#v / %s / %s", persistedRequest, terminalJSON, eventJSON)
	}
}
