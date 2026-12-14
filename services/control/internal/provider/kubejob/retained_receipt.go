package kubejob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// RetainAndRequestCleanup requests deletion only after durable verification
// evidence is available. A returned ref with an error means evidence is safe
// but deletion was not acknowledged. Kubernetes may finish cleanup later.
func (v *Verifier) RetainAndRequestCleanup(ctx context.Context, pods Pods, store artifact.Store, request provider.SubmitRequest) (artifact.Ref, error) {
	ref, err := v.RetainReceipt(ctx, pods, store, request)
	if err != nil || ref == (artifact.Ref{}) {
		return ref, err
	}
	job, err := v.job(request)
	if err != nil {
		return ref, err
	}
	err = v.jobs.Delete(ctx, job.Name, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: new(types.UID(request.KnownJob.ID))},
		PropagationPolicy: new(metav1.DeletePropagationForeground),
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return ref, fmt.Errorf("request verifier Job cleanup: %w", err)
	}
	return ref, nil
}

// RetainReceipt returns a content-addressed record of the matching input receipt.
// The caller must keep the dispatch and recorded Job UID across restarts, and
// supply an evidence store with writes restricted to trusted publishers. It must
// not clean up the Job unless this returns a nonzero ref and no error.
// This does not record an execution result or perform cleanup itself.
func (v *Verifier) RetainReceipt(ctx context.Context, pods Pods, store artifact.Store, request provider.SubmitRequest) (artifact.Ref, error) {
	if store == nil || pods == nil || request.KnownJob.ID == "" {
		return artifact.Ref{}, provider.ErrInvalidSubmission
	}
	job, err := v.job(request)
	if err != nil {
		return artifact.Ref{}, err
	}
	// The only accepted receipt equals ExpectedInputReceipt. This makes the
	// lookup key reproducible without a second mutable index or a live Job.
	content, err := json.Marshal(struct {
		Version        int                   `json:"version"`
		JobUID         string                `json:"job_uid"`
		DispatchSHA256 string                `json:"dispatch_sha256"`
		Receipt        provider.InputReceipt `json:"receipt"`
	}{1, request.KnownJob.ID, job.Annotations[bindingAnnotation], request.ExpectedInputReceipt()})
	if err != nil {
		return artifact.Ref{}, err
	}
	want := artifact.Ref{Digest: artifact.Digest(content), SizeBytes: int64(len(content))}
	stored, err := store.Get(ctx, want.Digest, want.SizeBytes)
	if err == nil {
		if !bytes.Equal(stored, content) {
			return artifact.Ref{}, artifact.ErrCorrupt
		}
		return want, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return artifact.Ref{}, fmt.Errorf("read retained verifier receipt: %w", err)
	}
	receipt, err := v.CollectReceipt(ctx, pods, request)
	if err != nil || receipt == nil {
		return artifact.Ref{}, err
	}
	ref, err := store.Put(ctx, content)
	if err != nil {
		return artifact.Ref{}, fmt.Errorf("retain verifier receipt: %w", err)
	}
	if ref != want {
		return artifact.Ref{}, artifact.ErrCorrupt
	}
	return ref, nil
}
