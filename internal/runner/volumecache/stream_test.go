package volumecache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/volume"
)

func volumeFor(data []byte, baseURL string) runnerruntime.Volume {
	key := keyFor(data)
	return runnerruntime.Volume{
		Scope: key.Scope, SHA256: key.SHA256, Size: int64(len(data)), Kind: volume.KindTar,
		URL: baseURL + "/objects/a?" + token,
	}
}

// stallPoint is where a test server stops sending.
type stallPoint int

const (
	beforeHeaders stallPoint = iota
	midBody
)

// serveStalled stops at point and waits for the client to go away, which it
// reports on gone. reached is closed when the request arrives.
func serveStalled(t *testing.T, data []byte, point stallPoint) (baseURL string, reached, gone <-chan struct{}) {
	t.Helper()
	arrived, left := make(chan struct{}), make(chan struct{})
	server := serveTLS(t, func(writer http.ResponseWriter, request *http.Request) {
		close(arrived)
		if point == midBody {
			writer.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = writer.Write(data[:len(data)/2])
			writer.(http.Flusher).Flush()
		}
		<-request.Context().Done()
		close(left)
	})
	return server.URL, arrived, left
}

func wantNoSource(t *testing.T, err error, baseURL string) {
	t.Helper()
	if strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), strings.TrimPrefix(baseURL, "https://")) {
		t.Errorf("error names the source: %v", err)
	}
}

func TestOpenVolumeReadsTheObject(t *testing.T) {
	cache, _ := newTestCache(t, 1<<30) // 1 GiB
	data := randomBytes(t, 300<<10)    // 300 KiB
	server := serve(t, data)

	body, err := cache.OpenVolume(context.Background(), volumeFor(data, server.URL))
	if err != nil {
		t.Fatalf("OpenVolume() failed: %v", err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes, error %v; want the %d bytes of the object", len(got), err, len(data))
	}
	if count, err := body.Read(make([]byte, 1)); count != 0 || err != io.EOF {
		t.Errorf("Read() after the end = %d, %v, want 0, EOF", count, err)
	}
}

func TestOpenVolumeRefusesABodyThatDoesNotMatch(t *testing.T) {
	data := randomBytes(t, 3*sparseBlock)
	chunked := func(writer http.ResponseWriter, _ *http.Request) {
		writer.(http.Flusher).Flush()
		_, _ = writer.Write(data)
	}
	cutShort := func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = writer.Write(data[:len(data)/2])
	}
	for _, testCase := range []struct {
		name    string
		handler http.HandlerFunc
		digest  []byte
		size    int
		want    string
	}{
		{"wrong sha256", chunked, []byte("something else"), len(data), "sha256"},
		{"body longer than size", chunked, data, len(data) - 10, "longer"},
		{"body shorter than size", chunked, data, len(data) + 10, "shorter"},
		{"body cut off", cutShort, data, len(data), "shorter"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cache, _ := newTestCache(t, 1<<30) // 1 GiB
			server := serveTLS(t, testCase.handler)
			testVolume := volumeFor(testCase.digest, server.URL)
			testVolume.Size = int64(testCase.size)

			body, err := cache.OpenVolume(context.Background(), testVolume)
			if err != nil {
				t.Fatalf("OpenVolume() failed: %v", err)
			}
			defer body.Close()
			got, err := io.ReadAll(body)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("read error = %v, want %q", err, testCase.want)
			}
			if int64(len(got)) > testVolume.Size {
				t.Errorf("read %d bytes, more than the size %d", len(got), testVolume.Size)
			}
			wantNoSource(t, err, server.URL)
			if _, err := body.Read(make([]byte, 1)); err == nil || err == io.EOF {
				t.Errorf("Read() after the failure = %v, want the failure again", err)
			}
		})
	}
}

func TestOpenVolumeRefusesRedirectsAndKeepsSecrets(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	redirect := serveTLS(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Location", "https://elsewhere.invalid/a?"+token)
		writer.WriteHeader(http.StatusFound)
	})
	cache, _ := newTestCache(t, 1<<30) // 1 GiB

	_, err := cache.OpenVolume(context.Background(), volumeFor([]byte("x"), redirect.URL))
	if err == nil || !strings.Contains(err.Error(), "status 302") {
		t.Fatalf("OpenVolume() error = %v, want status 302", err)
	}
	wantNoSource(t, err, redirect.URL)
	out := logs.String()
	if !strings.Contains(out, "volume cache stream failed") || !strings.Contains(out, redirect.URL+"/objects/a") || strings.Contains(out, "secret-token") {
		t.Errorf("the warning does not name the source without its token:\n%s", out)
	}
}

// Acquire's tests cover the rest of the validation, which OpenVolume shares.
func TestOpenVolumeRefusesAnInvalidVolume(t *testing.T) {
	cache, _ := newTestCache(t, 1<<30) // 1 GiB
	badDigest := volumeFor([]byte("x"), "https://storage.invalid")
	badDigest.SHA256 = "abc"
	plainHTTP := volumeFor([]byte("x"), "https://storage.invalid")
	plainHTTP.URL = "http://storage.invalid/a?" + token
	for name, testVolume := range map[string]runnerruntime.Volume{"bad digest": badDigest, "http URL": plainHTTP} {
		t.Run(name, func(t *testing.T) {
			if _, err := cache.OpenVolume(context.Background(), testVolume); err == nil || strings.Contains(err.Error(), "secret-token") {
				t.Errorf("OpenVolume() error = %v, want a refusal without the token", err)
			}
		})
	}
}

func TestOpenVolumeCloseEndsTheDownload(t *testing.T) {
	cache, _ := newTestCache(t, 1<<30) // 1 GiB
	data := randomBytes(t, 3*sparseBlock)
	baseURL, _, gone := serveStalled(t, data, midBody)

	body, err := cache.OpenVolume(context.Background(), volumeFor(data, baseURL))
	if err != nil {
		t.Fatalf("OpenVolume() failed: %v", err)
	}
	if _, err := io.ReadFull(body, make([]byte, 10)); err != nil {
		t.Fatalf("read before the end failed: %v", err)
	}
	if err := body.Close(); err != nil {
		t.Errorf("Close() failed: %v", err)
	}
	if body.(*verifiedBody).ctx.Err() == nil {
		t.Error("Close() leaves the fetch timeout running")
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the server still sees the connection after Close()")
	}
}

func TestOpenVolumeStopsWhenTheContextEnds(t *testing.T) {
	data := randomBytes(t, 3*sparseBlock)
	root := t.TempDir()
	cacheConfig := testConfig(filepath.Join(root, "cache"), filepath.Join(root, "data"))
	cacheConfig.FetchTimeout = 500 * time.Millisecond
	cache, _ := openCache(t, cacheConfig)

	for _, testCase := range []struct {
		name    string
		point   stallPoint
		cancels bool
	}{
		{"cancel before headers", beforeHeaders, true},
		{"timeout before headers", beforeHeaders, false},
		{"cancel mid body", midBody, true},
		{"timeout mid body", midBody, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			baseURL, reached, gone := serveStalled(t, data, testCase.point)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			opened, result := make(chan struct{}), make(chan error, 1)
			go func() {
				body, err := cache.OpenVolume(ctx, volumeFor(data, baseURL))
				close(opened)
				if err == nil {
					defer body.Close()
					_, err = io.ReadAll(body)
				}
				result <- err
			}()
			// Cancel while OpenVolume waits for the headers, or once it has them.
			if testCase.point == beforeHeaders {
				<-reached
			} else {
				<-opened
			}
			if testCase.cancels {
				cancel()
			}
			select {
			case err := <-result:
				timedOut := err != nil && strings.Contains(err.Error(), "timed out")
				if testCase.cancels && (!errors.Is(err, context.Canceled) || timedOut) {
					t.Errorf("error = %v, want context.Canceled and no timeout", err)
				}
				if !testCase.cancels && !timedOut {
					t.Errorf("error = %v, want a timeout", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the stream did not stop")
			}
			select {
			case <-gone:
			case <-time.After(5 * time.Second):
				t.Fatal("the server still sees the connection")
			}
		})
	}
}
