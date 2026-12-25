package middleware_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lowaa/go-server-kit/web/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newHandler(buf *bytes.Buffer) slog.Handler {
	return slog.NewTextHandler(buf, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}})
}

func muxWith(wrap func(http.Handler) http.Handler, h http.HandlerFunc) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /things/{id}", h)
	return wrap(mux)
}

func serve(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

func TestLoggingLogsRouteByDefault(t *testing.T) {
	var buf bytes.Buffer
	h := muxWith(func(n http.Handler) http.Handler { return middleware.Logging(n, newHandler(&buf)) },
		func(http.ResponseWriter, *http.Request) {})
	serve(h, "/things/secretid")
	serve(h, "/hidden/name")
	out := buf.String()
	assert.Contains(t, out, `route="GET /things/{id}"`)
	assert.Contains(t, out, "route=unmatched")
	assert.NotContains(t, out, "secretid")
	assert.NotContains(t, out, "hidden")
	assert.NotContains(t, out, "path=")
}

func TestLoggingWithPathsLogsPath(t *testing.T) {
	var buf bytes.Buffer
	h := muxWith(func(n http.Handler) http.Handler {
		return middleware.Logging(n, newHandler(&buf), middleware.WithPaths())
	}, func(http.ResponseWriter, *http.Request) {})
	serve(h, "/things/secretid")
	assert.Contains(t, buf.String(), "path=/things/secretid")
	assert.NotContains(t, buf.String(), "route=")
}

func TestRecoverDefaultLogsNeitherPanicValueNorPath(t *testing.T) {
	var buf bytes.Buffer
	h := muxWith(func(n http.Handler) http.Handler { return middleware.Recover(n, newHandler(&buf)) },
		func(http.ResponseWriter, *http.Request) { panic("patient-name") })
	rec := serve(h, "/things/secret-path-id")
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.JSONEq(t, `{"error":"internal server error"}`, rec.Body.String())
	out := buf.String()
	assert.NotContains(t, out, "patient-name")
	assert.NotContains(t, out, "secret-path-id")
	assert.NotContains(t, out, "err=")
	assert.Contains(t, out, "panic_type=string")
	assert.Contains(t, out, "stack_id=")
	assert.Contains(t, out, "middleware_test.go:")
	assert.Contains(t, out, `route="GET /things/{id}"`)
}

func TestRecoverWithPanicValuesAndPathsLogsTheOldLine(t *testing.T) {
	var buf bytes.Buffer
	h := muxWith(func(n http.Handler) http.Handler {
		return middleware.Recover(n, newHandler(&buf), middleware.WithPanicValues(), middleware.WithPaths())
	}, func(http.ResponseWriter, *http.Request) { panic("boom") })
	rec := serve(h, "/things/1")
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	out := buf.String()
	assert.Contains(t, out, "err=boom")
	assert.Contains(t, out, "path=/things/1")
	assert.NotContains(t, out, "panic_type=")
	assert.NotContains(t, out, "route=")
}

func TestRecoverWithPanicValuesAloneLogsRoute(t *testing.T) {
	var buf bytes.Buffer
	h := muxWith(func(n http.Handler) http.Handler {
		return middleware.Recover(n, newHandler(&buf), middleware.WithPanicValues())
	}, func(http.ResponseWriter, *http.Request) { panic("boom") })
	serve(h, "/things/777")
	assert.Contains(t, buf.String(), "err=boom")
	assert.Contains(t, buf.String(), `route="GET /things/{id}"`)
	assert.NotContains(t, buf.String(), "/things/777")
}

func TestRecoverWithPathsAloneLogsPanicSiteAndPath(t *testing.T) {
	var buf bytes.Buffer
	h := muxWith(func(n http.Handler) http.Handler {
		return middleware.Recover(n, newHandler(&buf), middleware.WithPaths())
	}, func(http.ResponseWriter, *http.Request) { panic("patient-name") })
	serve(h, "/things/777")
	assert.Contains(t, buf.String(), "panic_type=string")
	assert.Contains(t, buf.String(), "path=/things/777")
	assert.NotContains(t, buf.String(), "patient-name")
}

// The options that used to ask for today's defaults still compile, and
// change nothing.
func TestDeprecatedOptionsAreNoOps(t *testing.T) {
	var buf bytes.Buffer
	h := muxWith(func(n http.Handler) http.Handler {
		//nolint:staticcheck // the deprecated options are what is under test
		opts := []middleware.Option{middleware.WithRouteLabels(), middleware.WithPanicSites()}
		return middleware.Recover(middleware.Logging(n, newHandler(&buf), opts...), newHandler(&buf), opts...)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "panic" {
			panic("patient-name")
		}
	})
	serve(h, "/things/secretid")
	serve(h, "/things/panic")
	out := buf.String()
	assert.Contains(t, out, `msg=request method=GET route="GET /things/{id}"`)
	assert.Contains(t, out, "panic_type=string")
	assert.NotContains(t, out, "patient-name")
	assert.NotContains(t, out, "secretid")
}

func TestRecoverRepanicsErrAbortHandler(t *testing.T) {
	var buf bytes.Buffer
	h := middleware.Recover(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }), newHandler(&buf))
	rec := httptest.NewRecorder()
	assert.PanicsWithValue(t, http.ErrAbortHandler, func() { h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil)) })
	assert.Empty(t, buf.String())
}

func TestLoggingRecordsMethodAndDuration(t *testing.T) {
	var buf bytes.Buffer
	h := middleware.Logging(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), newHandler(&buf))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/p", nil))
	assert.Contains(t, buf.String(), "level=INFO msg=request method=POST")
	assert.Contains(t, buf.String(), "duration=")
}

func TestSecurityHeaders(t *testing.T) {
	var next http.HandlerFunc = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }
	for _, https := range []bool{false, true} {
		rec := httptest.NewRecorder()
		middleware.SecurityHeaders(next, https).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		res := rec.Result()
		assert.Equal(t, "default-src 'none'; frame-ancestors 'none'", res.Header.Get("Content-Security-Policy"))
		assert.Equal(t, "nosniff", res.Header.Get("X-Content-Type-Options"))
		assert.Equal(t, "no-referrer", res.Header.Get("Referrer-Policy"))
		assert.Equal(t, "same-origin", res.Header.Get("Cross-Origin-Resource-Policy"))
		assert.Equal(t, "no-store", res.Header.Get("Cache-Control"))
		if https {
			assert.Equal(t, "max-age=31536000; includeSubDomains", res.Header.Get("Strict-Transport-Security"))
		} else {
			assert.Empty(t, res.Header.Get("Strict-Transport-Security"))
		}
	}
}
