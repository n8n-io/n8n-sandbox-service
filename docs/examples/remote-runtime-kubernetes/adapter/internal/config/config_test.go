// Tests the defaults of the configuration and the errors of a bad one.

package config

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

func lookupFrom(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, found := values[name]
		return value, found
	}
}

var required = map[string]string{"ADAPTER_TLS_CERT_FILE": "cert.pem", "ADAPTER_TLS_KEY_FILE": "key.pem", "ADAPTER_TOKEN": "secret-token"}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(lookupFrom(required))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddress != ":8443" || cfg.Namespace != "n8n-sandboxes" || cfg.Settings.RuntimeClass != "gvisor" || cfg.Kubeconfig != "" ||
		cfg.Settings.StorageClass != "" || strings.Join(cfg.Settings.DNSServers, ",") != "1.1.1.1,8.8.8.8" ||
		cfg.CapacityTotal != 0 || cfg.UnschedulableGrace != 20*time.Second || cfg.VolumeRepository != "" || cfg.VolumePlatform != "linux/amd64" ||
		cfg.Settings.StateSize.Cmp(resource.MustParse("2Gi")) != 0 || cfg.Settings.EphemeralStorage.Cmp(resource.MustParse("1Gi")) != 0 {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestLoadOverrides(t *testing.T) {
	values := map[string]string{
		"ADAPTER_LISTEN_ADDRESS": " 127.0.0.1:9000 ", "ADAPTER_NAMESPACE": "sandboxes", "ADAPTER_RUNTIME_CLASS": "gvisor-kvm",
		"ADAPTER_STORAGE_CLASS": "fast", "ADAPTER_STATE_SIZE": "5Gi", "ADAPTER_EPHEMERAL_STORAGE": "2Gi", "ADAPTER_CAPACITY_TOTAL": "40",
		"ADAPTER_UNSCHEDULABLE_GRACE": "0s", "ADAPTER_VOLUME_REPOSITORY": "registry.example/volumes", "ADAPTER_VOLUME_PLATFORM": "linux/arm64",
		"ADAPTER_KUBECONFIG": "/etc/kubeconfig", "ADAPTER_TLS_CLIENT_CA_FILE": "ca.pem", "ADAPTER_DNS_SERVERS": "9.9.9.9",
	}
	for name, value := range required {
		values[name] = value
	}
	cfg, err := Load(lookupFrom(values))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddress != "127.0.0.1:9000" || cfg.Namespace != "sandboxes" || cfg.Settings.RuntimeClass != "gvisor-kvm" || cfg.Settings.StorageClass != "fast" ||
		cfg.Settings.StateSize.Cmp(resource.MustParse("5Gi")) != 0 || cfg.CapacityTotal != 40 || cfg.UnschedulableGrace != 0 ||
		cfg.VolumeRepository != "registry.example/volumes" || cfg.VolumePlatform != "linux/arm64" || cfg.Kubeconfig != "/etc/kubeconfig" ||
		cfg.TLSClientCAFile != "ca.pem" || strings.Join(cfg.Settings.DNSServers, ",") != "9.9.9.9" || cfg.Token != "secret-token" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestLoadErrorsNameVariablesAndNeverShowTheToken(t *testing.T) {
	_, err := Load(lookupFrom(map[string]string{"ADAPTER_CAPACITY_TOTAL": "-1", "ADAPTER_UNSCHEDULABLE_GRACE": "soon", "ADAPTER_STATE_SIZE": "big", "ADAPTER_TOKEN": "secret-token"}))
	if err == nil {
		t.Fatal("want an error")
	}
	for _, name := range []string{"ADAPTER_CAPACITY_TOTAL", "ADAPTER_UNSCHEDULABLE_GRACE", "ADAPTER_STATE_SIZE", "ADAPTER_TLS_CERT_FILE"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("err = %v, want %s", err, name)
		}
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("err = %v shows the token", err)
	}

	_, err = Load(lookupFrom(map[string]string{"ADAPTER_TLS_CERT_FILE": "c", "ADAPTER_TLS_KEY_FILE": "k"}))
	if err == nil || !strings.Contains(err.Error(), "ADAPTER_TOKEN") {
		t.Errorf("a missing token: err = %v", err)
	}
}
