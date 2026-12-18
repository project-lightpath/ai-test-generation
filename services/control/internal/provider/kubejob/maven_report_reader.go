package kubejob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
)

// OpenMavenReport reads one Surefire report using a trusted, pinned image and
// a service account with no workload privileges. Call only after the writer
// has terminated, with exclusive access to the attempt's results claim. The
// reader does not execute files from the volume or receive storage credentials.
func OpenMavenReport(ctx context.Context, pods coreclient.PodInterface, image, serviceAccount, requiredSCC, claim, testClass string, maxBytes int64) (_ io.ReadCloser, err error) {
	if pods == nil || !pinnedImage.MatchString(image) || !surefireClass.MatchString(testClass) ||
		len(validation.IsDNS1123Subdomain(claim)) != 0 || len(validation.IsDNS1123Subdomain(serviceAccount)) != 0 ||
		(requiredSCC != "" && len(validation.IsDNS1123Subdomain(requiredSCC)) != 0) || maxBytes <= 0 || maxBytes > report.MaxReportBytes {
		return nil, errors.New("invalid Maven report reader configuration")
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "atg-junit-reader-"}, Spec: corev1.PodSpec{
		ServiceAccountName: serviceAccount, AutomountServiceAccountToken: new(false), EnableServiceLinks: new(false),
		RestartPolicy: corev1.RestartPolicyNever, ActiveDeadlineSeconds: new(int64(60)),
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{{Name: "report", Image: image, Command: []string{"/bin/sh", "-ec"},
			Args:            []string{readJUnitScript, "atg-junit-reader", "TEST-" + testClass + ".xml", strconv.FormatInt(maxBytes+1, 10)},
			SecurityContext: &corev1.SecurityContext{ReadOnlyRootFilesystem: new(true), AllowPrivilegeEscalation: new(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
			VolumeMounts:    []corev1.VolumeMount{{Name: "results", MountPath: "/results", ReadOnly: true}},
		}},
		Volumes: []corev1.Volume{{Name: "results", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: true},
		}}},
	}}
	if requiredSCC != "" {
		pod.Annotations = map[string]string{requiredSCCAnnotation: requiredSCC}
	}
	created, err := pods.Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if deleteErr := pods.Delete(cleanup, created.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &created.UID}}); deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
			err = errors.Join(err, fmt.Errorf("delete Maven report reader: %w", deleteErr))
		}
	}()
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 70*time.Second, true, func(c context.Context) (bool, error) {
		observed, err := pods.Get(c, created.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if observed.UID != created.UID {
			return false, errors.New("Maven report reader Pod was replaced")
		}
		if observed.Status.Phase == corev1.PodFailed {
			return false, errors.New("Maven report reader did not find a regular Surefire report")
		}
		return observed.Status.Phase == corev1.PodSucceeded, nil
	}); err != nil {
		return nil, err
	}
	stream, err := pods.GetLogs(created.Name, &corev1.PodLogOptions{Container: "report", LimitBytes: new(maxBytes + 1)}).Stream(ctx)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(stream, maxBytes+1))
	if err := errors.Join(err, stream.Close()); err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, report.ErrReportTooLarge
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

const readJUnitScript = `cd /results
for dir in workspace target surefire-reports; do
  test ! -L "$dir" && test -d "$dir" || exit 1
  cd "$dir"
done
test ! -L "$1" && test -f "$1" || exit 1
exec head -c "$2" -- "$1"`
