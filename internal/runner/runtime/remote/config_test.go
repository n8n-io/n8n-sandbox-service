package remote

import (
	"fmt"
	"strings"
	"testing"
)

func TestLoadConfigRefusesAMissingSettingOrAnUnpinnedImage(t *testing.T) {
	valid := map[string]string{
		"SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR":    "adapter.example:443",
		"SANDBOX_RUNNER_REMOTE_ADAPTER_TOKEN":   "token",
		"SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE": "/etc/adapter/ca.pem",
		"SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE":   testImage,
	}
	const imageKey = "SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE"
	cases := map[string]struct {
		overrides map[string]string
		wantErr   string
	}{
		"valid":                 {},
		"image with a tag only": {map[string]string{imageKey: "registry.example/n8n-sandbox:1.2.3"}, imageKey},
		"truncated digest":      {map[string]string{imageKey: testImage[:len(testImage)-1]}, imageKey},
		"empty port":            {map[string]string{"SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR": "adapter.example:"}, "port from 1 to 65535"},
		"only cert":             {map[string]string{"SANDBOX_RUNNER_REMOTE_ADAPTER_CERT_FILE": "/etc/adapter/cert.pem"}, "must be set together"},
		"only key":              {map[string]string{"SANDBOX_RUNNER_REMOTE_ADAPTER_KEY_FILE": "/etc/adapter/key.pem"}, "must be set together"},
	}
	for key := range valid {
		cases["no "+key] = struct {
			overrides map[string]string
			wantErr   string
		}{map[string]string{key: ""}, key}
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			settings := map[string]string{}
			for key, value := range valid {
				settings[key] = value
			}
			for key, value := range tc.overrides {
				settings[key] = value
			}
			for key, value := range settings {
				t.Setenv(key, value)
			}
			_, err := LoadConfig()
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("LoadConfig error = %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("LoadConfig error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestLoadConfigDaemonTLSSettingsAreAllOrNone(t *testing.T) {
	names := []string{"SANDBOX_RUNNER_REMOTE_DAEMON_CA_FILE", "SANDBOX_RUNNER_REMOTE_DAEMON_CERT_FILE", "SANDBOX_RUNNER_REMOTE_DAEMON_KEY_FILE"}
	t.Setenv("SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR", "adapter.example:443")
	t.Setenv("SANDBOX_RUNNER_REMOTE_ADAPTER_TOKEN", "token")
	t.Setenv("SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE", "/etc/adapter/ca.pem")
	t.Setenv("SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE", testImage)
	allSet := 1<<len(names) - 1 // every name set
	for mask := range allSet + 1 {
		t.Run(fmt.Sprintf("%03b", mask), func(t *testing.T) {
			for index, name := range names {
				value := ""
				if mask&(1<<index) != 0 { // bit index of mask sets names[index]
					value = "/etc/daemon/file.pem"
				}
				t.Setenv(name, value)
			}
			_, err := LoadConfig()
			if wantValid := mask == 0 || mask == allSet; wantValid != (err == nil) {
				t.Fatalf("LoadConfig error = %v, want valid: %v", err, wantValid)
			}
			for _, name := range names {
				if err != nil && !strings.Contains(err.Error(), name) {
					t.Errorf("LoadConfig error = %v, want it to name %s", err, name)
				}
			}
		})
	}
}
