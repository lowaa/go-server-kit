package objectstore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestLocal(t *testing.T) {
	b, err := NewLocal(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	t.Run("Conformance", func(t *testing.T) { conformance(t, &b.Store) })
}

func read(t *testing.T, b Bucket, key string) string {
	t.Helper()
	r, err := b.Get(t.Context(), key)
	require.NoError(t, err)
	data, err := io.ReadAll(r)
	require.NoError(t, r.Close())
	require.NoError(t, err)
	return string(data)
}

func keys(t *testing.T, b Lister) []string {
	t.Helper()
	var got []string
	require.NoError(t, b.List(t.Context(), func(o Object) error {
		require.False(t, o.LastModified.IsZero())
		got = append(got, o.Key)
		return nil
	}))
	return got
}

func conformance(t *testing.T, b *Store) {
	t.Run("ExactKeys", func(t *testing.T) {
		ctx := t.Context()
		segment := strings.Repeat("x", 204)
		names := []string{
			"a", "a/b", "A", "v1/x%2Fy+ z#?&", "v2/x%2Fy+ z#?&", "café/文",
			strings.Repeat(segment+"/", 4) + segment,
		}
		for i, k := range names {
			val := fmt.Sprint(i)
			require.NoError(t, b.PutIfAbsent(ctx, k, strings.NewReader(val), 1), k)
			require.ErrorIs(t, b.PutIfAbsent(ctx, k, strings.NewReader("new"), 3), ErrExists)
		}
		require.ElementsMatch(t, names, keys(t, b))
		for i, k := range names {
			require.Equal(t, fmt.Sprint(i), read(t, b, k))
		}
		require.NoError(t, b.PutIfAbsent(ctx, "empty", strings.NewReader(""), 0))
		require.Empty(t, read(t, b, "empty"))
	})
	t.Run("Streaming", func(t *testing.T) { streaming(t, b) })
	t.Run("Open", func(t *testing.T) { seeking(t, b) })
	t.Run("Publication", func(t *testing.T) { publication(t, b) })
	t.Run("InvalidKeys", func(t *testing.T) { invalidKeys(t, b) })
	t.Run("Pagination", func(t *testing.T) { pagination(t, b) })
	t.Run("Concurrent", func(t *testing.T) {
		const n = 12
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]error, n)
		for i := range n {
			wg.Go(func() {
				<-start
				value := fmt.Sprint(i)
				results[i] = b.PutIfAbsent(t.Context(), "race", strings.NewReader(value), int64(len(value)))
			})
		}
		close(start)
		wg.Wait()
		var winners []string
		for i, err := range results {
			if err == nil {
				winners = append(winners, fmt.Sprint(i))
			} else {
				require.ErrorIs(t, err, ErrExists)
			}
		}
		require.Len(t, winners, 1)
		require.Equal(t, winners[0], read(t, b, "race"))
	})
	t.Run("FailedUpload", func(t *testing.T) {
		boom := errors.New("source failed")
		for _, tc := range []struct {
			name string
			body io.Reader
			size int64
			want error
		}{
			{"negative", strings.NewReader(""), -1, ErrSize},
			{"short", strings.NewReader("abc"), 4, ErrSize},
			{"long", strings.NewReader("abc"), 2, ErrSize},
			{"zero", strings.NewReader("a"), 0, ErrSize},
			{"failure", io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(boom)), 3, boom},
			{"late", io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(boom)), 2, boom},
		} {
			t.Run(tc.name, func(t *testing.T) {
				require.ErrorIs(t, b.PutIfAbsent(t.Context(), tc.name, tc.body, tc.size), tc.want)
				_, err := b.Get(t.Context(), tc.name)
				require.ErrorIs(t, err, ErrNotFound)
			})
		}
	})
	t.Run("Tenants", func(t *testing.T) {
		ctx := t.Context()
		id := uuid.New()
		a, c := b.ForTenant(id), b.ForTenant(uuid.New())
		const k = "v1/file"
		require.NoError(t, a.PutIfAbsent(ctx, k, strings.NewReader("a"), 1))
		_, err := c.Get(ctx, k)
		require.ErrorIs(t, err, ErrNotFound)
		require.NoError(t, c.PutIfAbsent(ctx, k, strings.NewReader("b"), 1))
		require.NoError(t, a.Put(ctx, k, strings.NewReader("new"), 3, "text/plain"))
		require.Equal(t, "new", read(t, b, id.String()+"/"+k))
		require.Equal(t, "b", read(t, c, k))
		require.Equal(t, []string{k}, keys(t, a))
		require.NoError(t, a.Delete(ctx, k))
		require.NoError(t, a.Delete(ctx, k))
		require.Empty(t, keys(t, a))
		require.Equal(t, "b", read(t, c, k))
	})
	t.Run("Cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := b.Get(ctx, "a")
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, b.PutIfAbsent(ctx, "cancel", strings.NewReader(""), 0), context.Canceled)
		require.ErrorIs(t, b.Delete(ctx, "a"), context.Canceled)
		require.ErrorIs(t, b.List(ctx, nil), context.Canceled)
	})
}

func pagination(t *testing.T, b *Store) {
	v := b.ForTenant(uuid.New())
	expected := make(map[string]bool)
	var wg sync.WaitGroup
	for i := range 1005 {
		k := fmt.Sprintf("pages/%04d", i)
		expected[k] = true
	}
	for j := range 8 {
		wg.Go(func() {
			for i := j; i < 1005; i += 8 {
				k := fmt.Sprintf("pages/%04d", i)
				if err := v.PutIfAbsent(t.Context(), k, strings.NewReader("x"), 1); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	for _, key := range keys(t, v) {
		require.True(t, expected[key], key)
		delete(expected, key)
	}
	require.Empty(t, expected)
	stopped := errors.New("stop")
	count := 0
	err := v.List(t.Context(), func(Object) error { count++; return stopped })
	require.ErrorIs(t, err, stopped)
	require.Equal(t, 1, count)
}

func invalidKeys(t *testing.T, b *Store) {
	ctx := t.Context()
	v := b.ForTenant(uuid.New())
	for _, k := range []string{"", ".", "..", "../x", "x/../y", "x/./y", "/abs", "a//b", "a/", "x\\z", "\x00", "\xff", strings.Repeat("a", 988)} {
		require.ErrorIs(t, v.PutIfAbsent(ctx, k, strings.NewReader(""), 0), ErrInvalidKey, k)
		require.ErrorIs(t, v.Put(ctx, k, strings.NewReader(""), 0, ""), ErrInvalidKey, k)
		_, err := v.Get(ctx, k)
		require.ErrorIs(t, err, ErrInvalidKey, k)
		_, err = v.Open(ctx, k)
		require.ErrorIs(t, err, ErrInvalidKey, k)
		require.ErrorIs(t, v.Delete(ctx, k), ErrInvalidKey, k)
	}
}

type repeating byte

func (r repeating) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}
	return len(p), nil
}

func streaming(t *testing.T, b *Store) {
	const size = 20 << 20
	v := b.ForTenant(uuid.New())
	body := io.LimitReader(repeating('s'), size)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	require.NoError(t, v.PutIfAbsent(t.Context(), "large", body, size))
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(size/2), "upload buffered the object")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := v.Get(ctx, "large")
	require.NoError(t, err)
	cancel()
	_, err = r.Read(make([]byte, 1))
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, r.Close())
	runtime.ReadMemStats(&before)
	r, err = v.Get(t.Context(), "large")
	require.NoError(t, err)
	h := sha256.New()
	n, err := io.Copy(h, r)
	require.NoError(t, r.Close())
	require.NoError(t, err)
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(size/2), "download buffered the object")
	require.Equal(t, int64(size), n)
	expected := sha256.New()
	_, err = io.CopyN(expected, repeating('s'), size)
	require.NoError(t, err)
	require.Equal(t, expected.Sum(nil), h.Sum(nil))
}

func publication(t *testing.T, b *Store) {
	v := b.ForTenant(uuid.New())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, w := io.Pipe()
	defer func() { _ = w.Close() }()
	result := make(chan error, 1)
	go func() {
		err := v.PutIfAbsent(ctx, "pending", r, 4)
		_ = r.CloseWithError(err)
		result <- err
	}()
	_, err := io.WriteString(w, "ab")
	require.NoError(t, err)
	_, err = v.Get(ctx, "pending")
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, keys(t, v))
	cancel()
	_ = w.CloseWithError(context.Canceled)
	require.ErrorIs(t, <-result, context.Canceled)
	_, err = v.Get(t.Context(), "pending")
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, v.Put(t.Context(), "replace", strings.NewReader("old"), 3, "text/plain"))
	require.ErrorIs(t, v.Put(t.Context(), "replace", strings.NewReader("x"), 2, "text/plain"), ErrSize)
	require.Equal(t, "old", read(t, v, "replace"))
}

func seeking(t *testing.T, b *Store) {
	const data = "0123456789"
	ctx := t.Context()
	id := uuid.New()
	v := b.ForTenant(id)
	require.NoError(t, v.PutIfAbsent(ctx, "digits", strings.NewReader(data), int64(len(data))))
	require.NoError(t, v.PutIfAbsent(ctx, "empty", strings.NewReader(""), 0))
	open := func(t *testing.T, o Opener, key string) io.ReadSeekCloser {
		t.Helper()
		r, err := o.Open(ctx, key)
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	t.Run("Seeks", func(t *testing.T) {
		require.NoError(t, iotest.TestReader(open(t, v, "digits"), []byte(data)))
		require.NoError(t, iotest.TestReader(open(t, b, id.String()+"/digits"), []byte(data)))
	})
	t.Run("PastEnd", func(t *testing.T) {
		for key, size := range map[string]int64{"digits": int64(len(data)), "empty": 0} {
			r := open(t, v, key)
			end, err := r.Seek(0, io.SeekEnd)
			require.NoError(t, err)
			require.Equal(t, size, end)
			for _, offset := range []int64{size, size + 1, math.MaxInt64} {
				pos, err := r.Seek(offset, io.SeekStart)
				require.NoError(t, err)
				require.Equal(t, offset, pos)
				n, err := r.Read(make([]byte, 1))
				require.Zero(t, n)
				require.Equal(t, io.EOF, err)
			}
			_, err = r.Seek(-1, io.SeekStart)
			require.Error(t, err)
			_, err = r.Seek(0, io.SeekStart)
			require.NoError(t, err)
			got, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Equal(t, data[:size], string(got))
		}
	})
	t.Run("ServeContent", func(t *testing.T) {
		for _, tc := range []struct {
			key, ranges, body string
			status            int
		}{
			{"digits", "", data, http.StatusOK},
			{"digits", "bytes=7-8", "78", http.StatusPartialContent},
			{"digits", "bytes=7-", "789", http.StatusPartialContent},
			{"digits", "bytes=-2", "89", http.StatusPartialContent},
			{"digits", "bytes=10-", "", http.StatusRequestedRangeNotSatisfiable},
			{"empty", "", "", http.StatusOK},
		} {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Range", tc.ranges)
			w := httptest.NewRecorder()
			http.ServeContent(w, req, "", time.Time{}, open(t, v, tc.key))
			require.Equal(t, tc.status, w.Code, tc.ranges)
			if tc.status != http.StatusRequestedRangeNotSatisfiable {
				require.Equal(t, tc.body, w.Body.String(), tc.ranges)
			}
		}
	})
	t.Run("Missing", func(t *testing.T) {
		_, err := v.Open(ctx, "absent")
		require.ErrorIs(t, err, ErrNotFound)
		_, err = b.ForTenant(uuid.New()).Open(ctx, "digits")
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("Cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		r, err := v.Open(ctx, "digits")
		require.NoError(t, err)
		_, err = r.Read(make([]byte, 1))
		require.NoError(t, err)
		cancel()
		_, err = r.Read(make([]byte, 1))
		require.ErrorIs(t, err, context.Canceled)
		require.NoError(t, r.Close())
		_, err = v.Open(ctx, "digits")
		require.ErrorIs(t, err, context.Canceled)
	})
	t.Run("Closed", func(t *testing.T) {
		for _, started := range []bool{false, true} {
			r := open(t, v, "digits")
			if started {
				_, err := r.Read(make([]byte, 1))
				require.NoError(t, err)
			}
			require.NoError(t, r.Close())
			_, err := r.Read(make([]byte, 1))
			require.ErrorIs(t, err, fs.ErrClosed)
		}
	})
	t.Run("Replaced", func(t *testing.T) {
		require.NoError(t, v.Put(ctx, "changing", strings.NewReader("old bytes"), 9, ""))
		r := open(t, v, "changing")
		require.NoError(t, v.Put(ctx, "changing", strings.NewReader("new bytes"), 9, ""))
		_, err := r.Seek(4, io.SeekStart)
		require.NoError(t, err)
		_, err = io.ReadAll(r)
		if _, local := b.store.(*Local); local {
			require.NoError(t, err)
			_, err = r.Seek(0, io.SeekStart)
			require.NoError(t, err)
			got, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Equal(t, "old bytes", string(got))
		} else {
			require.Error(t, err)
		}
	})
}
