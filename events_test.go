package aws

import (
	"context"
	"testing"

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
