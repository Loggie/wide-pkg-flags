package flags_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/loggie/go-wide"
	flags "github.com/loggie/wide-pkg-flags"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type latency struct {
	Rate  float64 `json:"rate"`
	MaxMS int     `json:"max_ms"`
}

func open(t *testing.T, content string, c *clock) (*flags.Flags, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "flags.json")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	f, err := flags.Open(t.Context(), "file:"+path,
		flags.WithClock(c.Now), flags.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	return f, path
}

func TestGet(t *testing.T) {
	t.Parallel()

	f, _ := open(t, `{"svc.rate": 0.05, "svc.on": true, "svc.name": "x", "svc.n": 3,
		"svc.latency": {"rate": 0.1, "max_ms": 200}}`, &clock{})
	ctx := context.Background()

	if got := flags.Get(ctx, f, "svc.rate", 0.0); got != 0.05 {
		t.Errorf("rate = %v", got)
	}

	if got := flags.Get(ctx, f, "svc.on", false); !got {
		t.Errorf("on = %v", got)
	}

	if got := flags.Get(ctx, f, "svc.name", ""); got != "x" {
		t.Errorf("name = %q", got)
	}

	if got := flags.Get(ctx, f, "svc.n", 0); got != 3 {
		t.Errorf("n = %v", got)
	}

	if got := flags.Get(ctx, f, "svc.latency", latency{}); got != (latency{Rate: 0.1, MaxMS: 200}) {
		t.Errorf("latency = %+v", got)
	}

	if got := flags.Get(ctx, f, "svc.missing", 7); got != 7 {
		t.Errorf("missing = %v, want default", got)
	}

	if got := flags.Get(ctx, f, "svc.name", 7); got != 7 {
		t.Errorf("wrong type = %v, want default", got)
	}

	if got := flags.Get(ctx, nil, "svc.rate", 0.5); got != 0.5 {
		t.Errorf("nil flags = %v, want default", got)
	}
}

func TestNoStorage(t *testing.T) {
	t.Parallel()

	f, err := flags.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	if got := flags.Get(t.Context(), f, "svc.rate", 0.5); got != 0.5 {
		t.Errorf("got %v, want default", got)
	}

	if err = f.Set(t.Context(), "svc.rate", 1); err == nil {
		t.Error("Set without storage succeeded")
	}
}

func TestOpenBadURI(t *testing.T) {
	t.Parallel()

	for _, uri := range []string{"flags.json", "file:", "gs://bucket", "s3://b/o"} {
		if _, err := flags.Open(t.Context(), uri); err == nil {
			t.Errorf("Open(%q) succeeded", uri)
		}
	}
}

func TestSetDeleteAll(t *testing.T) {
	t.Parallel()

	f, path := open(t, "", &clock{}) // the file does not exist yet
	ctx := t.Context()

	if err := f.Set(ctx, "svc.rate", 0.05); err != nil {
		t.Fatal(err)
	}

	if err := f.Set(ctx, "svc.latency", latency{Rate: 0.1, MaxMS: 200}); err != nil {
		t.Fatal(err)
	}

	if got := flags.Get(ctx, f, "svc.rate", 0.0); got != 0.05 {
		t.Errorf("after Set: %v", got)
	}

	if err := f.Delete(ctx, "svc.rate"); err != nil {
		t.Fatal(err)
	}

	all, err := f.All(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(all) != 1 || string(all["svc.latency"]) != `{"rate":0.1,"max_ms":200}` {
		t.Errorf("All = %s", all)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	want := "{\n  \"svc.latency\": {\n    \"rate\": 0.1,\n    \"max_ms\": 200\n  }\n}\n"
	if string(b) != want {
		t.Errorf("file:\n%s\nwant:\n%s", b, want)
	}
}

func TestRefresh(t *testing.T) {
	t.Parallel()

	c := &clock{now: time.Unix(1000, 0)}
	f, path := open(t, `{"svc.rate": 0}`, c)
	ctx := context.Background()

	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(`{"svc.rate": 0.5}`)
	c.Advance(10 * time.Second)
	flags.Get(ctx, f, "svc.rate", 0.0)
	f.WaitRefresh()

	if got := flags.Get(ctx, f, "svc.rate", 0.0); got != 0 {
		t.Fatalf("re-read within the interval: %v", got)
	}

	c.Advance(10 * time.Second)
	if got := flags.Get(ctx, f, "svc.rate", 0.0); got != 0 {
		t.Fatalf("stale Get = %v, want the old value (never blocks)", got)
	}

	f.WaitRefresh()

	if got := flags.Get(ctx, f, "svc.rate", 0.0); got != 0.5 {
		t.Fatalf("after refresh = %v, want 0.5", got)
	}

	write(`not json`)
	c.Advance(time.Minute)
	flags.Get(ctx, f, "svc.rate", 0.0)
	f.WaitRefresh()

	if got := flags.Get(ctx, f, "svc.rate", 0.0); got != 0.5 {
		t.Fatalf("after a bad read = %v, want last good 0.5", got)
	}
}

func TestWideEvent(t *testing.T) {
	t.Parallel()

	f, _ := open(t, `{"kv.fault.latency": {"rate": 0.1, "max_ms": 200}}`, &clock{})

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	ctx, span := tp.Tracer("test").Start(t.Context(), "request")
	ctx = wide.NewContext(ctx, span)
	flags.Get(ctx, f, "kv.fault.latency", latency{})
	flags.Get(ctx, f, "kv.fault.error-rate", 0.0)
	span.End()

	got := map[string]string{}
	for _, kv := range rec.Ended()[0].Attributes() {
		got[string(kv.Key)] = kv.Value.String()
	}

	want := map[string]string{
		"feature_flag.kv.fault.latency":    `{"rate":0.1,"max_ms":200}`,
		"feature_flag.kv.fault.error-rate": "0",
	}

	if len(got) != len(want) || got["feature_flag.kv.fault.latency"] != want["feature_flag.kv.fault.latency"] ||
		got["feature_flag.kv.fault.error-rate"] != want["feature_flag.kv.fault.error-rate"] {
		t.Fatalf("attributes = %v, want %v", got, want)
	}
}
