package fargate

import (
	"context"
	"testing"

	"github.com/virtual-kubelet/aws-fargate/internal/fakeaws"
	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	corev1 "k8s.io/api/core/v1"
)

func efsPersistentVolume(handle string, attributes map[string]string, options ...string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{MountOptions: options,
		PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
			Driver: efsDriver, VolumeHandle: handle, VolumeAttributes: attributes}}}}
}

// TestAnEFSVolumeIsReadAsTheDriverReadsIt: the handle's three forms, and encryption in transit unless it is turned off.
func TestAnEFSVolumeIsReadAsTheDriverReadsIt(t *testing.T) {
	for name, c := range map[string]struct {
		volume *corev1.PersistentVolume
		want   EFSVolume
	}{
		"the file system": {efsPersistentVolume("fs-0123456789abcdef0", nil),
			EFSVolume{FileSystemID: "fs-0123456789abcdef0", Encrypted: true}},
		"with the driver's prefix": {efsPersistentVolume("efs:fs-12345678", nil),
			EFSVolume{FileSystemID: "fs-12345678", Encrypted: true}},
		"a path, not encrypted": {efsPersistentVolume("fs-12345678:/apps/web", map[string]string{"encryptInTransit": "false"}),
			EFSVolume{FileSystemID: "fs-12345678", RootDirectory: "/apps/web"}},
		"an access point, tls asked": {efsPersistentVolume("fs-12345678::fsap-0123456789abcdef0", nil, "tls"),
			EFSVolume{FileSystemID: "fs-12345678", AccessPointID: "fsap-0123456789abcdef0", Encrypted: true}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := EFSVolumeOf("data", c.volume)
			assert.NilError(t, err)
			assert.Check(t, is.DeepEqual(got, c.want))
		})
	}
}

// TestAVolumeATaskCannotBeGivenIsRefused: never mounted as something else, never left out.
func TestAVolumeATaskCannotBeGivenIsRefused(t *testing.T) {
	other := efsPersistentVolume("vol-12345678", nil)
	other.Spec.CSI.Driver = "ebs.csi.aws.com"
	for name, c := range map[string]struct {
		volume *corev1.PersistentVolume
		said   string
	}{
		"another driver":      {other, "is of an unsupported volume Type"},
		"no CSI volume":       {&corev1.PersistentVolume{}, "is of an unsupported volume Type"},
		"not a file system":   {efsPersistentVolume("data", nil), "is not an EFS file system's"},
		"too many parts":      {efsPersistentVolume("fs-12345678:::x", nil), "is not an EFS file system's"},
		"a relative path":     {efsPersistentVolume("fs-12345678:data", nil), "does not begin with /"},
		"not an access point": {efsPersistentVolume("fs-12345678::data", nil), "access point is not one"},
		"a mount target's address": {efsPersistentVolume("fs-12345678", map[string]string{"mounttargetip": "10.0.0.5"}),
			`has the volume attribute mounttargetip="10.0.0.5"`},
		"another attribute": {efsPersistentVolume("fs-12345678", map[string]string{"crossaccount": "true"}),
			`has the volume attribute crossaccount="true"`},
		"not a boolean": {efsPersistentVolume("fs-12345678", map[string]string{"encryptInTransit": "no"}),
			`has the volume attribute encryptInTransit="no"`},
		"another mount option": {efsPersistentVolume("fs-12345678", nil, "nfsvers=4.1"), `has the mount option "nfsvers=4.1"`},
		"tls turned off": {efsPersistentVolume("fs-12345678", map[string]string{"encryptInTransit": "false"}, "tls"),
			`has the mount option "tls"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := EFSVolumeOf("data", c.volume)
			assert.Assert(t, err != nil, "the volume was taken")
			assert.Check(t, is.Contains(err.Error(), "Pod not supported on Fargate: volumes not supported: data "))
			assert.Check(t, is.Contains(err.Error(), c.said))
		})
	}
}

// TestAClaimBecomesTheTasksEFSVolume: the task definition's volume and each container's mount point.
func TestAClaimBecomesTheTasksEFSVolume(t *testing.T) {
	fakeaws.Isolate(t)
	f := fakeaws.NewECS(t)
	t.Setenv("AWS_ENDPOINT_URL", f.Server.URL)
	cluster, err := NewCluster(context.Background(), testClusterConfig())
	assert.NilError(t, err)
	pod := examplePod()
	pod.Spec.Volumes = []corev1.Volume{
		{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}},
		{Name: "shown", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "d"}}},
	}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}, {Name: "shown", MountPath: "/shown"}}

	made, err := NewPod(context.Background(), cluster, pod, WithEFSVolumes(map[string]EFSVolume{
		"data":  {FileSystemID: "fs-12345678", RootDirectory: "/app", AccessPointID: "fsap-12345678", Encrypted: true},
		"shown": {FileSystemID: "fs-87654321", ReadOnly: true},
	}))
	assert.NilError(t, err)

	definition := f.Definition(made.taskDefArn)
	assert.Check(t, is.DeepEqual(definition["volumes"], []interface{}{
		map[string]interface{}{"name": "data", "efsVolumeConfiguration": map[string]interface{}{
			"fileSystemId": "fs-12345678", "rootDirectory": "/app", "transitEncryption": "ENABLED",
			"authorizationConfig": map[string]interface{}{"accessPointId": "fsap-12345678"}}},
		map[string]interface{}{"name": "shown", "efsVolumeConfiguration": map[string]interface{}{"fileSystemId": "fs-87654321"}},
	}))
	container := definition["containerDefinitions"].([]interface{})[0].(map[string]interface{})
	assert.Check(t, is.DeepEqual(container["mountPoints"], []interface{}{
		map[string]interface{}{"sourceVolume": "data", "containerPath": "/data", "readOnly": false},
		map[string]interface{}{"sourceVolume": "shown", "containerPath": "/shown", "readOnly": true},
	}))
}

// TestAClaimMountedWithASubPathIsRefused: ECS gives a volume one root directory, whoever mounts it.
func TestAClaimMountedWithASubPathIsRefused(t *testing.T) {
	pod := examplePod()
	pod.Spec.Volumes = []corev1.Volume{
		{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data", SubPath: "one"}}

	_, err := CheckPod(pod)

	assert.Assert(t, err != nil, "the pod was accepted")
	assert.Check(t, is.Equal(err.Error(), "Pod not supported on Fargate: volumes not supported: data is mounted with a subPath"))
}
