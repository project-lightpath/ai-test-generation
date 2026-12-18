package kubejob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/evidence"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
	"k8s.io/apimachinery/pkg/util/validation"
)

type CompletionTaskReader interface {
	GetTask(context.Context, string) (execution.TaskRecord, error)
}

type MavenEvidenceCheckpointer interface {
	CheckpointMavenEvidence(context.Context, MavenEvidenceLedger, artifact.Store, provider.SubmitRequest, string, []byte, []byte, func(context.Context, string) (io.ReadCloser, error)) (artifact.Ref, error)
	OpenMavenReport(context.Context, string, string, string, string, string, int64) (io.ReadCloser, error)
}

type ExecutionCleaner interface {
	Cleanup(context.Context, provider.SubmitRequest) error
}

type MavenCompletionConfig struct {
	ReaderImage, ReaderServiceAccount, RequiredSCC string
	Environment                                    execution.Identity
}

type MavenCompletionProcessor struct {
	client    MavenEvidenceCheckpointer
	stages    provider.ExecutionStageStore
	tasks     CompletionTaskReader
	store     artifact.Store
	ledger    MavenEvidenceLedger
	publisher *evidence.Publisher
	cleaner   ExecutionCleaner
	config    MavenCompletionConfig
}

func NewMavenCompletionProcessor(client MavenEvidenceCheckpointer, stages provider.ExecutionStageStore, tasks CompletionTaskReader, store artifact.Store, ledger MavenEvidenceLedger,
	publisher *evidence.Publisher, cleaner ExecutionCleaner, config MavenCompletionConfig,
) (*MavenCompletionProcessor, error) {
	if client == nil || stages == nil || tasks == nil || store == nil || ledger == nil || publisher == nil || cleaner == nil ||
		!pinnedImage.MatchString(config.ReaderImage) || len(validation.IsDNS1123Subdomain(config.ReaderServiceAccount)) != 0 ||
		(config.RequiredSCC != "" && len(validation.IsDNS1123Subdomain(config.RequiredSCC)) != 0) {
		return nil, errors.New("Maven completion requires task, evidence, cleanup, and pinned report-reader dependencies")
	}
	return &MavenCompletionProcessor{client: client, stages: stages, tasks: tasks, store: store, ledger: ledger, publisher: publisher, cleaner: cleaner, config: config}, nil
}

func (p *MavenCompletionProcessor) Process(ctx context.Context, claim execution.Claim, request provider.SubmitRequest, now time.Time) error {
	if claim.Action != execution.ActionCollect || claim.TaskID != request.TaskID || claim.AttemptID != request.AttemptID ||
		claim.TaskSpecDigest != request.TaskSpecDigest || claim.ProviderJob.ID == "" || claim.ProviderJob != request.KnownJob || now.IsZero() {
		return provider.ErrInvalidSubmission
	}
	task, err := p.tasks.GetTask(ctx, claim.TaskID)
	if err != nil {
		return err
	}
	stage, err := p.stages.GetExecutionStage(ctx, request)
	if err != nil {
		return err
	}
	if stage.ProviderJob != request.KnownJob || stage.State != "completed" || stage.MavenJob.ID == "" {
		return provider.ErrAttemptConflict
	}
	var published evidence.Published
	if task.ExecutionResult != nil {
		published, err = p.loadPublished(ctx, claim, request, stage.MavenJob.ID, task)
	} else {
		published, err = p.publishProvisional(ctx, claim, request, stage.MavenJob.ID, task, now)
	}
	if err != nil {
		return err
	}
	if err := p.cleaner.Cleanup(ctx, request); err != nil {
		return err
	}
	_, err = p.publisher.Finalize(ctx, published, "succeeded", true, now)
	return err
}

func (p *MavenCompletionProcessor) publishProvisional(ctx context.Context, claim execution.Claim, request provider.SubmitRequest,
	mavenJobUID string, task execution.TaskRecord, now time.Time,
) (evidence.Published, error) {
	if task.Status != "collecting" || task.Revision != claim.TaskRevision || claim.StartedAt.IsZero() || now.Before(claim.StartedAt) ||
		task.ActiveAttemptID != claim.AttemptID {
		return evidence.Published{}, execution.ErrResultNotReady
	}
	if artifact.Digest(claim.TaskSpec) != claim.TaskSpecDigest || request.TaskSpecArtifact.SizeBytes != int64(len(claim.TaskSpec)) {
		return evidence.Published{}, provider.ErrInvalidSubmission
	}
	spec, err := execution.DecodeTaskSpec(claim.TaskSpec)
	if err != nil || spec.TaskSpecID != claim.TaskID || spec.RunID != claim.RunID || spec.PairID != claim.PairID || spec.SubjectRole == "" {
		return evidence.Published{}, provider.ErrInvalidSubmission
	}
	profileBytes, err := p.store.Get(ctx, request.ProfileArtifact.Digest, request.ProfileArtifact.SizeBytes)
	if err != nil {
		return evidence.Published{}, err
	}
	if int64(len(profileBytes)) != request.ProfileArtifact.SizeBytes || artifact.Digest(profileBytes) != request.ProfileDigest {
		return evidence.Published{}, artifact.ErrCorrupt
	}
	profile, err := execution.DecodeBoundProfile(spec, profileBytes)
	if err != nil {
		return evidence.Published{}, err
	}
	maxReportBytes := min(profile.Limits.MaxArtifactBytes, int64(report.MaxReportBytes))
	openReport := func(ctx context.Context, claimName string) (io.ReadCloser, error) {
		return p.client.OpenMavenReport(ctx, p.config.ReaderImage, p.config.ReaderServiceAccount,
			p.config.RequiredSCC, claimName, profile.TestSelection.Selector, maxReportBytes)
	}
	evidenceRef, err := p.client.CheckpointMavenEvidence(ctx, p.ledger, p.store, request, mavenJobUID, claim.TaskSpec, profileBytes, openReport)
	if err != nil {
		return evidence.Published{}, err
	}
	evidenceBytes, err := p.store.Get(ctx, evidenceRef.Digest, evidenceRef.SizeBytes)
	if err != nil {
		return evidence.Published{}, err
	}
	if int64(len(evidenceBytes)) != evidenceRef.SizeBytes || artifact.Digest(evidenceBytes) != evidenceRef.Digest {
		return evidence.Published{}, artifact.ErrCorrupt
	}
	retained, err := DecodeMavenEvidence(evidenceBytes)
	if err != nil || retained.AttemptID != claim.AttemptID || retained.JobUID != mavenJobUID ||
		retained.TaskSpecDigest != request.TaskSpecDigest || retained.ProfileDigest != request.ProfileDigest {
		return evidence.Published{}, provider.ErrAttemptConflict
	}
	summary, err := VerifyMavenReport(spec, profile, retained.ExitCode, retained.JUnit)
	if err != nil {
		return evidence.Published{}, err
	}
	finishedAt := now.UTC().Format(time.RFC3339Nano)
	startedAt := claim.StartedAt.UTC().Format(time.RFC3339Nano)
	evidenceArtifact := execution.Artifact{
		ArtifactID: "maven-evidence-" + claim.AttemptID, MediaType: "application/vnd.atg.maven-evidence+json",
		Digest: evidenceRef.Digest, SizeBytes: evidenceRef.SizeBytes,
	}
	reportArtifact := execution.Artifact{
		ArtifactID: "junit-report-" + claim.AttemptID, MediaType: report.JUnitMediaType,
		Digest: retained.ReportDigest, SizeBytes: int64(len(retained.JUnit)),
	}
	exitCode := int(retained.ExitCode)
	result := execution.ExecutionResult{
		Contract: "atg.execution_result", Version: "1.0", ResultID: "result-" + claim.AttemptID,
		TaskID: claim.TaskID, RunID: claim.RunID, PairID: claim.PairID, AttemptID: claim.AttemptID,
		AttemptNumber: claim.AttemptNumber, ExpectedTaskRevision: claim.TaskRevision, TaskSpecDigest: claim.TaskSpecDigest,
		SubjectRole: spec.SubjectRole, Source: spec.Subject.Source.Identity, Subject: spec.Subject.Identity,
		Profile:     execution.ResultProfile{ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion, Digest: request.ProfileDigest},
		Provider:    execution.Identity{Kind: claim.Provider.Kind, ID: claim.Provider.ID, Version: claim.Provider.Version, Digest: claim.Provider.Digest},
		ProviderJob: execution.Identity{Kind: "kubernetes-job", ID: mavenJobUID},
		Worker:      profile.WorkerImage, Environment: p.config.Environment,
		Status: execution.ResultProvisional, ObservedOutcome: execution.ResultCompleted,
		Phases: []execution.ExecutionPhase{{
			Phase: "test", CommandID: profile.TestSelection.CommandID, Status: "succeeded", ExitCode: &exitCode,
			StartedAt: startedAt, FinishedAt: finishedAt, Artifacts: []execution.Artifact{reportArtifact},
		}},
		Tests: execution.TestExecutionEvidence{
			ExpectedTestIDs: append([]string{}, spec.ExpectedTestIDs...), DiscoveredTestIDs: append([]string{}, summary.ReportedTestIDs...),
			SelectedTestIDs: append([]string{}, spec.ExpectedTestIDs...), ExecutedTestIDs: append([]string{}, summary.ExecutedTestIDs...),
			SkippedTestIDs: append([]string{}, summary.SkippedTestIDs...), FailedTestIDs: append([]string{}, summary.FailedTestIDs...),
			ReportArtifacts: []execution.Artifact{reportArtifact},
		},
		Artifacts: []execution.Artifact{evidenceArtifact}, Cleanup: execution.CleanupEvidence{Status: "pending"},
		StartedAt: startedAt, UpdatedAt: finishedAt,
	}
	return p.publisher.PublishProvisional(ctx, result, []evidence.Content{
		{Artifact: evidenceArtifact, Bytes: evidenceBytes}, {Artifact: reportArtifact, Bytes: retained.JUnit},
	})
}

func (p *MavenCompletionProcessor) loadPublished(ctx context.Context, claim execution.Claim, request provider.SubmitRequest,
	mavenJobUID string, task execution.TaskRecord,
) (evidence.Published, error) {
	if task.Status != "collecting" || task.ExecutionResult == nil || task.ActiveAttemptID != claim.AttemptID {
		return evidence.Published{}, execution.ErrResultNotReady
	}
	reference := *task.ExecutionResult
	if err := reference.Validate(); err != nil || reference.MediaType != execution.ExecutionResultMediaType {
		return evidence.Published{}, execution.ErrStoredTaskCorrupt
	}
	encoded, err := p.store.Get(ctx, reference.Digest, reference.SizeBytes)
	if err != nil {
		return evidence.Published{}, err
	}
	if int64(len(encoded)) != reference.SizeBytes || artifact.Digest(encoded) != reference.Digest {
		return evidence.Published{}, artifact.ErrCorrupt
	}
	var result execution.ExecutionResult
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return evidence.Published{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return evidence.Published{}, fmt.Errorf("provisional execution result contains trailing data")
	}
	if err := result.Validate(); err != nil || result.Status != execution.ResultProvisional || result.ResultID != reference.ArtifactID ||
		result.TaskID != claim.TaskID || result.AttemptID != claim.AttemptID || result.TaskSpecDigest != claim.TaskSpecDigest ||
		result.ProviderJob.ID != mavenJobUID || result.ExpectedTaskRevision > claim.TaskRevision ||
		claim.TaskRevision > result.ExpectedTaskRevision+1 {
		return evidence.Published{}, execution.ErrResultConflict
	}
	for _, artifactRef := range append(append([]execution.Artifact(nil), result.Artifacts...), result.Tests.ReportArtifacts...) {
		content, err := p.store.Get(ctx, artifactRef.Digest, artifactRef.SizeBytes)
		if err != nil {
			return evidence.Published{}, err
		}
		if int64(len(content)) != artifactRef.SizeBytes || artifact.Digest(content) != artifactRef.Digest {
			return evidence.Published{}, artifact.ErrCorrupt
		}
	}
	return evidence.Published{Result: result, Reference: reference}, nil
}
