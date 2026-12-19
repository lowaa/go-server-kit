package objectstore

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	require.Error(t, b.PutIfAbsent(ctx, key, strings.NewReader("x"), 1))
	require.Error(t, b.Put(ctx, key, strings.NewReader("x"), 1, ""))
	require.Error(t, b.Delete(ctx, key))
	require.Empty(t, keys(t, b))
	require.NoError(t, os.Remove(shard))
	require.NoError(t, os.Mkdir(shard, 0o700))
	require.NoError(t, os.Symlink(target, filepath.Join(shard, leaf)))
	_, err = b.Get(ctx, key)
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
