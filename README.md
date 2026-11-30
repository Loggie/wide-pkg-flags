# wide-pkg-flags

Runtime feature flags stored as one flat JSON object in Cloud Storage or a local file.

```json
{
  "kv.fault.error-rate": 0.05,
  "kv.fault.latency": { "rate": 0.1, "max_ms": 200 }
}
```

```go
f, err := flags.Open(ctx, os.Getenv("FLAGS_URI")) // gs://bucket/flags.json, file:flags.json, or "" for defaults only
if err != nil {
	return err
}
defer f.Close()

rate := flags.Get(ctx, f, "kv.fault.error-rate", 0.0) // default when missing or of another type
lat := flags.Get(ctx, f, "kv.fault.latency", Latency{})

err = f.Set(ctx, "kv.fault.error-rate", 0.5)
err = f.Delete(ctx, "kv.fault.error-rate")
all, err := f.All(ctx)
```

- `Get` never blocks on storage. Values older than 15s (`WithRefreshInterval`) trigger one background re-read. A
  failed read keeps the last good values.
- `Get` records the value used on the request's [go-wide](https://github.com/loggie/go-wide) event as
  `feature_flag.<key>`.
- Last write wins; use bucket object versioning for history.
- `file:` writes replace the file by rename: in containers, mount the directory, not the file.
