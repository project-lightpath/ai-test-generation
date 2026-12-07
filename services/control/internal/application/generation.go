package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type GenerationWorker interface {
	Ready(context.Context) error
	PolicyDigest() string
	OutputAdapterID() string
	RunStage(context.Context, agentworker.StageRequest) (agentworker.StageResult, error)
	agentworker.PhaseOutputReader
	CancelRun(context.Context, string) (string, error)
	ConfirmOperations(context.Context, string, []string) error
	CleanupRun(context.Context, string) error
	RunEvidence(context.Context, string) ([]string, error)
}

type GenerationOutputAdapter interface {
	AdapterID() string
	SuggestedTestIDs(context.Context, agentworker.PhaseOutputReader, string) ([]string, error)
	ReadCodeArtifact(context.Context, agentworker.PhaseOutputReader, string, []string) ([]byte, error)
	BuildRepairFeedback(context.Context, testgenflow.Run, testgenflow.WorkRequest, artifact.Store, int64) (string, error)
}

const maxProtocolValidationRetries = testgenflow.MaxProtocolValidationRetries

type modelGenerationClaims interface {
	ClaimNextModelGenerationRun(context.Context, string, string, string, time.Duration) (*testgenflow.FlowClaim, error)
}

type modelGenerationRecoveryClaims interface {
	ClaimUnknownModelGenerationRun(context.Context, string, string, string, string, int64, time.Duration) (*testgenflow.FlowClaim, error)
}

func (s *Service) now() time.Time {
	if s.config.API.Now != nil {
		return s.config.API.Now().UTC().Truncate(time.Microsecond)
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (s *Service) reconcileUnknownPlan(ctx context.Context, runID string, expectedRevision int64) (testgenflow.Run, error) {
	if s.config.Generation == nil || !s.config.AllowModelCalls {
		return testgenflow.Run{}, agentworker.ErrExternalOperationsDisabled
	}
	claims, ok := s.config.Repository.(modelGenerationRecoveryClaims)
	if !ok {
		return testgenflow.Run{}, errors.New("model-generation recovery claims are unavailable")
	}
	lease := s.config.LeaseDuration
	if lease < time.Minute {
		lease = time.Minute
	}
	claim, err := claims.ClaimUnknownModelGenerationRun(ctx, runID, s.holder, s.config.API.ProfileDigest, s.config.API.GenerationPolicyDigest, expectedRevision, lease)
	if err != nil {
		return testgenflow.Run{}, err
	}
	if claim == nil {
		return testgenflow.Run{}, testgenflow.ErrRevisionConflict
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = s.config.Repository.ReleaseTestGenerationClaim(releaseCtx, *claim)
	}()

	run, err := s.config.Repository.GetRun(ctx, runID)
	if err != nil {
		return testgenflow.Run{}, err
	}
	if run.Status != testgenflow.StatusOutcomeUnknown || run.Stage != testgenflow.StageGenerate || run.Revision != expectedRevision || run.Request.InputMode != testgenflow.InputModeModelGeneration || run.Request.Generation == nil || run.Request.Generation.PolicyDigest != s.config.API.GenerationPolicyDigest || len(run.Attempts) != 1 || run.Attempts[0].Status != testgenflow.AttemptRunning || run.Checkpoint != nil || run.LastError != "generation evidence retained but completion acknowledgement unknown" {
		return testgenflow.Run{}, testgenflow.ErrInvalidTransition
	}
	for _, review := range run.Reviews {
		if review.Action != "approve" || review.Stage != "analysis" && review.Stage != "plan" {
			return testgenflow.Run{}, testgenflow.ErrInvalidTransition
		}
	}

	ops, err := s.config.Repository.ListTestGenerationOperations(ctx, runID)
	if err != nil {
		return testgenflow.Run{}, err
	}
	key := testgenflow.WorkKey(run.RunID, "generate", 1) + ":plan"
	var feedback *testgenflow.GenerationPlanFeedback
	if len(run.PlanFeedback) > 0 {
		current := run.PlanFeedback[len(run.PlanFeedback)-1]
		feedback = &current
		key = testgenflow.GenerationPlanFeedbackOperationKey(run.RunID, 1, current)
	}
	var planOp, analyzeOp *testgenflow.Operation
	for i := range ops {
		switch {
		case ops[i].Key == key && ops[i].Kind == "generation:plan":
			planOp = &ops[i]
		case ops[i].Key == testgenflow.WorkKey(run.RunID, "generate", 1)+":analyze" && ops[i].Kind == "generation:analyze":
			analyzeOp = &ops[i]
		}
	}
	if planOp == nil || analyzeOp == nil || analyzeOp.State != "completed" {
		return testgenflow.Run{}, testgenflow.ErrInvalidTransition
	}
	var analysis agentworker.StageResult
	if json.Unmarshal(analyzeOp.Result, &analysis) != nil || analysis.Status != "completed" || analysis.ArtifactRef == "" {
		return testgenflow.Run{}, testgenflow.ErrInvalidTransition
	}
	work := testgenflow.WorkRequest{
		RunID: run.RunID, IdempotencyKey: testgenflow.WorkKey(run.RunID, "generate", 1),
		Request: run.Request, ResolvedCommit: run.ResolvedCommit, Attempt: 1, RequestDigest: run.RequestDigest,
	}
	stageWork := work
	stageWork.IdempotencyKey = key
	if feedback != nil {
		stageWork.RepairFeedback = fmt.Sprintf("Plan feedback %s (payload %s): %s", feedback.FeedbackID, feedback.PayloadDigest, feedback.Reason)
	}
	request := agentworker.StageRequest{Work: stageWork, Phase: "plan", AnalysisRef: analysis.ArtifactRef}
	if feedback != nil {
		request.PlanRef = feedback.ArtifactRef
	}
	requestBytes, err := json.Marshal(request)
	if err != nil {
		return testgenflow.Run{}, err
	}
	inputDigest := artifact.Digest(requestBytes)
	if planOp.InputDigest != inputDigest || (planOp.State != "unknown" && planOp.State != "prepared" && planOp.State != "completed") || planOp.State == "unknown" && planOp.Diagnostic != "generation evidence retained but completion acknowledgement unknown" {
		return testgenflow.Run{}, testgenflow.ErrOperationConflict
	}
	if _, err := s.config.Artifacts.Get(ctx, analysis.ArtifactRef, httpapi.MaxArtifactBytes); err != nil {
		return testgenflow.Run{}, fmt.Errorf("retained Analyze evidence unavailable: %w", err)
	}
	analysisApproved := false
	for _, review := range run.Reviews {
		if review.Attempt == 1 && review.Stage == "analysis" {
			if review.Action != "approve" || review.ArtifactRef != analysis.ArtifactRef {
				return testgenflow.Run{}, testgenflow.ErrOperationConflict
			}
			analysisApproved = true
		}
	}
	if !analysisApproved {
		at := s.now()
		if at.Before(run.UpdatedAt) {
			at = run.UpdatedAt
		}
		checkpoint := &testgenflow.GenerationCheckpoint{
			Stage: "analysis", ArtifactRef: analysis.ArtifactRef, Attempt: 1,
			IssuedRevision: run.Revision + 1, ExpiresAt: at.Add(s.config.ReviewTTL).UTC().Truncate(time.Microsecond),
		}
		checkpoint.ID = testgenflow.GenerationCheckpointID(run.RunID, run.RequestDigest, 1, "analysis", analysis.ArtifactRef, checkpoint.IssuedRevision)
		eventDigest := artifact.Digest([]byte(analyzeOp.Key + "\x00" + analyzeOp.InputDigest + "\x00" + analysis.ArtifactRef))
		event := testgenflow.Event{
			ID: "generation-recovered:" + strings.TrimPrefix(eventDigest, "sha256:"), ExpectedRevision: run.Revision,
			Type: testgenflow.EventGenerationRecovered, OccurredAt: at, Checkpoint: checkpoint,
			Recovery: &testgenflow.GenerationRecovery{OperationKey: analyzeOp.Key, InputDigest: analyzeOp.InputDigest},
		}
		return s.config.Repository.ApplyClaimedTestGenerationEvent(ctx, *claim, event)
	}
	if _, _, err := s.config.Repository.BeginTestGenerationOperation(ctx, *claim, key, "generation:plan", inputDigest); err != nil {
		return testgenflow.Run{}, err
	}

	var result agentworker.StageResult
	if planOp.State == "completed" {
		if json.Unmarshal(planOp.Result, &result) != nil {
			return testgenflow.Run{}, testgenflow.ErrOperationConflict
		}
	} else {
		request.Work.ReconcileOnly = true
		request.RecoveryOnly = true
		result, err = s.config.Generation.RunStage(ctx, request)
		if err != nil {
			return testgenflow.Run{}, err
		}
		if result.Status != "completed" || result.ArtifactRef == "" {
			return testgenflow.Run{}, errors.New("retained Plan is not a completed generation result")
		}
		resultBytes, err := json.Marshal(result)
		if err != nil {
			return testgenflow.Run{}, err
		}
		if err := s.config.Repository.FinishTestGenerationOperation(ctx, *claim, key, "completed", resultBytes, ""); err != nil {
			return testgenflow.Run{}, err
		}
	}
	if result.Status != "completed" || result.ArtifactRef == "" {
		return testgenflow.Run{}, testgenflow.ErrOperationConflict
	}
	if _, err := s.config.Artifacts.Get(ctx, result.ArtifactRef, httpapi.MaxArtifactBytes); err != nil {
		return testgenflow.Run{}, fmt.Errorf("retained Plan evidence unavailable: %w", err)
	}

	at := s.now()
	if at.Before(run.UpdatedAt) {
		at = run.UpdatedAt
	}
	checkpoint := &testgenflow.GenerationCheckpoint{
		Stage: "plan", ArtifactRef: result.ArtifactRef, Attempt: 1, PlanRevision: run.NextPlanRevision(result.ArtifactRef),
		IssuedRevision: run.Revision + 1, ExpiresAt: at.Add(s.config.ReviewTTL).UTC().Truncate(time.Microsecond),
	}
	if feedback != nil {
		checkpoint.SupersedesCheckpointID = feedback.PlanCheckpointID
	}
	checkpoint.ID = testgenflow.GenerationCheckpointID(run.RunID, run.RequestDigest, 1, "plan", result.ArtifactRef, checkpoint.IssuedRevision)
	eventDigest := artifact.Digest([]byte(key + "\x00" + inputDigest + "\x00" + result.ArtifactRef))
	event := testgenflow.Event{
		ID: "generation-recovered:" + strings.TrimPrefix(eventDigest, "sha256:"), ExpectedRevision: run.Revision,
		Type: testgenflow.EventGenerationRecovered, OccurredAt: at, Checkpoint: checkpoint,
		Recovery: &testgenflow.GenerationRecovery{OperationKey: key, InputDigest: inputDigest},
	}
	return s.config.Repository.ApplyClaimedTestGenerationEvent(ctx, *claim, event)
}

func (s *Service) approveGeneratedCode(ctx context.Context, ref string, ids []string) (string, error) {
	if s.config.Generation == nil || !s.config.AllowModelCalls {
		return "", agentworker.ErrExternalOperationsDisabled
	}
	raw, err := s.config.GenerationAdapter.ReadCodeArtifact(ctx, s.config.Generation, ref, ids)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 || int64(len(raw)) > s.config.MaxTestArtifactBytes {
		return "", artifact.ErrTooLarge
	}
	if err := s.config.ValidateTestArtifact(raw); err != nil {
		return "", err
	}
	stored, err := s.config.Artifacts.Put(ctx, raw)
	if err != nil {
		return "", err
	}
	got, err := s.config.Artifacts.Get(ctx, stored.Digest, s.config.MaxTestArtifactBytes)
	if err != nil {
		return "", err
	}
	if stored.Digest != artifact.Digest(raw) || !bytes.Equal(raw, got) {
		return "", artifact.ErrCorrupt
	}
	return stored.Digest, nil
}

func isGenerationOperation(kind string) bool {
	return kind == "generation:analyze" || kind == "generation:plan" || kind == "generation:code"
}

func (s *Service) cleanupWorkers(ctx context.Context, runID string) error {
	if s.config.Generation != nil {
		if err := s.config.Generation.CleanupRun(ctx, runID); err != nil {
			return err
		}
	}
	return s.config.Worker.CleanupRun(ctx, runID)
}

func (s *Service) workerEvidence(ctx context.Context, runID string) ([]string, error) {
	refs, err := s.config.Worker.RunEvidence(ctx, runID)
	if err != nil {
		return nil, err
	}
	if s.config.Generation != nil {
		more, err := s.config.Generation.RunEvidence(ctx, runID)
		if err != nil {
			return nil, err
		}
		refs = append(refs, more...)
	}
	slices.Sort(refs)
	return slices.Compact(refs), nil
}

func (o *operations) GenerateTests(ctx context.Context, work testgenflow.WorkRequest) (testgenflow.GenerationResult, error) {
	s := o.service
	if !s.config.AllowModelCalls || s.config.Generation == nil {
		return testgenflow.GenerationResult{}, agentworker.ErrExternalOperationsDisabled
	}
	run, err := s.config.Repository.GetRun(ctx, work.RunID)
	if err != nil {
		return testgenflow.GenerationResult{}, fmt.Errorf("%w: generation run unavailable", testgenflow.ErrWorkPending)
	}
	if run.Request.InputMode != testgenflow.InputModeModelGeneration || run.Request.Generation == nil || run.Request.Generation.PolicyDigest != s.config.API.GenerationPolicyDigest || work.Attempt < 1 || work.Attempt != len(run.Attempts) {
		return testgenflow.GenerationResult{}, errors.New("generation attempt or policy differs from admitted run")
	}
	var analysisRef, planRef, approvedArtifact string
	previous, err := o.previousCode(ctx, work)
	if err != nil {
		return testgenflow.GenerationResult{}, err
	}
	work.RepairFeedback, err = o.repairFeedback(ctx, run, work)
	if err != nil {
		return testgenflow.GenerationResult{}, err
	}
	for _, phase := range []string{"analyze", "plan", "code"} {
		baseStageWork := work
		baseStageWork.IdempotencyKey = work.IdempotencyKey + ":" + phase
		if phase == "plan" && len(run.PlanFeedback) > 0 {
			feedback := run.PlanFeedback[len(run.PlanFeedback)-1]
			baseStageWork.IdempotencyKey = testgenflow.GenerationPlanFeedbackOperationKey(run.RunID, work.Attempt, feedback)
			baseStageWork.RepairFeedback = fmt.Sprintf("Plan feedback %s (payload %s): %s", feedback.FeedbackID, feedback.PayloadDigest, feedback.Reason)
		}
		var currentPlanApproval *testgenflow.GenerationReview
		if phase == "code" {
			currentPlanApproval = run.CurrentPlanApproval(work.Attempt)
			if currentPlanApproval == nil {
				return testgenflow.GenerationResult{}, errors.New("Code dispatch requires the current approved Plan")
			}
			if len(run.PlanFeedback) > 0 {
				baseStageWork.IdempotencyKey = testgenflow.GenerationCodeOperationKey(run.RunID, work.Attempt, currentPlanApproval.CheckpointID, true)
			}
			latest, err := s.config.Repository.GetRun(ctx, work.RunID)
			if err != nil || latest.Status != testgenflow.StatusRunning || latest.Checkpoint != nil {
				return testgenflow.GenerationResult{}, testgenflow.ErrWorkPending
			}
			latestPlan := latest.CurrentPlanApproval(work.Attempt)
			if latestPlan == nil || latestPlan.CheckpointID != currentPlanApproval.CheckpointID {
				return testgenflow.GenerationResult{}, testgenflow.ErrWorkPending
			}
		}
		// Reviews authorize later dispatch in the controller. They are not
		// mutable inputs to already-completed model phases or model context.
		baseStageWork.Reviews = nil
		var result agentworker.StageResult
		var validationFeedback string
		for validationRetry := 0; ; validationRetry++ {
			result = agentworker.StageResult{}
			stageWork := baseStageWork
			if validationRetry > 0 {
				stageWork.IdempotencyKey = testgenflow.GenerationProtocolRetryKey(baseStageWork.IdempotencyKey, validationRetry)
				stageWork.RepairFeedback = appendProtocolFeedback(baseStageWork.RepairFeedback, validationFeedback)
			}
			stagePlanRef := planRef
			if phase == "plan" && len(run.PlanFeedback) > 0 {
				stagePlanRef = run.PlanFeedback[len(run.PlanFeedback)-1].ArtifactRef
			}
			request := agentworker.StageRequest{Work: stageWork, Phase: phase, AnalysisRef: analysisRef, PlanRef: stagePlanRef, PreviousCandidateRef: previous}
			err := o.execute(ctx, stageWork.IdempotencyKey, "generation:"+phase, request, func(reconcile bool) (any, error) {
				// An authorized generation attempt is not itself a submitted phase.
				// Only this phase's write-ahead intent controls reconciliation-only mode.
				request.Work.ReconcileOnly = reconcile
				return s.config.Generation.RunStage(ctx, request)
			}, &result)
			if err != nil {
				return testgenflow.GenerationResult{}, err
			}
			if !result.Retryable {
				break
			}
			if result.Status != "inconclusive" {
				return testgenflow.GenerationResult{}, &testgenflow.WorkerFailure{Diagnostic: "worker marked a non-inconclusive protocol result retryable", OutcomeUnknown: true}
			}
			if validationRetry >= maxProtocolValidationRetries {
				diagnostic := fmt.Sprintf("%s protocol validation retry exhausted after %d bounded retry: %s", phase, validationRetry, result.Diagnostic)
				return testgenflow.GenerationResult{Outcome: "inconclusive", EvidenceRef: result.ArtifactRef, Diagnostic: diagnostic}, nil
			}
			validationFeedback = formatProtocolValidationFeedback(phase, result)
		}
		if _, err := s.config.Artifacts.Get(ctx, result.ArtifactRef, httpapi.MaxArtifactBytes); err != nil {
			return testgenflow.GenerationResult{}, fmt.Errorf("%w: generation evidence unavailable", testgenflow.ErrWorkPending)
		}
		reviewStage := phase
		if phase == "analyze" {
			reviewStage = "analysis"
		}
		switch result.Status {
		case "blocked", "inconclusive":
			diagnostic := strings.TrimSpace(strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return ' '
				}
				return r
			}, result.Diagnostic))
			if len(diagnostic) > 1024 {
				diagnostic = diagnostic[:1024]
				for !utf8.ValidString(diagnostic) {
					diagnostic = diagnostic[:len(diagnostic)-1]
				}
			}
			if diagnostic == "" {
				diagnostic = "generation phase reported " + result.Status
			}
			return testgenflow.GenerationResult{Outcome: result.Status, EvidenceRef: result.ArtifactRef, Diagnostic: diagnostic}, nil
		case "completed":
		default:
			return testgenflow.GenerationResult{}, &retainedFailure{ref: result.ArtifactRef, failure: &testgenflow.WorkerFailure{Diagnostic: "generation phase failed; inspect retained evidence"}}
		}
		var approval *testgenflow.GenerationReview
		if phase == "analysis" || phase == "analyze" {
			approval = run.GenerationApproval(work.Attempt, "analysis")
		} else if phase == "plan" {
			approval = run.CurrentPlanApproval(work.Attempt)
		} else {
			approval = run.GenerationApproval(work.Attempt, "code")
		}
		approved := approval != nil
		if approval != nil && approval.ArtifactRef != result.ArtifactRef {
			return testgenflow.GenerationResult{}, &testgenflow.WorkerFailure{Diagnostic: "reviewed generation artifact changed", OutcomeUnknown: true}
		}
		if phase == "code" && approval != nil {
			approvedArtifact = approval.ApprovedTestArtifactDigest
		}
		if !approved {
			at := s.now()
			if at.Before(run.UpdatedAt) {
				at = run.UpdatedAt
			}
			checkpoint := &testgenflow.GenerationCheckpoint{
				Stage: reviewStage, ArtifactRef: result.ArtifactRef, Attempt: work.Attempt,
				IssuedRevision: run.Revision + 1, ExpiresAt: at.Add(s.config.ReviewTTL).UTC().Truncate(time.Microsecond),
			}
			if phase == "plan" {
				checkpoint.PlanRevision = run.NextPlanRevision(result.ArtifactRef)
			}
			if phase == "plan" && len(run.PlanFeedback) > 0 {
				checkpoint.SupersedesCheckpointID = run.PlanFeedback[len(run.PlanFeedback)-1].PlanCheckpointID
			}
			if phase == "code" && currentPlanApproval != nil {
				checkpoint.PlanCheckpointID = currentPlanApproval.CheckpointID
				checkpoint.PlanRevision = currentPlanApproval.PlanRevision
			}
			checkpoint.ID = testgenflow.GenerationCheckpointID(run.RunID, run.RequestDigest, work.Attempt, reviewStage, result.ArtifactRef, checkpoint.IssuedRevision)
			return testgenflow.GenerationResult{Checkpoint: checkpoint}, nil
		}
		if phase == "analyze" {
			analysisRef = result.ArtifactRef
			continue
		}
		if phase == "plan" {
			planRef = result.ArtifactRef
		}
	}
	if approvedArtifact == "" {
		return testgenflow.GenerationResult{}, errors.New("code requires independently reviewed test artifact")
	}
	prepared := work
	prepared.IdempotencyKey = work.IdempotencyKey + ":materialize"
	prepared.TestArtifactDigest = approvedArtifact
	var result testgenflow.GenerationResult
	err = o.execute(ctx, prepared.IdempotencyKey, "generation:materialize", prepared, func(bool) (any, error) {
		materialized, err := s.config.Worker.PrepareTestArtifact(ctx, prepared)
		if err == nil && s.config.QualityFlow != nil {
			materialized.QualityMaterializationRef, err = s.config.QualityFlow.RetainQualityMaterialization(ctx, prepared, run.Reviews, planRef, materialized)
		}
		return materialized, err
	}, &result)
	return result, err
}

func formatProtocolValidationFeedback(phase string, result agentworker.StageResult) string {
	details, err := json.Marshal(result.DiagnosticDetails)
	if err != nil {
		details = []byte(`{}`)
	}
	if len(details) > 12*1024 {
		details = details[:12*1024]
	}
	return fmt.Sprintf("Previous %s output failed independent protocol validation (%s). Retry the phase once, correcting only the invalid output fields. For invalid citations, use exact paths and line ranges from available_source_paths and do not invent repository paths. Diagnostic details: %s. Retained evidence: %s", phase, result.Diagnostic, details, result.ArtifactRef)
}

func appendProtocolFeedback(existing, validation string) string {
	if existing == "" {
		return validation
	}
	return existing + "\n\n" + validation
}

// Repair context is retained data, not permission to change commands or reuse a
// previous approval. Every new candidate still needs its own reviews.
func (o *operations) repairFeedback(ctx context.Context, run testgenflow.Run, work testgenflow.WorkRequest) (string, error) {
	if work.Attempt <= 1 {
		return work.RepairFeedback, nil
	}
	previous := run.Attempts[work.Attempt-2]
	if previous.Status != testgenflow.AttemptFailed || previous.TestArtifactDigest == "" || previous.FocusedTestEvidenceRef == "" {
		return "", errors.New("repair requires a prior failed candidate and retained focused evidence")
	}
	if o.service.config.GenerationAdapter == nil {
		return "", errors.New("execution profile does not provide repair-evidence interpretation")
	}
	return o.service.config.GenerationAdapter.BuildRepairFeedback(ctx, run, work, o.service.config.Artifacts, o.service.config.MaxTestArtifactBytes)
}

func (o *operations) previousCode(ctx context.Context, work testgenflow.WorkRequest) (string, error) {
	if work.Attempt <= 1 {
		return "", nil
	}
	ops, err := o.service.config.Repository.ListTestGenerationOperations(ctx, work.RunID)
	if err != nil {
		return "", fmt.Errorf("%w: prior attempt evidence unavailable", testgenflow.ErrWorkPending)
	}
	key := testgenflow.WorkKey(work.RunID, "generate", work.Attempt-1) + ":code"
	for _, op := range ops {
		if op.Key == key && op.Kind == "generation:code" && op.State == "completed" {
			var result agentworker.StageResult
			if err := json.Unmarshal(op.Result, &result); err != nil {
				return "", err
			}
			return result.ArtifactRef, nil
		}
	}
	return "", errors.New("repair attempt lacks prior code evidence")
}
