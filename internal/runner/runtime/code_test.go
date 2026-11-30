package runtime

import (
	"fmt"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/codetask"
)

func TestParseCreateOptionsCodeSandbox(t *testing.T) {
	validMemory := fmt.Sprintf(`"memory_mb":%d`, codetask.MinSandboxMemoryMB)
	for _, tc := range []struct {
		name    string
		json    string
		wantErr string
	}{
		{
			name: "valid",
			json: `{"egress":"none","code_options":{` + validMemory + `}}`,
		},
		{
			name:    "memory below minimum",
			json:    fmt.Sprintf(`{"egress":"none","code_options":{"memory_mb":%d}}`, codetask.MinSandboxMemoryMB-1),
			wantErr: "memory_mb must be at least",
		},
		{
			name:    "public egress",
			json:    `{"egress":"public","code_options":{` + validMemory + `}}`,
			wantErr: "must have egress none",
		},
		{
			name:    "default egress",
			json:    `{"code_options":{` + validMemory + `}}`,
			wantErr: "must have egress none",
		},
		{
			name:    "volumes",
			json:    `{"egress":"none","volumes":[` + volumeJSON(t) + `],"code_options":{` + validMemory + `}}`,
			wantErr: "cannot have volumes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCreateOptions(tc.json)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ParseCreateOptions() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParseCreateOptions() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func volumeJSON(t *testing.T) string {
	t.Helper()
	raw := optionsJSON(t, testVolume())
	// optionsJSON gives {"volumes":[<volume>]}; keep only the volume.
	return strings.TrimSuffix(strings.TrimPrefix(raw, `{"volumes":[`), `]}`)
}
