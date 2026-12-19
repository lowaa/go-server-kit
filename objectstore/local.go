package objectstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

type Local struct {
	Store
	root *os.Root
}

// NewLocal opens an existing, dedicated directory. Close it after use.
func NewLocal(dir string) (*Local, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrBucketNotFound
	}
	if err != nil {
		return nil, err
	}
	l := &Local{root: root}
	l.store = l
	return l, nil
}

func (l *Local) Close() error { return l.root.Close() }

// Only the shard uses a hash. Hex keeps even case and Unicode variants
// distinct, and the suffix lets a key coexist with every extension of it.
func objectPath(key string) string {
	hash := sha256.Sum256([]byte(key))
	encoded := hex.EncodeToString([]byte(key))
	var p strings.Builder
	p.WriteString(hex.EncodeToString(hash[:1]))
	for len(encoded) > 240 {
		p.WriteByte('/')
		p.WriteString(encoded[:240])
		encoded = encoded[240:]
	}
	return p.String() + "/" + encoded + ".obj"
}

// Pin each directory separately. A symlink to a sibling must not turn
// one key into an alias of another, even inside the root.
func (l *Local) parent(key string, create bool) (*os.Root, string, error) {
	dir, name := path.Split(objectPath(key))
	root := l.root
	for part := range strings.SplitSeq(strings.TrimSuffix(dir, "/"), "/") {
		child, err := openDir(root, part, create)
		if root != l.root {
			_ = root.Close()
		}
		if err != nil {
			return nil, "", err
		}
		root = child
	}
	return root, name, nil
}

func openDir(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fs.ErrInvalid
	}
	return parent.OpenRoot(name)
}

func (l *Local) put(ctx context.Context, key string, body io.Reader, _ int64, _ string, exclusive bool) error {
	dir, name, err := l.parent(key, true)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	tmp := ".upload-" + rand.Text()
	f, err := dir.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Remove(tmp) }()
	_, copyErr := io.Copy(f, body)
	if err := errors.Join(copyErr, f.Close(), ctx.Err()); err != nil {
		return err
	}
	if !exclusive {
		return dir.Rename(tmp, name)
	}
	err = dir.Link(tmp, name)
	if errors.Is(err, fs.ErrExist) {
		// ErrExists lets a caller rely on a readable object. A directory or
		// symlink at the destination is an operational failure instead.
		if err := regularFile(dir, name); err != nil {
			return err
		}
		return ErrExists
	}
	return err
}

func regularFile(dir *os.Root, name string) error {
	info, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fs.ErrInvalid
	}
	return nil
}

func (l *Local) get(_ context.Context, key string) (io.ReadCloser, error) {
	dir, name, err := l.parent(key, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	if err := regularFile(dir, name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	f, err := dir.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

func (l *Local) remove(_ context.Context, key string) error {
	dir, name, err := l.parent(key, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	err = dir.Remove(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (l *Local) list(ctx context.Context, _ string, visit func(Object) error) error {
	return l.walk(ctx, ".", visit)
}

// Read bounded batches even when many objects land in a single shard.
func (l *Local) walk(ctx context.Context, dir string, visit func(Object) error) error {
	d, err := l.root.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	for {
		entries, err := d.ReadDir(128)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			p := path.Join(dir, entry.Name())
			if err := l.visitEntry(ctx, p, entry, visit); err != nil {
				return err
			}
		}
	}
}

func (l *Local) visitEntry(ctx context.Context, p string, entry fs.DirEntry, visit func(Object) error) error {
	if entry.IsDir() {
		return l.walk(ctx, p, visit)
	}
	if !entry.Type().IsRegular() || !strings.HasSuffix(p, ".obj") {
		return nil
	}
	_, encoded, _ := strings.Cut(p, "/")
	raw, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSuffix(encoded, ".obj"), "/", ""))
	if err != nil || objectPath(string(raw)) != p {
		return nil
	}
	info, err := entry.Info()
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return visit(Object{Key: string(raw), LastModified: info.ModTime()})
}
