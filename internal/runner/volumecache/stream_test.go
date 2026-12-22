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

// serveHalf sends half of data and then waits for the client to go away, which
// it reports on gone.
func serveHalf(t *testing.T, data []byte) (baseURL string, gone <-chan struct{}) {
	t.Helper()
	closed := make(chan struct{})
	server := serveTLS(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = writer.Write(data[:len(data)/2])
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
		close(closed)
	})
	return server.URL, closed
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

	target := serve(t, []byte("x"))
	redirect := serveTLS(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Location", target.URL+"/elsewhere?"+token)
		writer.WriteHeader(http.StatusFound)
	})
	cache, _ := newTestCache(t, 1<<30) // 1 GiB

	_, err := cache.OpenVolume(context.Background(), volumeFor(target.data, redirect.URL))
	if err == nil || !strings.Contains(err.Error(), "status 302") {
		t.Fatalf("OpenVolume() error = %v, want status 302", err)
	}
	wantNoSource(t, err, redirect.URL)
	if out := logs.String(); !strings.Contains(out, redirect.URL+"/objects/a") || strings.Contains(out, "secret-token") {
		t.Errorf("logs do not name the source without its token:\n%s", out)
	}
	if hits := target.hits.Load(); hits != 0 {
		t.Errorf("redirect target served %d requests, want 0", hits)
	}
}

func TestOpenVolumeRefusesAnInvalidVolume(t *testing.T) {
	cache, _ := newTestCache(t, 1<<30) // 1 GiB
	data := []byte("x")
	for name, change := range map[string]func(*runnerruntime.Volume){
		"bad digest": func(testVolume *runnerruntime.Volume) { testVolume.SHA256 = "abc" },
		"no size":    func(testVolume *runnerruntime.Volume) { testVolume.Size = 0 },
		"http URL":   func(testVolume *runnerruntime.Volume) { testVolume.URL = "http://storage.invalid/a?" + token },
	} {
		t.Run(name, func(t *testing.T) {
			testVolume := volumeFor(data, "https://storage.invalid")
			change(&testVolume)
			if _, err := cache.OpenVolume(context.Background(), testVolume); err == nil || strings.Contains(err.Error(), "secret-token") {
				t.Errorf("OpenVolume() error = %v, want a refusal without the token", err)
			}
		})
	}
}

func TestOpenVolumeCloseEndsTheDownload(t *testing.T) {
	cache, _ := newTestCache(t, 1<<30) // 1 GiB
	data := randomBytes(t, 3*sparseBlock)
	baseURL, gone := serveHalf(t, data)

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
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the server still sees the connection after Close()")
	}
}

// openShortTimeoutCache builds a cache whose fetch timeout ends quickly.
func openShortTimeoutCache(t *testing.T) *Cache {
	t.Helper()
	root := t.TempDir()
	cacheConfig := testConfig(filepath.Join(root, "cache"), filepath.Join(root, "data"))
	cacheConfig.FetchTimeout = 500 * time.Millisecond
	cache, _ := openCache(t, cacheConfig)
	return cache
}

func TestOpenVolumeStopsWhenTheContextEnds(t *testing.T) {
	data := randomBytes(t, 3*sparseBlock)
	cache := openShortTimeoutCache(t)

	for name, cancelsContext := range map[string]bool{"cancelled": true, "fetch timeout": false} {
		t.Run(name, func(t *testing.T) {
			baseURL, gone := serveHalf(t, data)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body, err := cache.OpenVolume(ctx, volumeFor(data, baseURL))
			if err != nil {
				t.Fatalf("OpenVolume() failed: %v", err)
			}
			defer body.Close()
			result := make(chan error, 1)
			go func() {
				_, err := io.ReadAll(body)
				result <- err
			}()
			want := "timed out"
			if cancelsContext {
				cancel()
				want = "canceled"
			}
			select {
			case err := <-result:
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("read error = %v, want %q", err, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the read did not stop")
			}
			<-gone
		})
	}
}

// The server holds the response headers, so OpenVolume itself is waiting.
func TestOpenVolumeStopsWhileWaitingForTheResponse(t *testing.T) {
	data := []byte("x")
	cache := openShortTimeoutCache(t)

	for name, cancelsContext := range map[string]bool{"cancelled": true, "fetch timeout": false} {
		t.Run(name, func(t *testing.T) {
			reached := make(chan struct{})
			server := serveTLS(t, func(_ http.ResponseWriter, request *http.Request) {
				close(reached)
				<-request.Context().Done()
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := cache.OpenVolume(ctx, volumeFor(data, server.URL))
				result <- err
			}()
			<-reached
			if cancelsContext {
				cancel()
			}
			select {
			case err := <-result:
				timedOut := err != nil && strings.Contains(err.Error(), "timed out")
				if cancelsContext && (!errors.Is(err, context.Canceled) || timedOut) {
					t.Errorf("OpenVolume() error = %v, want context.Canceled and no timeout", err)
				}
				if !cancelsContext && !timedOut {
					t.Errorf("OpenVolume() error = %v, want a timeout", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("OpenVolume() did not stop")
			}
		})
	}
}
