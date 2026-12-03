package fargate

import (
	"bytes"
	"context"
	"log"
	"os"
	"testing"

	"github.com/virtual-kubelet/aws-fargate/internal/fakeaws"
	"gotest.tools/assert"
	is "gotest.tools/assert/cmp"
	corev1 "k8s.io/api/core/v1"
)

// TestNoEnvironmentValueIsLogged: a Secret referenced by an environment variable reaches the provider as a literal value (Virtual
// Kubelet resolves it), so no line the provider logs while it registers, runs and stops a pod may hold an environment value.
func TestNoEnvironmentValueIsLogged(t *testing.T) {
	fakeaws.Isolate(t)
	f := fakeaws.NewECS(t)
	t.Setenv("AWS_ENDPOINT_URL", f.Server.URL)
	cluster, err := NewCluster(context.Background(), testClusterConfig())
	assert.NilError(t, err)
	pod := examplePod()
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "PASSWORD", Value: "s3cret-value-9f8e7d"}}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	fgPod, err := NewPod(context.Background(), cluster, pod)
	assert.NilError(t, err)
	assert.NilError(t, fgPod.Start(context.Background()))
	fgPod.GetStatus(context.Background())
	assert.NilError(t, fgPod.Stop(context.Background()))

	assert.Check(t, is.Contains(logged.String(), "RegisterTaskDefinition family:"), "the registration is still logged")
	assert.Check(t, !bytes.Contains(logged.Bytes(), []byte("s3cret-value-9f8e7d")), "an environment value reached the log:\n%s", logged.String())
}
