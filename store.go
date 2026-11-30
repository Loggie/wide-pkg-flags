package flags

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"cloud.google.com/go/storage"
)

// Writes replace the file by rename, so mount its directory (not the file) into containers.
type fileStore struct{ path string }

func (s fileStore) read(context.Context) ([]byte, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	return b, err
}

func (s fileStore) write(_ context.Context, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(s.path), "."+filepath.Base(s.path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	if _, err = tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}

	if err = tmp.Close(); err != nil {
		return err
	}

	if err = os.Chmod(tmp.Name(), 0o644); err != nil { //nolint:gosec // flags are not secret
		return err
	}

	return os.Rename(tmp.Name(), s.path)
}

func (fileStore) close() error { return nil }

type gcsStore struct {
	client *storage.Client
	obj    *storage.ObjectHandle
}

func newGCSStore(ctx context.Context, uri string) (*gcsStore, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("flags uri %q: %w", uri, err)
	}

	object := strings.TrimPrefix(u.Path, "/")
	if u.Host == "" || object == "" {
		return nil, fmt.Errorf("flags uri %q: want gs://bucket/object", uri)
	}

	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage client: %w", err)
	}

	return &gcsStore{client: client, obj: client.Bucket(u.Host).Object(object)}, nil
}

func (s *gcsStore) read(ctx context.Context) ([]byte, error) {
	r, err := s.obj.NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}
	defer r.Close()

	return io.ReadAll(r)
}

func (s *gcsStore) write(ctx context.Context, b []byte) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // aborts the upload if Write fails

	w := s.obj.NewWriter(ctx)
	w.ContentType = "application/json"
	w.CacheControl = "no-store"

	if _, err := w.Write(b); err != nil {
		return err
	}

	return w.Close()
}

func (s *gcsStore) close() error { return s.client.Close() }
