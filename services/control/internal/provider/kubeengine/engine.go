// Package kubeengine adapts the worker command protocol to isolated Kubernetes
// Jobs. Lifecycle and evidence interpretation remain in the worker packages.
package kubeengine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider/kubejob"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/workerengine"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"
)

const (
	workerKindLabel         = "atg.lightpath.io/worker-kind"
	workerHashLabel         = "atg.lightpath.io/worker-hash"
	workerRunLabel          = "atg.lightpath.io/run-hash"
	workerPhaseLabel        = "atg.lightpath.io/phase"
	workerNetworkLabel      = "atg.lightpath.io/network-scope"
	logicalNameAnnotation   = "atg.lightpath.io/logical-worker-name"
	logicalLabelsAnnotation = "atg.lightpath.io/logical-worker-labels"
	workerPIDsAnnotation    = "atg.lightpath.io/crio-worker-pids-v1"
	crioUnifiedPIDsWorker   = "io.kubernetes.cri-o.UnifiedCgroup.worker"
	workerContainerName     = "worker"
	PIDLimitModeCRIOLab     = "crio-unified-cgroup-v2"
)

var imageReference = regexp.MustCompile(`^.+@sha256:[a-f0-9]{64}$`)
var labelDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type Config struct {
	RESTConfig            *rest.Config
	Client                kubernetes.Interface
	Namespace             string
	ServiceAccount        string
	Image                 string
	WorkerLabel           string
	WorkerHarness         string
	RequiredSCC           string
	ImagePullSecrets      []corev1.LocalObjectReference
	Egress                []networkingv1.NetworkPolicyEgressRule
	ModelCredentialSecret string
	ModelCredentialKey    string
	SourceCAConfigMap     string
	PodPIDsLimit          int
	PIDLimitMode          string
	NodeSelector          map[string]string
	MaxMemory             string
	MaxCPU                string
	CPURequest            string
	MaxWork               string
	MaxTemp               string
	// WorkerTTLSeconds auto-deletes finished worker Jobs (and their pods)
	// after they complete, bounding API-object accumulation from test runs.
	// It must exceed the reconciliation window so sealed-evidence paths
	// always observe the completed Job before cleanup; 0 disables the TTL.
	WorkerTTLSeconds int32
}

type Executor interface {
	Exec(context.Context, string, string, []string, []byte, int64) ([]byte, error)
}

type Engine struct {
	config     Config
	client     kubernetes.Interface
	executor   Executor
	imageID    string
	cpuRequest *resource.Quantity
}

func New(config Config, executor Executor) (*Engine, error) {
	if config.RESTConfig == nil || config.Namespace == "" || config.ServiceAccount == "" ||
		!imageReference.MatchString(config.Image) || config.WorkerLabel == "" || config.RequiredSCC == "" ||
		config.PodPIDsLimit < 1 || config.PodPIDsLimit > 32768 {
		return nil, errors.New("Kubernetes worker requires pinned image, namespace, identity and verified pod PID limit")
	}
	if config.PIDLimitMode != PIDLimitModeCRIOLab || len(config.NodeSelector) == 0 {
		return nil, errors.New("Kubernetes worker requires an explicit CRI-O PID enforcer and worker node selector")
	}
	if config.WorkerTTLSeconds < 0 || config.WorkerTTLSeconds > 0 && config.WorkerTTLSeconds < 60 {
		return nil, errors.New("Kubernetes worker TTL must be zero or at least one minute")
	}
	if config.WorkerLabel == "generation-v8" && config.WorkerHarness != "pydantic_ai" && config.WorkerHarness != "aider" {
		return nil, errors.New("Kubernetes generation worker requires a supported harness identity")
	}
	if config.WorkerHarness != "" && config.WorkerHarness != "pydantic_ai" && config.WorkerHarness != "aider" {
		return nil, errors.New("Kubernetes worker has an unsupported harness identity")
	}
	if _, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: config.NodeSelector}); err != nil {
		return nil, errors.New("invalid Kubernetes worker node selector")
	}
	nodeSelector := make(map[string]string, len(config.NodeSelector))
	for key, value := range config.NodeSelector {
		nodeSelector[key] = value
	}
	config.NodeSelector = nodeSelector
	if config.Client == nil {
		client, err := kubernetes.NewForConfig(config.RESTConfig)
		if err != nil {
			return nil, err
		}
		config.Client = client
	}
	if config.MaxMemory == "" {
		config.MaxMemory = "3Gi"
	}
	if config.MaxCPU == "" {
		config.MaxCPU = "2"
	}
	if config.MaxWork == "" {
		config.MaxWork = "1536Mi"
	}
	if config.MaxTemp == "" {
		config.MaxTemp = "64Mi"
	}
	for _, quantity := range []string{config.MaxMemory, config.MaxCPU, config.MaxWork, config.MaxTemp} {
		if _, err := resource.ParseQuantity(quantity); err != nil {
			return nil, fmt.Errorf("invalid Kubernetes worker resource bound")
		}
	}
	var cpuRequest *resource.Quantity
	if config.CPURequest != "" {
		request, err := resource.ParseQuantity(config.CPURequest)
		if err != nil || request.Sign() <= 0 {
			return nil, errors.New("invalid Kubernetes worker CPU request")
		}
		limit, _ := resource.ParseQuantity(config.MaxCPU)
		if request.Cmp(limit) > 0 {
			return nil, errors.New("Kubernetes worker CPU request exceeds its sandbox limit")
		}
		cpuRequest = &request
	}
	var err error
	if len(config.Egress) > 0 {
		if err = kubejob.ValidatePreparationEgress(config.Egress); err != nil {
			return nil, fmt.Errorf("invalid Kubernetes worker egress: %w", err)
		}
	}
	if (config.ModelCredentialSecret == "") != (config.ModelCredentialKey == "") {
		return nil, errors.New("model credential Secret and key must be set together")
	}
	if executor == nil {
		executor = &SPDYExecutor{Config: config.RESTConfig, Client: config.Client, Namespace: config.Namespace}
	}
	digest := strings.TrimPrefix(config.Image[strings.LastIndex(config.Image, "@")+1:], "sha256:")
	return &Engine{config: config, client: config.Client, executor: executor, imageID: "sha256:" + digest, cpuRequest: cpuRequest}, nil
}

func (e *Engine) Run(ctx context.Context, stdin []byte, outputLimit int64, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if outputLimit < 0 || outputLimit > 64<<20 || len(args) == 0 {
		return nil, errors.New("worker command exceeds adapter bounds")
	}
	switch args[0] {
	case "info":
		if len(args) != 2 || args[1] != "--format=json" {
			return nil, exit(125, errors.New("unsupported info command"))
		}
		return []byte(`{"host":{"os":"linux","security":{"rootless":false,"sandboxed":true}}}`), nil
	case "image":
		return e.imageCommand(args)
	case "run":
		return e.runProbe(ctx, args, outputLimit)
	case "create":
		return nil, e.create(ctx, args)
	case "container":
		return e.container(ctx, args)
	case "start":
		if len(args) != 2 {
			return nil, exit(125, errors.New("invalid start command"))
		}
		if err := e.activateJob(ctx, args[1]); err != nil {
			return nil, err
		}
		_, err := e.waitStarted(ctx, args[1], 90*time.Second)
		return nil, err
	case "exec":
		return e.exec(ctx, stdin, outputLimit, args)
	case "logs":
		return e.logs(ctx, outputLimit, args)
	case "ps":
		return e.list(ctx, outputLimit, args)
	case "rm":
		return nil, e.remove(ctx, args)
	case "stop":
		return nil, e.stop(ctx, args)
	default:
		return nil, exit(125, errors.New("unsupported worker command"))
	}
}

func (e *Engine) imageCommand(args []string) ([]byte, error) {
	if len(args) != 3 || args[1] != "inspect" || (args[2] != e.config.Image && args[2] != e.imageID) {
		return nil, exit(1, errors.New("image is not the configured digest"))
	}
	imageLabels := map[string]string{"io.lightpath.atg.worker": e.config.WorkerLabel}
	if e.config.WorkerHarness != "" {
		imageLabels["io.lightpath.atg.harness"] = e.config.WorkerHarness
	}
	image := []struct {
		ID     string `json:"Id"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}{{ID: e.imageID, Config: struct {
		Labels map[string]string `json:"Labels"`
	}{Labels: imageLabels}}}
	return json.Marshal(image)
}

type jobOptions struct {
	name, network      string
	labels             map[string]string
	env                []corev1.EnvVar
	command            []string
	deadline           int64
	memory, cpu        resource.Quantity
	pids               int
	workSize, tempSize resource.Quantity
}

func (e *Engine) parseJobArgs(args []string, mode string) (jobOptions, error) {
	o := jobOptions{network: "bridge", labels: map[string]string{}, pids: e.config.PodPIDsLimit,
		memory: resource.MustParse(e.config.MaxMemory), cpu: resource.MustParse(e.config.MaxCPU),
		workSize: resource.MustParse(e.config.MaxWork), tempSize: resource.MustParse(e.config.MaxTemp)}
	if mode == "run" && len(args) > 1 && args[1] == "--rm" {
		args = append([]string{args[0]}, args[2:]...)
	}
	imageIndex := -1
	for i := 1; i < len(args); i++ {
		value := args[i]
		if value == e.imageID {
			imageIndex = i
			break
		}
		switch {
		case value == "--name" && i+1 < len(args):
			i++
			o.name = args[i]
		case strings.HasPrefix(value, "--label="):
			key, val, ok := strings.Cut(strings.TrimPrefix(value, "--label="), "=")
			if !ok || key == "" || len(key) > 253 || len(val) > 256 {
				return o, errors.New("invalid worker label")
			}
			o.labels[key] = val
		case strings.HasPrefix(value, "--env="):
			key, val, ok := strings.Cut(strings.TrimPrefix(value, "--env="), "=")
			if !ok || !safeEnvName(key) || strings.ContainsAny(val, "\x00\r\n") {
				return o, errors.New("invalid worker environment")
			}
			o.env = append(o.env, corev1.EnvVar{Name: key, Value: val})
		case strings.HasPrefix(value, "--timeout="):
			n, err := strconv.ParseInt(strings.TrimPrefix(value, "--timeout="), 10, 32)
			if err != nil || n < 1 || n > 3600 {
				return o, errors.New("invalid worker deadline")
			}
			o.deadline = n
		case strings.HasPrefix(value, "--network="):
			o.network = strings.TrimPrefix(value, "--network=")
		case strings.HasPrefix(value, "--pids-limit="):
			n, err := strconv.Atoi(strings.TrimPrefix(value, "--pids-limit="))
			if err != nil || n != e.config.PodPIDsLimit {
				return o, errors.New("worker PID limit differs from the configured profile")
			}
			o.pids = n
		case strings.HasPrefix(value, "--memory="):
			q, err := dockerQuantity(strings.TrimPrefix(value, "--memory="))
			if err != nil || q.Cmp(resource.MustParse(e.config.MaxMemory)) > 0 {
				return o, errors.New("worker memory request exceeds profile limit")
			}
			o.memory = q
		case strings.HasPrefix(value, "--cpus="):
			q, err := resource.ParseQuantity(strings.TrimPrefix(value, "--cpus="))
			if err != nil || q.Cmp(resource.MustParse(e.config.MaxCPU)) > 0 {
				return o, errors.New("worker CPU request exceeds profile limit")
			}
			o.cpu = q
		case strings.HasPrefix(value, "--tmpfs="):
			mount, opts, ok := strings.Cut(strings.TrimPrefix(value, "--tmpfs="), ":")
			if !ok {
				return o, errors.New("invalid worker tmpfs")
			}
			for _, option := range strings.Split(opts, ",") {
				if strings.HasPrefix(option, "size=") {
					q, err := dockerQuantity(strings.TrimPrefix(option, "size="))
					if err != nil {
						return o, errors.New("invalid worker tmpfs size")
					}
					if mount == "/work" && q.Cmp(resource.MustParse(e.config.MaxWork)) <= 0 {
						o.workSize = q
					}
					if mount == "/tmp" && q.Cmp(resource.MustParse(e.config.MaxTemp)) <= 0 {
						o.tempSize = q
					}
				}
			}
		case value == "--pull=never", value == "--image-volume=ignore", value == "--read-only", value == "--read-only-tmpfs=false",
			value == "--user=65532:65532", value == "--cap-drop=ALL", value == "--security-opt=no-new-privileges",
			value == "--http-proxy=false", value == "--unsetenv-all", value == "--log-driver=k8s-file", strings.HasPrefix(value, "--log-opt="), strings.HasPrefix(value, "--ulimit="):
		case value == "--memory-swap=3g" || value == "--memory-swap=1g" || value == "--stop-timeout=5":
		default:
			return o, errors.New("unsupported or malformed worker option")
		}
	}
	if imageIndex < 0 || o.name == "" || len(o.name) > 253 || o.network != "bridge" && o.network != "none" {
		return o, errors.New("worker command lacks pinned image, name or supported network mode")
	}
	o.command = append([]string(nil), args[imageIndex+1:]...)
	if len(o.command) == 0 {
		return o, errors.New("worker command is empty")
	}
	return o, nil
}

func dockerQuantity(value string) (resource.Quantity, error) {
	lower := strings.ToLower(value)
	for _, unit := range []struct{ suffix, quantity string }{{"g", "Gi"}, {"m", "Mi"}, {"k", "Ki"}} {
		if strings.HasSuffix(lower, unit.suffix) {
			return resource.ParseQuantity(value[:len(value)-1] + unit.quantity)
		}
	}
	return resource.ParseQuantity(value)
}

func safeEnvName(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z') {
			return false
		}
	}
	return true
}

func (e *Engine) create(ctx context.Context, args []string) error {
	o, err := e.parseJobArgs(args, "create")
	if err != nil {
		return exit(125, err)
	}
	_, err = e.createJob(ctx, o)
	return err
}

func (e *Engine) runProbe(ctx context.Context, args []string, limit int64) ([]byte, error) {
	o, err := e.parseJobArgs(args, "run")
	if err != nil || len(o.command) != 1 || o.command[0] != "probe" || o.network != "none" {
		return nil, exit(125, errors.New("only the network-isolated worker probe may run ephemerally"))
	}
	job, err := e.createJob(ctx, o)
	if err != nil {
		return nil, err
	}
	defer func() { _ = e.deleteJob(context.WithoutCancel(ctx), job) }()
	if err := e.activateJob(ctx, o.name); err != nil {
		return nil, err
	}
	if err := e.waitJob(ctx, job.Name, maxDuration(o.deadline, 60)); err != nil {
		logs, logErr := e.readJobLog(ctx, job, limit)
		if logErr == nil && len(logs) > 0 {
			return nil, fmt.Errorf("%w; worker probe output: %s", err, strings.TrimSpace(string(logs)))
		}
		return nil, err
	}
	return e.readJobLog(ctx, job, limit)
}

func maxDuration(seconds, fallback int64) int64 {
	if seconds > 0 {
		return seconds
	}
	return fallback
}

// volumeMountFor returns the named mount on the single worker container, or
// nil when the container has no such mount.
func volumeMountFor(job *batchv1.Job, name string) *corev1.VolumeMount {
	for i, mount := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.Name == name {
			return &job.Spec.Template.Spec.Containers[0].VolumeMounts[i]
		}
	}
	return nil
}

// envValueFor returns the value of the named plain env var, or "" when the
// container does not define it with a literal value.
func envValueFor(job *batchv1.Job, name string) string {
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == name && env.Value != "" {
			return env.Value
		}
	}
	return ""
}

// ttlSeconds returns the finished-Job TTL pointer, nil when disabled.
func (e *Engine) ttlSeconds() *int32 {
	if e.config.WorkerTTLSeconds <= 0 {
		return nil
	}
	ttl := e.config.WorkerTTLSeconds
	return &ttl
}

func (e *Engine) createJob(ctx context.Context, options jobOptions) (*batchv1.Job, error) {
	if options.network == "bridge" && len(e.config.Egress) == 0 {
		return nil, errors.New("worker egress policy is required")
	}
	if options.pids != e.config.PodPIDsLimit {
		return nil, errors.New("worker PID limit differs from the configured profile")
	}
	for _, variable := range options.env {
		if variable.Name == "ATG_EXPECTED_PIDS_MAX" {
			return nil, errors.New("worker environment cannot override the enforced PID limit")
		}
	}
	name := resourceName(options.name)
	workerHash := shortHash(options.name)
	labels := map[string]string{"app.kubernetes.io/name": "atg-worker", workerKindLabel: safeLabel(e.config.WorkerLabel), workerHashLabel: workerHash}
	if run := options.labels["io.lightpath.atg.run"]; run != "" {
		labels[workerRunLabel] = shortHash(run)
	}
	if phase := options.labels["io.lightpath.atg.phase"]; phase != "" {
		labels[workerPhaseLabel] = safeLabel(phase)
	}
	labels[workerNetworkLabel] = workerHash
	annotations := map[string]string{logicalNameAnnotation: options.name}
	labelBytes, _ := json.Marshal(options.labels)
	annotations[logicalLabelsAnnotation] = string(labelBytes)
	if err := e.ensurePolicy(ctx, name, labels, options.network); err != nil {
		return nil, err
	}
	deadline := options.deadline
	if deadline <= 0 {
		deadline = 1800
	}
	work := corev1.Volume{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &options.workSize}}}
	temporary := corev1.Volume{Name: "temporary", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &options.tempSize}}}
	volumes := []corev1.Volume{work, temporary}
	mounts := []corev1.VolumeMount{{Name: "work", MountPath: "/work"}, {Name: "temporary", MountPath: "/tmp"}}
	env := append([]corev1.EnvVar(nil), options.env...)
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "GIT_CONFIG", "SCM_TOKEN", "GH_TOKEN", "GITLAB_TOKEN", "OPENAI_API_KEY"} {
		env = append(env, corev1.EnvVar{Name: key, Value: ""})
	}
	if e.config.SourceCAConfigMap != "" {
		// Trust anchor for cloning the request-bound repository origin over
		// TLS (for example a lab Git route with a private certificate
		// authority). The worker harness verifies the fetched commit against
		// the request revision regardless of the transport trust store.
		volumes = append(volumes, corev1.Volume{Name: "source-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: e.config.SourceCAConfigMap}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
		}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "source-ca", MountPath: "/etc/atg-source-ca", ReadOnly: true})
		env = append(env, corev1.EnvVar{Name: "GIT_SSL_CAINFO", Value: "/etc/atg-source-ca/ca.crt"})
	}
	if e.config.ModelCredentialSecret != "" && e.config.WorkerLabel == "generation-v8" {
		volumes = append(volumes, corev1.Volume{Name: "model-credential", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: e.config.ModelCredentialSecret, Items: []corev1.KeyToPath{{Key: e.config.ModelCredentialKey, Path: "credential"}}, DefaultMode: int32ptr(0o440)}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "model-credential", MountPath: "/run/atg-secret/credential", SubPath: "credential", ReadOnly: true})
		env = append(env, corev1.EnvVar{Name: "ATG_MODEL_CREDENTIAL_FILE", Value: "/run/atg-secret/credential"})
	}
	env = append(env, corev1.EnvVar{Name: "ATG_EXPECTED_PIDS_MAX", Value: strconv.Itoa(options.pids)})
	backoff := int32(0)
	parallelism, completions := int32(1), int32(1)
	completionMode := batchv1.NonIndexedCompletion
	cpuRequest := options.cpu
	if e.cpuRequest != nil {
		if e.cpuRequest.Cmp(options.cpu) > 0 {
			return nil, errors.New("Kubernetes worker CPU request exceeds the requested sandbox limit")
		}
		cpuRequest = *e.cpuRequest
	}
	workerAnnotations := map[string]string{
		"openshift.io/required-scc": e.config.RequiredSCC,
		workerPIDsAnnotation:        "enabled",
		crioUnifiedPIDsWorker:       fmt.Sprintf("pids.max=%d", options.pids),
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, Annotations: annotations}, Spec: batchv1.JobSpec{
		BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline, Parallelism: &parallelism, Completions: &completions,
		CompletionMode: &completionMode, Suspend: boolptr(true),
		TTLSecondsAfterFinished: e.ttlSeconds(),
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: workerAnnotations}, Spec: corev1.PodSpec{
			ServiceAccountName: e.config.ServiceAccount, AutomountServiceAccountToken: boolptr(false), RestartPolicy: corev1.RestartPolicyNever, TerminationGracePeriodSeconds: int64ptr(10),
			ImagePullSecrets: e.config.ImagePullSecrets, NodeSelector: e.config.NodeSelector, SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: boolptr(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}, Volumes: volumes,
			Containers: []corev1.Container{{Name: workerContainerName, Image: e.config.Image, ImagePullPolicy: corev1.PullAlways, Args: options.command, Env: env, VolumeMounts: mounts,
				SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: boolptr(false), ReadOnlyRootFilesystem: boolptr(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
				Resources:       corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: cpuRequest, corev1.ResourceMemory: options.memory}, Limits: corev1.ResourceList{corev1.ResourceCPU: options.cpu, corev1.ResourceMemory: options.memory}},
			}},
		}},
	}}
	created, err := e.client.BatchV1().Jobs(e.config.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		got, getErr := e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, name, metav1.GetOptions{})
		caConfigured := volumeMountFor(got, "source-ca") != nil && envValueFor(got, "GIT_SSL_CAINFO") == "/etc/atg-source-ca/ca.crt"
		if getErr != nil || got.Annotations[logicalNameAnnotation] != options.name || len(got.Spec.Template.Spec.Containers) != 1 ||
			got.Spec.Template.Spec.Containers[0].Image != e.config.Image ||
			!apiequality.Semantic.DeepEqual(got.Spec.Template.Spec.NodeSelector, e.config.NodeSelector) ||
			got.Spec.Template.Annotations[workerPIDsAnnotation] != "enabled" ||
			got.Spec.Template.Annotations[crioUnifiedPIDsWorker] != fmt.Sprintf("pids.max=%d", options.pids) ||
			caConfigured != (e.config.SourceCAConfigMap != "") {
			return nil, errors.New("existing worker Job identity conflicts")
		}
		return got, nil
	}
	if err != nil {
		return nil, err
	}
	return created, nil
}

func (e *Engine) activateJob(ctx context.Context, logical string) error {
	name := resourceName(logical)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		job, err := e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if job.Annotations[logicalNameAnnotation] != logical {
			return errors.New("refusing to start a foreign worker Job")
		}
		if job.Spec.Suspend == nil {
			return errors.New("refusing to start a worker Job without the suspended-create protocol")
		}
		if !*job.Spec.Suspend {
			return nil
		}
		job.Spec.Suspend = boolptr(false)
		_, err = e.client.BatchV1().Jobs(e.config.Namespace).Update(ctx, job, metav1.UpdateOptions{})
		return err
	})
}

func int32ptr(v int32) *int32 { return &v }
func boolptr(v bool) *bool    { return &v }
func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:48]
}
func safeLabel(value string) string {
	if len(value) <= 63 && regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]*[A-Za-z0-9])?$`).MatchString(value) {
		return value
	}
	return shortHash(value)
}
func resourceName(value string) string { return "atg-worker-" + shortHash(value)[:40] }

func (e *Engine) ensurePolicy(ctx context.Context, job string, podLabels map[string]string, network string) error {
	policyName := job + "-net"
	selected := metav1.LabelSelector{MatchLabels: map[string]string{workerNetworkLabel: podLabels[workerNetworkLabel]}}
	egress := []networkingv1.NetworkPolicyEgressRule{}
	if network != "none" {
		egress = append(egress, e.config.Egress...)
	}
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName, Labels: map[string]string{"app.kubernetes.io/name": "atg-worker"}}, Spec: networkingv1.NetworkPolicySpec{
		PodSelector: selected, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}, Egress: egress,
	}}
	policies := e.client.NetworkingV1().NetworkPolicies(e.config.Namespace)
	if err := e.validateNoAdditionalEgress(ctx, policyName, podLabels); err != nil {
		return err
	}
	got, err := policies.Get(ctx, policyName, metav1.GetOptions{})
	if err == nil {
		if !apiequality.Semantic.DeepEqual(got.Spec, policy.Spec) {
			return errors.New("worker network policy identity conflicts")
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	} else {
		_, err = policies.Create(ctx, policy, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			got, err = policies.Get(ctx, policyName, metav1.GetOptions{})
			if err != nil || !apiequality.Semantic.DeepEqual(got.Spec, policy.Spec) {
				return errors.New("worker network policy creation acknowledgement conflicts")
			}
		} else if err != nil {
			return err
		}
	}
	return e.validateNoAdditionalEgress(ctx, policyName, podLabels)
}

func (e *Engine) validateNoAdditionalEgress(ctx context.Context, ownPolicy string, podLabels map[string]string) error {
	list, err := e.client.NetworkingV1().NetworkPolicies(e.config.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	selectedLabels := labels.Set(podLabels)
	for _, existing := range list.Items {
		selector, err := metav1.LabelSelectorAsSelector(&existing.Spec.PodSelector)
		if err != nil {
			return errors.New("invalid NetworkPolicy selector in worker namespace")
		}
		if existing.Name == ownPolicy || !selector.Matches(selectedLabels) || !policyHasEgress(existing) || len(existing.Spec.Egress) == 0 {
			continue
		}
		return errors.New("another NetworkPolicy may grant additional egress to the worker Pod")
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

func (e *Engine) container(ctx context.Context, args []string) ([]byte, error) {
	if len(args) != 3 || args[1] != "exists" && args[1] != "inspect" {
		return nil, exit(125, errors.New("unsupported container command"))
	}
	s, exists, err := e.inspect(ctx, args[2])
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, exit(1, os.ErrNotExist)
	}
	if args[1] == "exists" {
		return nil, nil
	}
	return json.Marshal([]any{s})
}

func (e *Engine) inspect(ctx context.Context, logical string) (containerState, bool, error) {
	name := resourceName(logical)
	job, err := e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return containerState{}, false, nil
	}
	if err != nil {
		return containerState{}, false, err
	}
	if job.Annotations[logicalNameAnnotation] != logical || len(job.Spec.Template.Spec.Containers) != 1 || job.Spec.Template.Spec.Containers[0].Image != e.config.Image {
		return containerState{}, false, errors.New("worker Job identity conflict")
	}
	var logicalLabels map[string]string
	if json.Unmarshal([]byte(job.Annotations[logicalLabelsAnnotation]), &logicalLabels) != nil {
		return containerState{}, false, errors.New("worker Job logical labels are invalid")
	}
	state := containerState{ID: logical, Image: e.imageID, Created: job.CreationTimestamp.Time}
	state.Config.Labels = logicalLabels
	pods, err := e.client.CoreV1().Pods(e.config.Namespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.ControllerUidLabel + "=" + string(job.UID)})
	if err != nil {
		return state, false, err
	}
	if len(pods.Items) > 1 {
		return state, false, errors.New("worker Job has multiple Pods")
	}
	if len(pods.Items) == 0 {
		state.State.Status = "created"
		return state, true, nil
	}
	pod := pods.Items[0]
	if !controlledByJob(pod, job.UID) {
		return state, false, errors.New("worker Pod owner differs from Job")
	}
	if pod.Status.StartTime != nil {
		state.State.StartedAt = pod.Status.StartTime.Time
	}
	switch pod.Status.Phase {
	case corev1.PodPending:
		state.State.Status = "created"
	case corev1.PodRunning:
		state.State.Status = "running"
		state.State.Running = true
	case corev1.PodSucceeded, corev1.PodFailed:
		state.State.Status = "exited"
		if len(pod.Status.ContainerStatuses) > 0 && pod.Status.ContainerStatuses[0].State.Terminated != nil {
			state.State.ExitCode = int(pod.Status.ContainerStatuses[0].State.Terminated.ExitCode)
		}
	default:
		state.State.Status = string(pod.Status.Phase)
	}
	return state, true, nil
}

type containerState struct {
	ID      string    `json:"Id"`
	Image   string    `json:"Image"`
	Created time.Time `json:"Created"`
	Config  struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Status    string    `json:"Status"`
		Running   bool      `json:"Running"`
		ExitCode  int       `json:"ExitCode"`
		StartedAt time.Time `json:"StartedAt"`
	} `json:"State"`
}

func controlledByJob(pod corev1.Pod, uid types.UID) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.UID == uid && owner.Kind == "Job" && owner.Controller != nil && *owner.Controller {
			return true
		}
	}
	return false
}

func (e *Engine) exec(ctx context.Context, stdin []byte, limit int64, args []string) ([]byte, error) {
	i := 1
	if i < len(args) && args[i] == "-i" {
		i++
	}
	if i >= len(args) {
		return nil, exit(125, errors.New("missing worker Job name"))
	}
	logical := args[i]
	i++
	if i >= len(args) {
		return nil, exit(125, errors.New("missing worker exec command"))
	}
	command := args[i:]
	if !allowedCommand(command) {
		return nil, exit(125, errors.New("worker exec command is outside protocol allowlist"))
	}
	job, err := e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, resourceName(logical), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	state, exists, err := e.inspect(ctx, logical)
	if err != nil || !exists {
		return nil, exit(1, os.ErrNotExist)
	}
	if !state.State.Running {
		return nil, exit(125, errors.New("worker Job is not running"))
	}
	pods, err := e.client.CoreV1().Pods(e.config.Namespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.ControllerUidLabel + "=" + string(job.UID)})
	if err != nil || len(pods.Items) != 1 {
		return nil, errors.New("worker Pod is unavailable")
	}
	if !controlledByJob(pods.Items[0], job.UID) {
		return nil, errors.New("worker Pod ownership mismatch")
	}
	return e.executor.Exec(ctx, pods.Items[0].Name, "worker", command, stdin, limit)
}

func allowedCommand(command []string) bool {
	if len(command) < 3 {
		return false
	}
	if command[0] == "/bin/sh" && command[1] == "/opt/atg/entrypoint.sh" {
		return true
	}
	if command[0] == "/bin/bash" && command[1] == "/opt/atg/worker.sh" {
		return true
	}
	return false
}

func (e *Engine) logs(ctx context.Context, limit int64, args []string) ([]byte, error) {
	if len(args) != 2 {
		return nil, exit(125, errors.New("invalid worker log command"))
	}
	job, err := e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, resourceName(args[1]), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	pods, err := e.client.CoreV1().Pods(e.config.Namespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.ControllerUidLabel + "=" + string(job.UID)})
	if err != nil || len(pods.Items) != 1 {
		return nil, errors.New("worker Pod log is unavailable")
	}
	if !controlledByJob(pods.Items[0], job.UID) {
		return nil, errors.New("worker Pod owner mismatch")
	}
	max := limit
	if max <= 0 || max > 64<<20 {
		return nil, errors.New("worker log limit is invalid")
	}
	stream, err := e.client.CoreV1().Pods(e.config.Namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{Container: "worker", LimitBytes: &max}).Stream(ctx)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	raw, err := io.ReadAll(io.LimitReader(stream, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		return nil, errors.New("worker log exceeds limit")
	}
	return raw, nil
}

func (e *Engine) list(ctx context.Context, limit int64, args []string) ([]byte, error) {
	if len(args) < 2 || args[1] != "--all" {
		return nil, exit(125, errors.New("invalid worker inventory request"))
	}
	list, err := e.client.BatchV1().Jobs(e.config.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=atg-worker"})
	if err != nil {
		return nil, err
	}
	rows := make([]struct {
		ID string `json:"Id"`
	}, 0, len(list.Items))
	filters := map[string]string{}
	for _, arg := range args[2:] {
		if strings.HasPrefix(arg, "--filter=label=") {
			key, val, ok := strings.Cut(strings.TrimPrefix(arg, "--filter=label="), "=")
			if ok {
				filters[key] = val
			}
		} else if arg != "--format=json" {
			return nil, exit(125, errors.New("unsupported worker inventory filter"))
		}
	}
	for _, job := range list.Items {
		var logical map[string]string
		if json.Unmarshal([]byte(job.Annotations[logicalLabelsAnnotation]), &logical) != nil {
			continue
		}
		match := true
		for key, value := range filters {
			if logical[key] != value {
				match = false
				break
			}
		}
		if match {
			rows = append(rows, struct {
				ID string `json:"Id"`
			}{job.Annotations[logicalNameAnnotation]})
		}
	}
	raw, err := json.Marshal(rows)
	if err != nil || int64(len(raw)) > limit {
		return nil, errors.New("worker inventory exceeds limit")
	}
	return raw, nil
}

func (e *Engine) remove(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return exit(125, errors.New("invalid remove command"))
	}
	job, err := e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, resourceName(args[1]), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Annotations[logicalNameAnnotation] != args[1] || job.Status.Active > 0 {
		return errors.New("refusing to remove active or foreign worker Job")
	}
	return e.deleteJob(ctx, job)
}

func (e *Engine) stop(ctx context.Context, args []string) error {
	if len(args) < 2 || len(args) > 3 || len(args) == 3 && args[1] != "--time=5" {
		return exit(125, errors.New("invalid stop command"))
	}
	logical := args[len(args)-1]
	job, err := e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, resourceName(logical), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Annotations[logicalNameAnnotation] != logical {
		return errors.New("refusing to stop a foreign worker Job")
	}
	return e.deleteJob(ctx, job)
}

func (e *Engine) deleteJob(ctx context.Context, job *batchv1.Job) error {
	prop := metav1.DeletePropagationForeground
	grace := int64(5)
	err := e.client.BatchV1().Jobs(e.config.Namespace).Delete(ctx, job.Name, metav1.DeleteOptions{PropagationPolicy: &prop, GracePeriodSeconds: &grace, Preconditions: &metav1.Preconditions{UID: &job.UID}})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, err = e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			break
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("worker Job deletion was not confirmed")
		case <-ticker.C:
		}
	}
	_ = e.client.NetworkingV1().NetworkPolicies(e.config.Namespace).Delete(ctx, job.Name+"-net", metav1.DeleteOptions{PropagationPolicy: &prop})
	return nil
}

func (e *Engine) waitStarted(ctx context.Context, logical string, timeout time.Duration) (containerState, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		state, exists, err := e.inspect(ctx, logical)
		if err != nil {
			return state, err
		}
		if !exists {
			return state, os.ErrNotExist
		}
		if state.State.Running || state.State.Status == "exited" {
			return state, nil
		}
		select {
		case <-ctx.Done():
			return state, ctx.Err()
		case <-deadline.C:
			return state, errors.New("worker Pod scheduling timed out")
		case <-tick.C:
		}
	}
}

func (e *Engine) waitJob(ctx context.Context, name string, seconds int64) error {
	deadline := time.NewTimer(time.Duration(seconds) * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		job, err := e.client.BatchV1().Jobs(e.config.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if job.Status.Succeeded > 0 {
			return nil
		}
		if job.Status.Failed > 0 {
			return errors.New("worker readiness probe failed")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("worker probe timed out")
		case <-tick.C:
		}
	}
}

func (e *Engine) readJobLog(ctx context.Context, job *batchv1.Job, limit int64) ([]byte, error) {
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		pods, err := e.client.CoreV1().Pods(e.config.Namespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.ControllerUidLabel + "=" + string(job.UID)})
		if err == nil && len(pods.Items) == 1 {
			max := limit
			stream, err := e.client.CoreV1().Pods(e.config.Namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{Container: "worker", LimitBytes: &max}).Stream(ctx)
			if err == nil {
				raw, readErr := io.ReadAll(io.LimitReader(stream, max+1))
				stream.Close()
				if readErr == nil && int64(len(raw)) <= max {
					return raw, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, errors.New("worker probe log unavailable")
		case <-tick.C:
		}
	}
}

func exit(code int, err error) error { return &workerengine.ExitError{Code: code, Err: err} }

type SPDYExecutor struct {
	Config    *rest.Config
	Client    kubernetes.Interface
	Namespace string
}

func (x *SPDYExecutor) Exec(ctx context.Context, pod, container string, command []string, input []byte, limit int64) ([]byte, error) {
	if len(command) == 0 || limit <= 0 || limit > 64<<20 {
		return nil, errors.New("invalid remote worker exec bounds")
	}
	if x.Config == nil || x.Client == nil || x.Namespace == "" {
		return nil, errors.New("remote worker exec is not configured")
	}
	options := &corev1.PodExecOptions{Container: container, Command: command, Stdin: input != nil, Stdout: true, Stderr: true}
	request := x.Client.CoreV1().RESTClient().Post().Resource("pods").Name(pod).Namespace(x.Namespace).SubResource("exec").VersionedParams(options, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(x.Config, "POST", request.URL())
	if err != nil {
		return nil, err
	}
	output := &boundedOutput{limit: limit}
	var stdinReader io.Reader
	if input != nil {
		stdinReader = bytes.NewReader(input)
	}
	var stderr limitedSink
	streamErr := executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdinReader, Stdout: output, Stderr: &stderr, Tty: false})
	if streamErr != nil {
		var exitErr interface{ ExitStatus() int }
		if errors.As(streamErr, &exitErr) {
			return output.Bytes(), &workerengine.ExitError{Code: exitErr.ExitStatus(), Err: errors.New("worker command failed")}
		}
		return output.Bytes(), streamErr
	}
	if output.overflow {
		return nil, errors.New("worker response exceeded limit")
	}
	return output.Bytes(), nil
}

type boundedOutput struct {
	bytes.Buffer
	limit    int64
	overflow bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if int64(b.Len()+len(p)) > b.limit {
		b.overflow = true
		return 0, errors.New("bounded worker response exceeded limit")
	}
	return b.Buffer.Write(p)
}

type limitedSink struct{}

func (*limitedSink) Write(p []byte) (int, error) { return len(p), nil }

func int64ptr(v int64) *int64 { return &v }
