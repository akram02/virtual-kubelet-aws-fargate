package fargate

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	corev1 "k8s.io/api/core/v1"
)

// stoppedTask is a task in the given status whose containers, named c0, c1, ..., ended with the given exit codes (nil:
// none, the container never ran).
func stoppedTask(status string, codes ...*int32) (*Pod, *types.Task) {
	pod := &Pod{taskStatus: status, containers: map[string]*container{}}
	task := &types.Task{LastStatus: aws.String(status)}
	for i, code := range codes {
		name := "c" + string(rune('0'+i))
		pod.containers[name] = &container{}
		task.Containers = append(task.Containers, types.Container{Name: aws.String(name), LastStatus: aws.String(status), ExitCode: code})
	}
	return pod, task
}

// TestAStoppedTasksPhaseIsKubernetesRule: a pod whose task stopped is Succeeded only when every container exited 0, and
// Failed when any exited with another code or with none, as Kubernetes phases a pod whose containers have all ended
// (`restartPolicy: Never` and `exit 3` read Succeeded before, on 2026-11-22).
func TestAStoppedTasksPhaseIsKubernetesRule(t *testing.T) {
	for _, c := range []struct {
		name   string
		status string
		codes  []*int32
		want   corev1.PodPhase
	}{
		{"every container exited 0", taskStatusStopped, []*int32{aws.Int32(0), aws.Int32(0)}, corev1.PodSucceeded},
		{"one container exited 3", taskStatusStopped, []*int32{aws.Int32(0), aws.Int32(3)}, corev1.PodFailed},
		{"the only container exited 3", taskStatusStopped, []*int32{aws.Int32(3)}, corev1.PodFailed},
		{"a container that never ran", taskStatusStopped, []*int32{aws.Int32(0), nil}, corev1.PodFailed},
		{"a task still running", taskStatusRunning, []*int32{nil}, corev1.PodRunning},
	} {
		t.Run(c.name, func(t *testing.T) {
			pod, task := stoppedTask(c.status, c.codes...)
			assert.Check(t, is.Equal(pod.getStatus(task).Phase, c.want))
		})
	}
}
