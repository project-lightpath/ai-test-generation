package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider/kubejob"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

func TestWorkerInputsKindOneShot(t *testing.T) {
	if os.Getenv("ATG_TEST_KIND") != "1" {
		t.Skip("requires explicit disposable Kind lane")
	}
	engine, image := os.Getenv("KIND_EXPERIMENTAL_PROVIDER"), os.Getenv("ATG_TEST_WORKER_INPUTS_IMAGE")
	if (engine != "docker" && engine != "podman") || image == "" {
		t.Fatal("Kind lane requires docker or podman and a locally built verifier image")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Minute)
	defer cancel()
	name := "atg-verifier-" + rand.Text()[:8]
	name = strings.ToLower(name)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	run := func(program string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, program, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", program, args, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if out, err := exec.CommandContext(cleanup, "kind", "delete", "cluster", "--name", name, "--kubeconfig", kubeconfig).CombinedOutput(); err != nil {
			t.Errorf("remove disposable cluster %s: %v\n%s", name, err, out)
		}
	})
	t.Log(run("kind", "create", "cluster", "--name", name, "--kubeconfig", kubeconfig, "--wait", "90s"))
	archive := filepath.Join(t.TempDir(), "image.tar")
	load := func(ref string) {
		t.Helper()
		run(engine, "save", "-o", archive, ref)
		run("kind", "load", "image-archive", "--name", name, archive)
		if err := os.Remove(archive); err != nil {
			t.Fatal(err)
		}
	}
	load(image)
	const s3Image = "docker.io/chrislusf/seaweedfs:4.00"
	run(engine, "pull", s3Image)
	load(s3Image)
	// Give the locally loaded containerd image the same digest-qualified name
	// that a registry pull would resolve, without pushing it anywhere.
	node := name + "-control-plane"
	var pinned string
	for line := range strings.SplitSeq(run(engine, "exec", node, "ctr", "-n", "k8s.io", "images", "ls"), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == image && strings.HasPrefix(fields[2], "sha256:") {
			pinned = strings.Split(image, ":")[0] + "@" + fields[2]
			break
		}
	}
	if pinned == "" {
		t.Fatalf("could not resolve locally loaded image %q", image)
	}
	run(engine, "exec", node, "ctr", "-n", "k8s.io", "images", "tag", image, pinned)
	connection, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	core, err := coreclient.NewForConfig(connection)
	if err != nil {
		t.Fatal(err)
	}
	const namespace, bucket, region = "atg-verifier", "atg-kind-artifacts", "us-east-1"
	if _, err := core.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	access, secret := rand.Text(), rand.Text()
	cert, key := kindS3Certificate(t)
	for name, data := range map[string]map[string][]byte{
		"s3-tls":         {"tls.crt": cert, "tls.key": key},
		"s3-credentials": {"AWS_ACCESS_KEY_ID": []byte(access), "AWS_SECRET_ACCESS_KEY": []byte(secret)},
	} {
		if _, err := core.Secrets(namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: data}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := core.ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "s3-ca"}, Data: map[string]string{"ca.crt": string(cert)}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pods := core.Pods(namespace)
	_, err = pods.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "seaweedfs", Labels: map[string]string{"app": "seaweedfs"}}, Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "s3", Image: s3Image, ImagePullPolicy: corev1.PullNever,
			Args:           []string{"server", "-s3", "-ip.bind=0.0.0.0", "-volume.max=16", "-master.volumeSizeLimitMB=64", "-s3.port.https=8334", "-s3.cert.file=/tls/tls.crt", "-s3.key.file=/tls/tls.key"},
			EnvFrom:        []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "s3-credentials"}}}},
			VolumeMounts:   []corev1.VolumeMount{{Name: "tls", MountPath: "/tls", ReadOnly: true}},
			ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8334)}}},
		}},
		Volumes: []corev1.Volume{{Name: "tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "s3-tls"}}}},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.Services(namespace).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "seaweedfs"}, Spec: corev1.ServiceSpec{
		Selector: map[string]string{"app": "seaweedfs"}, Ports: []corev1.ServicePort{{Port: 8334}},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(c context.Context) (bool, error) {
		pod, err := pods.Get(c, "seaweedfs", metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		logs, _ := pods.GetLogs("seaweedfs", &corev1.PodLogOptions{TailLines: new(int64(20))}).DoRaw(ctx)
		t.Fatalf("SeaweedFS did not start: %v\n%s", err, logs)
	}
	endpoint := kindS3PortForward(t, ctx, connection, namespace)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("load disposable S3 certificate")
	}
	storage := s3.New(s3.Options{Region: region, BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: access, SecretAccessKey: secret}, nil
		}), HTTPClient: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}},
	})
	var bucketErr error
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 30*time.Second, true, func(c context.Context) (bool, error) {
		_, bucketErr = storage.CreateBucket(c, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
		return bucketErr == nil, nil
	}); err != nil {
		t.Fatalf("provision disposable bucket: %v (last S3 error: %v)", err, bucketErr)
	}
	store, err := artifact.NewS3Store(storage, bucket, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	request := workerInputRequest(t, func(mediaType string, data []byte) artifact.Reference {
		ref, err := store.Publish(ctx, mediaType, data)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	})
	config := kubejob.Config{Image: pinned, ServiceAccount: "default", Endpoint: "https://seaweedfs:8334", Bucket: bucket, Region: region, CredentialsSecret: "s3-credentials", CAConfigMap: "s3-ca"}
	// Validate the preparation manifest against the real batch API without
	// starting a preparation Pod. This fixture is not eligible for execution.
	preparation, err := kubejob.PreparationJob(config, request, pinned, "fixture-workspace")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := batchclient.NewForConfig(connection)
	if err != nil {
		t.Fatal(err)
	}
	jobs := batch.Jobs(namespace)
	if admitted, err := jobs.Create(ctx, preparation, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil || admitted.Name != preparation.Name {
		t.Fatalf("dry-run preparation Job: %v", err)
	}
	client, err := kubejob.NewClient(connection, namespace, config)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := client.Submit(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := kubejob.NewClient(connection, namespace, config)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := restarted.Submit(ctx, request); err != nil || got != ref {
		t.Fatalf("restart submission = %v, %v; want %v", got, err, ref)
	}
	request.KnownJob = ref
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 150*time.Second, true, func(c context.Context) (bool, error) {
		_, phase, err := restarted.Observe(c, request)
		if phase == kubejob.Failed {
			return false, fmt.Errorf("verifier Job %s failed", ref.ID)
		}
		return phase == kubejob.AwaitingReceipt, err
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := restarted.CollectReceipt(ctx, request); err != nil || got == nil || *got != request.ExpectedInputReceipt() {
		t.Fatalf("Job %s receipt = %v, %v; want %+v", ref.ID, got, err, request.ExpectedInputReceipt())
	} else {
		t.Logf("Job UID %s: %+v", ref.ID, *got)
	}
	launched, err := jobs.List(ctx, metav1.ListOptions{})
	if err != nil || len(launched.Items) != 1 || string(launched.Items[0].UID) != ref.ID {
		t.Fatalf("want exactly the original Job after resubmission: %v, %v", launched, err)
	}
	const evidenceBucket = "atg-kind-evidence"
	if _, err := storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(evidenceBucket)}); err != nil {
		t.Fatal(err)
	}
	evidenceStore, err := artifact.NewS3Store(storage, evidenceBucket, 4096)
	if err != nil {
		t.Fatal(err)
	}
	retained, err := restarted.RetainAndRequestCleanup(ctx, evidenceStore, request)
	if err != nil || retained.Digest == "" {
		t.Fatalf("retain evidence and request cleanup: %v, %v", retained, err)
	}
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 45*time.Second, true, func(c context.Context) (bool, error) {
		_, err := jobs.Get(c, launched.Items[0].Name, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			return false, err
		}
		remaining, err := pods.List(c, metav1.ListOptions{LabelSelector: batchv1.ControllerUidLabel + "=" + ref.ID})
		return err == nil && len(remaining.Items) == 0, err
	}); err != nil {
		t.Fatalf("wait for verifier Job and Pod cleanup: %v", err)
	}
	afterCleanup, err := kubejob.NewClient(connection, namespace, config)
	if err != nil {
		t.Fatal(err)
	}
	if got, phase, err := afterCleanup.Observe(ctx, request); err != nil || got != ref || phase != kubejob.OutcomeUnknown {
		t.Fatalf("observation after cleanup = %v, %v, %v; want original UID and missing Job", got, phase, err)
	}
	if got, err := afterCleanup.RetainAndRequestCleanup(ctx, evidenceStore, request); err != nil || got != retained {
		t.Fatalf("recover evidence and repeat cleanup = %v, %v; want %v", got, err, retained)
	}
	t.Logf("Job UID %s and Pod removed; recovered evidence %s", ref.ID, retained.Digest)
	profile := request.ProfileArtifact
	profileKey := aws.String(strings.TrimPrefix(profile.URI, "s3://"+bucket+"/"))
	for _, tc := range []struct {
		name, diagnostic string
		change           func() error
	}{
		{"corrupt", "attempt artifact verification failed", func() error {
			_, err := storage.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: profileKey, Body: bytes.NewReader(bytes.Repeat([]byte("x"), int(profile.SizeBytes)))})
			return err
		}},
		{"missing", "attempt artifact is missing", func() error {
			_, err := storage.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: profileKey})
			return err
		}},
	} {
		if !t.Run(tc.name, func(t *testing.T) {
			if err := tc.change(); err != nil {
				t.Fatalf("prepare %s profile: %v", tc.name, err)
			}
			input := request
			input.SubmissionToken, input.AttemptID, input.KnownJob.ID = "fixture-"+tc.name, "fixture-"+tc.name+"-attempt", ""
			bad, err := restarted.Submit(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			input.KnownJob = bad
			if err := wait.PollUntilContextTimeout(ctx, time.Second, 150*time.Second, true, func(c context.Context) (bool, error) {
				_, phase, err := restarted.Observe(c, input)
				if phase == kubejob.AwaitingReceipt {
					return false, fmt.Errorf("%s-input Job %s unexpectedly completed", tc.name, bad.ID)
				}
				return phase == kubejob.Failed, err
			}); err != nil {
				t.Fatal(err)
			}
			if got, err := restarted.CollectReceipt(ctx, input); err != nil || got != nil {
				t.Fatalf("Job %s receipt = %v, %v; want none", bad.ID, got, err)
			}
			failed, err := pods.List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/controller-uid=" + bad.ID})
			if err != nil || len(failed.Items) != 1 {
				t.Fatalf("expected one %s-input Pod: %v", tc.name, err)
			}
			logs, err := pods.GetLogs(failed.Items[0].Name, &corev1.PodLogOptions{Container: "verify-inputs", LimitBytes: new(int64(4096))}).DoRaw(ctx)
			if err != nil || !strings.HasSuffix(string(logs), tc.diagnostic+"\n") {
				t.Fatalf("diagnostic = %q, %v; want %q", logs, err, tc.diagnostic)
			}
			t.Logf("Job UID %s: %s; no accepted receipt", bad.ID, tc.diagnostic)
		}) {
			return
		}
	}
	remaining, err := jobs.List(ctx, metav1.ListOptions{})
	if err != nil || len(remaining.Items) != 2 {
		t.Fatalf("want only the two failed test Jobs, got %v, %v", remaining, err)
	}
	for _, remainingJob := range remaining.Items {
		if string(remainingJob.UID) == ref.ID || remainingJob.Name == launched.Items[0].Name {
			t.Fatalf("successful Job was recreated: %s", remainingJob.Name)
		}
	}
}

func kindS3Certificate(t *testing.T) ([]byte, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		DNSNames: []string{"seaweedfs"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
}

func kindS3PortForward(t *testing.T, ctx context.Context, connection *rest.Config, namespace string) string {
	t.Helper()
	endpoint, err := url.Parse(connection.Host)
	if err != nil {
		t.Fatal(err)
	}
	endpoint.Path = "/api/v1/namespaces/" + namespace + "/pods/seaweedfs/portforward"
	roundTripper, upgrader, err := spdy.RoundTripperFor(connection)
	if err != nil {
		t.Fatal(err)
	}
	ready, done := make(chan struct{}), make(chan error, 1)
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: roundTripper}, http.MethodPost, endpoint)
	forward, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{"0:8334"}, ctx.Done(), ready, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	go func() { done <- forward.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("start S3 port forward: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	ports, err := forward.GetPorts()
	if err != nil || len(ports) != 1 {
		t.Fatalf("discover S3 port forward: %v, %v", ports, err)
	}
	return fmt.Sprintf("https://127.0.0.1:%d", ports[0].Local)
}
