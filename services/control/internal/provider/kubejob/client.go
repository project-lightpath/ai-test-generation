package kubejob

import (
	"context"
	"errors"
	"io"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"k8s.io/apimachinery/pkg/util/validation"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

// Client binds the verifier and receipt lookup to the same Kubernetes namespace.
// It is not an execution provider.
type Client struct {
	*Verifier
	pods       Pods
	reportPods coreclient.PodInterface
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
	verifier, err := NewVerifier(batch.Jobs(namespace), config)
	if err != nil {
		return nil, err
	}
	return &Client{Verifier: verifier, pods: core.Pods(namespace), reportPods: core.Pods(namespace)}, nil
}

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
