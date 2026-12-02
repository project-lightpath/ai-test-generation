package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
)

// AuthorizationAuditEvent holds authorization metadata, not authentication credentials or request bodies.
type AuthorizationAuditEvent struct {
	Identity         execution.Identity
	Role             string
	AuthorizationRef string
	Permission       string
	Resource         string
	IdempotencyKey   string
	RequestDigest    string
	AuthorizedAt     time.Time
}

// RecordAuthorization appends a record for each authorized request, including retries.
func (s *Store) RecordAuthorization(ctx context.Context, event AuthorizationAuditEvent) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO execution_authorization_audit (
			principal_kind, principal_id, principal_version, principal_digest, principal_role,
			authorization_ref, permission, resource, idempotency_key, request_digest, authorized_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		event.Identity.Kind, event.Identity.ID, event.Identity.Version, event.Identity.Digest, event.Role,
		event.AuthorizationRef, event.Permission, event.Resource, event.IdempotencyKey, event.RequestDigest, event.AuthorizedAt)
	if err != nil {
		return fmt.Errorf("record execution authorization audit: %w", err)
	}
	return nil
}
