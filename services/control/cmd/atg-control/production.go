package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/adapters/executioncatalog"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/adapters/kubeauth"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/evidence"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider/kubejob"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/store/postgres"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const productionArtifactLimit = int64(1 << 30)

var productionDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var productionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)
var productionImage = regexp.MustCompile(`^.+@sha256:[a-f0-9]{64}$`)

type productionConfig struct {
	databaseURL, endpoint, bucket, region, caFile   string
	namespace, catalogFile, catalogDigest           string
	workerInputImage, workerInputServiceAccount     string
	workerPrepareImage, workerPrepareServiceAccount string
	executionImage, executionServiceAccount         string
	reportImage, reportServiceAccount               string
	workerCredentialsSecret, workerCAConfigMap      string
	storageClass, workspaceSize, resultsSize        string
	requiredSCC, apiAudience, authorizationRef      string
	providerID, controllerID                        string
	environment                                     execution.Identity
	roleGroups                                      map[string]string
	egress                                          []networkingv1.NetworkPolicyEgressRule
	claimLease, pollInterval                        time.Duration
}

type productionRuntime struct {
	handler      http.Handler
	controller   *execution.Controller
	controllerID string
	pollInterval time.Duration
	logger       *slog.Logger
	store        *postgres.Store
	transport    *http.Transport
}

func loadProductionConfig(getenv func(string) string) (productionConfig, error) {
	required := func(key string) (string, error) {
		value := getenv(key)
		if value == "" || strings.TrimSpace(value) != value {
			return "", fmt.Errorf("production configuration requires %s", key)
		}
		return value, nil
	}
	var config productionConfig
	var err error
	for _, item := range []struct {
		key    string
		target *string
	}{
		{"ATG_DATABASE_URL", &config.databaseURL}, {"ATG_S3_ENDPOINT", &config.endpoint},
		{"ATG_S3_BUCKET", &config.bucket}, {"ATG_AWS_REGION", &config.region},
		{"ATG_NAMESPACE", &config.namespace}, {"ATG_EXECUTION_CATALOG_FILE", &config.catalogFile},
		{"ATG_EXECUTION_CATALOG_SHA256", &config.catalogDigest},
		{"ATG_WORKER_INPUTS_IMAGE", &config.workerInputImage}, {"ATG_WORKER_INPUTS_SERVICE_ACCOUNT", &config.workerInputServiceAccount},
		{"ATG_WORKER_PREPARATION_IMAGE", &config.workerPrepareImage}, {"ATG_WORKER_PREPARATION_SERVICE_ACCOUNT", &config.workerPrepareServiceAccount},
		{"ATG_WORKER_EXECUTION_IMAGE", &config.executionImage}, {"ATG_WORKER_EXECUTION_SERVICE_ACCOUNT", &config.executionServiceAccount},
		{"ATG_REPORT_READER_IMAGE", &config.reportImage}, {"ATG_REPORT_READER_SERVICE_ACCOUNT", &config.reportServiceAccount},
		{"ATG_WORKER_S3_CREDENTIALS_SECRET", &config.workerCredentialsSecret}, {"ATG_WORKER_S3_CA_CONFIGMAP", &config.workerCAConfigMap},
		{"ATG_EXECUTION_STORAGE_CLASS", &config.storageClass}, {"ATG_WORKSPACE_PVC_SIZE", &config.workspaceSize},
		{"ATG_RESULTS_PVC_SIZE", &config.resultsSize}, {"ATG_REQUIRED_SCC", &config.requiredSCC},
		{"ATG_API_AUDIENCE", &config.apiAudience}, {"ATG_AUTHORIZATION_REF", &config.authorizationRef},
		{"ATG_PROVIDER_ID", &config.providerID}, {"ATG_CONTROLLER_ID", &config.controllerID},
	} {
		*item.target, err = required(item.key)
		if err != nil {
			return productionConfig{}, err
		}
	}
	config.caFile = getenv("ATG_S3_CA_FILE")
	if !productionDigest.MatchString(config.catalogDigest) {
		return productionConfig{}, errors.New("approved execution catalog requires a lowercase SHA-256 pin")
	}
	databaseURL, err := url.Parse(config.databaseURL)
	if err != nil || (databaseURL.Scheme != "postgres" && databaseURL.Scheme != "postgresql") || databaseURL.Host == "" ||
		databaseURL.Path == "" || databaseURL.Query().Get("sslmode") != "verify-full" {
		return productionConfig{}, errors.New("production PostgreSQL URL must name a database and require sslmode=verify-full")
	}
	for _, image := range []string{config.workerInputImage, config.workerPrepareImage, config.executionImage, config.reportImage} {
		if !productionImage.MatchString(image) {
			return productionConfig{}, errors.New("all production worker images must be pinned by lowercase SHA-256 digest")
		}
	}
	endpoint, err := url.Parse(config.endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path != "" {
		return productionConfig{}, errors.New("production S3 endpoint must be a credential-free HTTPS origin")
	}
	config.environment = execution.Identity{
		Kind: getenv("ATG_ENVIRONMENT_KIND"), ID: getenv("ATG_ENVIRONMENT_ID"),
		Version: getenv("ATG_ENVIRONMENT_VERSION"), Digest: getenv("ATG_ENVIRONMENT_SHA256"),
	}
	if !productionID.MatchString(config.environment.Kind) || !productionID.MatchString(config.environment.ID) ||
		!productionID.MatchString(config.environment.Version) || !productionDigest.MatchString(config.environment.Digest) ||
		!productionID.MatchString(config.providerID) || !productionID.MatchString(config.controllerID) {
		return productionConfig{}, errors.New("production provider, controller, and environment identities are invalid or incomplete")
	}
	config.egress, err = decodeProductionEgress(getenv("ATG_PREPARATION_EGRESS_RULES_JSON"))
	if err != nil {
		return productionConfig{}, fmt.Errorf("invalid preparation egress configuration: %w", err)
	}
	if err := kubejob.ValidatePreparationEgress(config.egress); err != nil {
		return productionConfig{}, fmt.Errorf("invalid preparation egress configuration: %w", err)
	}
	config.roleGroups, err = decodeRoleGroups(getenv("ATG_ROLE_GROUPS_JSON"))
	if err != nil {
		return productionConfig{}, fmt.Errorf("invalid role group configuration: %w", err)
	}
	config.claimLease, err = durationSetting(getenv("ATG_EXECUTION_CLAIM_LEASE"), 5*time.Minute)
	if err != nil {
		return productionConfig{}, errors.New("ATG_EXECUTION_CLAIM_LEASE must be a positive duration")
	}
	config.pollInterval, err = durationSetting(getenv("ATG_EXECUTION_POLL_INTERVAL"), 2*time.Second)
	if err != nil || config.pollInterval >= config.claimLease {
		return productionConfig{}, errors.New("ATG_EXECUTION_POLL_INTERVAL must be positive and shorter than the claim lease")
	}
	return config, nil
}

func decodeProductionEgress(raw string) ([]networkingv1.NetworkPolicyEgressRule, error) {
	if raw == "" || len(raw) > 64*1024 {
		return nil, errors.New("explicit egress rules are required and bounded")
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var rules []networkingv1.NetworkPolicyEgressRule
	if err := decoder.Decode(&rules); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) || len(rules) == 0 {
		return nil, errors.New("egress rules must be one nonempty JSON array")
	}
	return rules, nil
}

func decodeRoleGroups(raw string) (map[string]string, error) {
	if raw == "" {
		return map[string]string{}, nil
	}
	if len(raw) > 16*1024 {
		return nil, errors.New("role group map exceeds size limit")
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var groups map[string]string
	if err := decoder.Decode(&groups); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) || groups == nil {
		return nil, errors.New("role group map must be one JSON object")
	}
	return groups, nil
}

func durationSetting(raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return 0, errors.New("duration must be positive")
	}
	return value, nil
}

func newProductionRuntime(ctx context.Context, getenv func(string) string, logger *slog.Logger) (*productionRuntime, error) {
	config, err := loadProductionConfig(getenv)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	database, err := postgres.Open(ctx, config.databaseURL)
	if err != nil {
		return nil, errors.New("production PostgreSQL connection or migrations failed")
	}
	fail := func(err error) (*productionRuntime, error) {
		_ = database.Close()
		return nil, err
	}
	awsConfig, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(config.region), awsconfig.WithEC2IMDSClientEnableState(imds.ClientDisabled))
	if err != nil {
		return fail(errors.New("production AWS credentials or region configuration failed"))
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if config.caFile != "" {
		roots, rootErr := x509.SystemCertPool()
		if rootErr != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		certificate, readErr := os.ReadFile(config.caFile)
		if readErr != nil || !roots.AppendCertsFromPEM(certificate) {
			return fail(errors.New("production S3 CA file is unreadable or contains no certificates"))
		}
		transport.TLSClientConfig.RootCAs = roots
	}
	objects := s3.NewFromConfig(awsConfig, func(options *s3.Options) {
		options.BaseEndpoint = aws.String(config.endpoint)
		options.UsePathStyle = true
		options.HTTPClient = &http.Client{Transport: transport}
	})
	if _, err := objects.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(config.bucket)}); err != nil {
		return fail(errors.New("production S3 bucket is unavailable"))
	}
	store, err := artifact.NewS3Store(objects, config.bucket, productionArtifactLimit)
	if err != nil {
		return fail(err)
	}
	connection, err := rest.InClusterConfig()
	if err != nil {
		return fail(errors.New("production runtime requires in-cluster Kubernetes credentials"))
	}
	connection.Timeout = 5 * time.Second
	kubeClient, err := kubernetes.NewForConfig(connection)
	if err != nil {
		return fail(errors.New("production Kubernetes client configuration failed"))
	}
	if _, err := kubeClient.Discovery().ServerVersion(); err != nil {
		return fail(errors.New("production Kubernetes API is unavailable"))
	}
	inputConfig := kubejob.Config{
		Image: config.workerInputImage, ServiceAccount: config.workerInputServiceAccount,
		Endpoint: config.endpoint, Bucket: config.bucket, Region: config.region,
		CredentialsSecret: config.workerCredentialsSecret, CAConfigMap: config.workerCAConfigMap, RequiredSCC: config.requiredSCC,
	}
	preparationConfig := inputConfig
	preparationConfig.Image = config.workerPrepareImage
	preparationConfig.ServiceAccount = config.workerPrepareServiceAccount
	client, err := kubejob.NewClient(connection, config.namespace, inputConfig)
	if err != nil {
		return fail(fmt.Errorf("configure namespace-scoped Kubernetes execution client: %w", err))
	}
	auth, err := kubeauth.New(kubeClient, kubeauth.Config{
		Namespace: config.namespace, APIGroup: "execution.atg.lightpath.io", AuthorizationRef: config.authorizationRef,
		Audience: config.apiAudience, RoleGroups: config.roleGroups,
	})
	if err != nil {
		return fail(err)
	}
	catalog, err := executioncatalog.Load(ctx, config.catalogFile, config.catalogDigest, store, store)
	if err != nil {
		return fail(fmt.Errorf("load approved execution catalog: %w", err))
	}
	executionProvider, err := kubejob.NewKubernetesProvider(client, database, store, store, database, kubejob.ExecutionProviderConfig{
		Namespace: config.namespace, Inputs: preparationConfig,
		Maven:        kubejob.MavenConfig{Image: config.executionImage, ServiceAccount: config.executionServiceAccount, RequiredSCC: config.requiredSCC},
		StorageClass: config.storageClass, WorkspaceSize: config.workspaceSize, ResultsSize: config.resultsSize,
		PreparationEgress: config.egress,
	}, execution.SystemClock())
	if err != nil {
		return fail(fmt.Errorf("configure staged Kubernetes execution provider: %w", err))
	}
	publisher, err := evidence.NewPublisher(store, database, productionArtifactLimit)
	if err != nil {
		return fail(err)
	}
	completion, err := kubejob.NewMavenCompletionProcessor(client, database, database, store, database, publisher, executionProvider,
		kubejob.MavenCompletionConfig{
			ReaderImage: config.reportImage, ReaderServiceAccount: config.reportServiceAccount,
			RequiredSCC: config.requiredSCC, Environment: config.environment,
		})
	if err != nil {
		return fail(fmt.Errorf("configure durable Maven completion: %w", err))
	}
	providerID := provider.Identity{Kind: "kubernetes", ID: config.providerID}
	controller, err := execution.NewController(database, executionProvider, providerID, execution.SystemClock(), catalog,
		execution.ControllerConfig{
			ClaimLease: config.claimLease, PollInterval: config.pollInterval,
			References: store, Completion: completion,
		})
	if err != nil {
		return fail(err)
	}
	api := &httpapi.ExecutionAPI{
		Repository: database, Authenticator: auth, Authorizer: auth, Resolver: catalog,
		Audit: productionAudit{store: database}, Clock: execution.SystemClock(),
	}
	ready := func(checkCtx context.Context) error {
		if err := database.Ready(checkCtx); err != nil {
			return err
		}
		if _, err := objects.HeadBucket(checkCtx, &s3.HeadBucketInput{Bucket: aws.String(config.bucket)}); err != nil {
			return err
		}
		_, err := kubeClient.Discovery().ServerVersion()
		return err
	}
	runtime := &productionRuntime{
		controller: controller, controllerID: config.controllerID, pollInterval: config.pollInterval,
		logger: logger, store: database, transport: transport,
	}
	runtime.handler = httpapi.NewHandler(httpapi.Dependencies{
		Postgres: true, ArtifactStore: true, Provider: true, Execution: api,
		QualityOptional: true, ApplicationReady: ready,
	})
	return runtime, nil
}

func (r *productionRuntime) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		worked, err := r.controller.ProcessNext(ctx, r.controllerID)
		if err != nil {
			r.logger.Error("execution reconciliation failed", "error", err)
		}
		if err != nil || !worked {
			timer := time.NewTimer(r.pollInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return ctx.Err()
}

func (r *productionRuntime) Close() error {
	if r.transport != nil {
		r.transport.CloseIdleConnections()
	}
	return r.store.Close()
}

type productionAudit struct{ store *postgres.Store }

func (a productionAudit) RecordAuthorization(ctx context.Context, event httpapi.AuditEvent) error {
	return a.store.RecordAuthorization(ctx, postgres.AuthorizationAuditEvent{
		Identity: event.Principal.Identity, Role: event.Principal.Role,
		AuthorizationRef: event.Principal.AuthorizationRef, Permission: string(event.Permission),
		Resource: event.Resource, IdempotencyKey: event.IdempotencyKey,
		RequestDigest: event.RequestDigest, AuthorizedAt: event.AuthorizedAt,
	})
}

var _ httpapi.AuditRecorder = productionAudit{}
var _ provider.Provider = (*kubejob.KubernetesProvider)(nil)
