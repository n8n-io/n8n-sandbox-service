package remote

import "testing"

func TestLoadConfigRefusesAMissingSettingOrAnUnpinnedImage(t *testing.T) {
	valid := map[string]string{
		"SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR":    "adapter.example:443",
		"SANDBOX_RUNNER_REMOTE_ADAPTER_TOKEN":   "token",
		"SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE": "/etc/adapter/ca.pem",
		"SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE":   testImage,
	}
	cases := map[string]map[string]string{"valid": nil}
	for key := range valid {
		cases["no "+key] = map[string]string{key: ""}
	}
	cases["image with a tag only"] = map[string]string{"SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE": "registry.example/n8n-sandbox:1.2.3"}

	for name, overrides := range cases {
		t.Run(name, func(t *testing.T) {
			for key, value := range valid {
				if override, ok := overrides[key]; ok {
					value = override
				}
				t.Setenv(key, value)
			}
			if _, err := LoadConfig(); (err == nil) != (name == "valid") {
				t.Errorf("LoadConfig error = %v", err)
			}
		})
	}
}
