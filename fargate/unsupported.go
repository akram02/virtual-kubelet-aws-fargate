package fargate

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// injectedTokenPrefix is the name Kubernetes' admission gives the ServiceAccount token volume it adds to a pod that does not turn
// `automountServiceAccountToken` off.
const injectedTokenPrefix = "kube-api-access-"

// CheckPod says whether the pod can run on Fargate as Kubernetes would run it. The error names the first thing that cannot, so that
// the pod is refused rather than started without it. skipped names the volumes the pod runs without and its owner should be told of:
// only the ServiceAccount token volume admission added, which every pod carries and ECS has no way to hold.
//
// ECS has one volume a pod's containers can share without storage of the customer's own: a bind volume, which an emptyDir is. It has
// no ConfigMap or Secret volume; its `secrets` give environment variables from Secrets Manager or Parameter Store, not files.
func CheckPod(pod *corev1.Pod) (skipped []string, err error) {
	// A sidecar (an init container that keeps running) has no ECS equivalent that Kubernetes' order would survive.
	for _, c := range pod.Spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			return nil, fmt.Errorf("init container %q is a sidecar (restartPolicy Always), which is not supported on AWS Fargate", c.Name)
		}
	}

	emptyDirs := map[string]bool{}
	for _, volume := range pod.Spec.Volumes {
		switch {
		case volume.EmptyDir != nil:
			emptyDirs[volume.Name] = true
		case isInjectedTokenVolume(volume):
			skipped = append(skipped, volume.Name)
		default:
			return nil, fmt.Errorf("volume %q (%s) is not supported on AWS Fargate: only emptyDir volumes are",
				volume.Name, volumeKind(volume))
		}
	}

	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for _, c := range containers {
			for _, mount := range c.VolumeMounts {
				if emptyDirs[mount.Name] && (mount.SubPath != "" || mount.SubPathExpr != "") {
					return nil, fmt.Errorf("container %q mounts a subPath of volume %q, which is not supported on AWS Fargate",
						c.Name, mount.Name)
				}
			}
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

// volumeKind is the volume's source as a pod's manifest names it.
func volumeKind(volume corev1.Volume) string {
	switch {
	case volume.ConfigMap != nil:
		return "configMap"
	case volume.Secret != nil:
		return "secret"
	case volume.Projected != nil:
		return "projected"
	case volume.DownwardAPI != nil:
		return "downwardAPI"
	case volume.PersistentVolumeClaim != nil:
		return "persistentVolumeClaim"
	case volume.HostPath != nil:
		return "hostPath"
	default:
		return "this volume type"
	}
}
