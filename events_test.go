package aws

import (
	"bytes"
	"context"
	"log"
	"os"
	"testing"

	"github.com/virtual-kubelet/aws-fargate/fargate"
	"github.com/virtual-kubelet/aws-fargate/internal/fakeaws"
	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
)

// TestARefusedPodIsAnInvalidInput: CreatePod answers an error that names the volume, which Virtual Kubelet puts on the pod, and
// calls nothing.
func TestARefusedPodIsAnInvalidInput(t *testing.T) {
	p := &FargateProvider{}
	events := record.NewFakeRecorder(5)
	p.UseEventRecorder(events)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}, Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "c", Image: "i"}},
		Volumes:    []corev1.Volume{{Name: "keys", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{}}}}}}

	err := p.CreatePod(context.Background(), pod)

	assert.Assert(t, err != nil)
	assert.Check(t, is.Contains(err.Error(), "Pod not supported on Fargate: volumes not supported: keys is of an unsupported volume Type"))
	assert.Check(t, is.Len(events.Events, 0))
}

// TestAWarningIsRecordedOnThePod: the event a pod that runs without its token carries.
func TestAWarningIsRecordedOnThePod(t *testing.T) {
	p := &FargateProvider{}
	events := record.NewFakeRecorder(5)
	p.UseEventRecorder(events)

	p.warn(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}, reasonTokenNotMounted, "not mounted")

	assert.Assert(t, is.Len(events.Events, 1), "no event was recorded")
	assert.Check(t, is.Equal(<-events.Events, "Warning ServiceAccountTokenNotMounted not mounted"))
}

// TestCreatePodLogsNoEnvironmentValue: the pod CreatePod is handed holds each referenced Secret's value as a literal, and a
// pod printed with %+v prints them all.
func TestCreatePodLogsNoEnvironmentValue(t *testing.T) {
	fakeaws.Isolate(t)
	f := fakeaws.NewECS(t)
	t.Setenv("AWS_ENDPOINT_URL", f.Server.URL)
	cluster, err := fargate.NewCluster(context.Background(), &fargate.ClusterConfig{Region: fakeaws.Region, Name: "test",
		Subnets: []string{fakeaws.Subnet}, SecurityGroups: []string{fakeaws.SecurityGroup}, PlatformVersion: "LATEST"})
	assert.NilError(t, err)
	p := &FargateProvider{cluster: cluster}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: "u1"}, Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "c", Image: "i", Env: []corev1.EnvVar{{Name: "PASSWORD", Value: "s3cret-value-9f8e7d"}}}}}}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	assert.NilError(t, p.CreatePod(context.Background(), pod))

	assert.Check(t, is.Contains(logged.String(), "Received CreatePod request for default/p"), "the request is still logged")
	assert.Check(t, !bytes.Contains(logged.Bytes(), []byte("s3cret-value-9f8e7d")), "an environment value reached the log")
}
