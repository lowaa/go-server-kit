package objectstore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalLayout(t *testing.T) {
	dir := t.TempDir()
	_, err := NewLocal(filepath.Join(dir, "absent"))
	require.ErrorIs(t, err, ErrBucketNotFound)
	b, err := NewLocal(dir)
	require.NoError(t, err)
	ctx := t.Context()
	k := strings.Repeat("x", 1024)
	require.NoError(t, b.PutIfAbsent(ctx, k, strings.NewReader("value"), 5))
	require.ErrorIs(t, b.PutIfAbsent(ctx, k, strings.NewReader("other"), 5), ErrExists)
	require.ErrorIs(t, b.PutIfAbsent(ctx, "failed", strings.NewReader("short"), 10), ErrSize)
	require.NoError(t, b.Close())
	b, err = NewLocal(dir)
	require.NoError(t, err)
	defer func() { _ = b.Close() }()
	require.Equal(t, "value", read(t, b, k))
	require.Equal(t, []string{k}, keys(t, b))
	var files []string
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		require.LessOrEqual(t, len(d.Name()), 255)
		if !d.IsDir() {
			files = append(files, p)
		}
		return nil
	}))
	require.Len(t, files, 1)
	require.DirExists(t, filepath.Join(dir, fmt.Sprintf("%02x", sha256.Sum256([]byte(k))[0])))
	require.NoError(t, b.Delete(ctx, k))
	require.NoError(t, b.Delete(ctx, "never"))
	require.Empty(t, keys(t, b))
}

func TestLocalSymlinks(t *testing.T) {
	ctx := t.Context()
	dir, out := t.TempDir(), t.TempDir()
	b, err := NewLocal(dir)
	require.NoError(t, err)
	defer func() { _ = b.Close() }()
	const key = "file"
	shard, leaf := filepath.Split(filepath.Join(dir, objectPath(key)))
	shard = filepath.Clean(shard)
	target := filepath.Join(out, leaf)
	require.NoError(t, os.WriteFile(target, []byte("outside"), 0o600))
	require.NoError(t, os.Symlink(out, shard))
	_, err = b.Get(ctx, key)
	require.Error(t, err)
	_, err = b.Open(ctx, key)
	require.Error(t, err)
	require.Error(t, b.PutIfAbsent(ctx, key, strings.NewReader("x"), 1))
	require.Error(t, b.Put(ctx, key, strings.NewReader("x"), 1, ""))
	require.Error(t, b.Delete(ctx, key))
	require.Empty(t, keys(t, b))
	require.NoError(t, os.Remove(shard))
	require.NoError(t, os.Mkdir(shard, 0o700))
	require.NoError(t, os.Symlink(target, filepath.Join(shard, leaf)))
	_, err = b.Get(ctx, key)
	require.Error(t, err)
	_, err = b.Open(ctx, key)
	require.Error(t, err)
	require.Empty(t, keys(t, b))
	err = b.PutIfAbsent(ctx, key, strings.NewReader("x"), 1)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrExists)
	require.NoError(t, b.Put(ctx, key, strings.NewReader("x"), 1, ""))
	require.Equal(t, "x", read(t, b, key))
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "outside", string(data))
}

func TestLocalSymlinkInsideRoot(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	b, err := NewLocal(dir)
	require.NoError(t, err)
	defer func() { _ = b.Close() }()
	const key = "file"
	require.NoError(t, b.PutIfAbsent(ctx, key, strings.NewReader("x"), 1))
	object := filepath.Join(dir, objectPath(key))
	require.NoError(t, os.Rename(object, object+".moved"))
	require.NoError(t, os.Symlink(filepath.Base(object)+".moved", object))
	_, err = b.Get(ctx, key)
	require.ErrorIs(t, err, fs.ErrInvalid)
	_, err = b.Open(ctx, key)
	require.ErrorIs(t, err, fs.ErrInvalid)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func files(t *testing.T, dir string) []string {
	t.Helper()
	var got []string
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			got = append(got, p)
		}
		return err
	}))
	return got
}

// interrupt leaves what a crash during an upload of key would: the file is
// put back where the upload had staged it, as the upload itself cleans up.
func interrupt(t *testing.T, b *Local, dir, key string) string {
	t.Helper()
	before := files(t, dir)
	var staged []string
	err := b.PutIfAbsent(t.Context(), key, readerFunc(func([]byte) (int, error) {
		for _, p := range files(t, dir) {
			if !slices.Contains(before, p) {
				staged = append(staged, p)
			}
		}
		return 0, io.ErrUnexpectedEOF
	}), 1)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Len(t, staged, 1)
	require.NoFileExists(t, staged[0])
	require.NoError(t, os.WriteFile(staged[0], []byte("partial"), 0o600))
	return staged[0]
}

type errContext struct {
	context.Context
	err func() error
}

func (c errContext) Err() error { return c.err() }

func TestLocalRemoveStaging(t *testing.T) {
	open := func(t *testing.T) (*Local, string) {
		dir := t.TempDir()
		b, err := NewLocal(dir)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, b.Close()) })
		return b, dir
	}
	t.Run("Empty", func(t *testing.T) {
		b, dir := open(t)
		require.NoError(t, b.RemoveStaging(t.Context()))
		require.Empty(t, files(t, dir))
	})
	t.Run("Interrupted", func(t *testing.T) {
		b, dir := open(t)
		// The hex of 120 bytes fills one chunk exactly, and 1024 bytes is the longest key.
		names := []string{"a", strings.Repeat("b", 120), strings.Repeat("c", 121), strings.Repeat("d", 1024)}
		for _, k := range names {
			interrupt(t, b, dir, k)
			interrupt(t, b, dir, k)
			require.NoError(t, b.PutIfAbsent(t.Context(), k, strings.NewReader("value"), 5))
		}
		require.Len(t, files(t, dir), 3*len(names))
		require.NoError(t, b.RemoveStaging(t.Context()))
		require.Len(t, files(t, dir), len(names))
		require.ElementsMatch(t, names, keys(t, b))
		for _, k := range names {
			require.Equal(t, "value", read(t, b, k))
		}
		require.NoError(t, b.RemoveStaging(t.Context()))
	})
	t.Run("Published", func(t *testing.T) {
		// A crash between the link and the unlink leaves both names on one file.
		b, dir := open(t)
		staged := interrupt(t, b, dir, "a")
		require.NoError(t, b.PutIfAbsent(t.Context(), "a", strings.NewReader("value"), 5))
		require.NoError(t, os.Remove(staged))
		require.NoError(t, os.Link(filepath.Join(dir, objectPath("a")), staged))
		require.NoError(t, b.RemoveStaging(t.Context()))
		require.NoFileExists(t, staged)
		require.Equal(t, "value", read(t, b, "a"))
	})
	t.Run("Foreign", func(t *testing.T) {
		b, dir := open(t)
		name := stagingPrefix + strings.Repeat("A", 26)
		chunk := strings.Repeat("ab", chunkLen/2)
		for _, p := range []string{
			name,
			"zz/" + name,
			"AB/" + name,
			"abc/" + name,
			"backup/ab/" + name,
			"ab/cd/" + name,
			"ab/" + chunk + "/cd/" + name,
			"ab/" + chunk[1:] + "/" + name,
			"ab/" + strings.Repeat("z", chunkLen) + "/" + name,
			"ab/" + strings.Repeat(chunk+"/", 9) + name, // The longest key has 8.
			"ab/x" + name,
			"ab/" + name[1:],
			"ab/" + name[:len(name)-1],
			"ab/" + name + ".obj",
			"ab/" + strings.ToLower(name),
			"ab/" + stagingPrefix + "notes",
			"ab/notes.txt",
		} {
			p = filepath.Join(dir, p)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
			require.NoError(t, os.WriteFile(p, nil, 0o600))
		}
		require.NoError(t, os.Mkdir(filepath.Join(dir, "ab", name), 0o700))
		before := files(t, dir)
		require.NoError(t, b.RemoveStaging(t.Context()))
		require.Equal(t, before, files(t, dir))
		require.DirExists(t, filepath.Join(dir, "ab", name))
	})
	t.Run("Symlinks", func(t *testing.T) {
		b, dir := open(t)
		out := t.TempDir()
		name := stagingPrefix + strings.Repeat("A", 26)
		target := filepath.Join(out, name)
		require.NoError(t, os.WriteFile(target, nil, 0o600))
		inside := filepath.Join(dir, "elsewhere")
		require.NoError(t, os.Mkdir(inside, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(inside, name), nil, 0o600))
		require.NoError(t, os.Mkdir(filepath.Join(dir, "ab"), 0o700))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, "ab", name)))
		require.NoError(t, os.Symlink(out, filepath.Join(dir, "cd")))
		require.NoError(t, os.Symlink("elsewhere", filepath.Join(dir, "ef")))
		before := files(t, dir)
		require.NoError(t, b.RemoveStaging(t.Context()))
		require.Equal(t, before, files(t, dir))
		require.FileExists(t, target)
	})
	t.Run("Cancel", func(t *testing.T) {
		b, dir := open(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, b.RemoveStaging(ctx), context.Canceled)
		staged := interrupt(t, b, dir, "a")
		require.ErrorIs(t, b.RemoveStaging(ctx), context.Canceled)
		require.FileExists(t, staged)
	})
	t.Run("CancelBetweenRemovals", func(t *testing.T) {
		b, dir := open(t)
		for range 3 {
			interrupt(t, b, dir, "a")
		}
		ctx := errContext{t.Context(), func() error {
			if len(files(t, dir)) < 3 {
				return context.Canceled
			}
			return nil
		}}
		require.ErrorIs(t, b.RemoveStaging(ctx), context.Canceled)
		require.Len(t, files(t, dir), 2)
	})
	t.Run("Failure", func(t *testing.T) {
		b, err := NewLocal(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, b.Close())
		require.ErrorIs(t, b.RemoveStaging(t.Context()), os.ErrClosed)
	})
}
