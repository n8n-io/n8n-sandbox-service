package volumedrives

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/volume"
)

func volumesBody(t *testing.T, volumes ...Volume) string {
	t.Helper()
	body, err := json.Marshal(map[string][]Volume{"volumes": volumes})
	if err != nil {
		t.Fatalf("marshal volumes: %v", err)
	}
	return string(body)
}

func TestParseRequest(t *testing.T) {
	tooMany := make([]Volume, volume.MaxDrives+1)
	for index := range tooMany {
		tooMany[index] = Volume{Drive: index, Sectors: 1, Path: fmt.Sprintf("/mnt/v%d", index)}
	}
	most := tooMany[:volume.MaxDrives]
	vol := func(drive int, sectors uint64, path string) Volume {
		return Volume{Drive: drive, Sectors: sectors, Path: path}
	}

	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"empty list", `{"volumes":[]}`, ""},
		{"no volumes field", `{}`, ""},
		{"one volume", `{"volumes":[{"drive":0,"sectors":265416,"path":"/mnt/knowledge"}]}`, ""},
		{"fifteen volumes", volumesBody(t, most...), ""},
		{"last drive", volumesBody(t, vol(14, 1, "/mnt/data/set")), ""},
		{"sibling with a common prefix", volumesBody(t, vol(0, 1, "/mnt/a"), vol(1, 1, "/mnt/ab")), ""},

		{"sixteen volumes", volumesBody(t, tooMany...), "at most 15 volumes"},
		{"negative drive", volumesBody(t, vol(-1, 1, "/mnt/a")), "drive must be 0 to 14"},
		{"drive past the last", volumesBody(t, vol(15, 1, "/mnt/a")), "drive must be 0 to 14"},
		{"drive listed twice", volumesBody(t, vol(3, 1, "/mnt/a"), vol(3, 1, "/mnt/b")), "drive 3 is listed twice"},
		{"no sectors", volumesBody(t, vol(0, 0, "/mnt/a")), "sectors out of range"},
		{"sectors overflow bytes", volumesBody(t, vol(0, 1<<55, "/mnt/a")), "sectors out of range"}, // 2^55 sectors of 512 bytes = 2^64 bytes, past uint64
		{"negative sectors", `{"volumes":[{"drive":0,"sectors":-1,"path":"/mnt/a"}]}`, "cannot unmarshal"},
		{"drive as string", `{"volumes":[{"drive":"0","sectors":1,"path":"/mnt/a"}]}`, "cannot unmarshal"},
		{"invalid path", volumesBody(t, vol(0, 1, "/etc/cron.d")), "volume 0: path \"/etc/cron.d\" is not below"},
		{"path in the home directory", volumesBody(t, vol(0, 1, "/home/user/data")), "volume 0: path \"/home/user/data\" is not below /mnt/"},
		{"invalid later path", volumesBody(t, vol(0, 1, "/mnt/a"), vol(1, 1, "/mnt/../etc")), "volume 1: path \"/mnt/../etc\" is not absolute and clean"},
		{"same path twice", volumesBody(t, vol(0, 1, "/mnt/a"), vol(1, 1, "/mnt/a")), "overlaps"},
		{"path inside an earlier one", volumesBody(t, vol(0, 1, "/mnt/a"), vol(1, 1, "/mnt/a/b")), "overlaps"},
		{"path around an earlier one", volumesBody(t, vol(0, 1, "/mnt/a/b"), vol(1, 1, "/mnt/a")), "overlaps"},
		{"unknown field", `{"volumes":[],"extra":true}`, "unknown field"},
		{"unknown volume field", `{"volumes":[{"drive":0,"sectors":1,"path":"/mnt/a","rw":true}]}`, "unknown field"},
		{"trailing value", `{"volumes":[]}{}`, "single JSON value"},
		{"not JSON", `volumes`, "invalid character"},
		{"empty body", ``, "EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseRequest([]byte(tt.body))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ParseRequest() error = %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ParseRequest() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// The runner encodes the request with encoding/json, which escapes '<' as
// \u003c: six bytes for each path byte.
func TestMaxRequestBytesFitsTheLargestRequest(t *testing.T) {
	volumes := make([]Volume, volume.MaxDrives)
	for index := range volumes {
		mountPath := fmt.Sprintf("/mnt/%c", 'a'+index)
		mountPath += strings.Repeat("<", 255-len(mountPath))
		volumes[index] = Volume{Drive: index, Sectors: math.MaxUint64 / sectorBytes, Path: mountPath}
	}
	body := volumesBody(t, volumes...)

	if len(body) > MaxRequestBytes {
		t.Fatalf("request with %d volumes has %d bytes, more than MaxRequestBytes (%d)", len(volumes), len(body), MaxRequestBytes)
	}
	if _, err := ParseRequest([]byte(body)); err != nil {
		t.Fatalf("ParseRequest() error = %v, want none", err)
	}
}

func TestDevicePath(t *testing.T) {
	for drive, want := range map[int]string{0: "/dev/vdb", 1: "/dev/vdc", 14: "/dev/vdp"} {
		if got := devicePath(drive); got != want {
			t.Errorf("devicePath(%d) = %s, want %s", drive, got, want)
		}
	}
}

// fakeSys records system calls. Size reads are only counted: how many there
// are depends on timing.
type fakeSys struct {
	mu         sync.Mutex
	calls      []string
	sizes      map[string]uint64 // what a device reports once it has its size
	readyAfter map[string]int    // size reads that report 0 before that
	sizeReads  map[string]int
	errs       map[string]error // keyed by the recorded call
}

func newFakeSys() *fakeSys {
	return &fakeSys{
		sizes:      map[string]uint64{},
		readyAfter: map[string]int{},
		sizeReads:  map[string]int{},
		errs:       map[string]error{},
	}
}

func (f *fakeSys) record(call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	return f.errs[call]
}

func (f *fakeSys) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeSys) DeviceSize(device string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sizeReads[device]++
	if f.sizeReads[device] <= f.readyAfter[device] {
		return 0, nil
	}
	return f.sizes[device], nil
}

func (f *fakeSys) FlushBuffers(device string) error { return f.record("flush " + device) }
func (f *fakeSys) MakeMountPoint(path string) error { return f.record("mkdir " + path) }
func (f *fakeSys) Mount(device, path string) error  { return f.record("mount " + device + " " + path) }

func testMounter(sys Sys) *Mounter {
	mounter := NewMounter(sys)
	mounter.sizeTimeout = 50 * time.Millisecond
	mounter.pollInterval = time.Millisecond
	return mounter
}

func requireCalls(t *testing.T, sys *fakeSys, want ...string) {
	t.Helper()
	if got := sys.recorded(); !slices.Equal(got, want) {
		t.Fatalf("system calls:\n got %q\nwant %q", got, want)
	}
}

func TestMountEachMountsEachVolumeInOrder(t *testing.T) {
	sys := newFakeSys()
	sys.sizes["/dev/vdb"] = 8 * 512
	sys.sizes["/dev/vdc"] = 16 * 512

	outcomes, err := testMounter(sys).MountEach([]Volume{
		{Drive: 0, Sectors: 8, Path: "/mnt/a"},
		{Drive: 1, Sectors: 16, Path: "/mnt/b"},
	})
	if err != nil {
		t.Fatalf("MountEach() error = %v", err)
	}
	if want := []Outcome{{Drive: 0, Mounted: true}, {Drive: 1, Mounted: true}}; !slices.Equal(outcomes, want) {
		t.Fatalf("outcomes = %+v, want %+v", outcomes, want)
	}
	requireCalls(t, sys,
		"flush /dev/vdb", "mkdir /mnt/a", "mount /dev/vdb /mnt/a",
		"flush /dev/vdc", "mkdir /mnt/b", "mount /dev/vdc /mnt/b",
	)
}

func TestMountEachWaitsForTheNewSize(t *testing.T) {
	sys := newFakeSys()
	sys.sizes["/dev/vdb"] = 8 * 512
	sys.readyAfter["/dev/vdb"] = 3

	if _, err := testMounter(sys).MountEach([]Volume{{Drive: 0, Sectors: 8, Path: "/mnt/a"}}); err != nil {
		t.Fatalf("MountEach() error = %v", err)
	}
	if got := sys.sizeReads["/dev/vdb"]; got != 4 {
		t.Fatalf("size reads = %d, want 4: three before the size arrived and the one that saw it", got)
	}
}

func TestMountEachRefusesADeviceWithoutItsSize(t *testing.T) {
	for name, size := range map[string]uint64{"never resized": 0, "another size": 9 * 512} {
		t.Run(name, func(t *testing.T) {
			sys := newFakeSys()
			sys.sizes["/dev/vdb"] = 8 * 512
			sys.sizes["/dev/vdc"] = size

			outcomes, err := testMounter(sys).MountEach([]Volume{
				{Drive: 0, Sectors: 8, Path: "/mnt/a"},
				{Drive: 1, Sectors: 8, Path: "/mnt/b"},
			})
			if err == nil || !strings.Contains(err.Error(), "want 4096") {
				t.Fatalf("MountEach() error = %v, want the size mismatch", err)
			}
			if want := []Outcome{{Drive: 0, Mounted: true}, {Drive: 1, Reason: ReasonDrive}}; !slices.Equal(outcomes, want) {
				t.Fatalf("outcomes = %+v, want %+v", outcomes, want)
			}
			if sys.sizeReads["/dev/vdc"] < 2 {
				t.Fatalf("size reads = %d, want the mount to have waited", sys.sizeReads["/dev/vdc"])
			}
			requireCalls(t, sys, "flush /dev/vdb", "mkdir /mnt/a", "mount /dev/vdb /mnt/a")
		})
	}
}

// A volume that fails leaves the volumes before and after it as they are.
func TestMountEachMountsTheOthersAroundAFailure(t *testing.T) {
	tests := []struct {
		name, failing, reason string
	}{
		{"size never arrives", "", ReasonDrive},
		{"flush", "flush /dev/vdc", ReasonDrive},
		{"mkdir", "mkdir /mnt/b", ReasonMountPoint},
		{"mount", "mount /dev/vdc /mnt/b", ReasonMount},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sys := newFakeSys()
			for _, dev := range []string{"/dev/vdb", "/dev/vdc", "/dev/vdd"} {
				sys.sizes[dev] = 512
			}
			if tt.failing != "" {
				sys.errs[tt.failing] = errors.New("boom")
			} else {
				delete(sys.sizes, "/dev/vdc")
			}

			outcomes, err := testMounter(sys).MountEach([]Volume{
				{Drive: 0, Sectors: 1, Path: "/mnt/a"},
				{Drive: 1, Sectors: 1, Path: "/mnt/b"},
				{Drive: 2, Sectors: 1, Path: "/mnt/c"},
			})
			if err == nil || !strings.Contains(err.Error(), "volume drive 1 at /mnt/b") {
				t.Fatalf("MountEach() error = %v, want the second volume's failure", err)
			}
			want := []Outcome{{Drive: 0, Mounted: true}, {Drive: 1, Reason: tt.reason}, {Drive: 2, Mounted: true}}
			if !slices.Equal(outcomes, want) {
				t.Fatalf("outcomes = %+v, want %+v", outcomes, want)
			}
			calls := sys.recorded()
			for _, mount := range []string{"mount /dev/vdb /mnt/a", "mount /dev/vdd /mnt/c"} {
				if !slices.Contains(calls, mount) {
					t.Fatalf("calls %q lack %q", calls, mount)
				}
			}
		})
	}
}

func TestMountEachReportsEveryFailure(t *testing.T) {
	sys := newFakeSys()
	sys.sizes["/dev/vdb"] = 512
	sys.sizes["/dev/vdc"] = 512
	sys.errs["mount /dev/vdb /mnt/a"] = errors.New("bad superblock")
	sys.errs["mkdir /mnt/b"] = errors.New("symlink on the path")

	outcomes, err := testMounter(sys).MountEach([]Volume{
		{Drive: 0, Sectors: 1, Path: "/mnt/a"},
		{Drive: 1, Sectors: 1, Path: "/mnt/b"},
	})
	if err == nil || !strings.Contains(err.Error(), "bad superblock") || !strings.Contains(err.Error(), "symlink on the path") {
		t.Fatalf("MountEach() error = %v, want both failures", err)
	}
	if want := []Outcome{{Drive: 0, Reason: ReasonMount}, {Drive: 1, Reason: ReasonMountPoint}}; !slices.Equal(outcomes, want) {
		t.Fatalf("outcomes = %+v, want %+v", outcomes, want)
	}
}

func TestMountEachWithNoVolumesTouchesNothing(t *testing.T) {
	sys := newFakeSys()
	outcomes, err := testMounter(sys).MountEach(nil)
	if err != nil || len(outcomes) != 0 {
		t.Fatalf("MountEach() = %+v, %v; want nothing", outcomes, err)
	}
	requireCalls(t, sys)
}

func TestParseAnswer(t *testing.T) {
	requested := []Volume{
		{Drive: 0, Sectors: 1, Path: "/mnt/a"},
		{Drive: 3, Sectors: 1, Path: "/mnt/b"},
	}
	tests := []struct {
		name    string
		body    string
		want    []Outcome
		wantErr string
	}{
		{"all mounted", `{"volumes":[{"drive":0,"mounted":true},{"drive":3,"mounted":true}]}`,
			[]Outcome{{Drive: 0, Mounted: true}, {Drive: 3, Mounted: true}}, ""},
		{"one failed", `{"volumes":[{"drive":0,"mounted":false,"reason":"mount_point"},{"drive":3,"mounted":true}]}` + "\n",
			[]Outcome{{Drive: 0, Reason: ReasonMountPoint}, {Drive: 3, Mounted: true}}, ""},
		{"reason drive", `{"volumes":[{"drive":0,"mounted":true},{"drive":3,"mounted":false,"reason":"drive"}]}`,
			[]Outcome{{Drive: 0, Mounted: true}, {Drive: 3, Reason: ReasonDrive}}, ""},

		{"drive missing", `{"volumes":[{"drive":0,"mounted":true}]}`, nil, "answer has 1 volumes, the request 2"},
		{"no volumes", `{}`, nil, "answer has 0 volumes, the request 2"},
		{"extra drive", `{"volumes":[{"drive":0,"mounted":true},{"drive":3,"mounted":true},{"drive":4,"mounted":true}]}`, nil, "answer has 3 volumes"},
		{"drive not asked for", `{"volumes":[{"drive":0,"mounted":true},{"drive":4,"mounted":true}]}`, nil, "answer volume 1 is drive 4"},
		{"drive twice", `{"volumes":[{"drive":0,"mounted":true},{"drive":0,"mounted":true}]}`, nil, "answer volume 1 is drive 0"},
		{"out of order", `{"volumes":[{"drive":3,"mounted":true},{"drive":0,"mounted":true}]}`, nil, "answer volume 0 is drive 3"},
		{"unknown reason", `{"volumes":[{"drive":0,"mounted":false,"reason":"/etc/shadow"},{"drive":3,"mounted":true}]}`, nil, "answer volume 0 has an unknown reason"},
		{"failed without reason", `{"volumes":[{"drive":0,"mounted":false},{"drive":3,"mounted":true}]}`, nil, "answer volume 0 has an unknown reason"},
		{"mounted with reason", `{"volumes":[{"drive":0,"mounted":true,"reason":"mount"},{"drive":3,"mounted":true}]}`, nil, "contradicts mounted"},
		{"unknown field", `{"volumes":[{"drive":0,"mounted":true,"path":"/etc"},{"drive":3,"mounted":true}]}`, nil, "not a JSON object of volume outcomes"},
		{"trailing value", `{"volumes":[{"drive":0,"mounted":true},{"drive":3,"mounted":true}]}{}`, nil, "single JSON value"},
		{"not JSON", `guest says no`, nil, "not a JSON object"},
		{"oversized", `{"volumes":[{"drive":0,"mounted":true},{"drive":3,"mounted":true}]}` + strings.Repeat(" ", MaxAnswerBytes), nil, "longer than 4096 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseAnswer([]byte(tt.body), requested)
			if tt.wantErr == "" {
				if err != nil || !slices.Equal(got, tt.want) {
					t.Fatalf("ParseAnswer() = %+v, %v; want %+v", got, err, tt.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ParseAnswer() error = %v, want one containing %q", err, tt.wantErr)
			}
			for _, guestText := range []string{"/etc", "guest says"} {
				if strings.Contains(err.Error(), guestText) {
					t.Fatalf("ParseAnswer() error %q repeats the answer", err)
				}
			}
		})
	}
}

func TestMaxAnswerBytesFitsTheLargestAnswer(t *testing.T) {
	requested := make([]Volume, volume.MaxDrives)
	outcomes := make([]Outcome, volume.MaxDrives)
	for index := range requested {
		requested[index] = Volume{Drive: index, Sectors: 1, Path: fmt.Sprintf("/mnt/%c", 'a'+index)}
		outcomes[index] = Outcome{Drive: index, Reason: ReasonMountPoint}
	}
	body, err := json.Marshal(Answer{Volumes: outcomes})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) > MaxAnswerBytes {
		t.Fatalf("answer for %d volumes has %d bytes, more than MaxAnswerBytes (%d)", len(outcomes), len(body), MaxAnswerBytes)
	}
	if _, err := ParseAnswer(body, requested); err != nil {
		t.Fatalf("ParseAnswer() error = %v, want none", err)
	}
}

// tempRoot is a temporary directory with no symlink on its path (macOS puts
// t.TempDir under one).
func tempRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func currentUID() uint32 {
	return uint32(os.Getuid())
}

// The second call finds the directories the first one created. The umask would
// leave them 0700.
func TestMakeMountPointCreatesMissingDirectories(t *testing.T) {
	previousUmask := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(previousUmask) })
	root := tempRoot(t)
	for range 2 {
		if err := makeMountPoint(root, filepath.Join(root, "mnt", "a", "b"), currentUID()); err != nil {
			t.Fatalf("makeMountPoint() error = %v", err)
		}
	}
	for _, dir := range []string{"mnt", "mnt/a", "mnt/a/b"} {
		info, err := os.Lstat(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o755 {
			t.Fatalf("%s has mode %v, want a directory with mode 0755", dir, info.Mode())
		}
	}
}

func TestMakeMountPointRefusesSymlinksAndFiles(t *testing.T) {
	root := tempRoot(t)
	outside := tempRoot(t)
	if err := os.Mkdir(filepath.Join(root, "mnt"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"link", "mnt/link"} {
		if err := os.Symlink(outside, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{"link", "link/b", "mnt/link", "mnt/link/b", "file", "file/b"} {
		err := makeMountPoint(root, filepath.Join(root, dir), currentUID())
		if err == nil || !strings.Contains(err.Error(), "is a symlink or not a directory") {
			t.Fatalf("makeMountPoint(%s) error = %v, want it refused", dir, err)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("created %v through the symlink", entries)
	}
}

func TestMakeMountPointRefusesADirectoryAnotherUserControls(t *testing.T) {
	tests := []struct {
		name    string
		dir     string
		mode    os.FileMode
		owner   uint32 // the owner makeMountPoint requires
		wantErr string
	}{
		{"group-writable", "mnt", 0o775, currentUID(), "is writable by group or others"},
		{"world-writable", "mnt", 0o777, currentUID(), "is writable by group or others"},
		{"sticky world-writable", "mnt", 0o777 | os.ModeSticky, currentUID(), "is writable by group or others"},
		{"world-writable below a safe directory", "mnt/data", 0o777, currentUID(), "is writable by group or others"},
		{"owned by another uid", "mnt", 0o755, currentUID() + 1, fmt.Sprintf("is not owned by uid %d", currentUID()+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := tempRoot(t)
			dir := filepath.Join(root, tt.dir)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, tt.mode); err != nil {
				t.Fatal(err)
			}

			err := makeMountPoint(root, filepath.Join(dir, "a", "b"), tt.owner)
			if err == nil || !strings.Contains(err.Error(), dir+" "+tt.wantErr) {
				t.Fatalf("makeMountPoint() error = %v, want one containing %q", err, tt.wantErr)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatalf("created %v below the refused directory", entries)
			}
		})
	}
}

func TestMakeMountPointRefusesAPathOutsideItsBase(t *testing.T) {
	root := tempRoot(t)
	outside := tempRoot(t)
	for _, path := range []string{filepath.Join(outside, "a"), root, "mnt/a"} {
		err := makeMountPoint(root, path, currentUID())
		if err == nil || !strings.Contains(err.Error(), "is not below "+root) {
			t.Fatalf("makeMountPoint(%s) error = %v, want it refused", path, err)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("created %v outside the base", entries)
	}
}

// The mount would resolve link before "..", so checking the cleaned path is not
// enough.
func TestMakeMountPointRefusesAnUncleanPath(t *testing.T) {
	root := tempRoot(t)
	if err := os.Symlink(tempRoot(t), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{root + "/link/../a", root + "/a/", root + "//a"} {
		err := makeMountPoint(root, path, currentUID())
		if err == nil || !strings.Contains(err.Error(), "is not a clean path") {
			t.Fatalf("makeMountPoint(%s) error = %v, want it refused", path, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "a")); err == nil {
		t.Fatal("created a directory for an unclean path")
	}
}
