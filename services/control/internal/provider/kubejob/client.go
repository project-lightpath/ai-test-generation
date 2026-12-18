package kubejob

import (
	"context"
	"errors"
	"io"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	networkingclient "k8s.io/client-go/kubernetes/typed/networking/v1"
	"k8s.io/client-go/rest"
)

// Client binds the verifier and receipt lookup to the same Kubernetes namespace.
// It is not an execution provider.
type Client struct {
	*Verifier
	pods       Pods
	reportPods coreclient.PodInterface
	claims     coreclient.PersistentVolumeClaimInterface
	policies   networkingclient.NetworkPolicyInterface
	namespace  string
}

// NewClient uses explicitly supplied Kubernetes connection and namespace settings.
// Construction does not contact the API server or pick a kubeconfig context.
func NewClient(connection *rest.Config, namespace string, config Config) (*Client, error) {
	if connection == nil || connection.Host == "" || len(validation.IsDNS1123Label(namespace)) != 0 {
		return nil, errors.New("verifier requires an explicit Kubernetes API host and namespace")
	}
	httpClient, err := rest.HTTPClientFor(connection)
	if err != nil {
		return nil, err
	}
	batch, err := batchclient.NewForConfigAndClient(connection, httpClient)
	if err != nil {
		return nil, err
	}
	core, err := coreclient.NewForConfigAndClient(connection, httpClient)
	if err != nil {
		return nil, err
	}
	networking, err := networkingclient.NewForConfigAndClient(connection, httpClient)
	if err != nil {
		return nil, err
	}
	verifier, err := NewVerifier(batch.Jobs(namespace), config)
	if err != nil {
		return nil, err
	}
	return &Client{Verifier: verifier, pods: core.Pods(namespace), reportPods: core.Pods(namespace),
		claims: core.PersistentVolumeClaims(namespace), policies: networking.NetworkPolicies(namespace), namespace: namespace}, nil
}

func (c *Client) Namespace() string { return c.namespace }

func (c *Client) CollectReceipt(ctx context.Context, request provider.SubmitRequest) (*provider.InputReceipt, error) {
	return c.Verifier.CollectReceipt(ctx, c.pods, request)
}

func (c *Client) RetainReceipt(ctx context.Context, store artifact.Store, request provider.SubmitRequest) (artifact.Ref, error) {
	return c.Verifier.RetainReceipt(ctx, c.pods, store, request)
}

func (c *Client) RetainAndRequestCleanup(ctx context.Context, store artifact.Store, request provider.SubmitRequest) (artifact.Ref, error) {
	return c.Verifier.RetainAndRequestCleanup(ctx, c.pods, store, request)
}

func (c *Client) OpenMavenReport(ctx context.Context, image, serviceAccount, requiredSCC, claim, testClass string, maxBytes int64) (io.ReadCloser, error) {
	return OpenMavenReport(ctx, c.reportPods, image, serviceAccount, requiredSCC, claim, testClass, maxBytes)
}

func (c *Client) CreateJob(ctx context.Context, job *batchv1.Job) (*batchv1.Job, error) {
	return c.jobs.Create(ctx, job, metav1.CreateOptions{})
}

func (c *Client) GetJob(ctx context.Context, name string) (*batchv1.Job, error) {
	return c.jobs.Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) DeleteJob(ctx context.Context, name string, uid types.UID, resourceVersion string) error {
	propagation := metav1.DeletePropagationForeground
	return c.jobs.Delete(ctx, name, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
		Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion},
	})
}

func (c *Client) CreateClaim(ctx context.Context, claim *corev1.PersistentVolumeClaim) (*corev1.PersistentVolumeClaim, error) {
	return c.claims.Create(ctx, claim, metav1.CreateOptions{})
}

func (c *Client) GetClaim(ctx context.Context, name string) (*corev1.PersistentVolumeClaim, error) {
	return c.claims.Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) DeleteClaim(ctx context.Context, name string, uid types.UID, resourceVersion string) error {
	return c.claims.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}})
}

func (c *Client) CreatePolicy(ctx context.Context, policy *networkingv1.NetworkPolicy) (*networkingv1.NetworkPolicy, error) {
	return c.policies.Create(ctx, policy, metav1.CreateOptions{})
}

func (c *Client) GetPolicy(ctx context.Context, name string) (*networkingv1.NetworkPolicy, error) {
	return c.policies.Get(ctx, name, metav1.GetOptions{})
}

func (c *Client) ListPolicies(ctx context.Context) ([]networkingv1.NetworkPolicy, error) {
	list, err := c.policies.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c *Client) DeletePolicy(ctx context.Context, name string, uid types.UID, resourceVersion string) error {
	return c.policies.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}})
}

func (c *Client) ListPodsForJob(ctx context.Context, uid string) ([]corev1.Pod, error) {
	list, err := c.pods.List(ctx, metav1.ListOptions{LabelSelector: batchv1.ControllerUidLabel + "=" + uid})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c *Client) ReadPodLog(ctx context.Context, name, container string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, errors.New("positive Pod log limit is required")
	}
	limit := maxBytes + 1
	stream, err := c.reportPods.GetLogs(name, &corev1.PodLogOptions{Container: container, LimitBytes: &limit}).Stream(ctx)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	data, err := io.ReadAll(io.LimitReader(stream, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("Pod log exceeded configured limit")
	}
	return data, nil
}
