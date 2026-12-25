// Package fsx replaces files atomically.
package fsx

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// tempPattern leaves out the target's name: added to a name near the
// filesystem's length limit, it would make a valid path fail.
const tempPattern = ".fsx-*.tmp"

// WriteFileAtomic makes data the content of path, with exactly mode. It is
// ReplaceFile for content already in memory.
func WriteFileAtomic(path string, data []byte, mode fs.FileMode) error {
	return ReplaceFile(path, mode, func(tmp *os.File) error {
		_, err := tmp.Write(data)
		return err
	})
}

// ReplaceFile puts the file that fill writes at path, creating or replacing
// it. A reader, or a crash, sees the old file or the new one, never part of
// one. On any error path is left as it was; fill's own error is wrapped.
//
// fill gets an empty file in path's directory, readable only by this user
// until fill returns. It may write through tmp, or have something else write
// to tmp.Name() in place, but must not close, rename or replace tmp. The file
// then gets exactly mode, whatever the umask, and is synced and renamed.
//
// path's directory must exist. A symlink at path is replaced, not followed.
//
// The guarantees are for Unix: elsewhere a rename may not be atomic, and
// Windows keeps only mode's owner-write bit.
func ReplaceFile(path string, mode fs.FileMode, fill func(tmp *os.File) error) error {
	if err := replaceFile(path, mode, fill); err != nil {
		return fmt.Errorf("fsx: replacing %s: %w", path, err)
	}
	return nil
}

func replaceFile(path string, mode fs.FileMode, fill func(tmp *os.File) error) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return err
	}
	renamed := false
	// Deferred, so that a panic in fill cleans up too.
	defer func() {
		if !renamed {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	if err := fill(tmp); err != nil {
		return err
	}
	// After fill, so that a read-only mode doesn't stop it writing by name.
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	renamed = true
	syncDir(dir)
	return nil
}

// syncDir makes a rename in dir survive a crash. It is best effort: the file
// is already in place and whole, so a failure isn't the caller's.
func syncDir(dir string) {
	d, err := os.Open(dir) // #nosec G304 -- the directory of the caller's own path
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
