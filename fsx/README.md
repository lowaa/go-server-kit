# fsx

Replaces a file atomically: a reader, or a crash, sees the old file or the new
one, never part of one. Standard library only.

```sh
go get github.com/lowaa/go-server-kit
```

```go
err := fsx.WriteFileAtomic(path, data, 0o644)
```

`ReplaceFile` is the same for a caller that fills the file itself: to stream
into it, to have something else write it by name, or to give up at the last
moment.

```go
err := fsx.ReplaceFile(path, 0o600, func(tmp *os.File) error {
	_, err := db.ExecContext(ctx, "VACUUM INTO ?", tmp.Name())
	return err
})
```

- The content goes to a temp file with a unique name, `.fsx-*.tmp`, in the
  same directory. It is 0600 until `fill` returns, then gets exactly the mode
  asked for, whatever the umask. A replaced file's own mode and owner aren't
  kept.
- The temp file is synced before the rename, and the directory after it. The
  directory's sync is best effort: when it fails the new file is in place and
  whole, so that isn't an error.
- On any error the path is left as it was and the temp file is removed, also
  when `fill` panics. `errors.Is` finds `fill`'s own error. A process killed
  part way can leave a temp file behind.
- `fill` must write in place: it must not close, rename or replace `tmp`.
- The directory must exist, and the user must be able to create files in it.
- **A symlink at the path is replaced, not followed.** To write through one,
  resolve it first (`filepath.EvalSymlinks`).
- These guarantees are for Unix. Go doesn't promise an atomic rename elsewhere,
  and Windows keeps only the mode's owner-write bit.
- Concurrent writers of one path all succeed, and the last rename wins. There
  is no lock: a `fill` that checks the original hasn't changed only narrows the
  window. The sync comes after `fill` returns and can be slow, so call
  `tmp.Sync()` before such a check to keep the window small.

## Tests

This library's tests are plain Go and need no Docker: `go test ./fsx/...` from the repo root. The repo's `./test.sh` runs them with everything else, including lint. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
