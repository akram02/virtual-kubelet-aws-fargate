package fargate

import (
	"context"
	"testing"

	"github.com/virtual-kubelet/aws-fargate/internal/fakeaws"
	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	corev1 "k8s.io/api/core/v1"
)

// injectedToken is the volume Kubernetes' admission adds to a pod, as it shapes it.
func injectedToken() corev1.Volume {
	return corev1.Volume{Name: "kube-api-access-x7k2p", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		Sources: []corev1.VolumeProjection{
			{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}},
			{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}}},
			{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{
				{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}}},
		}}}}
}

// TestAVolumeFargateCannotHoldIsRefusedByName: nothing is registered for a pod with a volume that would be left out.
func TestAVolumeFargateCannotHoldIsRefusedByName(t *testing.T) {
	secretProjection := injectedToken()
	secretProjection.Projected.Sources = append(secretProjection.Projected.Sources,
		corev1.VolumeProjection{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "s"}}})
	declaredToken := injectedToken()
	declaredToken.Name = "my-token"

	for _, c := range []struct {
		volume corev1.Volume
		kind   string
	}{
		{corev1.Volume{Name: "settings", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}}, "configMap"},
		{corev1.Volume{Name: "keys", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{}}}, "secret"},
		{corev1.Volume{Name: "labels", VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{}}}, "downwardAPI"},
		{corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{}}}, "persistentVolumeClaim"},
		{corev1.Volume{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/etc"}}}, "hostPath"},
		{declaredToken, "projected"},
		{secretProjection, "projected"},
	} {
		t.Run(c.volume.Name+"/"+c.kind, func(t *testing.T) {
			fakeaws.Isolate(t)
			f := fakeaws.NewECS(t)
			t.Setenv("AWS_ENDPOINT_URL", f.Server.URL)
			cluster, err := NewCluster(context.Background(), testClusterConfig())
			assert.NilError(t, err)
			pod := examplePod()
			pod.Spec.Volumes = []corev1.Volume{c.volume}

			_, err = NewPod(context.Background(), cluster, pod)

			assert.Assert(t, err != nil, "the pod was accepted")
			assert.Check(t, is.Contains(err.Error(), `volume "`+c.volume.Name+`" (`+c.kind+`)`))
			assert.Check(t, is.Equal(f.Count("RegisterTaskDefinition"), 0))
		})
	}
}

// TestTheInjectedTokenIsLeftOutAndNamed: the one volume every pod carries does not refuse it.
func TestTheInjectedTokenIsLeftOutAndNamed(t *testing.T) {
	fakeaws.Isolate(t)
	f := fakeaws.NewECS(t)
	t.Setenv("AWS_ENDPOINT_URL", f.Server.URL)
	cluster, err := NewCluster(context.Background(), testClusterConfig())
	assert.NilError(t, err)
	pod := examplePod()
	pod.Spec.Volumes = []corev1.Volume{injectedToken()}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "kube-api-access-x7k2p", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount"}}

	skipped, err := CheckPod(pod)
	assert.NilError(t, err)
	assert.Check(t, is.DeepEqual(skipped, []string{"kube-api-access-x7k2p"}))
	_, err = NewPod(context.Background(), cluster, pod)
	assert.NilError(t, err)
	registered := f.Last("RegisterTaskDefinition").Body
	assert.Check(t, registered["volumes"] == nil)
	web := registered["containerDefinitions"].([]interface{})[0].(map[string]interface{})
	assert.Check(t, web["mountPoints"] == nil)
}

// TestASubPathIsRefused: Fargate mounts a volume whole, so a subPath would show the container what the pod did not give it.
func TestASubPathIsRefused(t *testing.T) {
	for _, mount := range []corev1.VolumeMount{
		{Name: "scratch", MountPath: "/a", SubPath: "one"},
		{Name: "scratch", MountPath: "/a", SubPathExpr: "$(X)"},
	} {
		pod := examplePod()
		pod.Spec.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{mount}
		_, err := CheckPod(pod)
		assert.Assert(t, err != nil)
		assert.Check(t, is.Contains(err.Error(), `subPath of volume "scratch"`))
	}
}
