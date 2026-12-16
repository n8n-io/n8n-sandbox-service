// This file gives requests a place to collect fields for the one log event that
// the API logging middleware writes when a request ends.

package obs

import (
	"context"
	"sync"
)

// Fields collects attributes for the canonical event that a logging middleware
// emits once per request.
//
// The outermost middleware puts a *Fields on the request context; middleware
// and handlers further in add to it through that pointer. They cannot pass
// values back any other way, because each of them runs with a request derived
// from the outer one, whose context the outer middleware never sees.
type Fields struct {
	mu sync.Mutex
	kv []any
}

type fieldsKey struct{}

// WithFields returns a context carrying a fresh Fields, plus the Fields itself
// so the caller can read it back when the request is done.
func WithFields(ctx context.Context) (context.Context, *Fields) {
	fields := &Fields{}
	return context.WithValue(ctx, fieldsKey{}, fields), fields
}

// FieldsFrom returns the Fields carried on ctx, or nil when there is none.
// Add on a nil *Fields is a no-op, so callers never need a nil check.
func FieldsFrom(ctx context.Context) *Fields {
	fields, _ := ctx.Value(fieldsKey{}).(*Fields)
	return fields
}

// Add records a key/value pair for the request's event, plus any further pairs
// passed as trailing arguments: Add("sandbox_id", id, "runner_id", run.ID).
//
// A trailing list that does not pair up is left for slog to report, the same as
// any other malformed argument list handed to it.
func (f *Fields) Add(key string, value any, more ...any) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kv = append(f.kv, key, value)
	f.kv = append(f.kv, more...)
}

// Attrs returns the collected pairs as a slog-style variadic argument list.
func (f *Fields) Attrs() []any {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]any(nil), f.kv...)
}
