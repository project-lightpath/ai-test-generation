package materialization

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

// PreparedWorkspace is an isolated, staged checkout, not an execution result.
// The caller owns Root and must remove it after the attempt.
type PreparedWorkspace struct {
	Root    string
	Task    execution.TaskSpec
	Profile execution.ExecutionProfile
	Tests   Result
}

// PrepareExecutionWorkspace checks all input bindings before checkout and stages
// the approved tests without invoking profile commands. The caller supplies a
// worker-owned parent, a bounded context, and acquisition network isolation.
func PrepareExecutionWorkspace(ctx context.Context, parent string, store execution.AttemptInputStore, request provider.SubmitRequest, imageDigest string) (PreparedWorkspace, error) {
	return prepareExecutionWorkspace(ctx, parent, store, request, imageDigest, execution.CheckoutExecutionSource)
}

func prepareExecutionWorkspace(ctx context.Context, parent string, store execution.AttemptInputStore, request provider.SubmitRequest, imageDigest string,
	checkoutSource func(context.Context, string, execution.TaskSpec, execution.ExecutionProfile) (execution.GitCheckout, error),
) (PreparedWorkspace, error) {
	spec, profile, err := execution.LoadExecutionInputs(ctx, store, request, imageDigest)
	if err != nil {
		return PreparedWorkspace{}, fmt.Errorf("verify execution inputs: %w", err)
	}
	checkout, err := checkoutSource(ctx, parent, spec, profile)
	if err != nil {
		return PreparedWorkspace{}, fmt.Errorf("acquire execution source: %w", err)
	}
	result, err := MaterializeGitCheckout(ctx, checkout, spec, store)
	if err != nil {
		return PreparedWorkspace{}, errors.Join(fmt.Errorf("stage approved tests: %w", err), os.RemoveAll(checkout.Root))
	}
	return PreparedWorkspace{Root: checkout.Root, Task: spec, Profile: profile, Tests: result}, nil
}
