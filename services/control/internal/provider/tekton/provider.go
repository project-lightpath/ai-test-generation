package tekton

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	networkPolicyUIDAnnotation          = "atg-networkpolicy-egress-uid"
	isolationNetworkPolicyUIDAnnotation = "atg-networkpolicy-isolation-uid"
)

var (
	ErrAlreadyExists       = errors.New("Tekton run already exists")
	ErrNotFound            = errors.New("Tekton run not found")
	ErrCreateAckLost       = errors.New("Tekton run create acknowledgement was lost")
	ErrPolicyCreateAckLost = errors.New("Tekton NetworkPolicy create acknowledgement was lost")
	ErrForbidden           = errors.New("Tekton API request is forbidden")
	ErrInvalidResource     = errors.New("Tekton rejected the run resource")
	ErrCleanupNotReady     = errors.New("Tekton cleanup is not yet safe")
	ErrCleanupPending      = errors.New("Tekton cleanup is pending")
	ErrEvidenceNotDurable  = errors.New("required evidence is not durably acknowledged")
)

// API is the narrow Tekton API boundary. Implementations must use UID and
// resourceVersion preconditions for cancellation/deletion. DeleteRun may return
// confirmed=true only after the run and its owned workload resources are gone.
type API interface {
	CreateRun(context.Context, Resource) (Resource, error)
	GetRun(context.Context, string, RunKind, string) (Resource, error)
	CreateNetworkPolicy(context.Context, *networkingv1.NetworkPolicy) (*networkingv1.NetworkPolicy, error)
	GetNetworkPolicy(context.Context, string) (*networkingv1.NetworkPolicy, error)
	ListNetworkPolicies(context.Context) ([]networkingv1.NetworkPolicy, error)
	DeleteNetworkPolicy(context.Context, *networkingv1.NetworkPolicy) (confirmed bool, err error)
	ConfirmNetworkPolicyDeletion(context.Context, *networkingv1.NetworkPolicy) (confirmed bool, err error)
	RequestCancellation(context.Context, Resource) (Resource, error)
	DeleteRun(context.Context, Resource) (confirmed bool, err error)
	// ConfirmDeletion is read-only and accepts namespace/kind/name/UID even when
	// the run is gone. Confirmation must cover owned workloads using API-visible
	// ownership or durable deletion records, never process-local history or just
	// GetRun NotFound. This must remain valid across provider/client restarts.
	ConfirmDeletion(context.Context, Resource) (confirmed bool, err error)
}

type EvidenceGate interface {
	Durable(context.Context, provider.SubmitRequest) (bool, error)
}

type Clock interface {
	Now() time.Time
}

type Provider struct {
	config   Config
	api      API
	evidence EvidenceGate
	clock    Clock
}

func NewProvider(config Config, api API, evidence EvidenceGate, clock Clock) (*Provider, error) {
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	if api == nil || evidence == nil {
		return nil, fmt.Errorf("Tekton API and durable evidence gates are required")
	}
	if clock == nil {
		return nil, fmt.Errorf("Tekton provider clock is required")
	}
	config.WorkerNodeSelector = cloneWorkerNodeSelector(config.WorkerNodeSelector)
	config.PIDContainerNames = append([]string(nil), config.PIDContainerNames...)
	config.EgressRules = cloneEgressRules(config.EgressRules)
	return &Provider{config: config, api: api, evidence: evidence, clock: clock}, nil
}

func (p *Provider) Submit(ctx context.Context, request provider.SubmitRequest) (provider.JobRef, error) {
	expected, err := Render(p.config, request)
	if err != nil {
		return provider.JobRef{}, err
	}
	actual, err := p.api.GetRun(ctx, p.config.Namespace, p.config.Kind, expected.Metadata.Name)
	if err == nil {
		if request.KnownJob.ID != "" && jobReference(actual) != request.KnownJob {
			return provider.JobRef{}, provider.ErrAttemptConflict
		}
		if err := p.verifyExistingRun(ctx, expected, request, actual); err != nil {
			return provider.JobRef{}, err
		}
		return jobReference(actual), nil
	}
	if !errors.Is(err, ErrNotFound) {
		// The run may still exist or be executing: the failed lookup is an
		// observation failure, not a definite submit outcome, so the attempt
		// must stay unknown until the run is observed again.
		return provider.JobRef{}, &provider.SubmissionError{Category: "provider_unavailable", Err: err, OutcomeUnknown: true}
	}
	if request.KnownJob.ID != "" {
		return provider.JobRef{}, ErrNotFound
	}
	isolationPolicy, egressPolicy, err := RenderNetworkPolicies(p.config, request)
	if err != nil {
		return provider.JobRef{}, err
	}
	isolation, err := p.ensureNetworkPolicy(ctx, isolationPolicy, true)
	if err != nil {
		if cleanupErr := p.cleanupUnusedNetworkPolicies(ctx, request); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
		if errors.Is(err, ErrForbidden) {
			return provider.JobRef{}, &provider.SubmissionError{Category: "unauthorized", Err: err}
		}
		if errors.Is(err, ErrInvalidResource) {
			return provider.JobRef{}, &provider.SubmissionError{Category: "invalid_input", Err: err}
		}
		if errors.Is(err, provider.ErrAttemptConflict) {
			return provider.JobRef{}, err
		}
		return provider.JobRef{}, &provider.SubmissionError{Category: "provider_unavailable", Err: err}
	}
	egress, err := p.ensureNetworkPolicy(ctx, egressPolicy, true)
	if err != nil {
		if cleanupErr := p.cleanupUnusedNetworkPolicies(ctx, request); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
		if errors.Is(err, ErrForbidden) {
			return provider.JobRef{}, &provider.SubmissionError{Category: "unauthorized", Err: err}
		}
		if errors.Is(err, ErrInvalidResource) {
			return provider.JobRef{}, &provider.SubmissionError{Category: "invalid_input", Err: err}
		}
		if errors.Is(err, provider.ErrAttemptConflict) {
			return provider.JobRef{}, err
		}
		return provider.JobRef{}, &provider.SubmissionError{Category: "provider_unavailable", Err: err}
	}
	if err := p.ensureExclusiveEgressPolicy(ctx, egressPolicy, isolationPolicy.Name); err != nil {
		if cleanupErr := p.cleanupUnusedNetworkPolicies(ctx, request); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
		if errors.Is(err, provider.ErrAttemptConflict) {
			return provider.JobRef{}, err
		}
		if errors.Is(err, ErrForbidden) {
			return provider.JobRef{}, &provider.SubmissionError{Category: "unauthorized", Err: err}
		}
		return provider.JobRef{}, err
	}
	expected.Metadata.Annotations[isolationNetworkPolicyUIDAnnotation] = string(isolation.UID)
	expected.Metadata.Annotations[networkPolicyUIDAnnotation] = string(egress.UID)
	created, err := p.api.CreateRun(ctx, expected)
	if errors.Is(err, ErrAlreadyExists) {
		created, err = p.api.GetRun(ctx, p.config.Namespace, p.config.Kind, expected.Metadata.Name)
		if errors.Is(err, ErrNotFound) {
			return provider.JobRef{}, &provider.SubmissionError{Category: "provider_unavailable", OutcomeUnknown: true, Err: err}
		}
		if err != nil {
			return provider.JobRef{}, err
		}
		if err := p.verifyExistingRun(ctx, expected, request, created); err != nil {
			return provider.JobRef{}, err
		}
		return jobReference(created), nil
	}
	if err != nil {
		if errors.Is(err, ErrForbidden) || errors.Is(err, ErrInvalidResource) {
			if cleanupErr := p.cleanupNetworkPolicies(ctx, request, string(isolation.UID), string(egress.UID)); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
			if errors.Is(err, ErrForbidden) {
				return provider.JobRef{}, &provider.SubmissionError{Category: "unauthorized", Err: err}
			}
			return provider.JobRef{}, &provider.SubmissionError{Category: "invalid_input", Err: err}
		}
		if errors.Is(err, ErrCreateAckLost) {
			return provider.JobRef{}, &provider.SubmissionError{Category: "provider_unavailable", OutcomeUnknown: true, Err: err}
		}
		return provider.JobRef{}, &provider.SubmissionError{Category: "provider_unavailable", OutcomeUnknown: true, Err: err}
	}
	if err := VerifyResourceIdentity(expected, created); err != nil {
		return provider.JobRef{}, err
	}
	return jobReference(created), nil
}

func (p *Provider) verifyExistingRun(ctx context.Context, expected Resource, request provider.SubmitRequest, actual Resource) error {
	bound, err := p.bindRunIdentity(expected, request, actual)
	if err != nil {
		return err
	}
	isolationPolicy, egressPolicy, err := RenderNetworkPolicies(p.config, request)
	if err != nil {
		return err
	}
	isolation, err := p.ensureNetworkPolicy(ctx, isolationPolicy, false)
	if err != nil {
		return err
	}
	egress, err := p.ensureNetworkPolicy(ctx, egressPolicy, false)
	if err != nil {
		return err
	}
	if err := p.ensureExclusiveEgressPolicy(ctx, egressPolicy, isolationPolicy.Name); err != nil {
		return err
	}
	if string(isolation.UID) != bound.Metadata.Annotations[isolationNetworkPolicyUIDAnnotation] ||
		string(egress.UID) != bound.Metadata.Annotations[networkPolicyUIDAnnotation] {
		return provider.ErrAttemptConflict
	}
	return nil
}

func (p *Provider) bindRunIdentity(expected Resource, request provider.SubmitRequest, actual Resource) (Resource, error) {
	isolationUID := actual.Metadata.Annotations[isolationNetworkPolicyUIDAnnotation]
	egressUID := actual.Metadata.Annotations[networkPolicyUIDAnnotation]
	if isolationUID == "" || egressUID == "" {
		return Resource{}, provider.ErrAttemptConflict
	}
	expected.Metadata.Annotations[isolationNetworkPolicyUIDAnnotation] = isolationUID
	expected.Metadata.Annotations[networkPolicyUIDAnnotation] = egressUID
	if err := VerifyResourceIdentity(expected, actual); err != nil {
		return Resource{}, err
	}
	if request.KnownJob.ID != "" && jobReference(actual) != request.KnownJob {
		return Resource{}, provider.ErrAttemptConflict
	}
	return expected, nil
}

func (p *Provider) ensureNetworkPolicy(ctx context.Context, want *networkingv1.NetworkPolicy, create bool) (*networkingv1.NetworkPolicy, error) {
	var err error
	var actual *networkingv1.NetworkPolicy
	if create {
		actual, err = p.api.CreateNetworkPolicy(ctx, want)
		if errors.Is(err, ErrAlreadyExists) || errors.Is(err, ErrPolicyCreateAckLost) {
			createErr := err
			actual, err = p.api.GetNetworkPolicy(ctx, want.Name)
			if errors.Is(err, ErrNotFound) && errors.Is(createErr, ErrPolicyCreateAckLost) {
				return nil, createErr
			}
			if errors.Is(err, ErrNotFound) {
				return nil, provider.ErrAttemptConflict
			}
		}
	} else {
		actual, err = p.api.GetNetworkPolicy(ctx, want.Name)
		if errors.Is(err, ErrNotFound) {
			return nil, provider.ErrAttemptConflict
		}
	}
	if err != nil {
		return nil, err
	}
	if err := verifyNetworkPolicy(want, actual); err != nil {
		return nil, err
	}
	return actual, nil
}

func cloneWorkerNodeSelector(values map[string]string) map[string]string {
	cloned := make(map[string]string, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func cloneEgressRules(rules []networkingv1.NetworkPolicyEgressRule) []networkingv1.NetworkPolicyEgressRule {
	cloned := make([]networkingv1.NetworkPolicyEgressRule, len(rules))
	for index := range rules {
		rules[index].DeepCopyInto(&cloned[index])
	}
	return cloned
}

func verifyNetworkPolicy(expected, actual *networkingv1.NetworkPolicy) error {
	if expected == nil || actual == nil || actual.UID == "" || actual.ResourceVersion == "" ||
		actual.APIVersion != expected.APIVersion || actual.Kind != expected.Kind || actual.Namespace != expected.Namespace || actual.Name != expected.Name ||
		!apiequality.Semantic.DeepEqual(actual.Spec, expected.Spec) {
		return provider.ErrAttemptConflict
	}
	for key, value := range expected.Annotations {
		if actual.Annotations[key] != value {
			return provider.ErrAttemptConflict
		}
	}
	for key, value := range expected.Labels {
		if actual.Labels[key] != value {
			return provider.ErrAttemptConflict
		}
	}
	return nil
}

func (p *Provider) ensureExclusiveEgressPolicy(ctx context.Context, expected *networkingv1.NetworkPolicy, isolationName string) error {
	policies, err := p.api.ListNetworkPolicies(ctx)
	if err != nil {
		return err
	}
	selectedLabels := labels.Set(expected.Spec.PodSelector.MatchLabels)
	for index := range policies {
		policy := &policies[index]
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		if err != nil {
			return provider.ErrAttemptConflict
		}
		if policy.Name == expected.Name || policy.Name == isolationName || !selector.Matches(selectedLabels) || !networkPolicyHasEgress(policy) {
			continue
		}
		if len(policy.Spec.Egress) != 0 {
			return provider.ErrAttemptConflict
		}
	}
	return nil
}

func networkPolicyHasEgress(policy *networkingv1.NetworkPolicy) bool {
	for _, policyType := range policy.Spec.PolicyTypes {
		if policyType == networkingv1.PolicyTypeEgress {
			return true
		}
	}
	return len(policy.Spec.Egress) > 0
}

func (p *Provider) cleanupNetworkPolicy(ctx context.Context, want *networkingv1.NetworkPolicy, expectedUID string) error {
	actual, err := p.api.GetNetworkPolicy(ctx, want.Name)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if err := verifyNetworkPolicy(want, actual); err != nil {
		return err
	}
	if expectedUID != "" && string(actual.UID) != expectedUID {
		return provider.ErrAttemptConflict
	}
	confirmed, err := p.api.DeleteNetworkPolicy(ctx, actual)
	if err != nil {
		return err
	}
	if !confirmed {
		return ErrCleanupPending
	}
	return nil
}

func (p *Provider) cleanupNetworkPolicies(ctx context.Context, request provider.SubmitRequest, isolationUID, egressUID string) error {
	isolation, egress, err := RenderNetworkPolicies(p.config, request)
	if err != nil {
		return err
	}
	if err := p.cleanupNetworkPolicy(ctx, egress, egressUID); err != nil {
		return err
	}
	return p.cleanupNetworkPolicy(ctx, isolation, isolationUID)
}

func (p *Provider) cleanupUnusedNetworkPolicies(ctx context.Context, request provider.SubmitRequest) error {
	run, err := Render(p.config, request)
	if err != nil {
		return err
	}
	if _, err := p.api.GetRun(ctx, p.config.Namespace, p.config.Kind, run.Metadata.Name); err == nil {
		return nil
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	return p.cleanupNetworkPolicies(ctx, request, "", "")
}

func (p *Provider) Observe(ctx context.Context, request provider.SubmitRequest) (provider.Observation, error) {
	expected, err := Render(p.config, request)
	if err != nil {
		return provider.Observation{}, err
	}
	resource, err := p.api.GetRun(ctx, p.config.Namespace, p.config.Kind, expected.Metadata.Name)
	if errors.Is(err, ErrNotFound) {
		return provider.Observation{
			SubmissionToken: request.SubmissionToken, TaskID: request.TaskID, AttemptID: request.AttemptID,
			TaskSpecDigest: request.TaskSpecDigest, ProfileID: request.ProfileID,
			ProfileVersion: request.ProfileVersion, ProfileDigest: request.ProfileDigest,
			Job: request.KnownJob, Status: provider.StatusNotFound, ObservedAt: p.clock.Now().UTC(),
		}, nil
	}
	if err != nil {
		return provider.Observation{}, err
	}
	if err := p.verifyExistingRun(ctx, expected, request, resource); err != nil {
		return provider.Observation{}, err
	}
	expected.Metadata.Annotations[isolationNetworkPolicyUIDAnnotation] = resource.Metadata.Annotations[isolationNetworkPolicyUIDAnnotation]
	expected.Metadata.Annotations[networkPolicyUIDAnnotation] = resource.Metadata.Annotations[networkPolicyUIDAnnotation]
	return ObservationFromResource(expected, request, resource, p.clock.Now())
}

func (p *Provider) Cancel(ctx context.Context, request provider.SubmitRequest) (provider.Observation, error) {
	expected, err := Render(p.config, request)
	if err != nil {
		return provider.Observation{}, err
	}
	resource, err := p.api.GetRun(ctx, p.config.Namespace, p.config.Kind, expected.Metadata.Name)
	if errors.Is(err, ErrNotFound) {
		return provider.Observation{
			SubmissionToken: request.SubmissionToken, TaskID: request.TaskID, AttemptID: request.AttemptID,
			TaskSpecDigest: request.TaskSpecDigest, ProfileID: request.ProfileID,
			ProfileVersion: request.ProfileVersion, ProfileDigest: request.ProfileDigest,
			Job: request.KnownJob, Status: provider.StatusNotFound, ObservedAt: p.clock.Now().UTC(),
		}, nil
	}
	if err != nil {
		return provider.Observation{}, err
	}
	bound, err := p.bindRunIdentity(expected, request, resource)
	if err != nil {
		return provider.Observation{}, err
	}
	current, err := ObservationFromResource(bound, request, resource, p.clock.Now())
	if err != nil {
		return provider.Observation{}, err
	}
	if current.Status == provider.StatusCompleted || current.Status == provider.StatusFailed || current.Status == provider.StatusCancelled || current.Status == provider.StatusCancelRequested {
		return current, nil
	}
	updated, err := p.api.RequestCancellation(ctx, resource)
	if err != nil {
		return provider.Observation{}, err
	}
	observation, err := ObservationFromResource(bound, request, updated, p.clock.Now())
	if err != nil {
		return provider.Observation{}, err
	}
	if observation.Status == provider.StatusPending || observation.Status == provider.StatusRunning || observation.Status == provider.StatusOutcomeUnknown {
		observation.Status = provider.StatusCancelRequested
		observation.TerminationConfirmed = false
	}
	return observation, nil
}

func (p *Provider) Cleanup(ctx context.Context, request provider.SubmitRequest) error {
	if err := request.Validate(); err != nil {
		return err
	}
	durable, err := p.evidence.Durable(ctx, request)
	if err != nil {
		return err
	}
	if !durable {
		return ErrEvidenceNotDurable
	}
	expected, err := Render(p.config, request)
	if err != nil {
		return err
	}
	resource, err := p.api.GetRun(ctx, p.config.Namespace, p.config.Kind, expected.Metadata.Name)
	if errors.Is(err, ErrNotFound) {
		if request.KnownJob.ID == "" {
			return ErrCleanupNotReady
		}
		uid, ok := strings.CutPrefix(request.KnownJob.ID, expected.Metadata.Namespace+"/"+expected.Metadata.Name+":")
		if !ok || uid == "" || strings.ContainsAny(uid, "/:") {
			return provider.ErrAttemptConflict
		}
		expected.Metadata.UID = uid
		confirmed, err := p.api.ConfirmDeletion(ctx, expected)
		if err != nil {
			return err
		}
		if !confirmed {
			return ErrCleanupPending
		}
		return p.cleanupNetworkPolicies(ctx, request, "", "")
	}
	if err != nil {
		return err
	}
	bound, err := p.bindRunIdentity(expected, request, resource)
	if err != nil {
		return err
	}
	observation, err := ObservationFromResource(bound, request, resource, p.clock.Now())
	if err != nil {
		return err
	}
	if !observation.TerminationConfirmed || observation.Status != provider.StatusCompleted && observation.Status != provider.StatusFailed && observation.Status != provider.StatusCancelled {
		return ErrCleanupNotReady
	}
	confirmed, err := p.api.DeleteRun(ctx, resource)
	if err != nil {
		return err
	}
	if !confirmed {
		return ErrCleanupPending
	}
	return p.cleanupNetworkPolicies(ctx, request,
		bound.Metadata.Annotations[isolationNetworkPolicyUIDAnnotation],
		bound.Metadata.Annotations[networkPolicyUIDAnnotation])
}

func jobReference(resource Resource) provider.JobRef {
	return provider.JobRef{ID: resource.Metadata.Namespace + "/" + resource.Metadata.Name + ":" + resource.Metadata.UID}
}
