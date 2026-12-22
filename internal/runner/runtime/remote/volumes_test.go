// Tests the volumes of a create: what is sent to the adapter, and what its
// answer makes of them.

package remote

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
	"github.com/n8n-io/sandbox-service/internal/volume"
)

var (
	digestFirst  = strings.Repeat("1", 64)
	digestSecond = strings.Repeat("2", 64)
	digestThird  = strings.Repeat("3", 64)
	// digestUnsent is never in a create request.
	digestUnsent = strings.Repeat("9", 64)
)

func requiredVolume(digest, mountPath string) runnerruntime.Volume {
	return runnerruntime.Volume{SHA256: digest, MountPath: mountPath, Kind: volume.KindTar}
}

func optionalVolume(digest, mountPath string) runnerruntime.Volume {
	vol := requiredVolume(digest, mountPath)
	vol.Optional = true
	return vol
}

func ext4Volume(vol runnerruntime.Volume) runnerruntime.Volume {
	vol.Kind = volume.KindExt4
	return vol
}

// digestsByCreate lists the volume digests of each create request, in order.
func digestsByCreate(creates []*pb.CreateSandboxRequest) [][]string {
	var digests [][]string
	for _, create := range creates {
		digestsOfCreate := []string{}
		for _, mount := range create.GetVolumes() {
			digestsOfCreate = append(digestsOfCreate, mount.GetSha256())
		}
		digests = append(digests, digestsOfCreate)
	}
	return digests
}

func TestCreateSandboxWithoutMountsVolumesSendsNoVolumes(t *testing.T) {
	cases := []struct {
		name               string
		volumes            runnerruntime.Volumes
		wantErr            error
		wantReasonsByIndex map[int]string
		wantCreate         bool
	}{
		{"required is refused", runnerruntime.Volumes{requiredVolume(digestFirst, "/mnt/a")}, runnerruntime.ErrVolumesUnsupported, nil, false},
		{"optional is left out as mount", runnerruntime.Volumes{optionalVolume(digestFirst, "/mnt/a")}, nil, map[int]string{0: runnerruntime.VolumeLeftOutMount}, true},
		{"a required one after an optional one is refused", runnerruntime.Volumes{optionalVolume(digestFirst, "/mnt/a"), requiredVolume(digestSecond, "/mnt/b")}, runnerruntime.ErrVolumesUnsupported, nil, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			daemon, _, _ := startFakeDaemon(t, http.StatusOK)
			adapter := newFakeAdapter(daemon.URL)
			adapter.storeVolumes(digestFirst, digestSecond)
			// An adapter without mounts_volumes has no say about volumes.
			adapter.attachedAnswer = []bool{false, false, false}
			runtime := prepareTestRuntime(t, adapter)

			info, err := runtime.CreateSandbox(context.Background(), testSandboxID, &runnerruntime.CreateOptions{Volumes: testCase.volumes})
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("error = %v, want %v", err, testCase.wantErr)
			}
			creates, deletes := adapter.seen()
			if testCase.wantCreate != (len(creates) == 1) || len(deletes) != 0 {
				t.Fatalf("creates = %d, deletes = %d; want a create: %v, no delete", len(creates), len(deletes), testCase.wantCreate)
			}
			if testCase.wantCreate && (len(creates[0].GetVolumes()) != 0 || !maps.Equal(info.VolumesLeftOut, testCase.wantReasonsByIndex)) {
				t.Errorf("volumes sent = %v, left out = %v; want none sent, left out %v", creates[0].GetVolumes(), info.VolumesLeftOut, testCase.wantReasonsByIndex)
			}
		})
	}
}

func TestCreateSandboxMountsVolumes(t *testing.T) {
	required := requiredVolume(digestFirst, "/mnt/a")
	optional := optionalVolume(digestSecond, "/mnt/b")
	cases := []struct {
		name               string
		volumes            runnerruntime.Volumes
		stored             []string
		attachedAnswer     []bool
		createErrors       []error
		wantErr            error
		wantReasonsByIndex map[int]string
		wantSent           [][]string // the digests of each create request
		wantDeletes        int
	}{
		{
			name:     "all attached",
			volumes:  runnerruntime.Volumes{required, optional},
			stored:   []string{digestFirst, digestSecond},
			wantSent: [][]string{{digestFirst, digestSecond}},
		},
		{
			name:           "required not attached",
			volumes:        runnerruntime.Volumes{required, optional},
			stored:         []string{digestFirst, digestSecond},
			attachedAnswer: []bool{false, true},
			wantErr:        errVolumeNotAttached,
			wantSent:       [][]string{{digestFirst, digestSecond}},
			wantDeletes:    1,
		},
		{
			name:               "optional not attached is left out as mount",
			volumes:            runnerruntime.Volumes{required, optional},
			stored:             []string{digestFirst, digestSecond},
			attachedAnswer:     []bool{true, false},
			wantReasonsByIndex: map[int]string{1: runnerruntime.VolumeLeftOutMount},
			wantSent:           [][]string{{digestFirst, digestSecond}},
		},
		{
			name:           "too few volumes_attached",
			volumes:        runnerruntime.Volumes{required, optional},
			stored:         []string{digestFirst, digestSecond},
			attachedAnswer: []bool{true},
			wantErr:        errVolumesAttachedLength,
			wantSent:       [][]string{{digestFirst, digestSecond}},
			wantDeletes:    1,
		},
		{
			name:           "too many volumes_attached",
			volumes:        runnerruntime.Volumes{required},
			stored:         []string{digestFirst},
			attachedAnswer: []bool{true, true},
			wantErr:        errVolumesAttachedLength,
			wantSent:       [][]string{{digestFirst}},
			wantDeletes:    1,
		},
		{
			name:    "a required volume that is not a tar is refused before the create",
			volumes: runnerruntime.Volumes{required, ext4Volume(requiredVolume(digestSecond, "/mnt/b"))},
			stored:  []string{digestFirst, digestSecond},
			wantErr: runnerruntime.ErrVolumesUnsupported,
		},
		{
			name:               "an optional volume that is not a tar is left out as mount, and not sent",
			volumes:            runnerruntime.Volumes{ext4Volume(optional), required},
			stored:             []string{digestFirst, digestSecond},
			wantReasonsByIndex: map[int]string{0: runnerruntime.VolumeLeftOutMount},
			wantSent:           [][]string{{digestFirst}},
		},
		{
			name:        "a required volume that the adapter lacks fails the create",
			volumes:     runnerruntime.Volumes{required, optional},
			stored:      []string{digestSecond},
			wantErr:     errVolumeMissing,
			wantSent:    [][]string{{digestFirst, digestSecond}},
			wantDeletes: 1,
		},
		{
			name:               "an optional volume that the adapter lacks is left out as download, and the create repeats without it",
			volumes:            runnerruntime.Volumes{required, optional},
			stored:             []string{digestFirst},
			wantReasonsByIndex: map[int]string{1: runnerruntime.VolumeLeftOutDownload},
			wantSent:           [][]string{{digestFirst, digestSecond}, {digestFirst}},
		},
		{
			name:               "the answer of the repeat maps to the volumes that were sent again",
			volumes:            runnerruntime.Volumes{optional, optionalVolume(digestThird, "/mnt/c"), required},
			stored:             []string{digestThird, digestFirst},
			attachedAnswer:     []bool{false, true},
			wantReasonsByIndex: map[int]string{0: runnerruntime.VolumeLeftOutDownload, 1: runnerruntime.VolumeLeftOutMount},
			wantSent:           [][]string{{digestSecond, digestThird, digestFirst}, {digestThird, digestFirst}},
		},
		{
			name:               "digests that were not sent are ignored",
			volumes:            runnerruntime.Volumes{required, optional},
			stored:             []string{digestFirst},
			createErrors:       []error{volumesMissingRefusal(digestUnsent, digestSecond)},
			wantReasonsByIndex: map[int]string{1: runnerruntime.VolumeLeftOutDownload},
			wantSent:           [][]string{{digestFirst, digestSecond}, {digestFirst}},
		},
		{
			name:         "only digests that were not sent: no repeat",
			volumes:      runnerruntime.Volumes{required, optional},
			stored:       []string{digestFirst, digestSecond},
			createErrors: []error{volumesMissingRefusal(digestUnsent)},
			wantErr:      errVolumesStillMissing,
			wantSent:     [][]string{{digestFirst, digestSecond}},
			wantDeletes:  1,
		},
		{
			name:               "the adapter loses another optional volume between the creates: each is left out in turn",
			volumes:            runnerruntime.Volumes{optional, optionalVolume(digestThird, "/mnt/c"), required},
			stored:             []string{digestFirst, digestSecond, digestThird},
			createErrors:       []error{volumesMissingRefusal(digestSecond), volumesMissingRefusal(digestThird)},
			wantReasonsByIndex: map[int]string{0: runnerruntime.VolumeLeftOutDownload, 1: runnerruntime.VolumeLeftOutDownload},
			wantSent:           [][]string{{digestSecond, digestThird, digestFirst}, {digestThird, digestFirst}, {digestFirst}},
		},
		{
			name:         "a required volume that is missing in a later round fails the create",
			volumes:      runnerruntime.Volumes{required, optional},
			stored:       []string{digestFirst, digestSecond},
			createErrors: []error{volumesMissingRefusal(digestSecond), volumesMissingRefusal(digestFirst)},
			wantErr:      errVolumeMissing,
			wantSent:     [][]string{{digestFirst, digestSecond}, {digestFirst}},
			wantDeletes:  1,
		},
		{
			name:         "an answer that names a volume that was left out already makes no progress",
			volumes:      runnerruntime.Volumes{required, optional},
			stored:       []string{digestFirst, digestSecond},
			createErrors: []error{volumesMissingRefusal(digestSecond), volumesMissingRefusal(digestSecond)},
			wantErr:      errVolumesStillMissing,
			wantSent:     [][]string{{digestFirst, digestSecond}, {digestFirst}},
			wantDeletes:  1,
		},
		{
			name:           "all optional volumes are left out, and the repeat answers a value",
			volumes:        runnerruntime.Volumes{optional},
			attachedAnswer: []bool{true},
			wantErr:        errVolumesAttachedLength,
			wantSent:       [][]string{{digestSecond}, {}},
			wantDeletes:    1,
		},
		{
			name:           "no volumes, and the adapter answers a value",
			attachedAnswer: []bool{true},
			wantErr:        errVolumesAttachedLength,
			wantSent:       [][]string{{}},
			wantDeletes:    1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			daemon, _, _ := startFakeDaemon(t, http.StatusOK)
			adapter := newFakeAdapter(daemon.URL)
			adapter.mountVolumes()
			adapter.storeVolumes(testCase.stored...)
			adapter.attachedAnswer = testCase.attachedAnswer
			adapter.createErrors = testCase.createErrors
			runtime := prepareTestRuntime(t, adapter)

			info, err := runtime.CreateSandbox(context.Background(), testSandboxID, &runnerruntime.CreateOptions{Volumes: testCase.volumes})
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("error = %v, want %v", err, testCase.wantErr)
			}
			creates, deletes := adapter.seen()
			if sent := digestsByCreate(creates); !slices.EqualFunc(sent, testCase.wantSent, slices.Equal) {
				t.Errorf("volumes sent by create = %v, want %v", sent, testCase.wantSent)
			}
			if len(deletes) != testCase.wantDeletes {
				t.Errorf("deletes = %v, want %d", deletes, testCase.wantDeletes)
			}
			if err == nil && !maps.Equal(info.VolumesLeftOut, testCase.wantReasonsByIndex) {
				t.Errorf("left out = %v, want %v", info.VolumesLeftOut, testCase.wantReasonsByIndex)
			}
		})
	}
}

func TestCreateSandboxSendsVolumesInOrderWithTheirFields(t *testing.T) {
	daemon, _, _ := startFakeDaemon(t, http.StatusOK)
	adapter := newFakeAdapter(daemon.URL)
	adapter.mountVolumes()
	adapter.storeVolumes(digestFirst, digestSecond, digestThird)
	runtime := prepareTestRuntime(t, adapter)
	volumes := runnerruntime.Volumes{
		optionalVolume(digestThird, "/mnt/c"),
		requiredVolume(digestFirst, "/mnt/a"),
		optionalVolume(digestSecond, "/mnt/b"),
	}

	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, &runnerruntime.CreateOptions{Volumes: volumes}); err != nil {
		t.Fatal(err)
	}
	creates, _ := adapter.seen()
	want := []*pb.VolumeMount{
		{Sha256: digestThird, MountPath: "/mnt/c", Optional: true},
		{Sha256: digestFirst, MountPath: "/mnt/a"},
		{Sha256: digestSecond, MountPath: "/mnt/b", Optional: true},
	}
	got := creates[0].GetVolumes()
	if len(got) != len(want) {
		t.Fatalf("volumes sent = %v, want %v", got, want)
	}
	for index := range want {
		if got[index].GetSha256() != want[index].GetSha256() || got[index].GetMountPath() != want[index].GetMountPath() || got[index].GetOptional() != want[index].GetOptional() {
			t.Errorf("volume %d = %v, want %v", index, got[index], want[index])
		}
	}
}

func TestStopAndStartOfASandboxWithVolumesSendNoVolumes(t *testing.T) {
	daemon, _, _ := startFakeDaemon(t, http.StatusOK)
	adapter := newFakeAdapter(daemon.URL)
	adapter.mountVolumes()
	adapter.storeVolumes(digestFirst)
	adapter.info.StopKeeps, adapter.kept = pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES
	runtime := prepareTestRuntime(t, adapter)
	options := &runnerruntime.CreateOptions{Volumes: runnerruntime.Volumes{requiredVolume(digestFirst, "/mnt/a")}}
	if _, err := runtime.CreateSandbox(context.Background(), testSandboxID, options); err != nil {
		t.Fatal(err)
	}

	if err := runtime.StopSandbox(context.Background(), testSandboxID); err != nil {
		t.Fatal(err)
	}
	if wake, err := runtime.EnsureSandboxRunning(context.Background(), testSandboxID); err != nil || wake.Recovered {
		t.Fatalf("EnsureSandboxRunning = %+v, %v", wake, err)
	}
	if creates, deletes := adapter.seen(); len(creates) != 1 || len(deletes) != 0 {
		t.Errorf("creates = %d, deletes = %v; want the one create and no delete", len(creates), deletes)
	}
}
