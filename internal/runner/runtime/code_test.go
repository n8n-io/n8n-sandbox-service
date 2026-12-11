package runtime

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/volume"
)

func TestParseCreateOptionsCodeSandbox(t *testing.T) {
	validMemory := fmt.Sprintf(`"memory_mb":%d`, codetask.MinSandboxMemoryMB)
	withVolumes := func(volumes ...Volume) string {
		raw, err := json.Marshal(volumes)
		if err != nil {
			t.Fatal(err)
		}
		return `{"egress":"none","volumes":` + string(raw) + `,"code_options":{` + validMemory + `}}`
	}
	tarRuntime := runtimeVolume()
	tarRuntime.Kind = volume.KindTar
	tarRuntime.URL = "https://objects.example/shared/runtime.tar?" + testToken
	tarRuntime.Tar = volume.TarCounts{Entries: 3, ContentBytes: 100, DecompressedBytes: tarRuntime.Size}
	otherPath := runtimeVolume()
	otherPath.MountPath = "/mnt/a"
	optional := runtimeVolume()
	optional.Optional = true
	tenantScoped := runtimeVolume()
	tenantScoped.Scope = "11111111-2222-3333-4444-555555555555"
	other := testVolume()
	other.SHA256 = strings.Repeat("f", 64)
	for _, tc := range []struct {
		name        string
		json        string
		wantVolumes Volumes
		wantErr     string
	}{
		{
			name:    "no volume",
			json:    `{"egress":"none","code_options":{` + validMemory + `}}`,
			wantErr: "exactly its runtime volume",
		},
		{
			name:    "empty volumes",
			json:    withVolumes(),
			wantErr: "exactly its runtime volume",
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
			name:        "ext4 runtime volume",
			json:        withVolumes(runtimeVolume()),
			wantVolumes: Volumes{runtimeVolume()},
		},
		{
			name:        "tar runtime volume",
			json:        withVolumes(tarRuntime),
			wantVolumes: Volumes{tarRuntime},
		},
		{
			name:    "volume at another mount path",
			json:    withVolumes(otherPath),
			wantErr: "exactly its runtime volume",
		},
		{
			name:    "optional runtime volume",
			json:    withVolumes(optional),
			wantErr: "exactly its runtime volume",
		},
		{
			name:    "runtime volume of a tenant",
			json:    withVolumes(tenantScoped),
			wantErr: "exactly its runtime volume",
		},
		{
			name:    "runtime volume and another volume",
			json:    withVolumes(runtimeVolume(), other),
			wantErr: "exactly its runtime volume",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := ParseCreateOptions(tc.json)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ParseCreateOptions() error = %v", err)
				}
				if !slices.Equal(opts.Volumes, tc.wantVolumes) {
					t.Fatalf("volumes = %v, want %v", opts.Volumes, tc.wantVolumes)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParseCreateOptions() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func runtimeVolume() Volume {
	vol := testVolume()
	vol.MountPath = codetask.RuntimeMountPath
	return vol
}
