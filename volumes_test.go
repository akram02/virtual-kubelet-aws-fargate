package aws

import (
	"context"
	"fmt"
	"testing"

	"github.com/virtual-kubelet/aws-fargate/fargate"
	"github.com/virtual-kubelet/aws-fargate/internal/fakeaws"
	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// claimed is a claim named "files" in "default" and the PersistentVolume bound to it, unless `change` says otherwise.
func claimed(change func(*corev1.PersistentVolumeClaim, *corev1.PersistentVolume)) []runtime.Object {
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "files", Namespace: "default"},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "efs-pv"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
	volume := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "efs-pv"},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: "efs.csi.aws.com", VolumeHandle: "fs-12345678"}}}}
	if change != nil {
		change(claim, volume)
	}
	return []runtime.Object{claim, volume}
}

func claimingPod(readOnly bool) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: "u3"}, Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "c", Image: "i", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}}},
		Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "files", ReadOnly: readOnly}}}}}}
}

func providerWith(t *testing.T, objects []runtime.Object) (*FargateProvider, *fakeaws.ECS) {
	fakeaws.Isolate(t)
	f := fakeaws.NewECS(t)
	t.Setenv("AWS_ENDPOINT_URL", f.Server.URL)
	cluster, err := fargate.NewCluster(context.Background(), &fargate.ClusterConfig{Region: fakeaws.Region, Name: "test",
		Subnets: []string{fakeaws.Subnet}, SecurityGroups: []string{fakeaws.SecurityGroup}, PlatformVersion: "LATEST"})
	assert.NilError(t, err)
	p := &FargateProvider{cluster: cluster}
	p.UseKubeClient(kubefake.NewSimpleClientset(objects...))
	return p, f
}

// TestAPodsClaimIsReadAndMounted: the claim's volume reaches the task definition, read-only where the claim says so.
func TestAPodsClaimIsReadAndMounted(t *testing.T) {
	p, f := providerWith(t, claimed(nil))

	assert.NilError(t, p.CreatePod(context.Background(), claimingPod(true)))

	tasks := f.Tasks()
	assert.Assert(t, is.Len(tasks, 1))
	definition := f.Definition(fmt.Sprint(tasks[0]["taskDefinitionArn"]))
	assert.Check(t, is.DeepEqual(definition["volumes"], []interface{}{map[string]interface{}{"name": "data",
		"efsVolumeConfiguration": map[string]interface{}{"fileSystemId": "fs-12345678", "transitEncryption": "ENABLED"}}}))
	container := definition["containerDefinitions"].([]interface{})[0].(map[string]interface{})
	assert.Check(t, is.DeepEqual(container["mountPoints"], []interface{}{
		map[string]interface{}{"sourceVolume": "data", "containerPath": "/data", "readOnly": true}}))
}

// TestAClaimThatCannotBeUsedYetOrAtAll: an unbound or missing claim is an error the pod is retried after; a volume that is not
// EFS refuses the pod. Nothing is registered either way.
func TestAClaimThatCannotBeUsedYetOrAtAll(t *testing.T) {
	unbound := claimed(func(c *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
		c.Status.Phase = corev1.ClaimPending
	})
	ebs := claimed(func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
		v.Spec.CSI.Driver = "ebs.csi.aws.com"
	})
	for name, c := range map[string]struct {
		objects []runtime.Object
		said    string
		refused bool
	}{
		"not bound":  {unbound, "claim files is not bound yet", false},
		"no claim":   {nil, "claim files", false},
		"not an EFS": {ebs, "volumes not supported: data is of an unsupported volume Type", true},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := providerWith(t, c.objects)

			err := p.CreatePod(context.Background(), claimingPod(false))

			assert.Assert(t, err != nil, "the pod was created")
			assert.Check(t, is.Contains(err.Error(), c.said))
			assert.Check(t, is.Equal(errdefs.IsInvalidInput(err), c.refused))
			assert.Check(t, is.Equal(f.Count("RegisterTaskDefinition"), 0))
		})
	}
}
