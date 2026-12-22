// Stream a volume object from its URL to a caller that keeps it somewhere
// other than the cache, and check its size and digest as it goes.

package volumecache

import (
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"log/slog"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

var _ runnerruntime.VolumeOpener = (*Cache)(nil)

// OpenVolume fetches vol's object like a download does, with the same
// transport, https only and no redirects, but hands out its bytes as they
// arrive and keeps nothing in the cache. Read returns at most vol.Size bytes
// and an error at the end unless they have vol's size and sha256, so the bytes
// can be trusted only after Read has returned io.EOF. The fetch timeout bounds
// the whole read, and Close ends it. Errors name neither the URL nor the host.
func (c *Cache) OpenVolume(ctx context.Context, vol runnerruntime.Volume) (io.ReadCloser, error) {
	if err := (Key{Scope: vol.Scope, SHA256: vol.SHA256, Kind: vol.Kind}).validate(); err != nil {
		return nil, err
	}
	sourceURL, err := parseSource(Source{URL: vol.URL, Size: vol.Size})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.config.FetchTimeout)
	resp, err := c.openObject(ctx, sourceURL, vol.Size)
	if err != nil {
		cancel()
		warnStreamFailed(ctx, vol.SHA256, redact(sourceURL), err)
		return nil, err
	}
	return &verifiedBody{
		ctx:     ctx,
		cancel:  cancel,
		body:    resp.Body,
		limited: io.LimitReader(resp.Body, vol.Size+1),
		size:    vol.Size,
		digest:  vol.SHA256,
		source:  redact(sourceURL),
		sum:     sha256.New(),
	}, nil
}

// verifiedBody hands out a response body and checks it at its end.
type verifiedBody struct {
	ctx    context.Context
	cancel context.CancelFunc
	body   io.Closer
	// limited reads one byte more than size, so that a longer body shows.
	limited io.Reader
	size    int64
	digest  string
	// source is the URL without its query, for logs.
	source string
	sum    hash.Hash
	read   int64
	// err is the result once the body has ended or failed: io.EOF if it was
	// right.
	err error
}

func (v *verifiedBody) Read(buf []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	count, err := v.limited.Read(buf)
	v.read += int64(count)
	if v.read > v.size {
		v.err = checkBody(v.read, v.size, v.sum, v.digest)
		warnStreamFailed(v.ctx, v.digest, v.source, v.err)
		return 0, v.err
	}
	v.sum.Write(buf[:count])
	switch {
	case err == nil:
		return count, nil
	// A body cut off mid-transfer ends here too; the size check refuses it.
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		if v.err = checkBody(v.read, v.size, v.sum, v.digest); v.err == nil {
			v.err = io.EOF
			return count, io.EOF
		}
	default:
		v.err = streamFailure(v.ctx, err)
	}
	warnStreamFailed(v.ctx, v.digest, v.source, v.err)
	return count, v.err
}

func (v *verifiedBody) Close() error {
	err := v.body.Close()
	v.cancel()
	return err
}

// streamFailure is networkFailure for a ctx the caller can cancel: a cancel is
// the caller's own and says so.
func streamFailure(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	return networkFailure(ctx, err)
}

// warnStreamFailed logs a failed stream, with the cause that its error leaves
// out.
func warnStreamFailed(ctx context.Context, digest, source string, err error) {
	attrs := []any{"sha256", digest, "source", source, "result", resultOf(err), "err", err}
	if cause := causeOf(err); cause != nil {
		attrs = append(attrs, "cause", cause)
	}
	slog.WarnContext(ctx, "volume cache stream failed", attrs...)
}
