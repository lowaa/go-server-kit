package fsx_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/fsx"
)

func requireFile(t *testing.T, path, content string, mode fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.Equal(t, mode, info.Mode())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, string(got))
}

// requireOnly fails if dir holds anything but names, a temp file included.
func requireOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	got := []string{}
	for _, e := range entries {
		got = append(got, e.Name())
	}
	require.ElementsMatch(t, names, got)
}

// original is a file "f", alone in its directory, for a test to replace.
func original(t *testing.T) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "f")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
	return dir, path
}

func TestWriteFileAtomicCreatesWithExactMode(t *testing.T) {
	// 0666 and 0777 are modes any usual umask would cut down; 0400 can't be
	// opened for writing once set.
	for _, mode := range []fs.FileMode{0o400, 0o600, 0o644, 0o666, 0o777} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "f")
			require.NoError(t, fsx.WriteFileAtomic(path, []byte("new"), mode))
			requireFile(t, path, "new", mode)
			requireOnly(t, dir, "f")
		})
	}
}

func TestWriteFileAtomicReplaces(t *testing.T) {
	dir, path := original(t)
	old, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = old.Close() }()

	require.NoError(t, fsx.WriteFileAtomic(path, []byte("new"), 0o640))
	requireFile(t, path, "new", 0o640)
	requireOnly(t, dir, "f")

	// A reader that had the file open still has the whole old one.
	var got bytes.Buffer
	_, err = got.ReadFrom(old)
	require.NoError(t, err)
	require.Equal(t, "original", got.String())
}

func TestWriteFileAtomicTakesTheLongestName(t *testing.T) {
	path := filepath.Join(t.TempDir(), strings.Repeat("n", 255))
	require.NoError(t, fsx.WriteFileAtomic(path, []byte("new"), 0o600))
	requireFile(t, path, "new", 0o600)
}

func TestWriteFileAtomicTakesABareName(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, fsx.WriteFileAtomic("f", []byte("new"), 0o600))
	requireFile(t, filepath.Join(dir, "f"), "new", 0o600)
	requireOnly(t, dir, "f")
}

func TestWriteFileAtomicReplacesASymlink(t *testing.T) {
	dir, target := original(t)
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(target, link))

	require.NoError(t, fsx.WriteFileAtomic(link, []byte("new"), 0o600))
	requireFile(t, link, "new", 0o600)
	requireFile(t, target, "original", 0o600)
}

func TestWriteFileAtomicNeedsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	err := fsx.WriteFileAtomic(filepath.Join(dir, "missing", "f"), []byte("new"), 0o600)
	require.ErrorIs(t, err, fs.ErrNotExist)
	requireOnly(t, dir)
}

func TestWriteFileAtomicFailedRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "d")
	require.NoError(t, os.Mkdir(path, 0o700))

	require.Error(t, fsx.WriteFileAtomic(path, []byte("new"), 0o600))
	requireOnly(t, dir, "d")
	require.DirExists(t, path)
}

func TestWriteFileAtomicUnsyncableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any directory")
	}
	dir, path := original(t)
	// Entries can be made and renamed, but the directory can't be opened.
	require.NoError(t, os.Chmod(dir, 0o300))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	require.NoError(t, fsx.WriteFileAtomic(path, []byte("new"), 0o600))
	requireFile(t, path, "new", 0o600)
}

func TestReplaceFileTempFile(t *testing.T) {
	dir, path := original(t)
	require.NoError(t, fsx.ReplaceFile(path, 0o444, func(tmp *os.File) error {
		assert.Equal(t, dir, filepath.Dir(tmp.Name()))
		assert.True(t, strings.HasPrefix(filepath.Base(tmp.Name()), "."))
		info, err := tmp.Stat()
		if err != nil {
			return err
		}
		assert.Equal(t, fs.FileMode(0o600), info.Mode())
		assert.Zero(t, info.Size())
		requireFile(t, path, "original", 0o600)
		// By name, as SQLite's VACUUM INTO does.
		return os.WriteFile(tmp.Name(), []byte("by name"), 0o600)
	}))
	requireFile(t, path, "by name", 0o444)
	requireOnly(t, dir, "f")
}

func TestReplaceFileFillFails(t *testing.T) {
	dir, path := original(t)
	errFill := errors.New("changed meanwhile")
	var held *os.File
	err := fsx.ReplaceFile(path, 0o644, func(tmp *os.File) error {
		held = tmp
		_, err := tmp.WriteString("half")
		return errors.Join(err, errFill)
	})
	require.ErrorIs(t, err, errFill)
	require.ErrorIs(t, held.Close(), os.ErrClosed, "the temp file was left open")
	requireFile(t, path, "original", 0o600)
	requireOnly(t, dir, "f")
}

func TestReplaceFileFillPanics(t *testing.T) {
	dir, path := original(t)
	var held *os.File
	require.PanicsWithValue(t, "boom", func() {
		_ = fsx.ReplaceFile(path, 0o644, func(tmp *os.File) error {
			held = tmp
			panic("boom")
		})
	})
	require.ErrorIs(t, held.Close(), os.ErrClosed, "the temp file was left open")
	requireFile(t, path, "original", 0o600)
	requireOnly(t, dir, "f")
}

func TestReplaceFileFillCloses(t *testing.T) {
	dir, path := original(t)
	err := fsx.ReplaceFile(path, 0o644, func(tmp *os.File) error { return tmp.Close() })
	require.ErrorIs(t, err, os.ErrClosed)
	requireFile(t, path, "original", 0o600)
	requireOnly(t, dir, "f")
}

func TestReplaceFileConcurrentWriters(t *testing.T) {
	dir, path := original(t)
	const writers = 16
	contents := make([]string, writers)
	errs := make([]error, writers)
	// Every writer has its temp file open and half written before any goes on,
	// so a shared name would mix them.
	var halfway, done sync.WaitGroup
	halfway.Add(writers)
	for i := range writers {
		half := strings.Repeat(string(rune('a'+i)), 1000*(i+1))
		contents[i] = half + half
		done.Go(func() {
			arrive := sync.OnceFunc(halfway.Done)
			defer arrive() // a writer that fails early must not hang the rest
			errs[i] = fsx.ReplaceFile(path, 0o600, func(tmp *os.File) error {
				if _, err := tmp.WriteString(half); err != nil {
					return err
				}
				arrive()
				halfway.Wait()
				_, err := tmp.WriteString(half)
				return err
			})
		})
	}
	done.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, contents, string(got))
	requireOnly(t, dir, "f")
}
