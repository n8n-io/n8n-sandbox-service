// Package hostinfo reads the memory and disk size of the machine a runner is on.
package hostinfo

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

var (
	errUnexpectedMemTotal = errors.New("read host memory: unexpected MemTotal line")
	errNoMemTotal         = errors.New("read host memory: no MemTotal")
)

// MeminfoPath is where the kernel reports host memory.
const MeminfoPath = "/proc/meminfo"

// MemTotal returns MemTotal from a /proc/meminfo-formatted file, in bytes.
func MemTotal(path string) (int64, error) {
	file, err := os.Open(path) //nolint:gosec // Production callers pass MeminfoPath; only tests pass another path.
	if err != nil {
		return 0, fmt.Errorf("read host memory: %w", err)
	}
	defer func() { _ = file.Close() }()

	sc := bufio.NewScanner(file)
	for sc.Scan() {
		rest, found := strings.CutPrefix(sc.Text(), "MemTotal:")
		if !found {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, fmt.Errorf("%w %q in %s", errUnexpectedMemTotal, sc.Text(), path)
		}
		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || kb <= 0 {
			return 0, fmt.Errorf("%w %q in %s", errUnexpectedMemTotal, sc.Text(), path)
		}
		return kb * 1024, nil
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("read host memory: %w", err)
	}
	return 0, fmt.Errorf("%w in %s", errNoMemTotal, path)
}

// VolumeTotal returns the total size, in bytes, of the filesystem holding path.
func VolumeTotal(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("read size of %s: %w", path, err)
	}
	return int64(stat.Blocks) * int64(stat.Bsize), nil //nolint:gosec // A filesystem's size is far below 2^63 bytes.
}
