package execution

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

type Admission interface {
	Check(context.Context, TaskSpec, provider.Identity) error
}

// CompletionProcessor retains result evidence and completes the durable result
// lifecycle for an attempt whose provider observation is completed.
type CompletionProcessor interface {
	Process(context.Context, Claim, provider.SubmitRequest, time.Time) error
}

type AdmissionFunc func(context.Context, TaskSpec, provider.Identity) error

func (f AdmissionFunc) Check(ctx context.Context, spec TaskSpec, identity provider.Identity) error {
	return f(ctx, spec, identity)
}

type AdmissionError struct {
	Category string
	Reason   string
}

func (e AdmissionError) Error() string {
	return e.Reason
}

type ControllerConfig struct {
	ClaimLease   time.Duration
	PollInterval time.Duration
	References   artifact.ReferenceStore
	Completion   CompletionProcessor
}

type Controller struct {
	repository Repository
	provider   provider.Provider
	providerID provider.Identity
	clock      Clock
	admission  Admission
	config     ControllerConfig
}

func NewController(repository Repository, executionProvider provider.Provider, providerID provider.Identity, clock Clock, admission Admission, config ControllerConfig) (*Controller, error) {
	if repository == nil || executionProvider == nil || providerID.Kind == "" || providerID.ID == "" || admission == nil || config.References == nil {
		return nil, fmt.Errorf("repository, provider identity, provider adapter, admission checker, and artifact references are required")
	}
	if config.ClaimLease <= 0 || config.PollInterval <= 0 {
		return nil, fmt.Errorf("claim lease and provider poll interval must be positive")
	}
	if clock == nil {
		clock = SystemClock()
	}
	return &Controller{repository: repository, provider: executionProvider, providerID: providerID, clock: clock, admission: admission, config: config}, nil
}

// ProcessNext claims and performs at most one provider operation. The claim and
// attempt have already committed before any external side effect occurs.
func (c *Controller) ProcessNext(ctx context.Context, holder string) (bool, error) {
	now := c.clock.Now().UTC()
	if err := c.repository.ScheduleRetryableFailures(ctx, now); err != nil {
		return false, err
	}
	claim, err := c.repository.ClaimNext(ctx, holder, c.providerID, now, c.config.ClaimLease, c.config.PollInterval)
	if err != nil {
		return false, err
	}
	if claim == nil {
		return false, nil
	}
	switch claim.Action {
	case ActionSubmit:
		return true, c.submit(ctx, *claim, now)
	case ActionObserve:
		request, err := c.providerRequest(*claim)
		if err != nil {
			return true, c.repository.BlockClaim(ctx, *claim, "invalid_input", "stored task specification is invalid", now)
		}
		observation, err := c.provider.Observe(ctx, request)
		if err != nil {
			return true, c.repository.ScheduleReconciliation(ctx, *claim, now, c.config.PollInterval)
		}
		return true, c.recordObservation(ctx, *claim, observation, now)
	case ActionCancel:
		request, err := c.providerRequest(*claim)
		if err != nil {
			return true, c.repository.BlockClaim(ctx, *claim, "invalid_input", "stored task specification is invalid", now)
		}
		observation, err := c.provider.Cancel(ctx, request)
		if err != nil {
			return true, c.repository.ScheduleReconciliation(ctx, *claim, now, c.config.PollInterval)
		}
		return true, c.recordObservation(ctx, *claim, observation, now)
	case ActionCollect:
		if c.config.Completion == nil {
			return true, c.repository.ScheduleReconciliation(ctx, *claim, now, c.config.PollInterval)
		}
		request, err := c.providerRequest(*claim)
		if err != nil {
			return true, c.repository.ScheduleReconciliation(ctx, *claim, now, c.config.PollInterval)
		}
		if err := c.config.Completion.Process(ctx, *claim, request, now); err != nil {
			return true, c.repository.ScheduleReconciliation(ctx, *claim, now, c.config.PollInterval)
		}
		return true, nil
	default:
		return true, fmt.Errorf("unsupported execution claim action %q", claim.Action)
	}
}

func (c *Controller) submit(ctx context.Context, claim Claim, now time.Time) error {
	request, err := c.providerRequest(claim)
	if err != nil {
		return c.repository.BlockClaim(ctx, claim, "invalid_input", "stored task specification is invalid", now)
	}
	spec, err := DecodeTaskSpec(claim.TaskSpec)
	if err != nil {
		return c.repository.BlockClaim(ctx, claim, "invalid_input", "stored task specification is invalid", now)
	}
	if err := c.admission.Check(ctx, spec, c.providerID); err != nil {
		var admissionErr AdmissionError
		if errors.As(err, &admissionErr) && validAdmissionFailure(admissionErr.Category) {
			return c.repository.BlockClaim(ctx, claim, admissionErr.Category, "dispatch admission denied: "+admissionErr.Category, now)
		}
		return c.repository.BlockClaim(ctx, claim, "capability_unavailable", "dispatch prerequisites are not satisfied", now)
	}
	published, err := c.config.References.Publish(ctx, "application/json", claim.TaskSpec)
	if err != nil {
		return c.repository.ScheduleReconciliation(ctx, claim, now, c.config.PollInterval)
	}
	if published != request.TaskSpecArtifact {
		return c.repository.BlockClaim(ctx, claim, "capability_unavailable", "task specification artifact reference is inconsistent", now)
	}
	job, err := c.provider.Submit(ctx, request)
	if err != nil {
		if errors.Is(err, provider.ErrAttemptConflict) {
			return c.repository.RecordSubmitFailure(ctx, claim, "invalid_input", now)
		}
		var submitErr *provider.SubmissionError
		if errors.As(err, &submitErr) && !submitErr.OutcomeUnknown && validSubmissionFailure(submitErr.Category) {
			if storeErr := c.repository.RecordSubmitFailure(ctx, claim, submitErr.Category, now); storeErr != nil {
				return storeErr
			}
			return c.authorizeRetryIfEligible(ctx, claim.TaskID, now)
		}
		return c.repository.RecordSubmissionUncertain(ctx, claim, now, c.config.PollInterval)
	}
	if job.ID == "" {
		return c.repository.RecordSubmissionUncertain(ctx, claim, now, c.config.PollInterval)
	}
	return c.repository.RecordSubmitted(ctx, claim, job, now, c.config.PollInterval)
}

func (c *Controller) recordObservation(ctx context.Context, claim Claim, observation provider.Observation, receivedAt time.Time) error {
	request, err := c.providerRequest(claim)
	if err != nil {
		return c.repository.BlockClaim(ctx, claim, "invalid_input", "stored task specification is invalid", receivedAt)
	}
	if err := observation.ValidateFor(request); err != nil {
		return err
	}
	if claim.FencingToken < 1 {
		return fmt.Errorf("provider observation claim has no positive fencing token")
	}
	observation.Sequence = uint64(claim.FencingToken)
	if err := c.repository.RecordObservation(ctx, claim, observation, receivedAt, c.config.PollInterval); err != nil {
		return err
	}
	if observation.Status == provider.StatusFailed {
		return c.authorizeRetryIfEligible(ctx, claim.TaskID, receivedAt)
	}
	return nil
}

func (c *Controller) providerRequest(claim Claim) (provider.SubmitRequest, error) {
	spec, err := DecodeTaskSpec(claim.TaskSpec)
	if err != nil {
		return provider.SubmitRequest{}, err
	}
	if spec.TaskSpecID != claim.TaskID || DigestTaskSpec(claim.TaskSpec) != claim.TaskSpecDigest {
		return provider.SubmitRequest{}, ErrStoredTaskCorrupt
	}
	taskSpecArtifact, err := c.config.References.Resolve("application/json", claim.TaskSpecDigest, int64(len(claim.TaskSpec)))
	if err != nil {
		return provider.SubmitRequest{}, err
	}
	if taskSpecArtifact.SizeBytes != int64(len(claim.TaskSpec)) {
		return provider.SubmitRequest{}, ErrStoredTaskCorrupt
	}
	profileArtifact := artifact.Reference{
		URI: spec.Profile.Artifact.URI, Digest: spec.Profile.Artifact.Digest,
		MediaType: spec.Profile.Artifact.MediaType, SizeBytes: spec.Profile.Artifact.SizeBytes,
	}
	if profileArtifact.URI == "" {
		resolvedProfile, err := c.config.References.Resolve(profileArtifact.MediaType, profileArtifact.Digest, profileArtifact.SizeBytes)
		if err != nil {
			return provider.SubmitRequest{}, err
		}
		profileArtifact = resolvedProfile
	}
	request := provider.SubmitRequest{
		SubmissionToken: claim.SubmissionToken, TaskID: claim.TaskID, AttemptID: claim.AttemptID,
		TaskSpecDigest: claim.TaskSpecDigest, ProfileID: spec.Profile.ProfileID,
		ProfileVersion: spec.Profile.ProfileVersion, ProfileDigest: spec.Profile.Artifact.Digest,
		TaskSpecArtifact: taskSpecArtifact, ProfileArtifact: profileArtifact,
		KnownJob: claim.ProviderJob,
	}
	if err := request.ValidateForDispatch(); err != nil {
		return provider.SubmitRequest{}, err
	}
	return request, nil
}

func (c *Controller) authorizeRetryIfEligible(ctx context.Context, taskID string, now time.Time) error {
	decisionID, err := newDecisionID()
	if err != nil {
		return err
	}
	_, err = c.repository.AuthorizeRetry(ctx, taskID, decisionID, now)
	if errors.Is(err, ErrRetryNotAuthorized) || errors.Is(err, ErrDeadlineExceeded) {
		return nil
	}
	return err
}

func newDecisionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate retry decision identity: %w", err)
	}
	return "retry-" + hex.EncodeToString(raw[:]), nil
}

func validAdmissionFailure(category string) bool {
	switch category {
	case "unauthorized", "profile_unapproved", "capability_unavailable":
		return true
	default:
		return false
	}
}

func validSubmissionFailure(category string) bool {
	switch category {
	case "invalid_input", "unauthorized", "profile_unapproved", "capability_unavailable", "provider_unavailable":
		return true
	default:
		return false
	}
}
