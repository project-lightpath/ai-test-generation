package javajunit

import (
	"context"
	"errors"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/application"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type QualityRepository interface {
	testgenflow.Repository
	ListTestGenerationOperations(context.Context, string) ([]testgenflow.Operation, error)
	RecordLocalExecutionPair(context.Context, execution.PairInput, execution.ExecutionResult, execution.ExecutionResult, execution.Artifact, execution.Artifact) (execution.PairRecord, error)
}

type QualityWorker interface {
	RunEvidence(context.Context, string) ([]string, error)
}

type PlanDecoder interface {
	ReadApprovedPlan(context.Context, agentworker.PhaseOutputReader, string, testgenflow.WorkRequest) (Plan, error)
}

type QualityFlowConfig struct {
	Repository           QualityRepository
	Artifacts            artifact.Store
	Worker               QualityWorker
	Profile              localworker.Profile
	Generation           *agentworker.Worker
	PlanDecoder          PlanDecoder
	ProfileApproval      execution.ProfileApproval
	ExecutionAPI         *httpapi.ExecutionAPI
	MaxTestArtifactBytes int64
}

type QualityFlow struct {
	config QualityFlowConfig
}

var _ application.QualityFlowAdapter = (*QualityFlow)(nil)

func NewQualityFlow(config QualityFlowConfig) (*QualityFlow, error) {
	if config.Repository == nil || config.Artifacts == nil || config.Worker == nil || config.Generation == nil || config.PlanDecoder == nil ||
		config.ExecutionAPI == nil || config.Profile.ID == "" || config.Profile.Digest == "" || config.ProfileApproval.DecisionID == "" ||
		config.ProfileApproval.ApprovedProfileDigest == "" {
		return nil, errors.New("Java/JUnit quality flow requires repository, artifacts, worker, profile, generation decoder, profile approval, and execution API")
	}
	if config.MaxTestArtifactBytes <= 0 {
		config.MaxTestArtifactBytes = localworker.MaxTestArtifactBytes
	}
	return &QualityFlow{config: config}, nil
}

func (q *QualityFlow) RetainFocusedQualityEvidence(ctx context.Context, work testgenflow.WorkRequest, materializationRef, focusedRef string) (string, error) {
	return q.retainFocusedQualityEvidence(ctx, work, materializationRef, focusedRef)
}
