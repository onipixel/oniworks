package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Local is a local-disk storage driver.
type Local struct {
	root    string // absolute path to the storage root
	baseURL string // public base URL, e.g. "https://example.com/storage"
}

// NewLocal creates a local disk driver.
//
//	disk := storage.NewLocal("/var/app/storage", "https://example.com/storage")
func NewLocal(root, baseURL string) (*Local, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	return &Local{root: abs, baseURL: strings.TrimRight(baseURL, "/")}, nil
}

// abs resolves a caller-supplied key to an absolute path inside the storage
// root, returning an error if the key would escape it. The leading-slash + Clean
// step neutralizes "../" on POSIX, and ToSlash normalizes Windows separators;
// the filepath.Rel containment check is the cross-platform backstop that also
// rejects absolute/volume-qualified (e.g. "C:\…", "\\host\share") inputs.
func (l *Local) abs(path string) (string, error) {
	clean := filepath.Clean("/" + filepath.ToSlash(path))
	joined := filepath.Join(l.root, clean)
	rel, err := filepath.Rel(l.root, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("storage/local: path %q escapes the storage root", path)
	}
	return joined, nil
}

func (l *Local) Put(_ context.Context, path string, r io.Reader, _ ...PutOptions) error {
	dst, err := l.abs(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("storage/local: mkdir: %w", err)
	}
	// Write to a temp file in the same directory, then rename into place, so a
	// crash mid-write never leaves a corrupt partial file at the destination.
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".oniworks-put-*")
	if err != nil {
		return fmt.Errorf("storage/local: create temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := io.Copy(tmp, r); err != nil {
		cleanup()
		return fmt.Errorf("storage/local: write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("storage/local: close temp: %w", err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("storage/local: rename into place: %w", err)
	}
	return nil
}

func (l *Local) Get(_ context.Context, path string) (io.ReadCloser, error) {
	p, err := l.abs(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("storage/local: open %q: %w", path, err)
	}
	return f, nil
}

func (l *Local) Delete(_ context.Context, path string) error {
	p, err := l.abs(path)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (l *Local) Exists(_ context.Context, path string) (bool, error) {
	p, err := l.abs(path)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// URL returns the public URL for p, cleaned like abs (so ".." cannot climb
// out of the base path) and percent-encoded ('#', '?', ' ' and '+' are safe).
func (l *Local) URL(p string) string {
	return l.baseURL + escapeKey(path.Clean("/"+filepath.ToSlash(p)))
}

// ErrSignedURLUnsupported is returned by drivers that cannot produce
// pre-signed URLs.
var ErrSignedURLUnsupported = errors.New("storage: signed URLs are not supported by this driver")

// SignedURL is not supported for local disk. It returns
// ErrSignedURLUnsupported rather than silently handing back a permanent,
// unsigned URL that callers would mistakenly treat as access-controlled.
func (l *Local) SignedURL(_ context.Context, _ string, _ time.Duration) (string, error) {
	return "", fmt.Errorf("storage/local: %w", ErrSignedURLUnsupported)
}

func (l *Local) List(_ context.Context, prefix string) ([]string, error) {
	root, err := l.abs(prefix)
	if err != nil {
		return nil, err
	}
	var keys []string
	werr := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(l.root, p)
		keys = append(keys, filepath.ToSlash(rel))
		return nil
	})
	return keys, werr
}

func (l *Local) Size(_ context.Context, path string) (int64, error) {
	p, err := l.abs(path)
	if err != nil {
		return 0, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

func (l *Local) Copy(ctx context.Context, src, dst string) error {
	r, err := l.Get(ctx, src)
	if err != nil {
		return err
	}
	defer r.Close()
	return l.Put(ctx, dst, r)
}

func (l *Local) Move(ctx context.Context, src, dst string) error {
	srcAbs, err := l.abs(src)
	if err != nil {
		return err
	}
	dstAbs, err := l.abs(dst)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstAbs), 0o755); err != nil {
		return fmt.Errorf("storage/local: mkdir: %w", err)
	}
	// Fast path: an atomic rename. Fall back to copy+delete only if rename
	// fails (e.g. across filesystems/devices).
	if err := os.Rename(srcAbs, dstAbs); err == nil {
		return nil
	}
	if err := l.Copy(ctx, src, dst); err != nil {
		return err
	}
	return l.Delete(ctx, src)
}
