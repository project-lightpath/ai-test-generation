// Package application composes the ATG control application from injected ports.
package application

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type Repository interface {
	testgenflow.Repository
	Ping(context.Context) error
	ClaimNextTestGenerationRun(context.Context, string, string, time.Duration) (*testgenflow.FlowClaim, error)
	RenewTestGenerationClaim(context.Context, testgenflow.FlowClaim, time.Duration) error
	ReleaseTestGenerationClaim(context.Context, testgenflow.FlowClaim) error
	ApplyClaimedTestGenerationEvent(context.Context, testgenflow.FlowClaim, testgenflow.Event) (testgenflow.Run, error)
	BeginTestGenerationOperation(context.Context, testgenflow.FlowClaim, string, string, string) (testgenflow.Operation, bool, error)
	FinishTestGenerationOperation(context.Context, testgenflow.FlowClaim, string, string, json.RawMessage, string) error
	ListTestGenerationOperations(context.Context, string) ([]testgenflow.Operation, error)
}

type Worker interface {
	testgenflow.SourceProvider
	testgenflow.ArtifactInputProvider
	testgenflow.ExecutionRunner
	Ready(context.Context) error
	CancelRun(context.Context, string) (string, error)
	CleanupRun(context.Context, string) error
	ConfirmOperations(context.Context, string, []string) error
	RunEvidence(context.Context, string) ([]string, error)
}

type Config struct {
	Repository           Repository
	Worker               Worker
	Artifacts            artifact.Store
	API                  httpapi.TestGenerationConfig
	ValidateTestArtifact func([]byte) error
	MaxTestArtifactBytes int64
	PollInterval         time.Duration
	LeaseDuration        time.Duration
	Logger               *slog.Logger
	Generation           GenerationWorker
	GenerationAdapter    GenerationOutputAdapter
	AllowModelCalls      bool
	ReviewTTL            time.Duration
	QualityAPI           *httpapi.ExecutionAPI
	QualityFlow          QualityFlowAdapter
}

type QualityFlowAdapter interface {
	RetainQualityMaterialization(context.Context, testgenflow.WorkRequest, []testgenflow.GenerationReview, string, testgenflow.GenerationResult) (string, error)
	ProjectCompletedQualityPair(context.Context, testgenflow.Run) (execution.PairRecord, error)
}

type Service struct {
	config  Config
	api     *httpapi.TestGenerationAPI
	holder  string
	running atomic.Bool
}

func New(config Config) (*Service, error) {
	if config.Repository == nil || config.Worker == nil || config.Artifacts == nil || config.ValidateTestArtifact == nil {
		return nil, errors.New("control application requires repository, artifact storage, an execution worker, and artifact validation")
	}
	modelMode := config.API.InputMode == testgenflow.InputModeModelGeneration
	if (!modelMode && config.API.InputMode != testgenflow.InputModeArtifactInput) || config.API.CompletionMode != testgenflow.CompletionModePatchOnly {
		return nil, errors.New("control application requires a supported input mode and completion policy")
	}
	if modelMode {
		if !config.AllowModelCalls {
			return nil, agentworker.ErrExternalOperationsDisabled
		}
		if config.Generation == nil || config.GenerationAdapter == nil || config.Generation.OutputAdapterID() != config.GenerationAdapter.AdapterID() || config.Generation.PolicyDigest() != config.API.GenerationPolicyDigest {
			return nil, errors.New("model mode requires a ready digest-bound generation worker")
		}
		if _, ok := config.Repository.(modelGenerationClaims); !ok {
			return nil, errors.New("model mode requires policy-scoped durable claims")
		}
	} else if config.Generation != nil || config.GenerationAdapter != nil || config.AllowModelCalls {
		return nil, errors.New("generation must not be configured for artifact-only mode")
	}
	if config.MaxTestArtifactBytes == 0 {
		config.MaxTestArtifactBytes = 1 << 20
	}
	if config.ReviewTTL == 0 {
		config.ReviewTTL = time.Hour
	}
	if config.ReviewTTL < time.Minute || config.ReviewTTL > 24*time.Hour {
		return nil, errors.New("generation review TTL must be between one minute and one day")
	}
	if config.PollInterval == 0 {
		config.PollInterval = 250 * time.Millisecond
	}
	if config.LeaseDuration == 0 {
		config.LeaseDuration = 15 * time.Second
	}
	if config.PollInterval < 10*time.Millisecond || config.LeaseDuration < 200*time.Millisecond {
		return nil, errors.New("control application polling or lease interval is too short")
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	api := &httpapi.TestGenerationAPI{
		Repository: config.Repository, Config: config.API, Artifacts: config.Artifacts,
		ValidateTestArtifact: config.ValidateTestArtifact, MaxTestArtifactBytes: config.MaxTestArtifactBytes,
		Operations: config.Repository.ListTestGenerationOperations,
	}
	service := &Service{config: config, api: api}
	if modelMode {
		api.ApproveGeneratedCode = service.approveGeneratedCode
		api.ReconcileGeneration = service.reconcileUnknownPlan
		if config.QualityFlow != nil {
			api.ProjectQualityPair = config.QualityFlow.ProjectCompletedQualityPair
			if config.QualityAPI != nil {
				api.Authenticator = config.QualityAPI.Authenticator
				api.Authorizer = config.QualityAPI.Authorizer
				api.Audit = config.QualityAPI.Audit
			}
		}
	}
	if !api.Ready() {
		return nil, errors.New("test-generation API configuration is invalid")
	}
	holder, err := testgenflow.NewRunID()
	if err != nil {
		return nil, err
	}
	service.holder = holder
	return service, nil
}

func (s *Service) Handler() http.Handler {
	return httpapi.NewHandler(httpapi.Dependencies{
		Postgres: true, ArtifactStore: true, Provider: true, Execution: s.config.QualityAPI, ExecutionOptional: true, QualityOptional: true,
		TestGeneration: s.api,
		ApplicationReady: func(ctx context.Context) error {
			if !s.running.Load() {
				return errors.New("control application is not running")
			}
			readyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			return s.Ready(readyCtx)
		},
	})
}

func (s *Service) Running() bool { return s.running.Load() }

func (s *Service) Ready(ctx context.Context) error {
	if err := s.config.Repository.Ping(ctx); err != nil {
		return fmt.Errorf("state repository unavailable: %w", err)
	}
	if err := s.config.Worker.Ready(ctx); err != nil {
		return fmt.Errorf("execution worker unavailable: %w", err)
	}
	if s.config.Generation != nil {
		if !s.config.AllowModelCalls {
			return agentworker.ErrExternalOperationsDisabled
		}
		if err := s.config.Generation.Ready(ctx); err != nil {
			return fmt.Errorf("generation worker unavailable: %w", err)
		}
	}
	canary := []byte("atg-artifact-store-readiness-v1\n")
	ref, err := s.config.Artifacts.Put(ctx, canary)
	if err != nil {
		return err
	}
	actual, err := s.config.Artifacts.Get(ctx, ref.Digest, 1024)
	if err != nil {
		return err
	}
	if !bytes.Equal(actual, canary) {
		return artifact.ErrCorrupt
	}
	return nil
}

// Run owns sequencing only; real workers are reconciled through durable operation
// identities. Stopping this process does not authorize a fresh external attempt.
func (s *Service) Run(ctx context.Context) error {
	if !s.running.CompareAndSwap(false, true) {
		return errors.New("control application driver is already running")
	}
	defer s.running.Store(false)
	ticker := time.NewTicker(s.config.PollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		worked, err := s.DriveOnce(ctx)
		if err != nil && ctx.Err() == nil {
			s.config.Logger.Error("control flow reconciliation failed", "error", err)
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) DriveOnce(ctx context.Context) (bool, error) {
	var claim *testgenflow.FlowClaim
	var err error
	if s.config.API.InputMode == testgenflow.InputModeModelGeneration {
		claim, err = s.config.Repository.(modelGenerationClaims).ClaimNextModelGenerationRun(ctx, s.holder, s.config.API.ProfileDigest, s.config.API.GenerationPolicyDigest, s.config.LeaseDuration)
	} else {
		claim, err = s.config.Repository.ClaimNextTestGenerationRun(ctx, s.holder, s.config.API.ProfileDigest, s.config.LeaseDuration)
	}
	if err != nil || claim == nil {
		return false, err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = s.config.Repository.ReleaseTestGenerationClaim(releaseCtx, *claim)
	}()
	run, err := s.config.Repository.GetRun(ctx, claim.RunID)
	if err != nil {
		return true, err
	}
	if run.Request.InputMode != s.config.API.InputMode || run.Request.CompletionMode != testgenflow.CompletionModePatchOnly || (run.Request.InputMode == testgenflow.InputModeModelGeneration && (run.Request.Generation == nil || run.Request.Generation.PolicyDigest != s.config.API.GenerationPolicyDigest)) {
		return true, errors.New("run policy differs from the configured control application")
	}
	workCtx, cancel := context.WithCancel(ctx)
	heartbeatStop, heartbeatDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(s.config.LeaseDuration / 4)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatStop:
				return
			case <-workCtx.Done():
				return
			case <-ticker.C:
				if err := s.config.Repository.RenewTestGenerationClaim(workCtx, *claim, s.config.LeaseDuration); err != nil {
					cancel()
					return
				}
				latest, err := s.config.Repository.GetRun(workCtx, claim.RunID)
				if err != nil || (latest.Status == testgenflow.StatusCancelRequested && run.Status != testgenflow.StatusCancelRequested) {
					cancel()
					return
				}
			}
		}
	}()
	workers := &operations{service: s, claim: *claim}
	if run.Status == testgenflow.StatusCancelRequested {
		err = workers.cancel(workCtx, run)
	} else {
		coordinator := testgenflow.Coordinator{
			Repository: &claimedRepository{Repository: s.config.Repository, claim: *claim},
			Source:     workers, ArtifactInput: workers, Execution: workers, Publisher: workers,
			Artifacts: s.config.Artifacts,
			Now:       s.now,
		}
		if s.config.Generation != nil {
			coordinator.Generation = workers
		}
		_, err = coordinator.Advance(workCtx, run.RunID)
		// The automatic gate decides while this pass still holds the run
		// claim: a waiting_review run is not claimable afterwards, and the
		// staged worker may return ErrWorkPending after journaling the
		// checkpoint, which must not skip the decision.
		if gateErr := s.decideAutomaticReview(workCtx, *claim, run.RunID); gateErr != nil && (err == nil || errors.Is(err, testgenflow.ErrWorkPending)) {
			err = gateErr
		}
	}
	close(heartbeatStop)
	cancel()
	<-heartbeatDone
	if errors.Is(err, testgenflow.ErrWorkPending) {
		return false, nil
	}
	if errors.Is(err, testgenflow.ErrRevisionConflict) || errors.Is(err, testgenflow.ErrFlowClaimLost) || (errors.Is(err, context.Canceled) && ctx.Err() == nil) {
		return true, nil
	}
	return true, err
}

type claimedRepository struct {
	Repository
	claim testgenflow.FlowClaim
}

// decideAutomaticReview applies the configured automatic review gate to a run
// paused at a checkpoint. Automatic decisions carry full attribution and a
// decision_mode marker so the audit trail distinguishes them from human
// reviews; the decision identity and time derive deterministically from the
// checkpoint so retries replay the same event. Only structurally validated
// stages ever reach a checkpoint, so the gate approves what independent
// validation already admitted.
func (s *Service) decideAutomaticReview(ctx context.Context, claim testgenflow.FlowClaim, runID string) error {
	if s.config.API.ReviewGateMode != "automatic" {
		return nil
	}
	run, err := s.config.Repository.GetRun(ctx, runID)
	if err != nil || run.Status != testgenflow.StatusWaitingReview || run.Checkpoint == nil {
		return err
	}
	checkpoint := *run.Checkpoint
	decision := testgenflow.GenerationReview{
		DecisionID:   "automatic-review:" + strings.TrimPrefix(checkpoint.ID, "sha256:"),
		CheckpointID: checkpoint.ID, CheckpointRevision: checkpoint.IssuedRevision, Stage: checkpoint.Stage, ArtifactRef: checkpoint.ArtifactRef,
		Attempt: checkpoint.Attempt, Action: "approve",
		ReviewerID: s.config.API.ReviewerID, ReviewerRole: s.config.API.ReviewerRole,
		AuthorizationRef: s.config.API.ReviewAuthorizationRef, DecisionMode: "automatic",
		Rationale: "automatic review gate: the stage output passed independent structural validation (protocol-validated paths, test identifiers, declared oracles, and scenario accounting); approved under the configured automatic review policy",
		DecidedAt: run.UpdatedAt,
	}
	if checkpoint.Stage == "code" {
		ids, err := s.suggestedTestIDs(ctx, checkpoint.ArtifactRef)
		if err != nil {
			return err
		}
		decision.ExpectedTestIDs = ids
		approved, err := s.approveGeneratedCode(ctx, checkpoint.ArtifactRef, ids)
		if err != nil {
			return err
		}
		decision.ApprovedTestArtifactDigest = approved
	}
	sum := sha256.Sum256([]byte(decision.DecisionID))
	_, err = s.config.Repository.ApplyClaimedTestGenerationEvent(ctx, claim, testgenflow.Event{
		ID: "generation-review:" + hex.EncodeToString(sum[:]), ExpectedRevision: run.Revision,
		Type: testgenflow.EventGenerationReviewDecided, OccurredAt: decision.DecidedAt, Review: &decision,
	})
	if err != nil && (errors.Is(err, testgenflow.ErrRevisionConflict) || errors.Is(err, testgenflow.ErrEventConflict)) {
		return nil
	}
	return err
}

// suggestedTestIDs reads the code stage result's non-authoritative suggested
// test identifiers. The stage output was already protocol-validated by the
// generation worker and is re-validated against the materialized artifact by
// the code-approval path.
func (s *Service) suggestedTestIDs(ctx context.Context, stageRef string) ([]string, error) {
	if s.config.Generation == nil || s.config.GenerationAdapter == nil {
		return nil, agentworker.ErrExternalOperationsDisabled
	}
	return s.config.GenerationAdapter.SuggestedTestIDs(ctx, s.config.Generation, stageRef)
}

func (r *claimedRepository) ApplyEvent(ctx context.Context, runID string, event testgenflow.Event) (testgenflow.Run, error) {
	if runID != r.claim.RunID {
		return testgenflow.Run{}, testgenflow.ErrFlowClaimLost
	}
	return r.ApplyClaimedTestGenerationEvent(ctx, r.claim, event)
}
