package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/materialization"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

func prepareWorkspace(ctx context.Context, input io.Reader, output io.Writer, parent, imageDigest string) error {
	request, err := readDispatch(input)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(parent) || imageDigest == "" {
		return errors.New("workspace preparation requires an absolute workspace parent and a configured image digest")
	}
	store, err := newAttemptStore(ctx, max(materialization.MaxJSONBytes, materialization.MaxPatchBytes))
	if err != nil {
		return err
	}
	prepared, err := materialization.PrepareExecutionWorkspace(ctx, parent, store, request, imageDigest)
	if err != nil {
		// Acquisition and artifact errors can carry untrusted remote details.
		return errors.New("execution workspace preparation failed")
	}
	if err := json.NewEncoder(output).Encode(provider.PreparedHandoff{
		Status: "workspace_prepared", AttemptID: request.AttemptID, TaskSpecDigest: request.TaskSpecDigest,
		Workspace: prepared.Root, MaterializedDigest: prepared.Tests.MaterializedDigest,
	}); err != nil {
		if cleanupErr := os.RemoveAll(prepared.Root); cleanupErr != nil {
			return errors.New("cannot write workspace handoff or remove prepared workspace")
		}
		return errors.New("cannot write workspace handoff")
	}
	return nil
}
