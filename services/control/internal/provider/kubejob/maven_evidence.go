package kubejob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type MavenEvidenceLedger interface {
	MavenEvidence(context.Context, provider.SubmitRequest, string) (artifact.Ref, error)
	RecordMavenEvidence(context.Context, provider.SubmitRequest, string, artifact.Ref) error
}

type MavenEvidence struct {
	Version        int    `json:"version"`
	Namespace      string `json:"Namespace"`
	JobUID         string `json:"JobUID"`
	PodUID         string `json:"PodUID"`
	AttemptID      string `json:"AttemptID"`
	TaskSpecDigest string `json:"TaskSpecDigest"`
	ProfileDigest  string `json:"ProfileDigest"`
	Image          string `json:"Image"`
	ResultsClaim   string `json:"ResultsClaim"`
	ReportDigest   string `json:"ReportDigest"`
	ExitCode       int32  `json:"ExitCode"`
	JUnit          []byte `json:"JUnit"`
}

// CheckpointMavenEvidence is the reconciliation boundary for passing Maven
// evidence. It returns a reference only after the attempt ledger records it.
// It does not authorize deletion or change the attempt's result status.
func (c *Client) CheckpointMavenEvidence(ctx context.Context, ledger MavenEvidenceLedger, store artifact.Store,
	request provider.SubmitRequest, mavenJobUID string, taskBytes, profileBytes []byte, openReport func(context.Context, string) (io.ReadCloser, error),
) (artifact.Ref, error) {
	if ledger == nil || store == nil || openReport == nil || request.KnownJob.ID == "" || mavenJobUID == "" {
		return artifact.Ref{}, provider.ErrInvalidSubmission
	}
	if err := request.ValidateForDispatch(); err != nil {
		return artifact.Ref{}, err
	}
	if _, _, err := decodeMavenInputs(request, taskBytes, profileBytes); err != nil {
		return artifact.Ref{}, err
	}
	ref, err := ledger.MavenEvidence(ctx, request, mavenJobUID)
	if err != nil {
		return artifact.Ref{}, err
	}
	if ref != (artifact.Ref{}) {
		data, err := store.Get(ctx, ref.Digest, ref.SizeBytes)
		if err != nil {
			return artifact.Ref{}, err
		}
		if int64(len(data)) != ref.SizeBytes || artifact.Digest(data) != ref.Digest {
			return artifact.Ref{}, artifact.ErrCorrupt
		}
		return ref, nil
	}
	job, err := c.jobs.Get(ctx, mavenJobName(request), metav1.GetOptions{})
	if err != nil {
		return artifact.Ref{}, err
	}
	if string(job.UID) != mavenJobUID {
		return artifact.Ref{}, provider.ErrAttemptConflict
	}
	pods, err := c.pods.List(ctx, metav1.ListOptions{LabelSelector: labels.Set{batchv1.ControllerUidLabel: request.KnownJob.ID}.String()})
	if err != nil {
		return artifact.Ref{}, err
	}
	evidenceRequest := request
	evidenceRequest.KnownJob.ID = mavenJobUID
	ref, err = RetainMavenEvidence(ctx, store, evidenceRequest, taskBytes, profileBytes, job, pods.Items, openReport)
	if err != nil {
		return artifact.Ref{}, err
	}
	if err := ledger.RecordMavenEvidence(ctx, request, mavenJobUID, ref); err != nil {
		return artifact.Ref{}, fmt.Errorf("record Maven evidence checkpoint: %w", err)
	}
	return ref, nil
}

func mavenDispatchDigest(request provider.SubmitRequest) string {
	request.KnownJob = provider.JobRef{}
	data, _ := json.Marshal(request) // SubmitRequest contains only JSON-encodable fields.
	return strings.TrimPrefix(artifact.Digest(data), "sha256:")
}

// RetainMavenEvidence verifies and retains passing evidence for the recorded
// Job. The caller must supply fresh API observations and a trusted read-only
// report transport for the attempt-exclusive results claim. Keep the returned
// reference durably before requesting cleanup. This does not finalize a run.
func RetainMavenEvidence(ctx context.Context, store artifact.Store, request provider.SubmitRequest,
	taskBytes, profileBytes []byte, job *batchv1.Job, pods []corev1.Pod,
	openReport func(context.Context, string) (io.ReadCloser, error),
) (artifact.Ref, error) {
	if err := request.ValidateForDispatch(); err != nil {
		return artifact.Ref{}, err
	}
	if store == nil || openReport == nil || job == nil || request.KnownJob.ID == "" || job.Namespace == "" ||
		string(job.UID) != request.KnownJob.ID || job.Name != mavenJobName(request) || job.Annotations[bindingAnnotation] != mavenDispatchDigest(request) || len(pods) != 1 {
		return artifact.Ref{}, provider.ErrAttemptConflict
	}
	complete := false
	for _, c := range job.Status.Conditions {
		if c.Status == corev1.ConditionTrue {
			if c.Type == batchv1.JobFailed {
				return artifact.Ref{}, errors.New("Maven Job failed")
			}
			complete = complete || c.Type == batchv1.JobComplete
		}
	}
	if !complete {
		return artifact.Ref{}, errors.New("Maven Job is not complete")
	}
	spec, profile, err := decodeMavenInputs(request, taskBytes, profileBytes)
	if err != nil {
		return artifact.Ref{}, err
	}
	pod := &pods[0]
	owner := metav1.GetControllerOfNoCopy(pod)
	if pod.UID == "" || pod.Namespace != job.Namespace || owner == nil || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != job.Name || owner.UID != job.UID ||
		pod.Status.Phase != corev1.PodSucceeded || len(pod.Status.ContainerStatuses) != 1 || len(pod.Spec.Containers) != 1 || len(job.Spec.Template.Spec.Containers) != 1 {
		return artifact.Ref{}, provider.ErrAttemptConflict
	}
	container, status := pod.Spec.Containers[0], pod.Status.ContainerStatuses[0]
	_, digest, _ := strings.Cut(container.Image, "@")
	if container.Name != "maven" || status.Name != container.Name || status.State.Terminated == nil || !pinnedImage.MatchString(container.Image) ||
		container.Image != job.Spec.Template.Spec.Containers[0].Image || digest != profile.WorkerImage.Digest {
		return artifact.Ref{}, provider.ErrAttemptConflict
	}
	claim := func(spec corev1.PodSpec) string {
		for _, volume := range spec.Volumes {
			if volume.Name == "results" && volume.PersistentVolumeClaim != nil {
				return volume.PersistentVolumeClaim.ClaimName
			}
		}
		return ""
	}
	results := claim(job.Spec.Template.Spec)
	if results == "" || claim(pod.Spec) != results {
		return artifact.Ref{}, provider.ErrAttemptConflict
	}
	limit := min(profile.Limits.MaxArtifactBytes, int64(report.MaxReportBytes))
	reader, err := openReport(ctx, results)
	if err != nil {
		return artifact.Ref{}, err
	}
	xml, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err := errors.Join(err, reader.Close()); err != nil {
		return artifact.Ref{}, err
	}
	exit := status.State.Terminated.ExitCode
	if _, err := VerifyMavenReport(spec, profile, exit, xml); err != nil {
		return artifact.Ref{}, err
	}
	data, err := json.Marshal(MavenEvidence{
		Version: 1, Namespace: job.Namespace, JobUID: string(job.UID), PodUID: string(pod.UID),
		AttemptID: request.AttemptID, TaskSpecDigest: request.TaskSpecDigest, ProfileDigest: request.ProfileDigest,
		Image: container.Image, ResultsClaim: results, ReportDigest: artifact.Digest(xml), ExitCode: exit, JUnit: xml,
	})
	if err != nil {
		return artifact.Ref{}, err
	}
	want := artifact.Ref{Digest: artifact.Digest(data), SizeBytes: int64(len(data))}
	got, err := store.Put(ctx, data)
	if err != nil {
		return artifact.Ref{}, fmt.Errorf("retain Maven evidence: %w", err)
	}
	if got != want {
		return artifact.Ref{}, artifact.ErrCorrupt
	}
	recovered, err := store.Get(ctx, got.Digest, got.SizeBytes)
	if err != nil {
		return artifact.Ref{}, fmt.Errorf("read retained Maven evidence: %w", err)
	}
	if !bytes.Equal(recovered, data) {
		return artifact.Ref{}, artifact.ErrCorrupt
	}
	return got, nil
}

func DecodeMavenEvidence(data []byte) (MavenEvidence, error) {
	var evidence MavenEvidence
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&evidence); err != nil {
		return MavenEvidence{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return MavenEvidence{}, fmt.Errorf("Maven evidence contains trailing data")
	}
	if evidence.Version != 1 || evidence.Namespace == "" || evidence.JobUID == "" || evidence.PodUID == "" ||
		evidence.AttemptID == "" || evidence.TaskSpecDigest == "" || evidence.ProfileDigest == "" ||
		!pinnedImage.MatchString(evidence.Image) || evidence.ResultsClaim == "" || evidence.ExitCode != 0 ||
		artifact.Digest(evidence.JUnit) != evidence.ReportDigest {
		return MavenEvidence{}, errors.New("Maven evidence identity or integrity is invalid")
	}
	return evidence, nil
}

// VerifyMavenReport verifies a passing report for an already bound attempt.
// The caller must obtain both report and exit status from that attempt's
// recorded Job and retain the evidence separately. This is not a run verdict.
func VerifyMavenReport(spec execution.TaskSpec, profile execution.ExecutionProfile, exitCode int32, content []byte) (report.Summary, error) {
	if err := spec.Validate(); err != nil {
		return report.Summary{}, err
	}
	if err := profile.Validate(); err != nil {
		return report.Summary{}, err
	}
	summary, err := report.Parse(profile.TestSelection.ReportMediaType, content, spec.ExpectedTestIDs, profile.Limits.MaxArtifactBytes)
	if err != nil {
		return report.Summary{}, err
	}
	if exitCode != 0 || !summary.EvidenceComplete || len(summary.UnexpectedTestIDs) != 0 || len(summary.SkippedTestIDs) != 0 ||
		len(summary.FailedTestIDs) != 0 || len(summary.ExecutedTestIDs) < profile.TestSelection.MinimumTestCount {
		return summary, errors.New("Maven exit and exact JUnit inventory do not establish passing test evidence")
	}
	return summary, nil
}
