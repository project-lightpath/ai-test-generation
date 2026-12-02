package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
)

func TestPostgresAuthorizationAuditPersistsRequestsAndReturnsWriteErrors(t *testing.T) {
	writer := integrationStore(t)
	reader := integrationStore(t)
	ctx := context.Background()
	event := AuthorizationAuditEvent{
		Identity: execution.Identity{
			Kind: "person", ID: "local-reviewer", Version: "1", Digest: execution.DigestTaskSpec([]byte("reviewer identity")),
		},
		Role: "execution-reviewer", AuthorizationRef: "local-policy-v1", Permission: "execution_pair:quality:evaluate",
		Resource: testID(t, "audit-pair"), IdempotencyKey: "quality-request-1", RequestDigest: execution.DigestTaskSpec([]byte("quality request")),
		AuthorizedAt: time.Date(2026, time.December, 2, 10, 20, 30, 123456000, time.UTC),
	}
	t.Cleanup(func() {
		if _, err := reader.db.ExecContext(ctx, `DELETE FROM execution_authorization_audit WHERE resource = $1`, event.Resource); err != nil {
			t.Errorf("delete authorization audit records: %v", err)
		}
	})
	retry := event
	retry.AuthorizedAt = event.AuthorizedAt.Add(time.Second)
	read := retry
	read.Permission = "execution_pair:read"
	read.IdempotencyKey = ""
	read.RequestDigest = ""
	want := []AuthorizationAuditEvent{event, retry, read}
	for _, request := range want {
		if err := writer.RecordAuthorization(ctx, request); err != nil {
			t.Fatalf("record authorization: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close audit writer: %v", err)
	}
	if err := writer.RecordAuthorization(ctx, event); err == nil {
		t.Fatal("audit write with closed database succeeded")
	}

	rows, err := reader.db.QueryContext(ctx, `
		SELECT principal_kind, principal_id, principal_version, principal_digest, principal_role,
			authorization_ref, permission, resource, idempotency_key, request_digest, authorized_at
		FROM execution_authorization_audit WHERE resource = $1 ORDER BY audit_id`, event.Resource)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []AuthorizationAuditEvent
	for rows.Next() {
		var record AuthorizationAuditEvent
		if err := rows.Scan(&record.Identity.Kind, &record.Identity.ID, &record.Identity.Version, &record.Identity.Digest, &record.Role,
			&record.AuthorizationRef, &record.Permission, &record.Resource, &record.IdempotencyKey, &record.RequestDigest, &record.AuthorizedAt); err != nil {
			t.Fatal(err)
		}
		record.AuthorizedAt = record.AuthorizedAt.UTC()
		got = append(got, record)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("audit record count = %d, want %d", len(got), len(want))
	}
	for i, record := range got {
		if record != want[i] {
			t.Errorf("audit record %d = %+v, want %+v", i, record, want[i])
		}
	}
}
