package objectstore

import (
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestRustFS(t *testing.T) {
	const image = "rustfs/rustfs:1.0.7@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c"
	ctx := t.Context()
	cfg := S3Config{Bucket: "objects", AccessKey: rand.Text(), SecretKey: rand.Text()}
	ctr, err := testcontainers.Run(ctx, image,
		testcontainers.WithEnv(map[string]string{
			"RUSTFS_ACCESS_KEY": cfg.AccessKey, "RUSTFS_SECRET_KEY": cfg.SecretKey, "RUSTFS_VOLUMES": "/data",
		}), testcontainers.WithExposedPorts("9000/tcp"),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/health/ready").WithPort("9000/tcp")))
	testcontainers.CleanupContainer(t, ctr)
	require.NoError(t, err)
	cfg.Endpoint, err = ctr.PortEndpoint(ctx, "9000/tcp", "http")
	require.NoError(t, err)
	b, err := NewS3(&cfg)
	require.NoError(t, err)
	require.ErrorIs(t, b.Check(ctx), ErrBucketNotFound)
	_, err = b.Get(ctx, "key")
	require.ErrorIs(t, err, ErrBucketNotFound)
	_, err = b.Open(ctx, "key")
	require.ErrorIs(t, err, ErrBucketNotFound)
	require.ErrorIs(t, b.PutIfAbsent(ctx, "key", strings.NewReader("x"), 1), ErrBucketNotFound)
	require.NoError(t, b.EnsureBucket(ctx))
	require.NoError(t, b.EnsureBucket(ctx))
	require.NoError(t, b.Check(ctx))
	cfg.SecretKey = rand.Text()
	wrong, err := NewS3(&cfg)
	require.NoError(t, err)
	err = wrong.Check(ctx)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrBucketNotFound)
	_, err = wrong.Get(ctx, "key")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)
	_, err = wrong.Open(ctx, "key")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)
	t.Run("Conformance", func(t *testing.T) { conformance(t, &b.Store) })
}

func TestS3Config(t *testing.T) {
	_, err := NewS3(&S3Config{})
	require.Error(t, err)
}

func testS3(t *testing.T, handler http.HandlerFunc) *S3 {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	b, err := NewS3(&S3Config{Endpoint: server.URL, Bucket: "objects", Region: "eu-west-1", AccessKey: rand.Text(), SecretKey: rand.Text()})
	require.NoError(t, err)
	return b
}

func TestConditionalConflict(t *testing.T) {
	for _, present := range []bool{true, false} {
		b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/objects/v1/a+b %2F", r.URL.Path)
			switch r.Method {
			case http.MethodHead:
				if !present {
					w.WriteHeader(http.StatusNotFound)
				}
			case http.MethodPut:
				assert.Equal(t, "*", r.Header.Get("If-None-Match"))
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, "<Error><Code>ConditionalRequestConflict</Code></Error>")
			default:
				t.Errorf("unexpected %s", r.Method)
			}
		})
		err := b.PutIfAbsent(t.Context(), "v1/a+b %2F", strings.NewReader("abc"), 3)
		require.Error(t, err)
		require.Equal(t, present, errors.Is(err, ErrExists), "%v", err)
	}
}

func TestAmbiguousNotFound(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusOK, ErrNotFound}, {http.StatusNotFound, ErrBucketNotFound}, {http.StatusForbidden, nil},
	} {
		b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				assert.Equal(t, "/objects", r.URL.Path)
				w.WriteHeader(tc.status)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		_, err := b.Get(t.Context(), "key")
		require.Error(t, err)
		if tc.want != nil {
			require.ErrorIs(t, err, tc.want)
		} else {
			require.NotErrorIs(t, err, ErrNotFound)
			require.NotErrorIs(t, err, ErrBucketNotFound)
		}
	}
}

func TestRegionalCreate(t *testing.T) {
	b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		assert.Equal(t, http.MethodPut, r.Method)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Contains(t, string(body), "<LocationConstraint>eu-west-1</LocationConstraint>")
	})
	require.NoError(t, b.EnsureBucket(t.Context()))
}

func openAt(t *testing.T, b *S3, offset int64) io.ReadSeekCloser {
	t.Helper()
	r, err := b.Open(t.Context(), "key")
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	_, err = r.Seek(offset, io.SeekStart)
	require.NoError(t, err)
	return r
}

func TestOpenRequests(t *testing.T) {
	const data = "0123456789"
	var requests []string
	b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.Header.Get("Range"))
		w.Header().Set("ETag", `"v1"`)
		if r.Method == http.MethodGet {
			assert.Equal(t, `"v1"`, r.Header.Get("If-Match"))
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(data))
	})
	r := openAt(t, b, 6)
	buf := make([]byte, 2)
	for _, want := range []string{"67", "89"} {
		_, err := io.ReadFull(r, buf)
		require.NoError(t, err)
		require.Equal(t, want, string(buf))
	}
	_, err := r.Read(buf)
	require.Equal(t, io.EOF, err)
	_, err = r.Seek(1, io.SeekStart)
	require.NoError(t, err)
	rest, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, data[1:], string(rest))
	require.Equal(t, []string{"HEAD ", "GET bytes=6-", "GET bytes=1-"}, requests)
}

func TestOpenBadResponses(t *testing.T) {
	for name, tc := range map[string]struct {
		get  http.HandlerFunc
		want error
	}{
		"IgnoredRange": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "0123456789")
		}, nil},
		"WrongRange": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 50-54/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "56789")
		}, nil},
		"CutShort": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 5-9/10")
			w.WriteHeader(http.StatusPartialContent)
		}, io.ErrUnexpectedEOF},
		"Deleted": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		}, ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Length", "10")
					return
				}
				tc.get(w, r)
			})
			got, err := io.ReadAll(openAt(t, b, 5))
			require.Error(t, err)
			require.Empty(t, got)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

func TestOpenUnknownSize(t *testing.T) {
	b := testS3(t, func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush()
	})
	_, err := b.Open(t.Context(), "key")
	require.Error(t, err)
}
