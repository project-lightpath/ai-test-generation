package kubejob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

const preparationMessageLimit = 4096 // Kubernetes' per-container termination message limit.

var ErrKubernetesCleanupPending = errors.New("Kubernetes execution cleanup is pending")

type ExecutionAPI interface {
	Namespace() string
	CreateJob(context.Context, *batchv1.Job) (*batchv1.Job, error)
	GetJob(context.Context, string) (*batchv1.Job, error)
	DeleteJob(context.Context, string, types.UID, string) error
	CreateClaim(context.Context, *corev1.PersistentVolumeClaim) (*corev1.PersistentVolumeClaim, error)
	GetClaim(context.Context, string) (*corev1.PersistentVolumeClaim, error)
	DeleteClaim(context.Context, string, types.UID, string) error
	CreatePolicy(context.Context, *networkingv1.NetworkPolicy) (*networkingv1.NetworkPolicy, error)
	GetPolicy(context.Context, string) (*networkingv1.NetworkPolicy, error)
	ListPolicies(context.Context) ([]networkingv1.NetworkPolicy, error)
	DeletePolicy(context.Context, string, types.UID, string) error
	ListPodsForJob(context.Context, string) ([]corev1.Pod, error)
}

type ProviderClock interface {
	Now() time.Time
}

type ExecutionProviderConfig struct {
	Namespace                  string
	Inputs                     Config
	Maven                      MavenConfig
	StorageClass               string
	WorkspaceSize, ResultsSize string
	PreparationEgress          []networkingv1.NetworkPolicyEgressRule
}

type KubernetesProvider struct {
	api       ExecutionAPI
	stages    provider.ExecutionStageStore
	inputs    execution.AttemptInputStore
	artifacts artifact.Store
	evidence  MavenEvidenceLedger
	config    ExecutionProviderConfig
	clock     ProviderClock
}

func NewKubernetesProvider(api ExecutionAPI, stages provider.ExecutionStageStore, inputs execution.AttemptInputStore,
	artifacts artifact.Store, evidence MavenEvidenceLedger, config ExecutionProviderConfig, clock ProviderClock,
) (*KubernetesProvider, error) {
	if api == nil || stages == nil || inputs == nil || artifacts == nil || evidence == nil || clock == nil {
		return nil, errors.New("Kubernetes execution requires API, stage, input, artifact, evidence, and clock dependencies")
	}
	if err := validateConfig(config.Inputs); err != nil {
		return nil, err
	}
	if err := validateMavenConfig(config.Maven); err != nil {
		return nil, err
	}
	if len(validation.IsDNS1123Label(config.Namespace)) != 0 || api.Namespace() != config.Namespace || config.Inputs.RequiredSCC != config.Maven.RequiredSCC ||
		len(validation.IsDNS1123Subdomain(config.StorageClass)) != 0 || validatePreparationEgress(config.PreparationEgress) != nil {
		return nil, errors.New("preparation and Maven Jobs require one namespace, SCC, and explicit storage class")
	}
	for _, value := range []string{config.WorkspaceSize, config.ResultsSize} {
		quantity, err := resource.ParseQuantity(value)
		if err != nil || quantity.Sign() <= 0 {
			return nil, errors.New("execution PVC sizes must be positive Kubernetes quantities")
		}
	}
	return &KubernetesProvider{api: api, stages: stages, inputs: inputs, artifacts: artifacts, evidence: evidence, config: config, clock: clock}, nil
}

func validateMavenConfig(config MavenConfig) error {
	if !pinnedImage.MatchString(config.Image) || len(validation.IsDNS1123Subdomain(config.ServiceAccount)) != 0 ||
		(config.RequiredSCC != "" && len(validation.IsDNS1123Subdomain(config.RequiredSCC)) != 0) {
		return errors.New("Maven Job requires a pinned image and service account")
	}
	return nil
}

func validatePreparationEgress(rules []networkingv1.NetworkPolicyEgressRule) error {
	if len(rules) == 0 {
		return errors.New("preparation requires explicit destination and port allow rules")
	}
	for _, rule := range rules {
		if len(rule.To) == 0 || len(rule.Ports) == 0 {
			return errors.New("preparation egress rules must constrain both destination and port")
		}
		for _, peer := range rule.To {
			restricted := false
			if peer.IPBlock != nil {
				_, cidr, err := net.ParseCIDR(peer.IPBlock.CIDR)
				if err != nil {
					return errors.New("preparation egress CIDR is invalid")
				}
				bits, _ := cidr.Mask.Size()
				if bits == 0 {
					return errors.New("unrestricted preparation egress CIDRs are forbidden")
				}
				restricted = true
			}
			for _, selector := range []*metav1.LabelSelector{peer.NamespaceSelector, peer.PodSelector} {
				if selector == nil {
					continue
				}
				parsed, err := metav1.LabelSelectorAsSelector(selector)
				if err != nil || parsed.Empty() {
					return errors.New("preparation egress selectors must be nonempty and valid")
				}
				restricted = true
			}
			if !restricted || peer.IPBlock != nil && (peer.NamespaceSelector != nil || peer.PodSelector != nil) {
				return errors.New("preparation egress peer is unrestricted or ambiguous")
			}
		}
		for _, port := range rule.Ports {
			if port.Port == nil || port.Port.Type != intstr.Int || port.Port.IntVal < 1 || port.Port.IntVal > 65535 ||
				port.Protocol != nil && *port.Protocol != corev1.ProtocolTCP && *port.Protocol != corev1.ProtocolUDP {
				return errors.New("preparation egress ports must be explicit TCP or UDP ports")
			}
		}
	}
	return nil
}

// ValidatePreparationEgress checks that acquisition destinations and ports are bounded.
func ValidatePreparationEgress(rules []networkingv1.NetworkPolicyEgressRule) error {
	return validatePreparationEgress(rules)
}

func (p *KubernetesProvider) Submit(ctx context.Context, request provider.SubmitRequest) (provider.JobRef, error) {
	if err := request.ValidateForDispatch(); err != nil {
		return provider.JobRef{}, &provider.SubmissionError{Category: "invalid_input", Err: err}
	}
	_, profile, err := execution.LoadExecutionInputs(ctx, p.inputs, request, imageDigest(p.config.Maven.Image))
	if err != nil {
		return provider.JobRef{}, &provider.SubmissionError{Category: "invalid_input", Err: err}
	}
	if profile.Target.BuildTool.Kind != "maven" {
		return provider.JobRef{}, &provider.SubmissionError{Category: "profile_unapproved", Err: provider.ErrInvalidSubmission}
	}
	stage, err := p.getStage(ctx, request)
	if errors.Is(err, provider.ErrStageNotFound) {
		if request.KnownJob.ID != "" {
			return provider.JobRef{}, provider.ErrAttemptConflict
		}
		stage = initialExecutionStage(request)
		if err := p.stages.CreateExecutionStage(ctx, request, stage); err != nil && !errors.Is(err, provider.ErrStageConflict) {
			return provider.JobRef{}, err
		}
		stage, err = p.getStage(ctx, request)
	}
	if err != nil {
		return provider.JobRef{}, err
	}
	if request.KnownJob.ID != "" && request.KnownJob != stage.ProviderJob {
		return provider.JobRef{}, provider.ErrAttemptConflict
	}
	if stage.State != "preparing" {
		return stage.ProviderJob, nil
	}
	if err := p.ensureClaims(ctx, request, &stage); err != nil {
		return provider.JobRef{}, classifyAPIError(err)
	}
	jobRequest := request
	jobRequest.KnownJob = provider.JobRef{}
	job, err := PreparationJob(p.config.Inputs, jobRequest, p.config.Maven.Image, stage.WorkspaceClaim)
	if err != nil {
		return provider.JobRef{}, &provider.SubmissionError{Category: "invalid_input", Err: err}
	}
	policy, err := p.preparationPolicy(request, job.Name)
	if err != nil {
		return provider.JobRef{}, err
	}
	actualPolicy, err := p.createOrGetPolicy(ctx, policy)
	if err != nil {
		return provider.JobRef{}, classifyAPIError(err)
	}
	if err := p.ensureExclusiveEgressPolicy(ctx, job.Spec.Template.Labels, actualPolicy.Name); err != nil {
		return provider.JobRef{}, classifyAPIError(err)
	}
	if stage.PreparationPolicy.ID != "" && stage.PreparationPolicy.ID != string(actualPolicy.UID) {
		return provider.JobRef{}, provider.ErrAttemptConflict
	}
	var prepJob *batchv1.Job
	if stage.PreparationJob.ID == "" {
		prepJob, err = p.createOrGetPreparationJob(ctx, job)
	} else {
		prepJob, err = p.api.GetJob(ctx, job.Name)
		if err == nil {
			if _, verifyErr := matchJob(job, prepJob, stage.PreparationJob); verifyErr != nil || string(prepJob.UID) != stage.PreparationJob.ID {
				return provider.JobRef{}, provider.ErrAttemptConflict
			}
		}
	}
	if err != nil {
		return provider.JobRef{}, classifyAPIError(err)
	}
	if stage.PreparationJob.ID == "" || stage.PreparationPolicy.ID == "" || stage.WorkspaceClaimUID == "" || stage.ResultsClaimUID == "" {
		next := stage
		next.Version++
		next.PreparationJob = provider.JobRef{ID: string(prepJob.UID)}
		next.PreparationPolicy = provider.JobRef{ID: string(actualPolicy.UID)}
		if err := p.stages.UpdateExecutionStage(ctx, request, stage.Version, next); err != nil {
			return provider.JobRef{}, &provider.SubmissionError{Category: "provider_unavailable", OutcomeUnknown: true, Err: err}
		}
	}
	return stage.ProviderJob, nil
}

func (p *KubernetesProvider) Observe(ctx context.Context, request provider.SubmitRequest) (provider.Observation, error) {
	if err := request.ValidateForDispatch(); err != nil || request.KnownJob.ID == "" {
		return provider.Observation{}, provider.ErrInvalidSubmission
	}
	stage, err := p.getStage(ctx, request)
	if err != nil {
		return provider.Observation{}, err
	}
	if request.KnownJob != stage.ProviderJob {
		return provider.Observation{}, provider.ErrAttemptConflict
	}
	switch stage.State {
	case "preparing":
		return p.observePreparation(ctx, request, stage)
	case "prepared":
		if err := p.startMaven(ctx, request, stage); err != nil {
			return provider.Observation{}, err
		}
		return p.observation(request, provider.StatusRunning, "", false), nil
	case "executing", "completed":
		return p.observeMaven(ctx, request, stage)
	case "failed":
		return p.observation(request, provider.StatusFailed, stage.FailureCategory, true), nil
	case "cancel_requested":
		return p.observeCancellation(ctx, request, stage)
	case "cancelled":
		return p.observation(request, provider.StatusCancelled, "", true), nil
	case "outcome_unknown":
		return p.observation(request, provider.StatusOutcomeUnknown, "unknown", false), nil
	default:
		return provider.Observation{}, provider.ErrAttemptConflict
	}
}

func (p *KubernetesProvider) Cancel(ctx context.Context, request provider.SubmitRequest) (provider.Observation, error) {
	if err := request.ValidateForDispatch(); err != nil || request.KnownJob.ID == "" {
		return provider.Observation{}, provider.ErrInvalidSubmission
	}
	stage, err := p.getStage(ctx, request)
	if err != nil {
		return provider.Observation{}, err
	}
	if request.KnownJob != stage.ProviderJob {
		return provider.Observation{}, provider.ErrAttemptConflict
	}
	switch stage.State {
	case "completed":
		return p.observation(request, provider.StatusCompleted, "", true), nil
	case "failed":
		return p.observation(request, provider.StatusFailed, stage.FailureCategory, true), nil
	case "cancelled":
		return p.observation(request, provider.StatusCancelled, "", true), nil
	case "outcome_unknown":
		return p.observation(request, provider.StatusOutcomeUnknown, "unknown", false), nil
	}
	if stage.State != "cancel_requested" {
		next := stage
		next.Version++
		next.State = "cancel_requested"
		if err := p.stages.UpdateExecutionStage(ctx, request, stage.Version, next); err != nil {
			if !errors.Is(err, provider.ErrStageConflict) {
				return provider.Observation{}, err
			}
			stage, err = p.getStage(ctx, request)
			if err != nil {
				return provider.Observation{}, err
			}
			if stage.State != "cancel_requested" {
				return provider.Observation{}, provider.ErrStageConflict
			}
		} else {
			stage = next
		}
	}
	return p.observeCancellation(ctx, request, stage)
}

func (p *KubernetesProvider) Cleanup(ctx context.Context, request provider.SubmitRequest) error {
	if err := request.ValidateForDispatch(); err != nil || request.KnownJob.ID == "" {
		return provider.ErrInvalidSubmission
	}
	stage, err := p.getStage(ctx, request)
	if err != nil {
		return err
	}
	if request.KnownJob != stage.ProviderJob || stage.State != "completed" || stage.MavenJob.ID == "" {
		return ErrKubernetesCleanupPending
	}
	ref, err := p.evidence.MavenEvidence(ctx, request, stage.MavenJob.ID)
	if err != nil || ref == (artifact.Ref{}) {
		if err != nil {
			return err
		}
		return ErrKubernetesCleanupPending
	}
	content, err := p.artifacts.Get(ctx, ref.Digest, ref.SizeBytes)
	if err != nil {
		return err
	}
	if int64(len(content)) != ref.SizeBytes || artifact.Digest(content) != ref.Digest {
		return artifact.ErrCorrupt
	}
	return p.deleteStageResources(ctx, request, stage)
}

func (p *KubernetesProvider) observeCancellation(ctx context.Context, request provider.SubmitRequest, stage provider.ExecutionStageRecord) (provider.Observation, error) {
	if stage.MavenJob.ID != "" {
		name := mavenJobName(request)
		job, err := p.api.GetJob(ctx, name)
		if err == nil {
			if string(job.UID) != stage.MavenJob.ID {
				return provider.Observation{}, provider.ErrAttemptConflict
			}
			status, failure := executionJobStatus(job)
			if status == provider.StatusCompleted {
				next := stage
				next.Version++
				next.State = "completed"
				if err := p.stages.UpdateExecutionStage(ctx, request, stage.Version, next); err != nil {
					return provider.Observation{}, err
				}
				return p.observation(request, provider.StatusCompleted, "", true), nil
			}
			if status == provider.StatusFailed {
				return p.failStage(ctx, request, stage, failure)
			}
			if err := p.api.DeleteJob(ctx, name, job.UID, job.ResourceVersion); err != nil && !apierrors.IsNotFound(err) {
				return provider.Observation{}, err
			}
		} else if !apierrors.IsNotFound(err) {
			return provider.Observation{}, err
		}
	}
	if stage.PreparationJob.ID != "" {
		jobRequest := request
		jobRequest.KnownJob = provider.JobRef{}
		want, err := PreparationJob(p.config.Inputs, jobRequest, p.config.Maven.Image, stage.WorkspaceClaim)
		if err != nil {
			return provider.Observation{}, err
		}
		job, err := p.api.GetJob(ctx, want.Name)
		if err == nil {
			if string(job.UID) != stage.PreparationJob.ID {
				return provider.Observation{}, provider.ErrAttemptConflict
			}
			if err := p.api.DeleteJob(ctx, want.Name, job.UID, job.ResourceVersion); err != nil && !apierrors.IsNotFound(err) {
				return provider.Observation{}, err
			}
		} else if !apierrors.IsNotFound(err) {
			return provider.Observation{}, err
		}
	}
	if err := p.deleteStageResources(ctx, request, stage); errors.Is(err, ErrKubernetesCleanupPending) {
		return p.observation(request, provider.StatusCancelRequested, "", false), nil
	} else if err != nil {
		return provider.Observation{}, err
	}
	next := stage
	next.Version++
	next.State = "cancelled"
	if err := p.stages.UpdateExecutionStage(ctx, request, stage.Version, next); err != nil {
		return provider.Observation{}, err
	}
	return p.observation(request, provider.StatusCancelled, "", true), nil
}

func (p *KubernetesProvider) deleteStageResources(ctx context.Context, request provider.SubmitRequest, stage provider.ExecutionStageRecord) error {
	if stage.MavenJob.ID != "" {
		if err := p.deleteJobAndConfirm(ctx, mavenJobName(request), stage.MavenJob.ID); err != nil {
			return err
		}
	}
	if stage.PreparationJob.ID != "" {
		jobRequest := request
		jobRequest.KnownJob = provider.JobRef{}
		want, err := PreparationJob(p.config.Inputs, jobRequest, p.config.Maven.Image, stage.WorkspaceClaim)
		if err != nil {
			return err
		}
		if err := p.deleteJobAndConfirm(ctx, want.Name, stage.PreparationJob.ID); err != nil {
			return err
		}
	}
	if stage.MavenPolicy.ID != "" {
		if err := p.deletePolicyAndConfirm(ctx, mavenJobName(request), stage.MavenPolicy.ID); err != nil {
			return err
		}
	}
	if stage.PreparationPolicy.ID != "" {
		if err := p.deletePolicyAndConfirm(ctx, preparationPolicyName(request), stage.PreparationPolicy.ID); err != nil {
			return err
		}
	}
	if stage.WorkspaceClaimUID != "" {
		if err := p.deleteClaimAndConfirm(ctx, stage.WorkspaceClaim, stage.WorkspaceClaimUID); err != nil {
			return err
		}
	}
	if stage.ResultsClaimUID != "" {
		if err := p.deleteClaimAndConfirm(ctx, stage.ResultsClaim, stage.ResultsClaimUID); err != nil {
			return err
		}
	}
	return nil
}

func (p *KubernetesProvider) deleteJobAndConfirm(ctx context.Context, name, expectedUID string) error {
	job, err := p.api.GetJob(ctx, name)
	if apierrors.IsNotFound(err) {
		return p.confirmNoPods(ctx, expectedUID)
	}
	if err != nil {
		return err
	}
	if string(job.UID) != expectedUID {
		return provider.ErrAttemptConflict
	}
	if err := p.api.DeleteJob(ctx, name, job.UID, job.ResourceVersion); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	job, err = p.api.GetJob(ctx, name)
	if err == nil {
		if string(job.UID) != expectedUID {
			return provider.ErrAttemptConflict
		}
		return ErrKubernetesCleanupPending
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	return p.confirmNoPods(ctx, expectedUID)
}

func (p *KubernetesProvider) confirmNoPods(ctx context.Context, uid string) error {
	pods, err := p.api.ListPodsForJob(ctx, uid)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if podOwnedBy(pod, types.UID(uid)) {
			return ErrKubernetesCleanupPending
		}
	}
	return nil
}

func (p *KubernetesProvider) deletePolicyAndConfirm(ctx context.Context, name, expectedUID string) error {
	policy, err := p.api.GetPolicy(ctx, name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(policy.UID) != expectedUID {
		return provider.ErrAttemptConflict
	}
	if err := p.api.DeletePolicy(ctx, name, policy.UID, policy.ResourceVersion); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if _, err := p.api.GetPolicy(ctx, name); err == nil {
		return ErrKubernetesCleanupPending
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (p *KubernetesProvider) deleteClaimAndConfirm(ctx context.Context, name, expectedUID string) error {
	claim, err := p.api.GetClaim(ctx, name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(claim.UID) != expectedUID {
		return provider.ErrAttemptConflict
	}
	if err := p.api.DeleteClaim(ctx, name, claim.UID, claim.ResourceVersion); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if _, err := p.api.GetClaim(ctx, name); err == nil {
		return ErrKubernetesCleanupPending
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (p *KubernetesProvider) observePreparation(ctx context.Context, request provider.SubmitRequest, stage provider.ExecutionStageRecord) (provider.Observation, error) {
	jobRequest := request
	jobRequest.KnownJob = provider.JobRef{}
	want, err := PreparationJob(p.config.Inputs, jobRequest, p.config.Maven.Image, stage.WorkspaceClaim)
	if err != nil {
		return provider.Observation{}, err
	}
	prepPolicy, err := p.preparationPolicy(request, want.Name)
	if err != nil {
		return provider.Observation{}, err
	}
	if err := p.ensurePolicy(ctx, prepPolicy, want.Spec.Template.Labels, stage.PreparationPolicy); err != nil {
		return provider.Observation{}, err
	}
	if err := p.verifyClaims(ctx, request, stage); err != nil {
		return provider.Observation{}, err
	}
	job, err := p.api.GetJob(ctx, want.Name)
	if apierrors.IsNotFound(err) {
		return p.observation(request, provider.StatusOutcomeUnknown, "unknown", false), nil
	}
	if err != nil {
		return provider.Observation{}, err
	}
	if _, err := matchJob(want, job, stage.PreparationJob); err != nil || string(job.UID) != stage.PreparationJob.ID {
		return provider.Observation{}, provider.ErrAttemptConflict
	}
	status, _ := executionJobStatus(job)
	if status == provider.StatusFailed {
		return p.failStage(ctx, request, stage, "worker_setup_failed")
	}
	if status != provider.StatusCompleted {
		return p.observation(request, status, "", false), nil
	}
	handoff, err := p.readPreparationHandoff(ctx, request, stage, job)
	if err != nil {
		return p.failStage(ctx, request, stage, "materialization_failed")
	}
	next := stage
	next.Version++
	next.State = "prepared"
	next.PreparedHandoff = &handoff
	if err := p.stages.UpdateExecutionStage(ctx, request, stage.Version, next); err != nil {
		if errors.Is(err, provider.ErrStageConflict) {
			return p.Observe(ctx, request)
		}
		return provider.Observation{}, err
	}
	if err := p.startMaven(ctx, request, next); err != nil {
		return provider.Observation{}, err
	}
	return p.observation(request, provider.StatusRunning, "", false), nil
}

func (p *KubernetesProvider) observeMaven(ctx context.Context, request provider.SubmitRequest, stage provider.ExecutionStageRecord) (provider.Observation, error) {
	jobRequest := request
	jobRequest.KnownJob = provider.JobRef{}
	config := p.config.Maven
	config.PreparedClaim, config.ResultsClaim = stage.WorkspaceClaim, stage.ResultsClaim
	taskBytes, profileBytes, err := p.readInputs(ctx, request)
	if err != nil {
		return provider.Observation{}, err
	}
	want, policy, err := MavenJob(config, jobRequest, taskBytes, profileBytes, *stage.PreparedHandoff)
	if err != nil {
		return provider.Observation{}, err
	}
	if err := p.ensurePolicy(ctx, policy, want.Spec.Template.Labels, stage.MavenPolicy); err != nil {
		return provider.Observation{}, err
	}
	if err := p.verifyClaims(ctx, request, stage); err != nil {
		return provider.Observation{}, err
	}
	job, err := p.api.GetJob(ctx, want.Name)
	if apierrors.IsNotFound(err) {
		return p.observation(request, provider.StatusOutcomeUnknown, "unknown", false), nil
	}
	if err != nil {
		return provider.Observation{}, err
	}
	if err := matchExecutionJob(want, job); err != nil || string(job.UID) != stage.MavenJob.ID {
		return provider.Observation{}, provider.ErrAttemptConflict
	}
	status, failure := executionJobStatus(job)
	if status == provider.StatusFailed {
		return p.failStage(ctx, request, stage, failure)
	}
	if status == provider.StatusCompleted && stage.State != "completed" {
		next := stage
		next.Version++
		next.State = "completed"
		if err := p.stages.UpdateExecutionStage(ctx, request, stage.Version, next); err != nil {
			if errors.Is(err, provider.ErrStageConflict) {
				return p.Observe(ctx, request)
			}
			return provider.Observation{}, err
		}
	}
	return p.observation(request, status, "", status == provider.StatusCompleted), nil
}

func (p *KubernetesProvider) startMaven(ctx context.Context, request provider.SubmitRequest, stage provider.ExecutionStageRecord) error {
	jobRequest := request
	jobRequest.KnownJob = provider.JobRef{}
	config := p.config.Maven
	config.PreparedClaim, config.ResultsClaim = stage.WorkspaceClaim, stage.ResultsClaim
	if err := p.verifyClaims(ctx, request, stage); err != nil {
		return err
	}
	taskBytes, err := p.inputs.Get(ctx, request.TaskSpecDigest, request.TaskSpecArtifact.SizeBytes)
	if err != nil {
		return err
	}
	profileBytes, err := p.inputs.Get(ctx, request.ProfileDigest, request.ProfileArtifact.SizeBytes)
	if err != nil {
		return err
	}
	want, policy, err := MavenJob(config, jobRequest, taskBytes, profileBytes, *stage.PreparedHandoff)
	if err != nil {
		return err
	}
	actualPolicy, err := p.createOrGetPolicy(ctx, policy)
	if err != nil {
		return err
	}
	if err := p.ensureExclusiveEgressPolicy(ctx, want.Spec.Template.Labels, actualPolicy.Name); err != nil {
		return err
	}
	job, err := p.createOrGetMavenJob(ctx, want)
	if err != nil {
		return err
	}
	next := stage
	next.Version++
	next.State = "executing"
	next.MavenJob = provider.JobRef{ID: string(job.UID)}
	next.MavenPolicy = provider.JobRef{ID: string(actualPolicy.UID)}
	if err := p.stages.UpdateExecutionStage(ctx, request, stage.Version, next); err != nil {
		if errors.Is(err, provider.ErrStageConflict) {
			current, getErr := p.getStage(ctx, request)
			if getErr == nil && current.State == "executing" && current.MavenJob.ID == next.MavenJob.ID && current.MavenPolicy.ID == next.MavenPolicy.ID {
				return nil
			}
		}
		return err
	}
	return nil
}

func (p *KubernetesProvider) ensureClaims(ctx context.Context, request provider.SubmitRequest, stage *provider.ExecutionStageRecord) error {
	for _, item := range []struct {
		name, size, uid string
		set             func(string)
	}{{stage.WorkspaceClaim, p.config.WorkspaceSize, stage.WorkspaceClaimUID, func(uid string) { stage.WorkspaceClaimUID = uid }},
		{stage.ResultsClaim, p.config.ResultsSize, stage.ResultsClaimUID, func(uid string) { stage.ResultsClaimUID = uid }}} {
		want, err := p.pvc(request, item.name, item.size)
		if err != nil {
			return err
		}
		got, err := p.api.CreateClaim(ctx, want)
		if apierrors.IsAlreadyExists(err) {
			got, err = p.api.GetClaim(ctx, item.name)
		}
		if err != nil {
			return err
		}
		if !matchPVC(want, got) || item.uid != "" && item.uid != string(got.UID) {
			return provider.ErrAttemptConflict
		}
		item.set(string(got.UID))
	}
	if stage.WorkspaceClaimUID != "" && stage.ResultsClaimUID != "" {
		return nil
	}
	return errors.New("execution PVC identities were not recorded")
}

func (p *KubernetesProvider) verifyClaims(ctx context.Context, request provider.SubmitRequest, stage provider.ExecutionStageRecord) error {
	for _, item := range []struct {
		name, size, uid string
	}{{stage.WorkspaceClaim, p.config.WorkspaceSize, stage.WorkspaceClaimUID}, {stage.ResultsClaim, p.config.ResultsSize, stage.ResultsClaimUID}} {
		want, err := p.pvc(request, item.name, item.size)
		if err != nil {
			return err
		}
		got, err := p.api.GetClaim(ctx, item.name)
		if err != nil {
			return err
		}
		if !matchPVC(want, got) || string(got.UID) != item.uid {
			return provider.ErrAttemptConflict
		}
	}
	return nil
}

func (p *KubernetesProvider) pvc(request provider.SubmitRequest, name, size string) (*corev1.PersistentVolumeClaim, error) {
	quantity, err := resource.ParseQuantity(size)
	if err != nil {
		return nil, err
	}
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{bindingAnnotation: dispatchDigest(request), "atg.lightpath.io/attempt-id": request.AttemptID}},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &p.config.StorageClass, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: quantity}}},
	}, nil
}

func (p *KubernetesProvider) readPreparationHandoff(ctx context.Context, request provider.SubmitRequest, stage provider.ExecutionStageRecord, job *batchv1.Job) (provider.PreparedHandoff, error) {
	pods, err := p.api.ListPodsForJob(ctx, string(job.UID))
	if err != nil || len(pods) != 1 || pods[0].UID == "" || pods[0].Status.Phase != corev1.PodSucceeded {
		return provider.PreparedHandoff{}, errors.New("preparation Job did not have one successful Pod")
	}
	statuses := pods[0].Status.ContainerStatuses
	if !podOwnedBy(pods[0], job.UID) || len(statuses) != 1 || statuses[0].Name != "prepare-workspace" ||
		statuses[0].State.Terminated == nil || statuses[0].State.Terminated.ExitCode != 0 {
		return provider.PreparedHandoff{}, errors.New("preparation Pod result is not owned or successful")
	}
	message := statuses[0].State.Terminated.Message
	if message == "" || len(message) > preparationMessageLimit {
		return provider.PreparedHandoff{}, errors.New("preparation termination message is unavailable or oversized")
	}
	decoder := json.NewDecoder(strings.NewReader(message))
	decoder.DisallowUnknownFields()
	var handoff provider.PreparedHandoff
	if err := decoder.Decode(&handoff); err != nil {
		return provider.PreparedHandoff{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) || handoff.Status != "workspace_prepared" ||
		handoff.AttemptID != request.AttemptID || handoff.TaskSpecDigest != request.TaskSpecDigest ||
		!preparedPath.MatchString(handoff.Workspace) || stage.WorkspaceClaimUID == "" || stage.ResultsClaimUID == "" {
		return provider.PreparedHandoff{}, provider.ErrAttemptConflict
	}
	return handoff, nil
}

func (p *KubernetesProvider) createOrGetPreparationJob(ctx context.Context, want *batchv1.Job) (*batchv1.Job, error) {
	got, err := p.api.CreateJob(ctx, want)
	if apierrors.IsAlreadyExists(err) {
		got, err = p.api.GetJob(ctx, want.Name)
	}
	if err != nil {
		return nil, err
	}
	if _, err := matchJob(want, got, provider.JobRef{}); err != nil {
		return nil, err
	}
	return got, nil
}

func (p *KubernetesProvider) createOrGetMavenJob(ctx context.Context, want *batchv1.Job) (*batchv1.Job, error) {
	got, err := p.api.CreateJob(ctx, want)
	if apierrors.IsAlreadyExists(err) {
		got, err = p.api.GetJob(ctx, want.Name)
	}
	if err != nil {
		return nil, err
	}
	if err := matchExecutionJob(want, got); err != nil {
		return nil, err
	}
	return got, nil
}

func (p *KubernetesProvider) createOrGetPolicy(ctx context.Context, want *networkingv1.NetworkPolicy) (*networkingv1.NetworkPolicy, error) {
	got, err := p.api.CreatePolicy(ctx, want)
	if apierrors.IsAlreadyExists(err) {
		got, err = p.api.GetPolicy(ctx, want.Name)
	}
	if err != nil {
		return nil, err
	}
	if got == nil || got.Name != want.Name || got.Annotations[bindingAnnotation] != want.Annotations[bindingAnnotation] || !reflect.DeepEqual(got.Spec, want.Spec) {
		return nil, provider.ErrAttemptConflict
	}
	return got, nil
}

func (p *KubernetesProvider) ensurePolicy(ctx context.Context, want *networkingv1.NetworkPolicy, podLabels map[string]string, known provider.JobRef) error {
	actual, err := p.api.GetPolicy(ctx, want.Name)
	if err != nil || actual == nil || string(actual.UID) != known.ID || actual.Annotations[bindingAnnotation] != want.Annotations[bindingAnnotation] || !reflect.DeepEqual(actual.Spec, want.Spec) {
		return provider.ErrAttemptConflict
	}
	return p.ensureExclusiveEgressPolicy(ctx, podLabels, want.Name)
}

func (p *KubernetesProvider) preparationPolicy(request provider.SubmitRequest, jobName string) (*networkingv1.NetworkPolicy, error) {
	if err := validatePreparationEgress(p.config.PreparationEgress); err != nil {
		return nil, err
	}
	rules := append([]networkingv1.NetworkPolicyEgressRule(nil), p.config.PreparationEgress...)
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: preparationPolicyName(request), Annotations: map[string]string{bindingAnnotation: dispatchDigest(request)}},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"atg.lightpath.io/preparation-job": jobName}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: rules,
		},
	}, nil
}

func preparationPolicyName(request provider.SubmitRequest) string {
	sum := sha256.Sum256([]byte(request.SubmissionToken))
	return "atg-prep-egress-" + hex.EncodeToString(sum[:16])
}

func (p *KubernetesProvider) ensureExclusiveEgressPolicy(ctx context.Context, podLabels map[string]string, ownPolicy string) error {
	policies, err := p.api.ListPolicies(ctx)
	if err != nil {
		return err
	}
	set := labels.Set(podLabels)
	for _, policy := range policies {
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		if err != nil {
			return provider.ErrAttemptConflict
		}
		if !selector.Matches(set) || !policyHasEgress(policy) || policy.Name == ownPolicy {
			continue
		}
		if len(policy.Spec.Egress) != 0 {
			return errors.New("another NetworkPolicy can grant egress to the Maven Pod")
		}
	}
	return nil
}

func policyHasEgress(policy networkingv1.NetworkPolicy) bool {
	for _, policyType := range policy.Spec.PolicyTypes {
		if policyType == networkingv1.PolicyTypeEgress {
			return true
		}
	}
	return len(policy.Spec.Egress) > 0
}

func (p *KubernetesProvider) failStage(ctx context.Context, request provider.SubmitRequest, stage provider.ExecutionStageRecord, category string) (provider.Observation, error) {
	next := stage
	next.Version++
	next.State, next.FailureCategory = "failed", category
	if err := p.stages.UpdateExecutionStage(ctx, request, stage.Version, next); err != nil {
		if errors.Is(err, provider.ErrStageConflict) {
			return p.Observe(ctx, request)
		}
		return provider.Observation{}, err
	}
	return p.observation(request, provider.StatusFailed, category, true), nil
}

func (p *KubernetesProvider) readInputs(ctx context.Context, request provider.SubmitRequest) ([]byte, []byte, error) {
	taskBytes, err := p.inputs.Get(ctx, request.TaskSpecDigest, request.TaskSpecArtifact.SizeBytes)
	if err != nil {
		return nil, nil, err
	}
	profileBytes, err := p.inputs.Get(ctx, request.ProfileDigest, request.ProfileArtifact.SizeBytes)
	if err != nil {
		return nil, nil, err
	}
	return taskBytes, profileBytes, nil
}

func (p *KubernetesProvider) observation(request provider.SubmitRequest, status provider.Status, failure string, terminated bool) provider.Observation {
	return provider.Observation{
		SubmissionToken: request.SubmissionToken, TaskID: request.TaskID, AttemptID: request.AttemptID,
		TaskSpecDigest: request.TaskSpecDigest, ProfileID: request.ProfileID, ProfileVersion: request.ProfileVersion,
		ProfileDigest: request.ProfileDigest, Job: request.KnownJob, ProviderRevision: request.KnownJob.ID,
		Status: status, FailureCategory: failure, TerminationConfirmed: terminated, ObservedAt: p.clock.Now().UTC(),
	}
}

func initialExecutionStage(request provider.SubmitRequest) provider.ExecutionStageRecord {
	handle := logicalExecutionID(request.SubmissionToken)
	return provider.ExecutionStageRecord{
		Version: 1, AttemptID: request.AttemptID, SubmissionToken: request.SubmissionToken, TaskSpecDigest: request.TaskSpecDigest,
		ProviderJob: provider.JobRef{ID: handle}, State: "preparing", WorkspaceClaim: "atg-work-" + strings.TrimPrefix(handle, "atg-attempt-"),
		ResultsClaim: "atg-result-" + strings.TrimPrefix(handle, "atg-attempt-"),
	}
}

func (p *KubernetesProvider) getStage(ctx context.Context, request provider.SubmitRequest) (provider.ExecutionStageRecord, error) {
	stage, err := p.stages.GetExecutionStage(ctx, request)
	if err != nil {
		return provider.ExecutionStageRecord{}, err
	}
	if stage.ProviderJob.ID != logicalExecutionID(request.SubmissionToken) {
		return provider.ExecutionStageRecord{}, provider.ErrStageConflict
	}
	return stage, nil
}

func logicalExecutionID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "atg-attempt-" + hex.EncodeToString(sum[:16])
}

func dispatchDigest(request provider.SubmitRequest) string {
	request.KnownJob = provider.JobRef{}
	data, _ := json.Marshal(request)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func imageDigest(image string) string {
	_, digest, _ := strings.Cut(image, "@")
	return digest
}

func matchPVC(want, got *corev1.PersistentVolumeClaim) bool {
	if want == nil || got == nil || got.UID == "" || got.Name != want.Name ||
		got.Annotations[bindingAnnotation] != want.Annotations[bindingAnnotation] ||
		got.Annotations["atg.lightpath.io/attempt-id"] != want.Annotations["atg.lightpath.io/attempt-id"] ||
		got.Spec.StorageClassName == nil || want.Spec.StorageClassName == nil || *got.Spec.StorageClassName != *want.Spec.StorageClassName ||
		!reflect.DeepEqual(got.Spec.AccessModes, want.Spec.AccessModes) {
		return false
	}
	wantSize, wantOK := want.Spec.Resources.Requests[corev1.ResourceStorage]
	gotSize, gotOK := got.Spec.Resources.Requests[corev1.ResourceStorage]
	return wantOK && gotOK && wantSize.Cmp(gotSize) == 0
}

func matchExecutionJob(want, got *batchv1.Job) error {
	if want == nil || got == nil || got.UID == "" || got.Name != want.Name || got.Annotations[bindingAnnotation] != want.Annotations[bindingAnnotation] ||
		got.Spec.BackoffLimit == nil || want.Spec.BackoffLimit == nil || *got.Spec.BackoffLimit != *want.Spec.BackoffLimit ||
		got.Spec.Completions == nil || want.Spec.Completions == nil || *got.Spec.Completions != *want.Spec.Completions ||
		got.Spec.Parallelism == nil || want.Spec.Parallelism == nil || *got.Spec.Parallelism != *want.Spec.Parallelism ||
		got.Spec.ActiveDeadlineSeconds == nil || want.Spec.ActiveDeadlineSeconds == nil || *got.Spec.ActiveDeadlineSeconds != *want.Spec.ActiveDeadlineSeconds ||
		!matchExecutionJobLabels(want, got) || !reflect.DeepEqual(got.Spec.Template.Annotations, want.Spec.Template.Annotations) {
		return provider.ErrAttemptConflict
	}
	a, b := got.Spec.Template.Spec, want.Spec.Template.Spec
	if a.ServiceAccountName != b.ServiceAccountName || a.AutomountServiceAccountToken == nil || b.AutomountServiceAccountToken == nil ||
		*a.AutomountServiceAccountToken != *b.AutomountServiceAccountToken || a.HostNetwork || a.HostPID || a.HostIPC ||
		!reflect.DeepEqual(a.SecurityContext, b.SecurityContext) || len(a.Containers) != len(b.Containers) ||
		len(a.InitContainers) != 0 || len(a.EphemeralContainers) != 0 || !sameVolumes(a.Volumes, b.Volumes) {
		return provider.ErrAttemptConflict
	}
	for i := range b.Containers {
		actual, expected := a.Containers[i], b.Containers[i]
		if actual.Name != expected.Name || actual.Image != expected.Image || !reflect.DeepEqual(actual.Command, expected.Command) ||
			!reflect.DeepEqual(actual.Args, expected.Args) || !reflect.DeepEqual(actual.Env, expected.Env) ||
			!reflect.DeepEqual(actual.SecurityContext, expected.SecurityContext) || !apiequality.Semantic.DeepEqual(actual.Resources, expected.Resources) ||
			!reflect.DeepEqual(actual.VolumeMounts, expected.VolumeMounts) {
			return provider.ErrAttemptConflict
		}
	}
	return nil
}

func matchExecutionJobLabels(want, got *batchv1.Job) bool {
	for key, value := range want.Spec.Template.Labels {
		if actual, ok := got.Spec.Template.Labels[key]; !ok || actual != value {
			return false
		}
	}
	for key, value := range got.Spec.Template.Labels {
		if _, ok := want.Spec.Template.Labels[key]; ok {
			continue
		}
		switch key {
		case batchv1.ControllerUidLabel, "controller-uid":
			if value != string(got.UID) {
				return false
			}
		case batchv1.JobNameLabel, "job-name":
			if value != got.Name {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func sameVolumes(actual, expected []corev1.Volume) bool {
	if len(actual) != len(expected) {
		return false
	}
	for _, want := range expected {
		var got *corev1.Volume
		for i := range actual {
			if actual[i].Name == want.Name {
				got = &actual[i]
				break
			}
		}
		if got == nil || (want.PersistentVolumeClaim != nil && (got.PersistentVolumeClaim == nil || *got.PersistentVolumeClaim != *want.PersistentVolumeClaim)) ||
			(want.EmptyDir != nil && (got.EmptyDir == nil || got.EmptyDir.SizeLimit.Cmp(*want.EmptyDir.SizeLimit) != 0)) {
			return false
		}
	}
	return true
}

func executionJobStatus(job *batchv1.Job) (provider.Status, string) {
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobComplete:
			if job.Status.Succeeded != 1 || job.Status.Active != 0 {
				return provider.StatusOutcomeUnknown, "unknown"
			}
			return provider.StatusCompleted, ""
		case batchv1.JobFailed:
			if condition.Reason == "DeadlineExceeded" {
				return provider.StatusFailed, "timed_out"
			}
			return provider.StatusFailed, "unknown"
		}
	}
	if job.Status.Active > 0 {
		return provider.StatusRunning, ""
	}
	return provider.StatusPending, ""
}

func podOwnedBy(pod corev1.Pod, uid types.UID) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.UID == uid && owner.Controller != nil && *owner.Controller {
			return true
		}
	}
	return false
}

func classifyAPIError(err error) error {
	if err == nil {
		return nil
	}
	if apierrors.IsForbidden(err) {
		return &provider.SubmissionError{Category: "unauthorized", Err: err}
	}
	if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
		return &provider.SubmissionError{Category: "invalid_input", Err: err}
	}
	return &provider.SubmissionError{Category: "provider_unavailable", OutcomeUnknown: true, Err: err}
}

var _ = metav1.DeleteOptions{}
