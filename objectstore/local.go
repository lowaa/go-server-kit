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
	"regexp"
	"strconv"
	"strings"
)

const (
	chunkLen = 240
	// The last chunk is in the file name, so only the ones before it are directories.
	maxChunkDirs  = (2*maxKeyLen - 1) / chunkLen
	stagingPrefix = ".upload-"
)

// The whole path has to be one put could have staged at, so that a file
// someone else left in the directory never matches. rand.Text returns
// base32 text of at least 26 characters, and may return more in future.
var stagingPath = regexp.MustCompile(`^[0-9a-f]{2}(/[0-9a-f]{` + strconv.Itoa(chunkLen) + `})*/` +
	regexp.QuoteMeta(stagingPrefix) + `[A-Z2-7]{26,}$`)

// The depth is checked here because the pattern can't hold it: regexp
// limits nested repeats to 1000 in total.
func isStaging(p string) bool {
	return strings.Count(p, "/") <= 1+maxChunkDirs && stagingPath.MatchString(p)
}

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
	for len(encoded) > chunkLen {
		p.WriteByte('/')
		p.WriteString(encoded[:chunkLen])
		encoded = encoded[chunkLen:]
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
	tmp := stagingPrefix + rand.Text()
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
	return l.openFile(key)
}

func (l *Local) open(_ context.Context, key string) (content, int64, error) {
	f, err := l.openFile(key)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

func (l *Local) openFile(key string) (*os.File, error) {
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
	return l.walk(ctx, ".", func(p string, entry fs.DirEntry) error {
		return visitObject(p, entry, visit)
	})
}

// RemoveStaging removes the staging files that interrupted uploads left
// behind, which List and Delete don't see. Finished objects, symlinks and
// files the store didn't make are left alone.
//
// The caller must guarantee that no upload to the directory is running, in
// this process or another, for example by holding an exclusive lock at
// start-up. The staging file of a running upload looks the same as an
// abandoned one, and removing it makes that upload fail.
func (l *Local) RemoveStaging(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Removing entries from a directory while reading it can make some
	// filesystems skip others, so find them all first.
	var staged []string
	err := l.walk(ctx, ".", func(p string, entry fs.DirEntry) error {
		if entry.Type().IsRegular() && isStaging(p) {
			staged = append(staged, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range staged {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := l.root.Remove(p); err != nil {
			return err
		}
	}
	return nil
}

// Read bounded batches even when many objects land in a single shard.
func (l *Local) walk(ctx context.Context, dir string, visit func(string, fs.DirEntry) error) error {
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
			if entry.IsDir() {
				err = l.walk(ctx, p, visit)
			} else {
				err = visit(p, entry)
			}
			if err != nil {
				return err
			}
		}
	}
}

func visitObject(p string, entry fs.DirEntry, visit func(Object) error) error {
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
