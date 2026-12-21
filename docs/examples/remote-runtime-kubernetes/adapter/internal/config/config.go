// The configuration of the adapter: environment variables, each with a default.

package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/n8n-io/sandbox-service/docs/examples/remote-runtime-kubernetes/adapter/internal/kube"
)

// Config is the configuration of the adapter. Token is a secret: never log it.
type Config struct {
	ListenAddress string
	TLSCertFile   string
	TLSKeyFile    string
	// TLSClientCAFile turns on mutual TLS when set.
	TLSClientCAFile string
	Token           string

	// Kubeconfig is empty to use the service account of the pod. The adapter
	// never reads a default kubeconfig: the current context of a person is
	// often a cluster that must not be touched.
	Kubeconfig string
	Namespace  string
	Settings   kube.Settings

	// CapacityTotal is reported by GetInfo: 0 is no limit.
	CapacityTotal int32
	// UnschedulableGrace is how long a pod may wait for a node before the
	// create is refused for capacity: 0 never refuses.
	UnschedulableGrace time.Duration

	// VolumeRepository is empty when the adapter keeps no volumes.
	VolumeRepository string
	VolumePlatform   string
}

// Load reads the configuration. lookup returns the value of a variable, as
// os.LookupEnv does. Errors name variables, and never show a secret.
func Load(lookup func(string) (string, bool)) (Config, error) {
	get := func(name, fallback string) string {
		if value, found := lookup(name); found && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
		return fallback
	}
	var problems []error
	parse := func(name, fallback string, convert func(string) error) {
		if err := convert(get(name, fallback)); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", name, err))
		}
	}

	cfg := Config{
		ListenAddress: get("ADAPTER_LISTEN_ADDRESS", ":8443"),
		TLSCertFile:   get("ADAPTER_TLS_CERT_FILE", ""),
		TLSKeyFile:    get("ADAPTER_TLS_KEY_FILE", ""),
		// A client certificate is optional: the token is the credential.
		TLSClientCAFile: get("ADAPTER_TLS_CLIENT_CA_FILE", ""),
		Token:           get("ADAPTER_TOKEN", ""),
		Kubeconfig:      get("ADAPTER_KUBECONFIG", ""),
		Namespace:       get("ADAPTER_NAMESPACE", "n8n-sandboxes"),
		Settings: kube.Settings{
			RuntimeClass: get("ADAPTER_RUNTIME_CLASS", "gvisor"),
			StorageClass: get("ADAPTER_STORAGE_CLASS", ""),
			// The public resolvers, as the Docker runtime uses. A sandbox must not
			// resolve the names of the cluster.
			DNSServers: strings.Split(get("ADAPTER_DNS_SERVERS", "1.1.1.1,8.8.8.8"), ","),
		},
		VolumeRepository: get("ADAPTER_VOLUME_REPOSITORY", ""),
		// Most clusters run amd64 nodes. containerd refuses an image of another platform.
		VolumePlatform: get("ADAPTER_VOLUME_PLATFORM", "linux/amd64"),
	}

	// 2 GiB: the home directory of the image is 195 MiB, and the minikube and GKE
	// runs of the example used this size.
	parse("ADAPTER_STATE_SIZE", "2Gi", func(value string) (err error) {
		cfg.Settings.StateSize, err = resource.ParseQuantity(value)
		return err
	})
	// 1 GiB: the size that the example runs used. In gVisor the root file system
	// of the container counts against it, and a pod that passes it is ended.
	parse("ADAPTER_EPHEMERAL_STORAGE", "1Gi", func(value string) (err error) {
		cfg.Settings.EphemeralStorage, err = resource.ParseQuantity(value)
		return err
	})
	parse("ADAPTER_CAPACITY_TOTAL", "0", func(value string) error {
		number, err := strconv.ParseInt(value, 10, 32)
		cfg.CapacityTotal = int32(number)
		if err == nil && number < 0 {
			err = errors.New("must not be negative")
		}
		return err
	})
	// 20 s: the runner repeats a create that takes more than 60 s, and a repeat is
	// never refused. A refusal must come within the first attempt. The scheduler
	// answers within a second, so 20 s means that no node has room.
	parse("ADAPTER_UNSCHEDULABLE_GRACE", "20s", func(value string) (err error) {
		cfg.UnschedulableGrace, err = time.ParseDuration(value)
		if err == nil && cfg.UnschedulableGrace < 0 {
			err = errors.New("must not be negative")
		}
		return err
	})

	if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
		problems = append(problems, errors.New("ADAPTER_TLS_CERT_FILE and ADAPTER_TLS_KEY_FILE must be set"))
	}
	if cfg.Token == "" {
		problems = append(problems, errors.New("ADAPTER_TOKEN must be set"))
	}
	return cfg, errors.Join(problems...)
}
