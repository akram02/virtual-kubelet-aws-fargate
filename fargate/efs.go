package fargate

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
	corev1 "k8s.io/api/core/v1"
)

// efsDriver is the aws-efs-csi-driver's name, by which Kubernetes on AWS Fargate mounts Amazon EFS: a pod's claim bound to a
// PersistentVolume of this driver, made beforehand (static provisioning).
const efsDriver = "efs.csi.aws.com"

var (
	efsFileSystemID = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)
	efsAccessPoint  = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)
)

// EFSVolume is what a pod's claim on an EFS PersistentVolume becomes in its task definition.
type EFSVolume struct {
	FileSystemID  string
	RootDirectory string // "" is the file system's root.
	AccessPointID string
	Encrypted     bool // in transit
	ReadOnly      bool
}

// EFSVolumeOf reads a PersistentVolume as the aws-efs-csi-driver reads it, for the pod's volume `name`: the volumeHandle
// `<file system>[:<path>[:<access point>]]`, and encryption in transit unless `encryptInTransit` says otherwise. What an ECS task
// cannot be given (another driver, a mount target's address, other mount options) refuses the pod rather than being left out.
func EFSVolumeOf(name string, volume *corev1.PersistentVolume) (EFSVolume, error) {
	csi := volume.Spec.CSI
	if csi == nil || csi.Driver != efsDriver {
		return EFSVolume{}, notSupported(unsupportedVolumeType, name)
	}
	parts := strings.Split(strings.TrimPrefix(csi.VolumeHandle, "efs:"), ":")
	if len(parts) > 3 || !efsFileSystemID.MatchString(parts[0]) {
		return EFSVolume{}, notSupported("volumes not supported: %s has a volumeHandle that is not an EFS file system's", name)
	}
	efs := EFSVolume{FileSystemID: parts[0], Encrypted: true, ReadOnly: csi.ReadOnly}
	if len(parts) > 1 && parts[1] != "" {
		if !strings.HasPrefix(parts[1], "/") {
			return EFSVolume{}, notSupported("volumes not supported: %s has a volumeHandle whose path does not begin with /", name)
		}
		efs.RootDirectory = parts[1]
	}
	if len(parts) > 2 && parts[2] != "" {
		if !efsAccessPoint.MatchString(parts[2]) {
			return EFSVolume{}, notSupported("volumes not supported: %s has a volumeHandle whose access point is not one", name)
		}
		efs.AccessPointID = parts[2]
	}
	for key, value := range csi.VolumeAttributes {
		encrypted, err := strconv.ParseBool(value)
		if key != "encryptInTransit" || err != nil {
			return EFSVolume{}, notSupported("volumes not supported: %s has the volume attribute %s=%q, which a Fargate task cannot be given",
				name, key, value)
		}
		efs.Encrypted = encrypted
	}
	for _, option := range volume.Spec.MountOptions {
		// `tls` asks for what the driver does anyway, and contradicts encryptInTransit "false", which the driver refuses.
		if option != "tls" || !efs.Encrypted {
			return EFSVolume{}, notSupported("volumes not supported: %s has the mount option %q, which a Fargate task cannot be given",
				name, option)
		}
	}
	return efs, nil
}

// configuration is the task definition's volume, as ECS takes an EFS file system.
func (v EFSVolume) configuration() *types.EFSVolumeConfiguration {
	configuration := &types.EFSVolumeConfiguration{FileSystemId: aws.String(v.FileSystemID)}
	if v.RootDirectory != "" {
		configuration.RootDirectory = aws.String(v.RootDirectory)
	}
	if v.Encrypted {
		configuration.TransitEncryption = types.EFSTransitEncryptionEnabled
	}
	if v.AccessPointID != "" {
		configuration.AuthorizationConfig = &types.EFSAuthorizationConfig{AccessPointId: aws.String(v.AccessPointID)}
	}
	return configuration
}

// PodOption adds to a pod what the pod itself does not say.
type PodOption func(*podOptions)

type podOptions struct {
	efs map[string]EFSVolume // by the pod's volume name
}

// WithEFSVolumes gives the EFS volume behind each of the pod's claims, by the pod's volume name.
func WithEFSVolumes(volumes map[string]EFSVolume) PodOption {
	return func(o *podOptions) { o.efs = volumes }
}

// claimsWithoutVolume names the first of the pod's claim volumes that none is given for, as a volume the pod cannot have.
func claimsWithoutVolume(pod *corev1.Pod, volumes map[string]EFSVolume) error {
	for _, volume := range pod.Spec.Volumes {
		if _, ok := volumes[volume.Name]; volume.PersistentVolumeClaim != nil && !ok {
			return notSupported(unsupportedVolumeType, volume.Name)
		}
	}
	return nil
}
