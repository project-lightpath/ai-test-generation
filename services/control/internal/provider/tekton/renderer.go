package tekton

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

const APIVersion = "tekton.dev/v1"

type RunKind string

const (
	TaskRunKind     RunKind = "TaskRun"
	PipelineRunKind RunKind = "PipelineRun"
)

var (
	ErrInvalidConfig       = errors.New("invalid provisional Tekton renderer configuration")
	dnsLabelPattern        = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?$`)
	quantityPattern        = regexp.MustCompile(`^[1-9][0-9]*(?:Ki|Mi|Gi|Ti)$`)
	digestPattern          = regexp.MustCompile(`^sha256:[A-Fa-f0-9]{64}$`)
	bundleReferencePattern = regexp.MustCompile(`^[a-z0-9]+(?:[.-][a-z0-9]+)*(?::[0-9]{1,5})?(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)+@sha256:[a-f0-9]{64}$`)
)

type Config struct {
	Kind               RunKind
	Namespace          string
	DefinitionName     string
	DefinitionBundle   string
	DefinitionDigest   string
	ServiceAccountName string
	WorkerNodeSelector map[string]string
	WorkerPIDsLimit    int
	PIDContainerNames  []string
	EgressRules        []networkingv1.NetworkPolicyEgressRule
	WorkspaceName      string
	WorkspaceSizeLimit string
	TimeoutSeconds     int64
	NativeRetries      int
}

type Resource struct {
	APIVersion string          `json:"apiVersion"`
	Kind       RunKind         `json:"kind"`
	Metadata   ObjectMeta      `json:"metadata"`
	Spec       json.RawMessage `json:"spec"`
	Status     *ResourceStatus `json:"status,omitempty"`
}

type ObjectMeta struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace"`
	UID             string            `json:"uid,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Labels          map[string]string `json:"labels"`
	Annotations     map[string]string `json:"annotations"`
}

type ResourceStatus struct {
	Conditions     []Condition           `json:"conditions,omitempty"`
	StartTime      *time.Time            `json:"startTime,omitempty"`
	CompletionTime *time.Time            `json:"completionTime,omitempty"`
	Results        []provider.TaskResult `json:"results,omitempty"`
}

type Condition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason,omitempty"`
	LastTransitionTime time.Time `json:"lastTransitionTime,omitempty"`
}

type reference struct {
	Name     string      `json:"name,omitempty"`
	Resolver string      `json:"resolver,omitempty"`
	Params   []parameter `json:"params,omitempty"`
}

type parameter struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type emptyDir struct {
	SizeLimit string `json:"sizeLimit"`
}

type workspace struct {
	Name     string   `json:"name"`
	EmptyDir emptyDir `json:"emptyDir"`
}

type taskRunSpec struct {
	TaskRef            reference   `json:"taskRef"`
	Params             []parameter `json:"params"`
	ServiceAccountName string      `json:"serviceAccountName"`
	PodTemplate        podTemplate `json:"podTemplate"`
	Timeout            string      `json:"timeout"`
	Workspaces         []workspace `json:"workspaces"`
}

type podTemplate struct {
	AutomountServiceAccountToken bool              `json:"automountServiceAccountToken"`
	NodeSelector                 map[string]string `json:"nodeSelector"`
}

type pipelineRunSpec struct {
	PipelineRef     reference   `json:"pipelineRef"`
	Params          []parameter `json:"params"`
	TaskRunTemplate struct {
		ServiceAccountName string      `json:"serviceAccountName"`
		PodTemplate        podTemplate `json:"podTemplate"`
	} `json:"taskRunTemplate"`
	Timeouts struct {
		Pipeline string `json:"pipeline"`
	} `json:"timeouts"`
	Workspaces []workspace `json:"workspaces"`
}

// Render creates a deterministic offline Tekton resource fixture. It does not
// submit or authorize a workload and is not a production provider adapter.
func Render(config Config, request provider.SubmitRequest) (Resource, error) {
	if err := validateConfig(config); err != nil {
		return Resource{}, err
	}
	if err := request.Validate(); err != nil {
		return Resource{}, fmt.Errorf("submission: %w", err)
	}
	params := []parameter{
		{Name: "task_id", Value: request.TaskID},
		{Name: "attempt_id", Value: request.AttemptID},
		{Name: "submission_token_sha256", Value: digest(request.SubmissionToken)},
		{Name: "task_spec_digest", Value: request.TaskSpecDigest},
		{Name: "profile_id", Value: request.ProfileID},
		{Name: "profile_version", Value: request.ProfileVersion},
		{Name: "profile_digest", Value: request.ProfileDigest},
	}
	workspaces := []workspace{{Name: config.WorkspaceName, EmptyDir: emptyDir{SizeLimit: config.WorkspaceSizeLimit}}}
	timeout := (time.Duration(config.TimeoutSeconds) * time.Second).String()
	var spec any
	switch config.Kind {
	case TaskRunKind:
		spec = taskRunSpec{
			TaskRef: definitionReference(config), Params: params,
			ServiceAccountName: config.ServiceAccountName, PodTemplate: workerPodTemplate(config),
			Timeout: timeout, Workspaces: workspaces,
		}
	case PipelineRunKind:
		pipeline := pipelineRunSpec{PipelineRef: definitionReference(config), Params: params, Workspaces: workspaces}
		pipeline.TaskRunTemplate.ServiceAccountName = config.ServiceAccountName
		pipeline.TaskRunTemplate.PodTemplate = workerPodTemplate(config)
		pipeline.Timeouts.Pipeline = timeout
		spec = pipeline
	}
	specBytes, err := json.Marshal(spec)
	if err != nil {
		return Resource{}, fmt.Errorf("marshal Tekton spec: %w", err)
	}
	submissionDigest := digest(request.SubmissionToken)
	taskDigest := digest(request.TaskID)
	name := resourceName(config.Kind, request.SubmissionToken)
	annotations := map[string]string{
		"atg-submission-token-sha256":          submissionDigest,
		"atg-task-id":                          request.TaskID,
		"atg-attempt-id":                       request.AttemptID,
		"atg-task-spec-digest":                 request.TaskSpecDigest,
		"atg-profile-id":                       request.ProfileID,
		"atg-profile-version":                  request.ProfileVersion,
		"atg-profile-digest":                   request.ProfileDigest,
		"atg-definition-digest":                config.DefinitionDigest,
		"atg-rendered-spec-sha256":             renderedSpecDigest(specBytes),
		"atg.lightpath.io/crio-worker-pids-v1": "enabled",
	}
	for _, name := range config.PIDContainerNames {
		annotations["io.kubernetes.cri-o.UnifiedCgroup."+name] = fmt.Sprintf("pids.max=%d", config.WorkerPIDsLimit)
	}
	return Resource{
		APIVersion: APIVersion,
		Kind:       config.Kind,
		Metadata: ObjectMeta{
			Name: name, Namespace: config.Namespace,
			Labels: map[string]string{
				"atg-submission": submissionDigest[:63],
				"atg-task":       taskDigest[:63],
			},
			Annotations: annotations,
		},
		Spec: specBytes,
	}, nil
}

func Marshal(resource Resource) ([]byte, error) {
	data, err := json.MarshalIndent(resource, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal Tekton resource: %w", err)
	}
	return append(data, '\n'), nil
}

// RenderNetworkPolicy binds the egress boundary to the rendered run labels.
// The rendered policy is the narrow allowlist; use RenderNetworkPolicies to
// also create its per-run deny-all floor.
func RenderNetworkPolicy(config Config, request provider.SubmitRequest) (*networkingv1.NetworkPolicy, error) {
	_, allow, err := RenderNetworkPolicies(config, request)
	return allow, err
}

// RenderNetworkPolicies returns the deny-all floor followed by the allowlist.
// The floor keeps a worker fail-closed if the allowlist is removed mid-run.
func RenderNetworkPolicies(config Config, request provider.SubmitRequest) (isolation, allow *networkingv1.NetworkPolicy, err error) {
	if err := validateConfig(config); err != nil {
		return nil, nil, err
	}
	run, err := Render(config, request)
	if err != nil {
		return nil, nil, err
	}
	submission := run.Metadata.Labels["atg-submission"]
	task := run.Metadata.Labels["atg-task"]
	if submission == "" || task == "" {
		return nil, nil, ErrInvalidConfig
	}
	// Tekton labels worker pods by the owning run kind: TaskRun pods carry
	// tekton.dev/taskRun, PipelineRun pods carry tekton.dev/pipelineRun.
	// Selecting the wrong label matches zero pods, so the isolation policy
	// must use the label matching the rendered kind.
	ownerLabel, ownerValue := "tekton.dev/taskRun", run.Metadata.Name
	if config.Kind == PipelineRunKind {
		ownerLabel = "tekton.dev/pipelineRun"
	}
	selector := metav1.LabelSelector{MatchLabels: map[string]string{
		"atg-submission": submission,
		"atg-task":       task,
		ownerLabel:       ownerValue,
	}}
	isolationSpec := networkingv1.NetworkPolicySpec{
		PodSelector: selector,
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
	}
	allowSpec := isolationSpec.DeepCopy()
	if len(config.EgressRules) > 0 {
		allowSpec.Egress = make([]networkingv1.NetworkPolicyEgressRule, len(config.EgressRules))
	}
	for index := range config.EgressRules {
		config.EgressRules[index].DeepCopyInto(&allowSpec.Egress[index])
	}
	isolation, err = renderNetworkPolicy(isolationPolicyName(request), "deny", config.Namespace, run.Metadata.Name, request, isolationSpec)
	if err != nil {
		return nil, nil, err
	}
	allow, err = renderNetworkPolicy(networkPolicyName(request), "allow", config.Namespace, run.Metadata.Name, request, *allowSpec)
	if err != nil {
		return nil, nil, err
	}
	return isolation, allow, nil
}

func renderNetworkPolicy(name, mode, namespace, runName string, request provider.SubmitRequest, spec networkingv1.NetworkPolicySpec) (*networkingv1.NetworkPolicy, error) {
	specBytes, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("marshal Tekton %s egress policy: %w", mode, err)
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace,
			Labels: map[string]string{"app.kubernetes.io/name": "atg-tekton-worker"},
			Annotations: map[string]string{
				"atg-submission-token-sha256":   digest(request.SubmissionToken),
				"atg-taskrun-name":              runName,
				"atg-networkpolicy-mode":        mode,
				"atg-networkpolicy-spec-sha256": digestBytes(specBytes),
			},
		},
		Spec: spec,
	}, nil
}

func isolationPolicyName(request provider.SubmitRequest) string {
	return "atg-tekton-deny-" + digest("deny:" + request.SubmissionToken)[:24]
}

func networkPolicyName(request provider.SubmitRequest) string {
	return "atg-tekton-egress-" + digest("egress:" + request.SubmissionToken)[:24]
}

// ObservationFromResource normalizes Tekton state without treating a successful
// run condition as a test verdict. Observation sequence is assigned by the
// controller's durable claim fence; Tekton resourceVersion remains attributable
// provider metadata because Kubernetes defines it as opaque.
func ObservationFromResource(expected Resource, request provider.SubmitRequest, resource Resource, observedAt time.Time) (provider.Observation, error) {
	if err := request.Validate(); err != nil {
		return provider.Observation{}, err
	}
	if observedAt.IsZero() {
		return provider.Observation{}, provider.ErrObservationConflict
	}
	if err := VerifyResourceIdentity(expected, resource); err != nil {
		return provider.Observation{}, err
	}
	if request.KnownJob.ID != "" && jobReference(resource) != request.KnownJob {
		return provider.Observation{}, provider.ErrAttemptConflict
	}
	observation := provider.Observation{
		SubmissionToken: request.SubmissionToken, TaskID: request.TaskID, AttemptID: request.AttemptID,
		TaskSpecDigest: request.TaskSpecDigest, ProfileID: request.ProfileID, ProfileVersion: request.ProfileVersion,
		ProfileDigest: request.ProfileDigest, Job: provider.JobRef{ID: resource.Metadata.Namespace + "/" + resource.Metadata.Name + ":" + resource.Metadata.UID},
		ProviderRevision: resource.Metadata.ResourceVersion, ObservedAt: observedAt.UTC(),
	}
	if resource.Status != nil {
		observation.TaskResults = append([]provider.TaskResult(nil), resource.Status.Results...)
	}
	if err := provider.ValidateTaskResults(observation.TaskResults); err != nil {
		return provider.Observation{}, fmt.Errorf("invalid Tekton task results: %w", err)
	}
	condition := succeededCondition(resource.Status)
	cancelRequested := runCancellationRequested(resource.Spec)
	if cancelRequested {
		observation.Status = provider.StatusCancelRequested
	}
	if condition == nil {
		if !cancelRequested {
			observation.Status = pendingOrRunning(resource.Status)
		}
		return observation, nil
	}
	switch condition.Status {
	case "Unknown":
		if !cancelRequested {
			observation.Status = pendingOrRunning(resource.Status)
		}
		if strings.Contains(strings.ToLower(condition.Reason), "unschedul") {
			observation.FailureCategory = "worker_resource_exhausted"
		}
	case "True":
		if resource.Status != nil && resource.Status.CompletionTime != nil {
			observation.Status = provider.StatusCompleted
			observation.TerminationConfirmed = true
		} else {
			observation.Status = provider.StatusOutcomeUnknown
		}
	case "False":
		if isCancellationReason(condition.Reason) {
			if resource.Status != nil && resource.Status.CompletionTime != nil {
				observation.Status = provider.StatusCancelled
				observation.TerminationConfirmed = true
			} else {
				observation.Status = provider.StatusCancelRequested
			}
		} else if resource.Status != nil && resource.Status.CompletionTime != nil {
			observation.Status = provider.StatusFailed
			observation.FailureCategory = "unknown"
			observation.TerminationConfirmed = true
		} else {
			observation.Status = provider.StatusOutcomeUnknown
		}
	default:
		return provider.Observation{}, fmt.Errorf("unsupported Tekton condition status %q", condition.Status)
	}
	return observation, nil
}

func VerifyResourceIdentity(expected, actual Resource) error {
	specDigest := renderedSpecDigest(actual.Spec)
	if expected.APIVersion != actual.APIVersion || expected.Kind != actual.Kind ||
		expected.Metadata.Name != actual.Metadata.Name || expected.Metadata.Namespace != actual.Metadata.Namespace ||
		actual.Metadata.UID == "" || actual.Metadata.ResourceVersion == "" ||
		specDigest == "" || specDigest != actual.Metadata.Annotations["atg-rendered-spec-sha256"] {
		return provider.ErrAttemptConflict
	}
	for key, value := range expected.Metadata.Annotations {
		if actual.Metadata.Annotations[key] != value {
			return provider.ErrAttemptConflict
		}
	}
	for key, value := range expected.Metadata.Labels {
		if actual.Metadata.Labels[key] != value {
			return provider.ErrAttemptConflict
		}
	}
	return nil
}

func resourceName(kind RunKind, token string) string {
	return "atg-" + strings.ToLower(string(kind)) + "-" + digest(token)[:24]
}

func succeededCondition(status *ResourceStatus) *Condition {
	if status == nil {
		return nil
	}
	for index := range status.Conditions {
		if status.Conditions[index].Type == "Succeeded" {
			return &status.Conditions[index]
		}
	}
	return nil
}

func pendingOrRunning(status *ResourceStatus) provider.Status {
	if status != nil && status.StartTime != nil {
		return provider.StatusRunning
	}
	return provider.StatusPending
}

func isCancellationReason(reason string) bool {
	switch strings.ToLower(reason) {
	case "taskruncancelled", "taskruncancelledbyuser", "taskrunstopped",
		"pipelineruncancelled", "pipelineruncancelledbyuser", "pipelinerunstopped",
		"cancelledrunfinally", "cancelled":
		return true
	default:
		return false
	}
}

func runCancellationRequested(spec json.RawMessage) bool {
	var value struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(spec, &value) != nil {
		return false
	}
	switch strings.ToLower(value.Status) {
	case "cancelled", "taskruncancelled", "taskruncancelledbyuser", "taskrunstopped",
		"pipelineruncancelled", "pipelineruncancelledbyuser", "pipelinerunstopped":
		return true
	default:
		return false
	}
}

func validateConfig(config Config) error {
	if (config.Kind != TaskRunKind && config.Kind != PipelineRunKind) ||
		!validDNSLabel(config.Namespace) || !validDNSLabel(config.DefinitionName) || !digestPattern.MatchString(config.DefinitionDigest) ||
		!bundleReferencePattern.MatchString(config.DefinitionBundle) || !strings.HasSuffix(config.DefinitionBundle, "@"+config.DefinitionDigest) ||
		!validDNSLabel(config.ServiceAccountName) || !validDNSLabel(config.WorkspaceName) ||
		!quantityPattern.MatchString(config.WorkspaceSizeLimit) || config.TimeoutSeconds < 1 ||
		config.TimeoutSeconds > 86400 || config.NativeRetries != 0 ||
		config.WorkerPIDsLimit < 1 || config.WorkerPIDsLimit > 32768 ||
		len(config.WorkerNodeSelector) == 0 || !validPIDContainerNames(config.PIDContainerNames) ||
		validateEgressRules(config.EgressRules) != nil {
		return ErrInvalidConfig
	}
	for key, value := range config.WorkerNodeSelector {
		if len(validation.IsQualifiedName(key)) != 0 || len(validation.IsValidLabelValue(value)) != 0 {
			return ErrInvalidConfig
		}
	}
	return nil
}

func validateEgressRules(rules []networkingv1.NetworkPolicyEgressRule) error {
	for _, rule := range rules {
		if len(rule.To) == 0 || len(rule.Ports) == 0 {
			return ErrInvalidConfig
		}
		for _, peer := range rule.To {
			restricted := false
			if peer.IPBlock != nil {
				_, cidr, err := net.ParseCIDR(peer.IPBlock.CIDR)
				if err != nil || peer.NamespaceSelector != nil || peer.PodSelector != nil {
					return ErrInvalidConfig
				}
				bits, width := cidr.Mask.Size()
				if width == 0 || bits == 0 {
					return ErrInvalidConfig
				}
				for _, except := range peer.IPBlock.Except {
					_, excluded, err := net.ParseCIDR(except)
					exceptBits, exceptWidth := 0, 0
					if err == nil {
						exceptBits, exceptWidth = excluded.Mask.Size()
					}
					if err != nil || exceptWidth != width || exceptBits < bits || !cidr.Contains(excluded.IP) {
						return ErrInvalidConfig
					}
				}
				restricted = true
			}
			for _, selector := range []*metav1.LabelSelector{peer.NamespaceSelector, peer.PodSelector} {
				if selector == nil {
					continue
				}
				parsed, err := metav1.LabelSelectorAsSelector(selector)
				if err != nil || parsed.Empty() {
					return ErrInvalidConfig
				}
				restricted = true
			}
			if !restricted {
				return ErrInvalidConfig
			}
		}
		for _, port := range rule.Ports {
			if port.Port == nil || port.Port.Type != intstr.Int || port.Port.IntVal < 1 || port.Port.IntVal > 65535 ||
				port.Protocol != nil && *port.Protocol != corev1.ProtocolTCP && *port.Protocol != corev1.ProtocolUDP {
				return ErrInvalidConfig
			}
		}
	}
	return nil
}

func workerPodTemplate(config Config) podTemplate {
	return podTemplate{NodeSelector: config.WorkerNodeSelector}
}

func validPIDContainerNames(names []string) bool {
	seen := make(map[string]struct{}, len(names))
	stepFound := false
	prepareFound := false
	for _, name := range names {
		if !validDNSLabel(name) {
			return false
		}
		if _, exists := seen[name]; exists {
			return false
		}
		seen[name] = struct{}{}
		switch name {
		case "prepare", "place-scripts", "working-dir-initializer":
			prepareFound = prepareFound || name == "prepare"
		default:
			if !strings.HasPrefix(name, "step-") {
				return false
			}
			stepFound = true
		}
	}
	return prepareFound && stepFound
}

func definitionReference(config Config) reference {
	kind := "task"
	if config.Kind == PipelineRunKind {
		kind = "pipeline"
	}
	return reference{
		Resolver: "bundles",
		Params: []parameter{
			{Name: "bundle", Value: config.DefinitionBundle},
			{Name: "name", Value: config.DefinitionName},
			{Name: "kind", Value: kind},
		},
	}
}

func validDNSLabel(value string) bool {
	return len(value) > 0 && len(value) <= 63 && dnsLabelPattern.MatchString(value)
}

func digest(value string) string { return digestBytes([]byte(value)) }

func digestBytes(value []byte) string {
	hash := sha256.Sum256(value)
	return hex.EncodeToString(hash[:])
}

func renderedSpecDigest(data []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	value, err := canonicalSpecValue(decoder)
	if err != nil {
		return ""
	}
	if _, err := decoder.Token(); err != io.EOF {
		return ""
	}
	spec, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	delete(spec, "status")
	canonical, err := json.Marshal(spec)
	if err != nil {
		return ""
	}
	return digestBytes(canonical)
}

// Decode recursively so key ordering is irrelevant at every depth. Numbers
// retain their exact JSON spelling, and duplicate keys fail closed.
func canonicalSpecValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("JSON object key is not a string")
			}
			if _, exists := object[key]; exists {
				return nil, fmt.Errorf("duplicate JSON key %q", key)
			}
			value, err := canonicalSpecValue(decoder)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
			return nil, fmt.Errorf("unterminated JSON object")
		}
		return object, nil
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			value, err := canonicalSpecValue(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
			return nil, fmt.Errorf("unterminated JSON array")
		}
		return array, nil
	default:
		if _, ok := token.(json.Delim); ok {
			return nil, fmt.Errorf("unexpected JSON delimiter")
		}
		return token, nil
	}
}
