package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider/kubejob"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	batchclient "k8s.io/client-go/kubernetes/typed/batch/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"
)

func TestWorkerInputsOpenShiftRGW(t *testing.T) {
	server := os.Getenv("ATG_TEST_OCP_API_SERVER")
	if server == "" {
		t.Skip("requires explicit OpenShift smoke-test configuration")
	}
	kubeContext, image := os.Getenv("ATG_TEST_OCP_CONTEXT"), os.Getenv("ATG_TEST_WORKER_INPUTS_IMAGE")
	forward := os.Getenv("ATG_TEST_RGW_FORWARD_ADDRESS")
	host, _, err := net.SplitHostPort(forward)
	if err != nil || !net.ParseIP(host).IsLoopback() || kubeContext == "" || image == "" {
		t.Fatal("OpenShift lane requires an explicit context, digest-pinned image, and loopback RGW forward")
	}
	connection, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	if connection.Host != server || !strings.HasPrefix(server, "https://") {
		t.Fatal("configured Kubernetes endpoint differs from the expected OpenShift API server")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	core, err := coreclient.NewForConfig(connection)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := batchclient.NewForConfig(connection)
	if err != nil {
		t.Fatal(err)
	}
	objects, err := dynamic.NewForConfig(connection)
	if err != nil {
		t.Fatal(err)
	}
	namespace := "atg-rgw-verifier-" + strings.ToLower(rand.Text()[:8])
	created, err := core.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("disposable namespace: %s", namespace)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 90*time.Second)
		defer stop()
		if err := core.Namespaces().Delete(cleanup, namespace, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &created.UID}}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete disposable namespace: %v", err)
		}
		if err := wait.PollUntilContextCancel(cleanup, time.Second, true, func(c context.Context) (bool, error) {
			_, err := core.Namespaces().Get(c, namespace, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}); err != nil {
			t.Errorf("confirm disposable namespace removal: %v", err)
		}
	})
	const workerSA = "atg-verifier"
	if _, err := core.ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: workerSA}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var caPEM string
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 30*time.Second, true, func(c context.Context) (bool, error) {
		ca, err := core.ConfigMaps(namespace).Get(c, "openshift-service-ca.crt", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		caPEM = ca.Data["service-ca.crt"]
		return caPEM != "", nil
	}); err != nil {
		t.Fatalf("wait for OpenShift service CA: %v", err)
	}
	const caConfig = "rgw-ca"
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(caPEM)) {
		t.Fatal("load OpenShift service CA")
	}
	if _, err := core.ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: caConfig}, Data: map[string]string{"ca.crt": caPEM}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	group := schema.GroupVersionResource{Group: "objectbucket.io", Version: "v1alpha1", Resource: "objectbucketclaims"}
	claims := objects.Resource(group).Namespace(namespace)
	type account struct {
		bucket, host, user string
		credentials        aws.Credentials
	}
	accounts := map[string]account{}
	for _, role := range []string{"inputs", "worker", "evidence"} {
		claim, err := claims.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "objectbucket.io/v1alpha1", "kind": "ObjectBucketClaim", "metadata": map[string]any{"name": role},
			"spec": map[string]any{"generateBucketName": namespace + "-" + role, "storageClassName": "ocs-storagecluster-ceph-rgw"},
		}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 45*time.Second)
			defer stop()
			uid := claim.GetUID()
			if err := claims.Delete(cleanup, role, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete %s bucket claim: %v", role, err)
			}
		})
		var objectBucket string
		if err := wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(c context.Context) (bool, error) {
			claim, err := claims.Get(c, role, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			phase, _, _ := unstructured.NestedString(claim.Object, "status", "phase")
			objectBucket, _, _ = unstructured.NestedString(claim.Object, "spec", "objectBucketName")
			return phase == "Bound" && objectBucket != "", nil
		}); err != nil {
			t.Fatalf("wait for %s bucket claim: %v", role, err)
		}
		bucket, err := objects.Resource(group.GroupVersion().WithResource("objectbuckets")).Get(ctx, objectBucket, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		user, _, _ := unstructured.NestedString(bucket.Object, "spec", "additionalState", "cephUser")
		settings, err := core.ConfigMaps(namespace).Get(ctx, role, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		secret, err := core.Secrets(namespace).Get(ctx, role, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		a := account{bucket: settings.Data["BUCKET_NAME"], host: settings.Data["BUCKET_HOST"], user: user,
			credentials: aws.Credentials{AccessKeyID: string(secret.Data["AWS_ACCESS_KEY_ID"]), SecretAccessKey: string(secret.Data["AWS_SECRET_ACCESS_KEY"])}}
		if a.bucket == "" || a.host == "" || a.user == "" || !a.credentials.HasKeys() {
			t.Fatalf("incomplete provisioned %s RGW settings", role)
		}
		accounts[role] = a
	}
	const region = "us-east-1"
	endpoint := "https://" + accounts["inputs"].host
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(c context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(c, network, forward)
		}}
	defer transport.CloseIdleConnections()
	newS3 := func(role string) *s3.Client {
		return s3.New(s3.Options{Region: region, BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
			HTTPClient: &http.Client{Transport: transport, Timeout: 15 * time.Second}, Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return accounts[role].credentials, nil
			})})
	}
	inputBucket, evidenceBucket := accounts["inputs"].bucket, accounts["evidence"].bucket
	owner, worker := newS3("inputs"), newS3("worker")
	store, err := artifact.NewS3Store(owner, inputBucket, 1<<20)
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
	keys := []string{strings.TrimPrefix(request.TaskSpecArtifact.URI, "s3://"+inputBucket+"/"), strings.TrimPrefix(request.ProfileArtifact.URI, "s3://"+inputBucket+"/")}
	policy, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect": "Allow", "Principal": map[string]string{"AWS": "arn:aws:iam:::user/" + accounts["worker"].user}, "Action": "s3:GetObject",
		"Resource": []string{"arn:aws:s3:::" + inputBucket + "/" + keys[0], "arn:aws:s3:::" + inputBucket + "/" + keys[1]},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String(inputBucket), Policy: aws.String(string(policy))}); err != nil {
		t.Fatal(err)
	}
	for _, target := range [][2]string{{inputBucket, keys[0]}, {evidenceBucket, "worker-write-probe"}} {
		_, err := worker.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(target[0]), Key: aws.String(target[1]), Body: bytes.NewReader([]byte("fixture write must be denied"))})
		var failure smithy.APIError
		if !errors.As(err, &failure) || failure.ErrorCode() != "AccessDenied" {
			t.Fatalf("worker write to %s: %v; want AccessDenied", target[0], err)
		}
	}
	config := kubejob.Config{Image: image, ServiceAccount: workerSA, RequiredSCC: "restricted-v2", Endpoint: endpoint, Bucket: inputBucket, Region: region, CredentialsSecret: "worker", CAConfigMap: caConfig}
	client, err := kubejob.NewClient(connection, namespace, config)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := client.Submit(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	request.KnownJob = ref
	t.Logf("submitted verifier Job UID %s", ref.ID)
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 150*time.Second, true, func(c context.Context) (bool, error) {
		_, phase, err := client.Observe(c, request)
		if phase == kubejob.Failed || phase == kubejob.OutcomeUnknown {
			return false, fmt.Errorf("verifier Job %s: %s", ref.ID, phase)
		}
		return phase == kubejob.AwaitingReceipt, err
	}); err != nil {
		t.Fatal(err)
	}
	pods := core.Pods(namespace)
	selector := batchv1.ControllerUidLabel + "=" + ref.ID
	seen, err := pods.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil || len(seen.Items) != 1 || seen.Items[0].Annotations["openshift.io/scc"] != "restricted-v2" {
		t.Fatalf("expected one verifier Pod admitted by restricted-v2: %v", err)
	}
	jobs := batch.Jobs(namespace)
	launched, err := jobs.List(ctx, metav1.ListOptions{})
	if err != nil || len(launched.Items) != 1 || string(launched.Items[0].UID) != ref.ID {
		t.Fatalf("expected one verifier Job with UID %s: %v", ref.ID, err)
	}
	evidence, err := artifact.NewS3Store(newS3("evidence"), evidenceBucket, 4096)
	if err != nil {
		t.Fatal(err)
	}
	retained, err := client.RetainAndRequestCleanup(ctx, evidence, request)
	if err != nil || retained.Digest == "" {
		t.Fatalf("retain receipt and request cleanup: %v, %v", retained, err)
	}
	if err := wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(c context.Context) (bool, error) {
		_, err := jobs.Get(c, launched.Items[0].Name, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			return false, err
		}
		remaining, err := pods.List(c, metav1.ListOptions{LabelSelector: selector})
		return err == nil && len(remaining.Items) == 0, err
	}); err != nil {
		t.Fatalf("confirm Job and Pod cleanup: %v", err)
	}
	restarted, err := kubejob.NewClient(connection, namespace, config)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := restarted.RetainAndRequestCleanup(ctx, evidence, request); err != nil || got != retained {
		t.Fatalf("recover retained evidence: %v, %v; want %v", got, err, retained)
	}
	remaining, err := jobs.List(ctx, metav1.ListOptions{})
	if err != nil || len(remaining.Items) != 0 {
		t.Fatalf("expected no Jobs after recovery: %v", err)
	}
	t.Logf("Job %s admitted by restricted-v2; Job and Pod removed; recovered evidence %s", ref.ID, retained.Digest)
}
