package fargate

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// unsupportedVolumeType names a volume of a kind Fargate cannot hold: every one but emptyDir and a claim on Amazon EFS.
const unsupportedVolumeType = "volumes not supported: %s is of an unsupported volume Type"

// injectedTokenPrefix is the name Kubernetes' admission gives the ServiceAccount token volume it adds to a pod that does not turn
// `automountServiceAccountToken` off.
const injectedTokenPrefix = "kube-api-access-"

// notSupported is how AWS's own Fargate for Kubernetes refuses a pod it cannot run, which stays Pending with the message: EKS's
// scheduler answers "Pod not supported on Fargate: volumes not supported: <name> is of an unsupported volume Type".
func notSupported(what string, args ...interface{}) error {
	return fmt.Errorf("Pod not supported on Fargate: "+what, args...)
}

// CheckPod says whether the pod can run on Fargate as Kubernetes would run it. The error names the first thing that cannot, so that
// the pod is refused rather than started without it. skipped names the volumes the pod runs without and its owner should be told of:
// only the ServiceAccount token volume admission added, which every pod carries and ECS has no way to hold.
//
// ECS has one volume a pod's containers can share without storage of the customer's own: a bind volume, which an emptyDir is. A
// memory-backed emptyDir is ECS's tmpfs mount, which is one container's own, so it can be mounted once. A PersistentVolumeClaim is
// taken here and held to Amazon EFS once its PersistentVolume is read (`EFSVolumeOf`). ECS has no ConfigMap or Secret volume; its
// `secrets` give environment variables from Secrets Manager or Parameter Store, not files.
func CheckPod(pod *corev1.Pod) (skipped []string, err error) {
	// A sidecar (an init container that keeps running) has no ECS equivalent that Kubernetes' order would survive.
	for _, c := range pod.Spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			return nil, notSupported("sidecar init containers not supported: %s", c.Name)
		}
	}

	emptyDirs := map[string]bool{}
	claims := map[string]bool{}
	var memory []string
	for _, volume := range pod.Spec.Volumes {
		switch {
		case volume.EmptyDir != nil && volume.EmptyDir.Medium != corev1.StorageMediumDefault && volume.EmptyDir.Medium != corev1.StorageMediumMemory:
			return nil, notSupported(unsupportedVolumeType, volume.Name)
		case volume.EmptyDir != nil:
			emptyDirs[volume.Name] = true
			if volume.EmptyDir.Medium == corev1.StorageMediumMemory {
				memory = append(memory, volume.Name)
			}
		case volume.PersistentVolumeClaim != nil:
			claims[volume.Name] = true
		case isInjectedTokenVolume(volume):
			skipped = append(skipped, volume.Name)
		default:
			return nil, notSupported(unsupportedVolumeType, volume.Name)
		}
	}

	mounts := map[string]int{}
	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for _, c := range containers {
			for _, mount := range c.VolumeMounts {
				mounts[mount.Name]++
				if (emptyDirs[mount.Name] || claims[mount.Name]) && (mount.SubPath != "" || mount.SubPathExpr != "") {
					return nil, notSupported("volumes not supported: %s is mounted with a subPath", mount.Name)
				}
			}
		}
	}

	for _, name := range memory {
		if mounts[name] > 1 {
			// Each ECS tmpfs mount is its container's own, so two mounts would not share the volume.
			return nil, notSupported("volumes not supported: %s is a memory emptyDir mounted more than once", name)
		}
	}

	return skipped, nil
}

// isInjectedTokenVolume reports whether the volume is the one admission adds: its name, and a projection of nothing but the
// ServiceAccount token, the cluster's CA certificate and the pod's namespace.
func isInjectedTokenVolume(volume corev1.Volume) bool {
	if !strings.HasPrefix(volume.Name, injectedTokenPrefix) || volume.Projected == nil {
		return false
	}
	for _, source := range volume.Projected.Sources {
		switch {
		case source.ServiceAccountToken != nil:
		case source.ConfigMap != nil && source.ConfigMap.Name == "kube-root-ca.crt":
		case source.DownwardAPI != nil:
			for _, item := range source.DownwardAPI.Items {
				if item.FieldRef == nil || item.FieldRef.FieldPath != "metadata.namespace" {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}
