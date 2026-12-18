package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/adapters/javajunit"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/store/postgres"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type localQualityAccess struct {
	token     string
	store     *postgres.Store
	artifacts artifact.Store
	principal httpapi.Principal
}

var localQualityPrincipal = httpapi.Principal{
	Identity: execution.Identity{Kind: "service", ID: "local-development-operator"},
	Role:     "execution-operator", AuthorizationRef: "local-development-bearer",
}

func (a localQualityAccess) Authenticate(_ context.Context, r *http.Request) (httpapi.Principal, error) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return httpapi.Principal{}, httpapi.ErrUnauthenticated
	}
	value, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(value), []byte(a.token)) != 1 {
		return httpapi.Principal{}, httpapi.ErrUnauthenticated
	}
	principal := a.principal
	if principal == (httpapi.Principal{}) {
		principal = localQualityPrincipal
	}
	return principal, nil
}

func (a localQualityAccess) Authorize(_ context.Context, p httpapi.Principal, permission httpapi.Permission, _ string) error {
	expected := a.principal
	if expected == (httpapi.Principal{}) {
		expected = localQualityPrincipal
	}
	if p != expected || (permission != httpapi.PermissionReadPair && permission != httpapi.PermissionEvaluateQuality) {
		return httpapi.ErrForbidden
	}
	return nil
}

func (a localQualityAccess) RecordAuthorization(ctx context.Context, event httpapi.AuditEvent) error {
	return a.store.RecordAuthorization(ctx, postgres.AuthorizationAuditEvent{
		Identity: event.Principal.Identity, Role: event.Principal.Role, AuthorizationRef: event.Principal.AuthorizationRef,
		Permission: string(event.Permission), Resource: event.Resource, IdempotencyKey: event.IdempotencyKey,
		RequestDigest: event.RequestDigest, AuthorizedAt: event.AuthorizedAt,
	})
}

func (a localQualityAccess) ResolveQualityEvidence(ctx context.Context, _ httpapi.Principal, pair execution.PairRecord, base, candidate execution.TaskRecord) (quality.Evidence, error) {
	run, err := a.store.GetRun(ctx, pair.RunID)
	if errors.Is(err, testgenflow.ErrRunNotFound) {
		return quality.Evidence{}, httpapi.ErrReferenceNotFound
	}
	if err != nil {
		return quality.Evidence{}, err
	}
	// A completed local run is immutable. Do not resolve a mutable snapshot
	// and later commit a decision after its authoritative revision advances.
	if run.Status != testgenflow.StatusCompleted {
		return quality.Evidence{}, execution.ErrResultNotReady
	}
	evidence, err := javajunit.LoadArtifactEvidence(ctx, a.artifacts, run.Revision, base, candidate)
	if err != nil {
		slog.Error("resolve completed-run quality evidence", "run_id", run.RunID, "pair_id", pair.PairID, "error", err)
	}
	if errors.Is(err, javajunit.ErrGenerationProvenance) {
		return quality.Evidence{}, httpapi.ErrReferenceInvalid
	}
	return evidence, err
}

func newLocalQualityAPI(store *postgres.Store, files *artifact.FileStore, token string) *httpapi.ExecutionAPI {
	return newStaticQualityAPI(store, files, token, localQualityPrincipal)
}

func newStaticQualityAPI(store *postgres.Store, artifacts artifact.Store, token string, principal httpapi.Principal) *httpapi.ExecutionAPI {
	access := localQualityAccess{token: token, store: store, artifacts: artifacts, principal: principal}
	return &httpapi.ExecutionAPI{
		Repository: store, QualityRepository: store, Authenticator: access, Authorizer: access,
		QualityResolver: access, QualityAnalyzer: javajunit.Adapter{}, Audit: access,
	}
}
