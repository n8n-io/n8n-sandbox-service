// This file retains published task outputs until expiry and serves downloads.

package codedaemon

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/n8n-io/sandbox-service/internal/codetask"
)

const (
	defaultOutputTTL     = 5 * time.Minute
	defaultRetainedBytes = 512 << 20 // 512 MiB
	maxRetainedTasks     = 256       // each retained output set owns a directory descriptor
	outputWriteTimeout   = 2 * time.Minute
)

var (
	errOutputStoreClosed    = errors.New("daemon shut down before retaining outputs")
	errOutputRetentionLimit = errors.New("output retention capacity exceeded")
)

type retainedOutputs struct {
	dir         string   // Whole task directory, removed on cleanup.
	root        *os.Root // Output directory used to open downloads.
	filesByPath map[string]outputEntry
	expiresAt   time.Time
	bytes       int64
	timer       *time.Timer
}

type outputStore struct {
	mu              sync.Mutex
	outputsByTaskID map[string]*retainedOutputs // nil after shutdown
	bytes, maxBytes int64                       // Total retained bytes and the limit.
	downloads       int                         // Files that open returned and endDownload did not get.
	emptied         chan struct{}               // The open channel that whenEmpty gave out, or nil.
}

// add publishes a task's outputs if there is room and takes ownership of root
// and dir only on success. Dispatched task IDs are never reused, including after
// expiry or deletion.
func (s *outputStore) add(id, dir string, root *os.Root, entries []outputEntry, ttl time.Duration) (time.Time, error) {
	outputs := &retainedOutputs{dir: dir, root: root, filesByPath: make(map[string]outputEntry, len(entries))}
	for _, entry := range entries {
		outputs.filesByPath[entry.Path] = entry
		outputs.bytes += entry.Size
	}
	var expired []*retainedOutputs
	s.mu.Lock()
	defer func() {
		s.signalIfEmpty()
		s.mu.Unlock()
		for _, outputs := range expired {
			outputs.cleanup()
		}
	}()
	if s.outputsByTaskID == nil {
		return time.Time{}, errOutputStoreClosed
	}
	if !s.hasRoom(outputs.bytes) {
		// Timers may not have run yet. Expired sets are already unavailable
		// to download and should not cause a retention limit error.
		now := time.Now()
		for id, outputs := range s.outputsByTaskID {
			if !now.Before(outputs.expiresAt) {
				expired = append(expired, s.detach(id))
			}
		}
		if !s.hasRoom(outputs.bytes) {
			return time.Time{}, errOutputRetentionLimit
		}
	}
	outputs.expiresAt = time.Now().Add(ttl)
	s.outputsByTaskID[id] = outputs
	s.bytes += outputs.bytes
	outputs.timer = time.AfterFunc(ttl, func() { s.remove(id) })
	return outputs.expiresAt.UTC(), nil
}

// hasRoom is called with mu held.
func (s *outputStore) hasRoom(bytes int64) bool {
	return len(s.outputsByTaskID) < maxRetainedTasks && bytes <= s.maxBytes-s.bytes
}

// open only serves files listed in the published output set before it expires.
// The caller must pass the file to endDownload.
func (s *outputStore) open(id, path string) (*os.File, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	outputs := s.outputsByTaskID[id]
	if outputs == nil || !time.Now().Before(outputs.expiresAt) {
		return nil, 0
	}
	entry, ok := outputs.filesByPath[path]
	if !ok {
		return nil, 0
	}
	file, err := openOutput(outputs.root, entry)
	if err != nil {
		return nil, 0
	}
	s.downloads++
	// Expiry can unlink the file after we release the lock; an open descriptor
	// remains readable for the download already in progress.
	return file, entry.Size
}

// endDownload closes a file that open returned.
func (s *outputStore) endDownload(file *os.File) {
	_ = file.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.downloads--
	s.signalIfEmpty()
}

func (s *outputStore) remove(id string) {
	s.mu.Lock()
	outputs := s.detach(id)
	s.signalIfEmpty()
	s.mu.Unlock()
	if outputs != nil {
		outputs.cleanup()
	}
}

// whenEmpty returns a channel that is closed when the store keeps no outputs
// and no download is in progress. Outputs that the store gets after that do
// not open it again.
func (s *outputStore) whenEmpty() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.emptied == nil {
		s.emptied = make(chan struct{})
	}
	emptied := s.emptied
	s.signalIfEmpty()
	return emptied
}

// signalIfEmpty closes the channel of whenEmpty if the store keeps no outputs
// and no download is in progress. It is called with mu held.
func (s *outputStore) signalIfEmpty() {
	if s.emptied != nil && len(s.outputsByTaskID) == 0 && s.downloads == 0 {
		close(s.emptied)
		s.emptied = nil
	}
}

// detach unpublishes an output set and frees its capacity with mu held. The
// caller cleans up the files after releasing mu.
func (s *outputStore) detach(id string) *retainedOutputs {
	outputs := s.outputsByTaskID[id]
	if outputs != nil {
		delete(s.outputsByTaskID, id)
		s.bytes -= outputs.bytes
		outputs.timer.Stop()
	}
	return outputs
}

// close prevents future publication and cleans up all remaining output sets.
func (s *outputStore) close() {
	s.mu.Lock()
	outputsByTaskID := s.outputsByTaskID
	s.outputsByTaskID, s.bytes = nil, 0
	s.signalIfEmpty()
	s.mu.Unlock()
	for _, outputs := range outputsByTaskID {
		outputs.timer.Stop()
		outputs.cleanup()
	}
}

func (o *retainedOutputs) cleanup() {
	_ = o.root.Close()
	// The shared runtime can still write into the directory, so removal can
	// fail. The sandbox disk limit bounds what stays.
	if err := os.RemoveAll(o.dir); err != nil {
		slog.Warn("remove retained task outputs", "dir", o.dir, "error", err)
	}
}

func (d *Daemon) handleOutput(writer http.ResponseWriter, request *http.Request) {
	id, path := request.PathValue("taskId"), request.PathValue("path")
	if !codetask.ValidTaskID(id) || !codetask.ValidFilePath(path) {
		writeTaskRejection(writer, http.StatusNotFound, "not_found", "task output not found")
		return
	}
	file, size := d.outputs.open(id, path)
	if file == nil {
		writeTaskRejection(writer, http.StatusNotFound, "not_found", "task output not found")
		return
	}
	defer d.outputs.endDownload(file)
	rc := http.NewResponseController(writer)
	_ = rc.SetWriteDeadline(time.Now().Add(outputWriteTimeout))
	defer rc.SetWriteDeadline(time.Time{})
	writer.Header().Set("Content-Type", "application/octet-stream")
	writer.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(http.StatusOK)
	if request.Method != http.MethodHead {
		_, _ = io.CopyN(writer, file, size)
	}
}
