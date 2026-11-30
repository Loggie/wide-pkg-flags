// Package flags reads and writes runtime feature flags stored as one flat JSON object in Cloud Storage or a local
// file.
package flags

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/loggie/go-wide"
)

const (
	DefaultRefreshInterval = 15 * time.Second
	storageTimeout         = 5 * time.Second
)

type Option func(*Flags)

// WithRefreshInterval sets how old the values may get before Get re-reads them (default 15s).
func WithRefreshInterval(d time.Duration) Option {
	return func(f *Flags) { f.interval = d }
}

// WithLogger sets the logger for read failures (default [slog.Default]).
func WithLogger(l *slog.Logger) Option {
	return func(f *Flags) { f.logger = l }
}

// WithClock replaces [time.Now], for tests.
func WithClock(now func() time.Time) Option {
	return func(f *Flags) { f.now = now }
}

// store holds the raw JSON document. A missing document reads as nil, nil.
type store interface {
	read(ctx context.Context) ([]byte, error)
	write(ctx context.Context, b []byte) error
	close() error
}

type Flags struct {
	store    store
	interval time.Duration
	logger   *slog.Logger
	now      func() time.Time

	snap       atomic.Pointer[snapshot]
	refreshing atomic.Bool
	wg         sync.WaitGroup
	writeMu    sync.Mutex
}

type snapshot struct {
	values  map[string]json.RawMessage
	checked time.Time // when storage was last asked, successfully or not
}

// Open returns the flags stored at uri. An empty uri means no storage: Get always returns the default. A failed
// first read is logged, not returned, so a service starts with its defaults and retries later.
func Open(ctx context.Context, uri string, opts ...Option) (*Flags, error) {
	f := &Flags{interval: DefaultRefreshInterval, logger: slog.Default(), now: time.Now}
	for _, o := range opts {
		o(f)
	}

	f.snap.Store(&snapshot{})

	switch {
	case uri == "":
		return f, nil

	case strings.HasPrefix(uri, "file:") && len(uri) > len("file:"):
		f.store = fileStore{path: strings.TrimPrefix(uri, "file:")}

	case strings.HasPrefix(uri, "gs://"):
		s, err := newGCSStore(ctx, uri)
		if err != nil {
			return nil, err
		}

		f.store = s

	default:
		return nil, fmt.Errorf("flags uri %q: want gs://bucket/object or file:path", uri)
	}

	if err := f.Refresh(ctx); err != nil {
		f.logger.WarnContext(ctx, "flags: first read failed, using defaults", "error", err)
	}

	return f, nil
}

// Close waits for a background refresh and releases the storage client.
func (f *Flags) Close() error {
	if f == nil || f.store == nil {
		return nil
	}

	f.wg.Wait()

	return f.store.close()
}

// Get returns the value of key decoded into T, or def if f is nil or the flag is missing or does not decode into T.
// It never blocks on storage: stale values trigger one background re-read. The value used is recorded as
// feature_flag.<key> (JSON) on the wide event in ctx.
func Get[T any](ctx context.Context, f *Flags, key string, def T) T {
	v := def

	if raw, ok := f.current()[key]; ok {
		var decoded T
		if err := json.Unmarshal(raw, &decoded); err == nil {
			v = decoded
		}
	}

	if b, err := json.Marshal(v); err == nil {
		wide.Set(ctx, attribute.String("feature_flag."+key, string(b)))
	}

	return v
}

func (f *Flags) current() map[string]json.RawMessage {
	if f == nil {
		return nil
	}

	s := f.snap.Load()
	if f.store == nil || f.now().Sub(s.checked) < f.interval || !f.refreshing.CompareAndSwap(false, true) {
		return s.values
	}

	f.wg.Go(func() {
		defer f.refreshing.Store(false)

		ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
		defer cancel()

		if err := f.Refresh(ctx); err != nil {
			f.logger.WarnContext(ctx, "flags: refresh failed, keeping last values", "error", err)
		}
	})

	return s.values
}

// Refresh re-reads the flags now. On error the previous values stay.
func (f *Flags) Refresh(ctx context.Context) error {
	if f.store == nil {
		return nil
	}

	values, err := f.read(ctx)
	if err != nil {
		f.snap.Store(&snapshot{values: f.snap.Load().values, checked: f.now()}) // retry after another interval
		return err
	}

	f.snap.Store(&snapshot{values: values, checked: f.now()})

	return nil
}

func (f *Flags) read(ctx context.Context) (map[string]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, storageTimeout)
	defer cancel()

	b, err := f.store.read(ctx)
	if err != nil {
		return nil, fmt.Errorf("read flags: %w", err)
	}

	values := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(b)) == 0 {
		return values, nil
	}

	if err = json.Unmarshal(b, &values); err != nil {
		return nil, fmt.Errorf("decode flags: %w", err)
	}

	for k, v := range values { // compact, so All and the wide event see one canonical form
		var buf bytes.Buffer
		if err = json.Compact(&buf, v); err != nil {
			return nil, fmt.Errorf("decode flag %q: %w", k, err)
		}

		values[k] = buf.Bytes()
	}

	return values, nil
}

// All re-reads and returns every flag as raw JSON.
func (f *Flags) All(ctx context.Context) (map[string]json.RawMessage, error) {
	if err := f.Refresh(ctx); err != nil {
		return nil, err
	}

	return maps.Clone(f.snap.Load().values), nil
}

// Set stores value (anything that encodes as JSON) under key. Concurrent writers in other processes are not
// detected: the last write wins.
func (f *Flags) Set(ctx context.Context, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("flag %q: %w", key, err)
	}

	return f.update(ctx, func(values map[string]json.RawMessage) { values[key] = raw })
}

func (f *Flags) Delete(ctx context.Context, key string) error {
	return f.update(ctx, func(values map[string]json.RawMessage) { delete(values, key) })
}

func (f *Flags) update(ctx context.Context, change func(map[string]json.RawMessage)) error {
	if f.store == nil {
		return errors.New("flags: no storage configured")
	}

	f.writeMu.Lock()
	defer f.writeMu.Unlock()

	values, err := f.read(ctx)
	if err != nil {
		return err
	}

	change(values)

	b, err := json.MarshalIndent(values, "", "  ")
	if err != nil {
		return fmt.Errorf("encode flags: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, storageTimeout)
	defer cancel()

	if err = f.store.write(ctx, append(b, '\n')); err != nil {
		return fmt.Errorf("write flags: %w", err)
	}

	f.snap.Store(&snapshot{values: values, checked: f.now()})

	return nil
}
