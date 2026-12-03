package fargate

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/virtual-kubelet/aws-fargate/internal/fakeaws"
	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func initPod() *corev1.Pod {
	size := func(cpu, memory string) corev1.ResourceRequirements {
		list := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
		return corev1.ResourceRequirements{Requests: list, Limits: list}
	}
	pod := examplePod()
	pod.Spec.InitContainers = []corev1.Container{
		{Name: "fetch", Image: "busybox", Resources: size("1", "2Gi")},
		{Name: "migrate", Image: "busybox"},
	}
	pod.Spec.Containers[0].Resources = size("250m", "256Mi")
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "side", Image: "busybox", Resources: size("250m", "256Mi")})
	return pod
}

// TestInitContainersAreContainerDependencies: in order, non-essential, each after the one before exited 0 and every app container
// after the last; the task sized by Kubernetes' rule, the larger of any one init container and the sum of the app containers.
func TestInitContainersAreContainerDependencies(t *testing.T) {
	fakeaws.Isolate(t)
	f := fakeaws.NewECS(t)
	t.Setenv("AWS_ENDPOINT_URL", f.Server.URL)
	cluster, err := NewCluster(context.Background(), testClusterConfig())
	assert.NilError(t, err)

	_, err = NewPod(context.Background(), cluster, initPod())
	assert.NilError(t, err)

	registered := f.Last("RegisterTaskDefinition").Body
	assert.Check(t, is.Equal(registered["cpu"], "1024"))
	assert.Check(t, is.Equal(registered["memory"], "2048"))
	definitions := map[string]map[string]interface{}{}
	names := []string{}
	for _, d := range registered["containerDefinitions"].([]interface{}) {
		definition := d.(map[string]interface{})
		names = append(names, definition["name"].(string))
		definitions[definition["name"].(string)] = definition
	}
	assert.Check(t, is.DeepEqual(names, []string{"fetch", "migrate", "web", "side"}))
	waitsOn := func(name string) []interface{} {
		return []interface{}{map[string]interface{}{"containerName": name, "condition": "SUCCESS"}}
	}
	assert.Check(t, definitions["fetch"]["dependsOn"] == nil)
	assert.Check(t, is.DeepEqual(definitions["migrate"]["dependsOn"], waitsOn("fetch")))
	assert.Check(t, is.DeepEqual(definitions["web"]["dependsOn"], waitsOn("migrate")))
	assert.Check(t, is.DeepEqual(definitions["side"]["dependsOn"], waitsOn("migrate")))
	for _, name := range []string{"fetch", "migrate"} {
		assert.Check(t, is.Equal(definitions[name]["essential"], false), name)
		assert.Check(t, definitions[name]["cpu"] == nil, "%s declares CPU, which ECS adds to the app containers'", name)
		assert.Check(t, definitions[name]["memoryReservation"] == nil, "%s declares a reservation, which ECS adds", name)
	}
	assert.Check(t, is.Equal(definitions["fetch"]["memory"], float64(2048)))
	assert.Check(t, definitions["web"]["essential"] == nil)
}

// TestASidecarInitContainerIsRefused: one that keeps running has no dependency ECS could express.
func TestASidecarInitContainerIsRefused(t *testing.T) {
	pod := initPod()
	always := corev1.ContainerRestartPolicyAlways
	pod.Spec.InitContainers[1].RestartPolicy = &always
	_, err := CheckPod(pod)
	assert.Assert(t, err != nil)
	assert.Check(t, is.Contains(err.Error(), "Pod not supported on Fargate: sidecar init containers not supported: migrate"))
}

func running(name string) types.Container {
	return types.Container{Name: aws.String(name), LastStatus: aws.String("RUNNING")}
}

func pending(name string) types.Container {
	return types.Container{Name: aws.String(name), LastStatus: aws.String("PENDING")}
}

func ended(name string, code *int32) types.Container {
	return types.Container{Name: aws.String(name), LastStatus: aws.String("STOPPED"), ExitCode: code}
}

// TestAPodsInitContainersInItsStatus: initialized only when each exited 0; until then, and after one fails, the containers
// after it are waiting.
func TestAPodsInitContainersInItsStatus(t *testing.T) {
	for _, c := range []struct {
		name        string
		status      string
		containers  []types.Container
		phase       corev1.PodPhase
		initialized corev1.ConditionStatus
		waiting     []string
	}{
		{"the first init container is running", taskStatusRunning,
			[]types.Container{pending("web"), running("fetch"), pending("migrate")},
			corev1.PodPending, corev1.ConditionFalse, []string{"migrate", "web"}},
		{"both exited 0", taskStatusRunning,
			[]types.Container{ended("fetch", aws.Int32(0)), ended("migrate", aws.Int32(0)), running("web")},
			corev1.PodRunning, corev1.ConditionTrue, nil},
		{"the first failed and the task stopped", taskStatusStopped,
			[]types.Container{ended("fetch", aws.Int32(2)), ended("migrate", nil), ended("web", nil)},
			corev1.PodFailed, corev1.ConditionFalse, []string{"migrate", "web"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pod := &Pod{taskStatus: c.status, initContainers: []string{"fetch", "migrate"},
				containers: map[string]*container{"fetch": {init: true}, "migrate": {init: true}, "web": {}}}

			status := pod.getStatus(&types.Task{LastStatus: aws.String(c.status), Containers: c.containers})

			assert.Check(t, is.Equal(status.Phase, c.phase))
			assert.Check(t, is.Equal(status.Conditions[1].Type, corev1.PodInitialized))
			assert.Check(t, is.Equal(status.Conditions[1].Status, c.initialized))
			assert.Check(t, is.Len(status.InitContainerStatuses, 2))
			assert.Check(t, is.Len(status.ContainerStatuses, 1))
			var waiting []string
			for _, s := range append(append([]corev1.ContainerStatus{}, status.InitContainerStatuses...), status.ContainerStatuses...) {
				if s.State.Waiting != nil && s.State.Waiting.Reason == "PodInitializing" {
					waiting = append(waiting, s.Name)
				}
			}
			assert.Check(t, is.DeepEqual(waiting, c.waiting))
		})
	}
}

// TestInitContainersSurviveARestartOfTheProvider: found again from its task, a pod still has its init containers apart.
func TestInitContainersSurviveARestartOfTheProvider(t *testing.T) {
	fakeaws.Isolate(t)
	f := fakeaws.NewECS(t)
	t.Setenv("AWS_ENDPOINT_URL", f.Server.URL)
	cluster, err := NewCluster(context.Background(), testClusterConfig())
	assert.NilError(t, err)
	fgPod, err := NewPod(context.Background(), cluster, initPod())
	assert.NilError(t, err)
	assert.NilError(t, fgPod.Start(context.Background()))

	again, err := NewCluster(context.Background(), testClusterConfig())
	assert.NilError(t, err)
	found, err := again.GetPod("default", "p1")
	assert.NilError(t, err)
	spec, err := found.GetSpec(context.Background())
	assert.NilError(t, err)

	assert.Check(t, is.DeepEqual(found.initContainers, []string{"fetch", "migrate"}))
	assert.Check(t, is.Len(spec.Spec.InitContainers, 2))
	assert.Check(t, is.Len(spec.Spec.Containers, 2))
}
