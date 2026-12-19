package kubeengine

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

func newTestEngine(t *testing.T, policies ...*networkingv1.NetworkPolicy) *Engine {
	t.Helper()
	client := fake.NewSimpleClientset()
	for _, policy := range policies {
		if _, err := client.NetworkingV1().NetworkPolicies("workers").Create(t.Context(), policy, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	engine, err := New(Config{
		RESTConfig: &rest.Config{}, Client: client, Namespace: "workers", ServiceAccount: "worker",
		Image: "registry.example/worker@sha256:" + strings.Repeat("a", 64), WorkerLabel: "generation-v8", WorkerHarness: "pydantic_ai",
		RequiredSCC: "restricted-v2", PodPIDsLimit: 128, PIDLimitMode: PIDLimitModeCRIOLab,
		NodeSelector: map[string]string{"node-role.kubernetes.io/atg-worker": ""},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func TestImageInspectReturnsConfiguredWorkerHarnessIdentity(t *testing.T) {
	engine := newTestEngine(t)
	raw, err := engine.Run(t.Context(), nil, 4096, "image", "inspect", engine.config.Image)
	if err != nil {
		t.Fatal(err)
	}
	var images []struct {
		ID     string `json:"Id"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(raw, &images); err != nil {
		t.Fatal(err)
	}
	if len(images) != 1 || images[0].ID != engine.imageID ||
		images[0].Config.Labels["io.lightpath.atg.worker"] != "generation-v8" ||
		images[0].Config.Labels["io.lightpath.atg.harness"] != "pydantic_ai" {
		t.Fatalf("image inspect identity = %s, want configured generation worker and harness labels", raw)
	}
}

func TestNewAcceptsGenerationPIDProfile(t *testing.T) {
	if got := newTestEngine(t); got.config.PodPIDsLimit != 128 {
		t.Fatalf("configured PID limit = %d, want 128", got.config.PodPIDsLimit)
	}
}

func TestNewRequiresExplicitCRIOLimitAndNodeSelector(t *testing.T) {
	base := newTestEngine(t)
	for name, mutate := range map[string]func(*Config){
		"missing enforcement":            func(config *Config) { config.PIDLimitMode = "" },
		"missing node selector":          func(config *Config) { config.NodeSelector = nil },
		"invalid node selector":          func(config *Config) { config.NodeSelector = map[string]string{"bad label key!": "atg"} },
		"missing generation harness":     func(config *Config) { config.WorkerHarness = "" },
		"unsupported generation harness": func(config *Config) { config.WorkerHarness = "unknown" },
	} {
		t.Run(name, func(t *testing.T) {
			config := base.config
			mutate(&config)
			if _, err := New(config, nil); err == nil {
				t.Fatal("unsupported PID enforcement configuration was accepted")
			}
		})
	}
}

func TestParseAgentWorkerJobArguments(t *testing.T) {
	e := newTestEngine(t)
	args := []string{
		"create", "--name", "atg-agent-run-code", "--pull=never", "--image-volume=ignore", "--read-only", "--read-only-tmpfs=false",
		"--user=65532:65532", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=128", "--memory=1g",
		"--memory-swap=1g", "--cpus=1", "--ulimit=nofile=256:256", "--ulimit=fsize=4194304:4194304", "--timeout=120",
		"--stop-timeout=5", "--network=none", "--http-proxy=false", "--unsetenv-all", "--env=PATH=/usr/local/bin:/usr/bin:/bin",
		"--env=ATG_GENERATION_ADAPTER=fixture", "--tmpfs=/work:rw,nosuid,nodev,noexec,size=64m,mode=1777",
		"--tmpfs=/tmp:rw,nosuid,nodev,noexec,size=16m,mode=1777", "--log-driver=k8s-file", "--log-opt=max-size=1mb",
		"--label=io.lightpath.atg.worker=generation-v8", "--label=io.lightpath.atg.run=run", "--label=io.lightpath.atg.input=sha256:abc",
		e.imageID, "/bin/sh", "/opt/atg/entrypoint.sh", "code",
	}
	o, err := e.parseJobArgs(args, "create")
	if err != nil {
		t.Fatal(err)
	}
	if o.pids != 128 || o.memory.String() != "1Gi" || o.cpu.String() != "1" || o.network != "none" || o.name != "atg-agent-run-code" {
		t.Fatalf("parsed worker options = %#v", o)
	}
	if strings.Join(o.command, " ") != "/bin/sh /opt/atg/entrypoint.sh code" {
		t.Fatalf("worker command = %q", o.command)
	}
}

func TestParseJobArgumentsRejectsProfileEscapes(t *testing.T) {
	e := newTestEngine(t)
	for name, args := range map[string][]string{
		"excessive pid limit":        {"create", "--name", "worker", "--pids-limit=129", e.imageID, "probe"},
		"reduced pid limit":          {"create", "--name", "worker", "--pids-limit=96", e.imageID, "probe"},
		"unsupported command option": {"create", "--name", "worker", "--privileged", e.imageID, "probe"},
		"mutable image":              {"create", "--name", "worker", "registry.example/worker:latest", "probe"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := e.parseJobArgs(args, "create"); err == nil {
				t.Fatal("unsafe worker arguments were accepted")
			}
		})
	}
}

func TestEnsurePolicyRejectsAdditionalEgressGrant(t *testing.T) {
	engine := newTestEngine(t, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "namespace-egress"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      []networkingv1.NetworkPolicyEgressRule{{}},
		},
	})
	workerLabels := map[string]string{workerNetworkLabel: "worker-hash"}
	if err := engine.ensurePolicy(t.Context(), "worker-job", workerLabels, "none"); err == nil || !strings.Contains(err.Error(), "additional egress") {
		t.Fatalf("ensurePolicy() error = %v, want overlapping egress rejection", err)
	}
	policies, err := engine.client.NetworkingV1().NetworkPolicies("workers").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(policies.Items) != 1 || policies.Items[0].Name != "namespace-egress" {
		t.Fatalf("failed isolation check left policies behind: %#v", policies.Items)
	}
}

func TestEnsurePolicyAllowsOverlappingDefaultDenyPolicy(t *testing.T) {
	engine := newTestEngine(t, &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "namespace-default-deny"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		},
	})
	if err := engine.ensurePolicy(t.Context(), "worker-job", map[string]string{workerNetworkLabel: "worker-hash"}, "none"); err != nil {
		t.Fatalf("ensure default-deny policy: %v", err)
	}
}

func TestEnsurePolicyRejectsChangedOwnedPolicy(t *testing.T) {
	engine := newTestEngine(t)
	workerLabels := map[string]string{"app.kubernetes.io/name": "atg-worker", workerNetworkLabel: "worker-hash"}
	if err := engine.ensurePolicy(t.Context(), "worker-job", workerLabels, "none"); err != nil {
		t.Fatal(err)
	}
	owned, err := engine.client.NetworkingV1().NetworkPolicies("workers").Get(t.Context(), "worker-job-net", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	owned.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
	if _, err := engine.client.NetworkingV1().NetworkPolicies("workers").Update(t.Context(), owned, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := engine.ensurePolicy(t.Context(), "worker-job", workerLabels, "none"); err == nil || !strings.Contains(err.Error(), "identity conflicts") {
		t.Fatalf("ensurePolicy() error = %v, want policy identity conflict", err)
	}
}

func TestStopDeletesActiveOwnedJobAndNetworkPolicy(t *testing.T) {
	engine := newTestEngine(t)
	const logical = "active-generation-worker"
	jobName := resourceName(logical)
	workerLabels := map[string]string{"app.kubernetes.io/name": "atg-worker", workerNetworkLabel: shortHash(logical)}
	if err := engine.ensurePolicy(t.Context(), jobName, workerLabels, "none"); err != nil {
		t.Fatal(err)
	}
	_, err := engine.client.BatchV1().Jobs("workers").Create(t.Context(), &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: jobName, UID: "job-uid", Annotations: map[string]string{logicalNameAnnotation: logical}},
		Status:     batchv1.JobStatus{Active: 1},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Run(t.Context(), nil, 4096, "stop", "--time=5", logical); err != nil {
		t.Fatalf("stop active worker: %v", err)
	}
	if _, err := engine.client.BatchV1().Jobs("workers").Get(t.Context(), jobName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("stopped Job lookup error = %v, want NotFound", err)
	}
	if _, err := engine.client.NetworkingV1().NetworkPolicies("workers").Get(t.Context(), jobName+"-net", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("stopped worker policy lookup error = %v, want NotFound", err)
	}
}

func TestGenerationProbeMountsCredentialReadOnlyForReadinessValidation(t *testing.T) {
	engine := newTestEngine(t)
	engine.config.ModelCredentialSecret = "atg-model-credentials"
	engine.config.ModelCredentialKey = "credential"
	job, err := engine.createJob(t.Context(), jobOptions{
		name: "probe", network: "none", command: []string{"probe"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var foundSecret, foundReadOnlyMount, foundCredentialPath bool
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.Name == "model-credential" && volume.Secret != nil && volume.Secret.SecretName == "atg-model-credentials" && volume.Secret.DefaultMode != nil && *volume.Secret.DefaultMode == 0o440 {
			foundSecret = true
		}
	}
	for _, mount := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.Name == "model-credential" && mount.MountPath == "/run/atg-secret/credential" && mount.SubPath == "credential" && mount.ReadOnly {
			foundReadOnlyMount = true
		}
	}
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "ATG_MODEL_CREDENTIAL_FILE" && env.Value == "/run/atg-secret/credential" {
			foundCredentialPath = true
		}
	}
	if !foundSecret || !foundReadOnlyMount || !foundCredentialPath {
		t.Fatalf("readiness credential mount is incomplete: secret=%t readOnly=%t path=%t", foundSecret, foundReadOnlyMount, foundCredentialPath)
	}
}

func TestSourceCAConfigMapBindsGitTrustStore(t *testing.T) {
	engine := newTestEngine(t)
	engine.config.SourceCAConfigMap = "atg-git-ca"
	job, err := engine.createJob(t.Context(), jobOptions{
		name: "ca-probe", network: "none", command: []string{"probe"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	var foundVolume, foundMount, foundEnv bool
	for _, volume := range pod.Volumes {
		if volume.Name == "source-ca" && volume.ConfigMap != nil && volume.ConfigMap.Name == "atg-git-ca" && len(volume.ConfigMap.Items) == 1 && volume.ConfigMap.Items[0].Key == "ca.crt" {
			foundVolume = true
		}
	}
	for _, mount := range pod.Containers[0].VolumeMounts {
		if mount.Name == "source-ca" && mount.MountPath == "/etc/atg-source-ca" && mount.ReadOnly {
			foundMount = true
		}
	}
	for _, env := range pod.Containers[0].Env {
		if env.Name == "GIT_SSL_CAINFO" && env.Value == "/etc/atg-source-ca/ca.crt" {
			foundEnv = true
		}
	}
	if !foundVolume || !foundMount || !foundEnv {
		t.Fatalf("source CA binding incomplete: volume=%t mount=%t env=%t", foundVolume, foundMount, foundEnv)
	}
}

func TestWorkerJobCreationIsSuspendedUntilExplicitStart(t *testing.T) {
	engine := newTestEngine(t)
	job, err := engine.createJob(t.Context(), jobOptions{
		name: "generation-run", network: "none", command: []string{"run", "analyze"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.Spec.Suspend == nil || !*job.Spec.Suspend {
		t.Fatal("new worker Job was not suspended")
	}
	state, exists, err := engine.inspect(t.Context(), "generation-run")
	if err != nil || !exists || state.State.Status != "created" || !state.State.StartedAt.IsZero() {
		t.Fatalf("suspended Job state = %#v, exists=%t, err=%v", state, exists, err)
	}
	if err := engine.activateJob(t.Context(), "generation-run"); err != nil {
		t.Fatal(err)
	}
	job, err = engine.client.BatchV1().Jobs("workers").Get(t.Context(), job.Name, metav1.GetOptions{})
	if err != nil || job.Spec.Suspend == nil || *job.Spec.Suspend {
		t.Fatalf("Job after explicit start = %#v, err=%v", job, err)
	}
}

func TestActivateJobRejectsJobWithoutSuspendedCreateProtocol(t *testing.T) {
	engine := newTestEngine(t)
	const logical = "legacy-worker"
	_, err := engine.client.BatchV1().Jobs("workers").Create(t.Context(), &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: resourceName(logical), Annotations: map[string]string{logicalNameAnnotation: logical}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.activateJob(t.Context(), logical); err == nil || !strings.Contains(err.Error(), "suspended-create protocol") {
		t.Fatalf("activate legacy Job error = %v, want fail-closed protocol rejection", err)
	}
}

func TestActivateJobRetriesConcurrentStatusUpdate(t *testing.T) {
	engine := newTestEngine(t)
	const logical = "conflicted-worker"
	job, err := engine.createJob(t.Context(), jobOptions{
		name: logical, network: "none", command: []string{"run", "analyze"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := engine.client.(*fake.Clientset)
	updates := 0
	client.PrependReactor("update", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		updates++
		if updates == 1 {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "jobs"}, job.Name, errors.New("concurrent status update"))
		}
		return false, nil, nil
	})
	if err := engine.activateJob(t.Context(), logical); err != nil {
		t.Fatalf("activate after concurrent status update: %v", err)
	}
	job, err = client.BatchV1().Jobs("workers").Get(t.Context(), job.Name, metav1.GetOptions{})
	if err != nil || job.Spec.Suspend == nil || *job.Spec.Suspend || updates < 2 {
		t.Fatalf("retried Job start = %#v updates=%d err=%v", job, updates, err)
	}
}

func TestGenerationWorkJobMountsModelCredentialReadOnly(t *testing.T) {
	engine := newTestEngine(t)
	engine.config.ModelCredentialSecret = "atg-model-credentials"
	engine.config.ModelCredentialKey = "credential"
	port := intstr.FromInt(443)
	engine.config.Egress = []networkingv1.NetworkPolicyEgressRule{{
		To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "203.0.113.0/24"}}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: protocolPtr(corev1.ProtocolTCP), Port: &port}},
	}}
	job, err := engine.createJob(t.Context(), jobOptions{
		name: "generation", network: "bridge", command: []string{"run", "analyze"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var foundSecret, foundReadOnlyMount bool
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.Name == "model-credential" && volume.Secret != nil && volume.Secret.SecretName == "atg-model-credentials" && volume.Secret.DefaultMode != nil && *volume.Secret.DefaultMode == 0o440 {
			foundSecret = true
		}
	}
	for _, mount := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.Name == "model-credential" && mount.MountPath == "/run/atg-secret/credential" && mount.SubPath == "credential" && mount.ReadOnly {
			foundReadOnlyMount = true
		}
	}
	if !foundSecret || !foundReadOnlyMount {
		t.Fatalf("expected read-only model Secret mount, foundSecret=%t foundReadOnlyMount=%t", foundSecret, foundReadOnlyMount)
	}
}

func TestWorkerJobsSeparateSchedulerRequestFromCPUQuota(t *testing.T) {
	base := newTestEngine(t)
	config := base.config
	config.CPURequest = "500m"
	engine, err := New(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	job, err := engine.createJob(t.Context(), jobOptions{
		name: "lower-request", network: "none", command: []string{"run", "baseline"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("2"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	resources := job.Spec.Template.Spec.Containers[0].Resources
	if got := resources.Requests.Cpu().String(); got != "500m" {
		t.Fatalf("CPU request = %s, want 500m", got)
	}
	if got := resources.Limits.Cpu().String(); got != "2" {
		t.Fatalf("CPU quota = %s, want 2", got)
	}
}

func TestWorkerJobSetsTrustedCRIOLimitAndNodeSelector(t *testing.T) {
	base := newTestEngine(t)
	for name, pidLimit := range map[string]int{"generation": 128, "execution": 256} {
		t.Run(name, func(t *testing.T) {
			config := base.config
			config.PodPIDsLimit = pidLimit
			engine, err := New(config, nil)
			if err != nil {
				t.Fatal(err)
			}
			job, err := engine.createJob(t.Context(), jobOptions{
				name: "bounded-pids-" + name, network: "none", command: []string{"probe"}, pids: pidLimit,
				memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
				workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
			})
			if err != nil {
				t.Fatal(err)
			}
			annotations := job.Spec.Template.Annotations
			if annotations[workerPIDsAnnotation] != "enabled" || annotations[crioUnifiedPIDsWorker] != "pids.max="+strconv.Itoa(pidLimit) {
				t.Fatalf("worker PID annotations = %#v", annotations)
			}
			if got := job.Spec.Template.Spec.NodeSelector["node-role.kubernetes.io/atg-worker"]; got != "" {
				t.Fatalf("worker node selector = %#v", job.Spec.Template.Spec.NodeSelector)
			}
			for _, variable := range job.Spec.Template.Spec.Containers[0].Env {
				if variable.Name == "ATG_EXPECTED_PIDS_MAX" && variable.Value == strconv.Itoa(pidLimit) {
					return
				}
			}
			t.Fatal("worker probe was not given the enforced PID limit")
		})
	}
}

func TestWorkerEnvironmentCannotOverridePIDExpectation(t *testing.T) {
	engine := newTestEngine(t)
	_, err := engine.createJob(t.Context(), jobOptions{
		name: "override-pids", network: "none", command: []string{"probe"}, pids: 128,
		env:    []corev1.EnvVar{{Name: "ATG_EXPECTED_PIDS_MAX", Value: "max"}},
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err == nil || !strings.Contains(err.Error(), "cannot override") {
		t.Fatalf("worker PID override error = %v", err)
	}
}

func TestNewRejectsCPUSchedulerRequestAboveWorkerQuota(t *testing.T) {
	base := newTestEngine(t)
	config := base.config
	config.MaxCPU = "2"
	config.CPURequest = "2500m"
	if _, err := New(config, nil); err == nil {
		t.Fatal("CPU scheduling request above the worker quota was accepted")
	}
}

func TestCreateJobRejectsSchedulerRequestAbovePhaseLimit(t *testing.T) {
	base := newTestEngine(t)
	config := base.config
	config.CPURequest = "1500m"
	engine, err := New(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.createJob(t.Context(), jobOptions{
		name: "under-quota", network: "none", command: []string{"probe"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	}); err == nil {
		t.Fatal("CPU scheduling request above the phase limit was accepted")
	}
}

func protocolPtr(value corev1.Protocol) *corev1.Protocol { return &value }

func TestJobReuseRejectsPreCAWorker(t *testing.T) {
	engine := newTestEngine(t)
	engine.config.SourceCAConfigMap = "atg-git-ca"
	job, err := engine.createJob(t.Context(), jobOptions{
		name: "reuse-probe", network: "none", command: []string{"probe"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a suspended Job created before the CA config existed: strip the
	// source-ca mount and env from the stored Job, then attempt reuse via the
	// AlreadyExists path. The fake client deep-copies on Get, so the stored
	// object must be updated through the client itself.
	stored, err := engine.client.BatchV1().Jobs("workers").Get(t.Context(), job.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	stored = stored.DeepCopy()
	container := &stored.Spec.Template.Spec.Containers[0]
	mounts := container.VolumeMounts[:0]
	for _, mount := range container.VolumeMounts {
		if mount.Name != "source-ca" {
			mounts = append(mounts, mount)
		}
	}
	container.VolumeMounts = mounts
	env := container.Env[:0]
	for _, e := range container.Env {
		if e.Name != "GIT_SSL_CAINFO" {
			env = append(env, e)
		}
	}
	container.Env = env
	if _, err := engine.client.BatchV1().Jobs("workers").Update(t.Context(), stored, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.createJob(t.Context(), jobOptions{
		name: "reuse-probe", network: "none", command: []string{"probe"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	}); err == nil || !strings.Contains(err.Error(), "identity conflicts") {
		t.Fatalf("pre-CA Job reuse must conflict: %v", err)
	}
}

func TestCreateJobSetsWorkerTTLWhenConfigured(t *testing.T) {
	engine := newTestEngine(t)
	engine.config.WorkerTTLSeconds = 3600
	job, err := engine.createJob(t.Context(), jobOptions{
		name: "ttl-probe", network: "none", command: []string{"probe"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != 3600 {
		t.Fatalf("worker TTL not set on the Job: %#v", job.Spec.TTLSecondsAfterFinished)
	}
}

func TestCreateJobOmitsWorkerTTLWhenDisabled(t *testing.T) {
	engine := newTestEngine(t)
	engine.config.WorkerTTLSeconds = 0
	job, err := engine.createJob(t.Context(), jobOptions{
		name: "no-ttl-probe", network: "none", command: []string{"probe"}, pids: 128,
		memory: resource.MustParse("1Gi"), cpu: resource.MustParse("1"),
		workSize: resource.MustParse("64Mi"), tempSize: resource.MustParse("16Mi"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.Spec.TTLSecondsAfterFinished != nil {
		t.Fatalf("disabled worker TTL must stay unset: %#v", job.Spec.TTLSecondsAfterFinished)
	}
}

func TestNewRejectsSubMinuteWorkerTTL(t *testing.T) {
	client := fake.NewSimpleClientset()
	_, err := New(Config{
		RESTConfig: &rest.Config{}, Client: client, Namespace: "workers", ServiceAccount: "worker",
		Image: "registry.example/worker@sha256:" + strings.Repeat("a", 64), WorkerLabel: "generation-v8", WorkerHarness: "pydantic_ai",
		RequiredSCC: "restricted-v2", PodPIDsLimit: 128, PIDLimitMode: PIDLimitModeCRIOLab,
		NodeSelector:     map[string]string{"node-role.kubernetes.io/atg-worker": ""},
		WorkerTTLSeconds: 30,
	}, nil)
	if err == nil {
		t.Fatal("sub-minute worker TTL must be rejected")
	}
}
