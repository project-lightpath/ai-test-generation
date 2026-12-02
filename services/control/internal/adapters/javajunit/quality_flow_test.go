package javajunit

import (
	"context"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestQualityFlowRetainsOnlyJavaMappedQualityMaterializations(t *testing.T) {
	files, err := artifact.NewFileStore(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })

	decoder := &qualityPlanDecoderStub{plan: Plan{Summary: "Legacy plan without Java test mappings"}}
	flow, err := NewQualityFlow(QualityFlowConfig{
		Repository: qualityRepositoryStub{}, Artifacts: files, Worker: qualityWorkerStub{},
		Profile:    localworker.Profile{ID: "java-profile", Digest: artifact.Digest([]byte("profile"))},
		Generation: &agentworker.Worker{}, PlanDecoder: decoder,
		ProfileApproval: execution.ProfileApproval{DecisionID: "profile-approval", ApprovedProfileDigest: artifact.Digest([]byte("approved-profile"))},
		ExecutionAPI:    &httpapi.ExecutionAPI{},
	})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := flow.RetainQualityMaterialization(t.Context(), testgenflow.WorkRequest{}, nil, "plan-ref", testgenflow.GenerationResult{})
	if err != nil || ref != "" || !decoder.called {
		t.Fatalf("legacy plan retention = %q, err=%v, decoder called=%t", ref, err, decoder.called)
	}
}

type qualityPlanDecoderStub struct {
	plan   Plan
	called bool
}

func (d *qualityPlanDecoderStub) ReadApprovedPlan(_ context.Context, _ agentworker.PhaseOutputReader, _ string, _ testgenflow.WorkRequest) (Plan, error) {
	d.called = true
	return d.plan, nil
}

type qualityRepositoryStub struct{ testgenflow.Repository }

func (qualityRepositoryStub) ListTestGenerationOperations(context.Context, string) ([]testgenflow.Operation, error) {
	return nil, nil
}

func (qualityRepositoryStub) RecordLocalExecutionPair(context.Context, execution.PairInput, execution.ExecutionResult, execution.ExecutionResult, execution.Artifact, execution.Artifact) (execution.PairRecord, error) {
	return execution.PairRecord{}, nil
}

type qualityWorkerStub struct{}

func (qualityWorkerStub) RunEvidence(context.Context, string) ([]string, error) { return nil, nil }
