// Package objectstore provides streaming object storage on a local filesystem or an S3-compatible service.
package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	ErrExists         = errors.New("objectstore: object already exists")
	ErrNotFound       = errors.New("objectstore: object not found")
	ErrBucketNotFound = errors.New("objectstore: bucket not found")
	ErrInvalidKey     = errors.New("objectstore: invalid key")
	ErrSize           = errors.New("objectstore: incorrect object size")
)

// Bucket exposes only write-once uploads and reads. Callers close successful Gets.
type Bucket interface {
	PutIfAbsent(ctx context.Context, key string, body io.Reader, size int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
}

// Opener reads from any position without reading what comes before it. The
// reader suits http.ServeContent. As with Get, callers close it, and the
// context must outlive it. It isn't safe for concurrent use.
//
// Seeking past the end is allowed, and reading there returns io.EOF, as does
// any read of an empty object.
type Opener interface {
	Open(ctx context.Context, key string) (io.ReadSeekCloser, error)
}

// Writer can replace an existing object.
type Writer interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
}

type Deleter interface {
	Delete(ctx context.Context, key string) error
}

type Object struct {
	Key          string
	LastModified time.Time
}

type Lister interface {
	List(ctx context.Context, visit func(Object) error) error
}

type backend interface {
	put(context.Context, string, io.Reader, int64, string, bool) error
	get(context.Context, string) (io.ReadCloser, error)
	open(context.Context, string) (content, int64, error)
	remove(context.Context, string) error
	list(context.Context, string, func(Object) error) error
}

// content is only asked for bytes within the size that open returned.
type content interface {
	io.ReaderAt
	io.Closer
}

// View works with keys relative to its scope. It cannot change scope.
type View struct{ *scope }

type scope struct {
	store  backend
	prefix string
}

// Store accesses the entire bucket. Only give it to trusted code.
type Store struct{ scope }

// ForTenant scopes every operation to the canonical UUID followed by a slash.
func (s *Store) ForTenant(id uuid.UUID) *View {
	return &View{&scope{store: s.store, prefix: id.String() + "/"}}
}

const maxKeyLen = 1024

func validKey(key string) bool {
	return len(key) <= maxKeyLen && key != "." && fs.ValidPath(key) && !strings.ContainsAny(key, "\\\x00")
}

func (v *scope) PutIfAbsent(ctx context.Context, key string, body io.Reader, size int64) error {
	return v.upload(ctx, key, body, size, "application/octet-stream", true)
}

func (v *scope) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	return v.upload(ctx, key, body, size, contentType, false)
}

func (v *scope) upload(ctx context.Context, key string, body io.Reader, size int64, contentType string, exclusive bool) error {
	if !validKey(v.prefix + key) {
		return ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if size < 0 || body == nil {
		return ErrSize
	}
	r := &uploadReader{ctx: ctx, body: body, left: size}
	if size == 0 {
		if err := r.finish(); err != nil {
			return err
		}
	}
	err := v.store.put(ctx, v.prefix+key, r, size, contentType, exclusive)
	if err == nil {
		return nil
	}
	// The service saw a short body, and its complaint about that can arrive
	// before the reason the body was short.
	cause := r.failure()
	if cause == nil {
		// Cancelling closes the connection even while the source blocks, so
		// the reader may have nothing to report.
		cause = ctx.Err()
	}
	if cause != nil && !errors.Is(err, cause) {
		return fmt.Errorf("%w: %w", cause, err)
	}
	return err
}

func (v *scope) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if !validKey(v.prefix + key) {
		return nil, ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := v.store.get(ctx, v.prefix+key)
	if err != nil {
		return nil, err
	}
	return &reader{ReadCloser: r, ctx: ctx}, nil
}

func (v *scope) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	if !validKey(v.prefix + key) {
		return nil, ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c, size, err := v.store.open(ctx, v.prefix+key)
	if err != nil {
		return nil, err
	}
	section := io.NewSectionReader(c, 0, size)
	return &seekReader{reader: reader{ReadCloser: sectionCloser{section, c}, ctx: ctx}, Seeker: section}, nil
}

func (v *scope) Delete(ctx context.Context, key string) error {
	if !validKey(v.prefix + key) {
		return ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return v.store.remove(ctx, v.prefix+key)
}

// List visits objects in unspecified order until visit returns an error.
func (v *scope) List(ctx context.Context, visit func(Object) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return v.store.list(ctx, v.prefix, func(obj Object) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		key, ok := strings.CutPrefix(obj.Key, v.prefix)
		if !ok || !validKey(obj.Key) {
			return nil
		}
		obj.Key = key
		return visit(obj)
	})
}

type reader struct {
	io.ReadCloser
	ctx context.Context
}

func (r *reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadCloser.Read(p)
}

type sectionCloser struct {
	io.Reader
	io.Closer
}

type seekReader struct {
	reader
	io.Seeker
}

// Withhold the final bytes until EOF. An HTTP server may commit as soon
// as it receives Content-Length, before the transport reads a source error.
type uploadReader struct {
	ctx  context.Context
	body io.Reader
	left int64

	// An HTTP client can answer while it is still reading the body, so the
	// upload may ask for failed during a Read.
	mu     sync.Mutex
	failed error
}

// failure is why the upload's bytes ended early, nil if they didn't.
func (r *uploadReader) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
}

func (r *uploadReader) Read(p []byte) (int, error) {
	n, err := r.read(p)
	if err != nil && err != io.EOF {
		r.mu.Lock()
		r.failed = err
		r.mu.Unlock()
	}
	return n, err
}

func (r *uploadReader) read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.left == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.body.Read(p)
	r.left -= int64(n)
	if err != nil && err != io.EOF {
		return 0, err
	}
	if err == io.EOF && r.left != 0 {
		return 0, ErrSize
	}
	if r.left == 0 && err == nil {
		if err := r.finish(); err != nil {
			return 0, err
		}
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return n, err
}

func (r *uploadReader) finish() error {
	var extra [1]byte
	n, err := io.ReadFull(r.body, extra[:])
	if n != 0 {
		return ErrSize
	}
	if err != io.EOF {
		return err
	}
	return r.ctx.Err()
}
