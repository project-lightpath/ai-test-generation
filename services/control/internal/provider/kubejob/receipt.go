package kubejob

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type Pods interface {
	List(context.Context, metav1.ListOptions) (*corev1.PodList, error)
}

var ErrInvalidReceipt = errors.New("invalid verifier Job receipt")

// CollectReceipt returns nil when no receipt is available yet. It only accepts
// the termination message of a successful verifier Pod owned by the known Job.
func (v *Verifier) CollectReceipt(ctx context.Context, pods Pods, request provider.SubmitRequest) (*provider.InputReceipt, error) {
	if pods == nil || request.KnownJob.ID == "" {
		return nil, provider.ErrInvalidSubmission
	}
	ref, phase, err := v.Observe(ctx, request)
	if err != nil || phase != AwaitingReceipt {
		return nil, err
	}
	job, err := v.job(request)
	if err != nil {
		return nil, err
	}
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: labels.Set{batchv1.ControllerUidLabel: ref.ID}.String()})
	if err != nil {
		return nil, err
	}
	var receipt *provider.InputReceipt
	for _, pod := range list.Items {
		owner := metav1.GetControllerOfNoCopy(&pod)
		if pod.Status.Phase != corev1.PodSucceeded || owner == nil || string(owner.UID) != ref.ID || owner.Name != job.Name || owner.Kind != "Job" || owner.APIVersion != "batch/v1" {
			continue
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != verifierContainer {
				continue
			}
			terminated := status.State.Terminated
			if terminated == nil || terminated.ExitCode != 0 || terminated.Message == "" {
				continue
			}
			if receipt != nil || len(terminated.Message) > 4096 {
				return nil, ErrInvalidReceipt
			}
			decoder := json.NewDecoder(strings.NewReader(terminated.Message))
			decoder.DisallowUnknownFields()
			var got provider.InputReceipt
			if decoder.Decode(&got) != nil || decoder.Decode(new(any)) != io.EOF || got != request.ExpectedInputReceipt() {
				return nil, ErrInvalidReceipt
			}
			receipt = &got
		}
	}
	return receipt, nil
}
