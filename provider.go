package aws

import (
	"context"
	"fmt"
	"io"
	"log"

	dto "github.com/prometheus/client_model/go"
	"github.com/virtual-kubelet/aws-fargate/fargate"
	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/record"
	statsv1alpha1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

// FargateProvider implements the virtual-kubelet provider interface.
type FargateProvider struct {
	nodeName           string
	operatingSystem    string
	internalIP         string
	daemonEndpointPort int32

	// AWS resources.
	region         string
	subnets        []string
	securityGroups []string

	// Fargate resources.
	cluster                 *fargate.Cluster
	clusterName             string
	capacity                capacity
	assignPublicIPv4Address bool
	executionRoleArn        string
	cloudWatchLogGroupName  string
	platformVersion         string

	// The pods as Kubernetes holds them (Virtual Kubelet's lister), from which a pod's status takes its QoS class.
	pods corev1listers.PodLister

	// Where warnings about a pod are recorded.
	events record.EventRecorder

	// The cluster's API, for the claims and volumes a pod names.
	kube kubernetes.Interface
}

// UsePodLister gives the provider Kubernetes' view of its pods, which Virtual Kubelet hands every provider
// (nodeutil.ProviderConfig.Pods).
func (p *FargateProvider) UsePodLister(pods corev1listers.PodLister) {
	p.pods = pods
}

// reasonTokenNotMounted is the reason of the event on a pod that runs without its ServiceAccount token.
const reasonTokenNotMounted = "ServiceAccountTokenNotMounted"

// reasonProbeNotRun is the reason of the event on a pod one of whose containers declares a probe, which this provider does not run.
const reasonProbeNotRun = "ProbeNotRun"

// UseEventRecorder gives the provider somewhere to record a warning about a pod it runs without part of.
func (p *FargateProvider) UseEventRecorder(recorder record.EventRecorder) {
	p.events = recorder
}

// UseKubeClient gives the provider the client it reads a pod's PersistentVolumeClaims and PersistentVolumes with.
func (p *FargateProvider) UseKubeClient(client kubernetes.Interface) {
	p.kube = client
}

// efsVolumes reads, for each of the pod's claim volumes, the claim and the PersistentVolume bound to it, as the EFS driver reads
// them. A claim not bound yet, or not read, is an error the pod is retried after; a volume that is not an EFS one a Fargate task
// can be given refuses the pod.
func (p *FargateProvider) efsVolumes(ctx context.Context, pod *corev1.Pod) (map[string]fargate.EFSVolume, error) {
	volumes := map[string]fargate.EFSVolume{}
	for _, volume := range pod.Spec.Volumes {
		claim := volume.PersistentVolumeClaim
		if claim == nil {
			continue
		}
		if p.kube == nil {
			return nil, fmt.Errorf("volume %s: no cluster client to read claim %s with", volume.Name, claim.ClaimName)
		}
		bound, err := p.kube.CoreV1().PersistentVolumeClaims(pod.Namespace).Get(ctx, claim.ClaimName, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("volume %s: claim %s: %w", volume.Name, claim.ClaimName, err)
		}
		if bound.Status.Phase != corev1.ClaimBound || bound.Spec.VolumeName == "" {
			return nil, fmt.Errorf("volume %s: claim %s is not bound yet", volume.Name, claim.ClaimName)
		}
		persistent, err := p.kube.CoreV1().PersistentVolumes().Get(ctx, bound.Spec.VolumeName, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("volume %s: PersistentVolume %s: %w", volume.Name, bound.Spec.VolumeName, err)
		}
		efs, err := fargate.EFSVolumeOf(volume.Name, persistent)
		if err != nil {
			return nil, errdefs.InvalidInput(err.Error())
		}
		volumes[volume.Name] = efs
	}
	return volumes, nil
}

func (p *FargateProvider) warn(pod *corev1.Pod, reason, message string) {
	log.Printf("Pod %s/%s: %s.\n", pod.Namespace, pod.Name, message)
	if p.events != nil {
		p.events.Event(pod, corev1.EventTypeWarning, reason, message)
	}
}

// unrunProbes says of each probe the pod's containers declare that it is not run, and what follows. Without it a pod reads Ready,
// and a container that would fail its probe is left running, with nothing said.
func unrunProbes(pod *corev1.Pod) (messages []string) {
	for _, c := range pod.Spec.Containers {
		for _, probe := range []struct {
			name     string
			declared *corev1.Probe
			follows  string
		}{
			{"livenessProbe", c.LivenessProbe, "the container is not restarted when it would fail it"},
			{"readinessProbe", c.ReadinessProbe, "the pod reads Ready as soon as its task runs"},
			{"startupProbe", c.StartupProbe, "the container counts as started as soon as it runs"},
		} {
			if probe.declared != nil {
				messages = append(messages, fmt.Sprintf("container %q: %s is not run: the AWS Fargate provider runs no probes, so %s.",
					c.Name, probe.name, probe.follows))
			}
		}
	}
	return messages
}

// Capacity represents the provisioned capacity on a Fargate cluster.
type capacity struct {
	cpu     string
	memory  string
	storage string
	pods    string
}

// NewFargateProvider creates a new Fargate provider.
func NewFargateProvider(
	ctx context.Context,
	config string,
	nodeName string,
	operatingSystem string,
	internalIP string,
	daemonEndpointPort int32) (*FargateProvider, error) {

	// Create the Fargate provider.
	log.Println("Creating Fargate provider.")

	p := FargateProvider{
		nodeName:           nodeName,
		operatingSystem:    operatingSystem,
		internalIP:         internalIP,
		daemonEndpointPort: daemonEndpointPort,
	}

	// Read the Fargate provider configuration file.
	err := p.loadConfigFile(config)
	if err != nil {
		err = fmt.Errorf("failed to load configuration file %s: %v", config, err)
		return nil, err
	}

	log.Printf("Loaded provider configuration file %s.", config)

	// Find or create the configured Fargate cluster.
	clusterConfig := fargate.ClusterConfig{
		Region:                  p.region,
		Name:                    p.clusterName,
		NodeName:                nodeName,
		Subnets:                 p.subnets,
		SecurityGroups:          p.securityGroups,
		AssignPublicIPv4Address: p.assignPublicIPv4Address,
		ExecutionRoleArn:        p.executionRoleArn,
		CloudWatchLogGroupName:  p.cloudWatchLogGroupName,
		PlatformVersion:         p.platformVersion,
	}

	p.cluster, err = fargate.NewCluster(ctx, &clusterConfig)
	if err != nil {
		err = fmt.Errorf("failed to create Fargate cluster: %v", err)
		return nil, err
	}

	log.Printf("Created Fargate provider: %+v.", p)

	return &p, nil
}

// CreatePod takes a Kubernetes Pod and deploys it within the Fargate provider.
func (p *FargateProvider) CreatePod(ctx context.Context, pod *corev1.Pod) error {
	log.Printf("Received CreatePod request for %s/%s.\n", pod.Namespace, pod.Name)

	skipped, err := fargate.CheckPod(pod)
	if err != nil {
		log.Printf("Refused pod %s/%s: %v.\n", pod.Namespace, pod.Name, err)
		return errdefs.InvalidInput(err.Error())
	}
	for _, volume := range skipped {
		p.warn(pod, reasonTokenNotMounted, fmt.Sprintf("volume %q, the ServiceAccount token, is not mounted: AWS Fargate "+
			"cannot hold it. A task gets AWS credentials from its task role (the %q annotation).", volume, "iam.amazonaws.com/role"))
	}
	for _, message := range unrunProbes(pod) {
		p.warn(pod, reasonProbeNotRun, message)
	}

	volumes, err := p.efsVolumes(ctx, pod)
	if err != nil {
		log.Printf("Failed to read the volumes of pod %s/%s: %v.\n", pod.Namespace, pod.Name, err)
		return err
	}

	fgPod, err := fargate.NewPod(ctx, p.cluster, pod, fargate.WithEFSVolumes(volumes))
	if err != nil {
		log.Printf("Failed to create pod: %v.\n", err)
		return err
	}

	err = fgPod.Start(ctx)
	if err != nil {
		log.Printf("Failed to start pod: %v.\n", err)
		return err
	}

	return nil
}

// UpdatePod takes a Kubernetes Pod and updates it within the provider.
func (p *FargateProvider) UpdatePod(ctx context.Context, pod *corev1.Pod) error {
	log.Printf("Received UpdatePod request for %s/%s.\n", pod.Namespace, pod.Name)
	return errdefs.InvalidInput("updating a pod is not supported by the AWS Fargate provider")
}

// DeletePod takes a Kubernetes Pod and deletes it from the provider.
func (p *FargateProvider) DeletePod(ctx context.Context, pod *corev1.Pod) error {
	log.Printf("Received DeletePod request for %s/%s.\n", pod.Namespace, pod.Name)

	fgPod, err := p.cluster.GetPod(pod.Namespace, pod.Name)
	if err != nil {
		log.Printf("Failed to get pod: %v.\n", err)
		return err
	}

	err = fgPod.Stop(ctx)
	if err != nil {
		log.Printf("Failed to stop pod: %v.\n", err)
		return err
	}

	return nil
}

// GetPod retrieves a pod by name from the provider (can be cached).
func (p *FargateProvider) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	log.Printf("Received GetPod request for %s/%s.\n", namespace, name)

	pod, err := p.cluster.GetPod(namespace, name)
	if err != nil {
		log.Printf("Failed to get pod: %v.\n", err)
		return nil, err
	}

	spec, err := pod.GetSpec(ctx)
	if err != nil {
		log.Printf("Failed to get pod spec: %v.\n", err)
		return nil, err
	}

	return spec, nil
}

// GetContainerLogs retrieves the logs of a container by name from the provider.
func (p *FargateProvider) GetContainerLogs(ctx context.Context, namespace, podName, containerName string, opts api.ContainerLogOpts) (io.ReadCloser, error) {
	log.Printf("Received GetContainerLogs request for %s/%s/%s.\n", namespace, podName, containerName)
	return p.cluster.GetContainerLogs(ctx, namespace, podName, containerName, opts)
}

// RunInContainer executes a command in a container in the pod, copying data
// between in/out/err and the container's stdin/stdout/stderr.
func (p *FargateProvider) RunInContainer(ctx context.Context, namespace, podName, containerName string, cmd []string, attach api.AttachIO) error {
	return errdefs.InvalidInput("exec is not supported by the AWS Fargate provider")
}

// AttachToContainer attaches to the executing process of a container in the pod.
func (p *FargateProvider) AttachToContainer(ctx context.Context, namespace, podName, containerName string, attach api.AttachIO) error {
	return errdefs.InvalidInput("attach is not supported by the AWS Fargate provider")
}

// PortForward forwards a local port to a port on the pod.
func (p *FargateProvider) PortForward(ctx context.Context, namespace, pod string, port int32, stream io.ReadWriteCloser) error {
	return errdefs.InvalidInput("port forwarding is not supported by the AWS Fargate provider")
}

// GetStatsSummary returns the node's stats summary. Fargate does not report per-pod resource usage to the provider, so
// the summary names the node and holds no pods.
func (p *FargateProvider) GetStatsSummary(ctx context.Context) (*statsv1alpha1.Summary, error) {
	return &statsv1alpha1.Summary{Node: statsv1alpha1.NodeStats{NodeName: p.nodeName}}, nil
}

// GetMetricsResource returns the node's resource metrics, of which the provider has none.
func (p *FargateProvider) GetMetricsResource(ctx context.Context) ([]*dto.MetricFamily, error) {
	return nil, nil
}

// GetPodStatus retrieves the status of a pod by name from the provider.
func (p *FargateProvider) GetPodStatus(ctx context.Context, namespace, name string) (*corev1.PodStatus, error) {
	log.Printf("Received GetPodStatus request for %s/%s.\n", namespace, name)

	pod, err := p.cluster.GetPod(namespace, name)
	if err != nil {
		log.Printf("Failed to get pod: %v.\n", err)
		return nil, err
	}

	status := pod.GetStatus(ctx)

	// A current API server refuses a status update that changes status.qosClass, which it set when the pod was made
	// ("field is immutable"), so the pod would never leave Pending. The class is Kubernetes' own: take it from the pod as
	// Kubernetes holds it, which also covers a pod this provider found again from its task after a restart.
	if p.pods != nil {
		if k8sPod, err := p.pods.Pods(namespace).Get(name); err == nil && k8sPod.Status.QOSClass != "" {
			status.QOSClass = k8sPod.Status.QOSClass
		}
	}

	log.Printf("Responding to GetPodStatus: %+v.\n", status)

	return &status, nil
}

// GetPods retrieves a list of all pods running on the provider (can be cached).
func (p *FargateProvider) GetPods(ctx context.Context) ([]*corev1.Pod, error) {
	log.Println("Received GetPods request.")

	pods, err := p.cluster.GetPods()
	if err != nil {
		log.Printf("Failed to get pods: %v.\n", err)
		return nil, err
	}

	var result []*corev1.Pod
	var podNames []string

	for _, pod := range pods {
		spec, err := pod.GetSpec(ctx)
		if err != nil {
			log.Printf("Failed to get pod spec: %v.\n", err)
			continue
		}

		result = append(result, spec)
		podNames = append(podNames, fmt.Sprintf("%s/%s", spec.Namespace, spec.Name))
	}

	log.Printf("Responding to GetPods: %+v.\n", podNames)

	return result, nil
}

// capacityList returns the capacity the provider advertises for the node.
func (p *FargateProvider) capacityList() corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:     resource.MustParse(p.capacity.cpu),
		corev1.ResourceMemory:  resource.MustParse(p.capacity.memory),
		corev1.ResourceStorage: resource.MustParse(p.capacity.storage),
		corev1.ResourcePods:    resource.MustParse(p.capacity.pods),
	}
}

// ConfigureNode sets the node's capacity, address, kubelet endpoint and operating system before it is registered.
// The node's conditions are kept by Virtual Kubelet's node controller.
func (p *FargateProvider) ConfigureNode(ctx context.Context, node *corev1.Node) {
	node.Status.Capacity = p.capacityList()
	node.Status.Allocatable = p.capacityList()
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: p.internalIP}}
	node.Status.DaemonEndpoints = corev1.NodeDaemonEndpoints{KubeletEndpoint: corev1.DaemonEndpoint{Port: p.daemonEndpointPort}}
	node.Status.NodeInfo.OperatingSystem = p.operatingSystem
	node.Status.NodeInfo.Architecture = "amd64"
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	node.Labels[corev1.LabelOSStable] = "linux"
	node.Labels[corev1.LabelArchStable] = "amd64"
	node.Labels["node.kubernetes.io/exclude-from-external-load-balancers"] = "true"
}
