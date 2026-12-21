// Builds the Sandbox and its network policy from a CreateSandbox request, with
// the settings that the contract asks of a sandbox.

package kube

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

const (
	// sandboxUserID is the user and the group of the sandbox, as the contract says.
	sandboxUserID = 1000

	// terminationGracePeriodSeconds is short because a stop is a pod delete and
	// the daemon has nothing to flush: files are written when the program writes them.
	terminationGracePeriodSeconds = 5

	// volumeMountRoot is where the volumes of the contract go. A mount anywhere
	// else could hide the daemon or the files of the image.
	volumeMountRoot = "/mnt/"

	stateVolumeName = "state"

	// seedScript copies the home directory of the image into the state volume at
	// the first start: the volume hides it. A later start finds /state/home.
	// The move at the end makes the copy appear whole or not at all.
	seedScript = `set -eu
if [ ! -d /state/home ]; then
  rm -rf /state/home.tmp
  cp -a /home/user /state/home.tmp
  mkdir -p /state/work /state/tmp
  chmod 1777 /state/work /state/tmp
  mv /state/home.tmp /state/home
fi
`
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Settings are what the operator sets for all sandboxes.
type Settings struct {
	RuntimeClass string
	// StorageClass is empty for the default class of the cluster.
	StorageClass string
	// StateSize is the size of the state volume when the request has no disk_bytes.
	StateSize resource.Quantity
	// EphemeralStorage is the limit for what a sandbox writes outside its volumes.
	EphemeralStorage resource.Quantity
	DNSServers       []string
}

// ImageVolume is a volume that the node mounts read-only from an image.
type ImageVolume struct {
	Reference string
	MountPath string
}

// RequestHash identifies a request, so that a repeat of a create can be told
// from another sandbox with the same ID.
func RequestHash(request *pb.CreateSandboxRequest) string {
	content, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		panic(err) // A message that was just decoded can be encoded.
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// BuildSandbox returns the Sandbox for a request. volumes are the volumes of the
// request that the node can mount. It returns an InvalidArgumentError for a
// request that the platform cannot honour.
func BuildSandbox(settings Settings, request *pb.CreateSandboxRequest, volumes []ImageVolume) (*Sandbox, error) {
	name, err := SandboxName(request.GetSandboxId())
	if err != nil {
		return nil, err
	}
	if request.GetKind() != pb.SandboxKind_SANDBOX_KIND_WORKSPACE {
		return nil, invalidArgument("kind %s is not supported", request.GetKind())
	}
	image, err := imageReference(request.GetImage())
	if err != nil {
		return nil, err
	}
	resources, stateSize, err := sandboxResources(settings, request.GetResources())
	if err != nil {
		return nil, err
	}
	env, err := environment(request.GetEnv())
	if err != nil {
		return nil, err
	}
	labels, err := sandboxLabels(request.GetLabels())
	if err != nil {
		return nil, err
	}
	if _, err := egressRules(request); err != nil {
		return nil, err
	}

	mounts := []corev1.VolumeMount{
		{Name: stateVolumeName, MountPath: "/home/user", SubPath: "home"},
		{Name: stateVolumeName, MountPath: "/work", SubPath: "work"},
		{Name: stateVolumeName, MountPath: "/tmp", SubPath: "tmp"},
	}
	podVolumes := []corev1.Volume{}
	for index, volume := range volumes {
		volumeName := fmt.Sprintf("volume-%d", index)
		podVolumes = append(podVolumes, corev1.Volume{
			Name:         volumeName,
			VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: volume.Reference, PullPolicy: corev1.PullIfNotPresent}},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: volumeName, MountPath: volume.MountPath, ReadOnly: true})
	}

	sandbox := &Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: map[string]string{specHashAnnotation: RequestHash(request)},
		},
		Spec: SandboxSpec{
			Service:         true,
			OperatingMode:   operatingModeRunning,
			FailedPodPolicy: "Retain",
		},
	}
	sandbox.Spec.VolumeClaimTemplates = []VolumeClaimTemplate{{Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: stateSize}},
	}}}
	sandbox.Spec.VolumeClaimTemplates[0].Metadata.Name = stateVolumeName
	if settings.StorageClass != "" {
		sandbox.Spec.VolumeClaimTemplates[0].Spec.StorageClassName = &settings.StorageClass
	}
	sandbox.Spec.PodTemplate.Metadata.Labels = map[string]string{roleLabel: roleValue, idLabel: name}
	sandbox.Spec.PodTemplate.Spec = corev1.PodSpec{
		RuntimeClassName:              &settings.RuntimeClass,
		AutomountServiceAccountToken:  new(false),
		EnableServiceLinks:            new(false),
		TerminationGracePeriodSeconds: new(int64(terminationGracePeriodSeconds)),
		// A container that ends must not start again in the same pod: it would
		// have lost its processes and the files outside the state volume, and
		// the runner would not see it. The pod ends, and the sandbox is gone.
		RestartPolicy: corev1.RestartPolicyNever,
		// The public resolvers, as the Docker runtime uses: no cluster name resolves.
		DNSPolicy: corev1.DNSNone,
		DNSConfig: &corev1.PodDNSConfig{
			Nameservers: settings.DNSServers,
			Options:     []corev1.PodDNSConfigOption{{Name: "ndots", Value: new("1")}},
		},
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot:   new(true),
			RunAsUser:      new(int64(sandboxUserID)),
			RunAsGroup:     new(int64(sandboxUserID)),
			FSGroup:        new(int64(sandboxUserID)),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		InitContainers: []corev1.Container{{
			Name:            "seed-state",
			Image:           image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"/bin/sh", "-c", seedScript},
			Resources:       equalRequestsAndLimits(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("256Mi")}),
			SecurityContext: restrictedContainer(),
			VolumeMounts:    []corev1.VolumeMount{{Name: stateVolumeName, MountPath: "/state"}},
		}},
		Containers: []corev1.Container{{
			Name:            "sandbox",
			Image:           image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Ports:           []corev1.ContainerPort{{ContainerPort: DaemonPort}},
			Env:             env,
			Resources:       equalRequestsAndLimits(resources),
			SecurityContext: restrictedContainer(),
			ReadinessProbe: &corev1.Probe{
				ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(DaemonPort)}},
				PeriodSeconds: 1,
			},
			VolumeMounts: mounts,
		}},
		Volumes: podVolumes,
	}
	return sandbox, nil
}

// BuildNetworkPolicy returns the egress policy of a sandbox. It belongs to the
// Sandbox, so deleting the Sandbox deletes it. The policies of the namespace
// deny all other egress and let only the runner in (see deploy/namespace.yaml).
func BuildNetworkPolicy(sandbox *Sandbox, request *pb.CreateSandboxRequest) (*networkingv1.NetworkPolicy, error) {
	rules, err := egressRules(request)
	if err != nil {
		return nil, err
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{
			Name:   sandbox.Name + "-egress",
			Labels: map[string]string{managedByLabel: managedByValue, idLabel: sandbox.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxAPIVersion, Kind: sandboxKind, Name: sandbox.Name, UID: sandbox.UID,
			}},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{idLabel: sandbox.Name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      rules,
		},
	}, nil
}

// egressRules returns the rules for the egress of the request. No rule denies
// everything, DNS included.
func egressRules(request *pb.CreateSandboxRequest) ([]networkingv1.NetworkPolicyEgressRule, error) {
	switch request.GetEgress() {
	case pb.Egress_EGRESS_NONE:
		return nil, nil
	case pb.Egress_EGRESS_PUBLIC:
		blocked := []string{}
		for _, cidr := range request.GetBlockedCidrs() {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil || !prefix.Addr().Is4() {
				return nil, invalidArgument("blocked_cidrs entry %q is not an IPv4 CIDR", cidr)
			}
			blocked = append(blocked, prefix.Masked().String())
		}
		return []networkingv1.NetworkPolicyEgressRule{{
			To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: blocked}}},
		}}, nil
	default:
		return nil, invalidArgument("egress %s is not supported", request.GetEgress())
	}
}

// imageReference returns the reference that the node runs. The digest decides:
// the contract wants exactly that image, and a reference that names another
// digest is refused.
func imageReference(image *pb.Image) (string, error) {
	reference, embedded, hasDigest := strings.Cut(image.GetReference(), "@")
	if reference == "" || strings.ContainsAny(reference, " \t\n") {
		return "", invalidArgument("image reference is empty or has white space")
	}
	if !digestPattern.MatchString(image.GetDigest()) {
		return "", invalidArgument("image digest must be sha256: and 64 hex characters")
	}
	if hasDigest && embedded != image.GetDigest() {
		return "", invalidArgument("image reference names another digest than the request")
	}
	return reference + "@" + image.GetDigest(), nil
}

// sandboxResources returns the limits of the main container and the size of
// the state volume. A limit of 0 means no limit. pids_limit has no field in a
// pod, so it is not applied.
func sandboxResources(settings Settings, requested *pb.Resources) (corev1.ResourceList, resource.Quantity, error) {
	if requested.GetMemoryBytes() < 0 || requested.GetCpuPercent() < 0 || requested.GetDiskBytes() < 0 {
		return nil, resource.Quantity{}, invalidArgument("resources must not be negative")
	}
	limits := corev1.ResourceList{corev1.ResourceEphemeralStorage: settings.EphemeralStorage}
	if requested.GetMemoryBytes() > 0 {
		limits[corev1.ResourceMemory] = *resource.NewQuantity(requested.GetMemoryBytes(), resource.BinarySI)
	}
	if requested.GetCpuPercent() > 0 {
		// 100 percent is one core, 1000 millicores.
		limits[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(requested.GetCpuPercent())*10, resource.DecimalSI)
	}
	stateSize := settings.StateSize
	if requested.GetDiskBytes() > 0 {
		stateSize = *resource.NewQuantity(requested.GetDiskBytes(), resource.BinarySI)
	}
	return limits, stateSize, nil
}

// equalRequestsAndLimits makes the requests equal to the limits: gVisor needs
// limits on every container for them to apply, and a pod with equal values has
// no surprise at the node.
func equalRequestsAndLimits(limits corev1.ResourceList) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: limits.DeepCopy(), Limits: limits}
}

func restrictedContainer() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func environment(variables map[string]string) ([]corev1.EnvVar, error) {
	names := make([]string, 0, len(variables))
	for variableName := range variables {
		if problems := validation.IsEnvVarName(variableName); len(problems) > 0 {
			return nil, invalidArgument("env name %q is not valid: %s", variableName, strings.Join(problems, ", "))
		}
		names = append(names, variableName)
	}
	slices.Sort(names)
	env := make([]corev1.EnvVar, 0, len(names))
	for _, variableName := range names {
		env = append(env, corev1.EnvVar{Name: variableName, Value: variables[variableName]})
	}
	return env, nil
}

// sandboxLabels returns the labels of the Sandbox: the ones of the request,
// which must be valid Kubernetes labels, and the ones of the adapter.
func sandboxLabels(requested map[string]string) (map[string]string, error) {
	labels := map[string]string{managedByLabel: managedByValue, kindLabel: "workspace"}
	for key, value := range requested {
		labelKey, err := contractLabelKey(key)
		if err != nil {
			return nil, err
		}
		if problems := validation.IsValidLabelValue(value); len(problems) > 0 {
			return nil, invalidArgument("label value for %q is not a valid Kubernetes label value: %s", key, strings.Join(problems, ", "))
		}
		labels[labelKey] = value
	}
	return labels, nil
}

// CheckVolumeMounts refuses mount paths that the platform cannot honour: a path
// that is not clean, is outside /mnt/ or is used twice.
func CheckVolumeMounts(mountPaths []string) error {
	seen := map[string]struct{}{}
	for _, mountPath := range mountPaths {
		if !strings.HasPrefix(mountPath, volumeMountRoot) || path.Clean(mountPath) != mountPath {
			return invalidArgument("volume mount_path %q must be a clean path under %s", mountPath, volumeMountRoot)
		}
		if _, duplicate := seen[mountPath]; duplicate {
			return invalidArgument("volume mount_path %q is used twice", mountPath)
		}
		seen[mountPath] = struct{}{}
	}
	return nil
}
