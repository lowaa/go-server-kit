// Package rpctest helps test what is built on rpc. NewClient calls a server
// in the same process. CheckAccess and CheckBrowser prove, from an app's own
// tests, that each of its methods refuses the callers it should.
package rpctest

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/web/rpc"
)

// NewClient calls server in the same process, each call with header, by
// which its caller is known. Rules, validation and errors are the server's
// own; what belongs to HTTP isn't there: message sizes, read and write
// deadlines, JSON, and unknown fields. Serve Mount's handler with
// net/http/httptest to test those.
func NewClient(t testing.TB, server *rpc.Server, errs *rpc.Errors, header http.Header) *connect.Client {
	t.Helper()
	client, err := rpc.NewClient(&rpc.ClientConfig{Transport: connectinprocess.New(server.Connect()), Errors: errs,
		Interceptors: []connect.ClientInterceptor{with(header)}})
	require.NoError(t, err)
	return client
}

// with sends header with every call.
func with(header http.Header) connect.ClientInterceptor {
	return func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			if info, ok := connect.CallInfoForClientContext(ctx); ok {
				for _, name := range slices.Sorted(maps.Keys(header)) {
					info.RequestHeader().SetValues(name, header[name])
				}
			}
			return next(ctx, spec)
		}
	}
}
