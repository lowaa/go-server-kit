package authn_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/auth/audit"
	"github.com/lowaa/go-server-kit/auth/audit/audittest"
	"github.com/lowaa/go-server-kit/auth/authn"
)

func TestCheckLinked_RefusesWhatAnotherSiteAskedFor(t *testing.T) {
	for name, tc := range map[string]struct {
		header http.Header
		admits bool
	}{
		"the app's page":            {http.Header{"Sec-Fetch-Site": {"same-origin"}}, true},
		"typed or bookmarked":       {http.Header{"Sec-Fetch-Site": {"none"}}, true},
		"a browser too old":         {nil, true},
		"a sister subdomain":        {http.Header{"Sec-Fetch-Site": {"same-site"}}, false},
		"another site":              {http.Header{"Sec-Fetch-Site": {"cross-site"}}, false},
		"a value nobody defined":    {http.Header{"Sec-Fetch-Site": {"Same-Origin, none"}}, false},
		"another site, same Origin": {http.Header{"Sec-Fetch-Site": {"cross-site"}, "Origin": {board}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			recorder, events := audittest.NewRecorder()
			guard, err := authn.NewBrowserGuard(board, func(string, string) bool { return false }, recorder)
			require.NoError(t, err)
			p := guard.CheckLinked(t.Context(), &authn.GuardedRequest{Operation: "/files/{id}", Method: http.MethodGet, Header: tc.header.Get})
			if tc.admits {
				assert.Nil(t, p)
				assert.Zero(t, events.Count(audit.CrossOriginRefused))
				return
			}
			require.NotNil(t, p)
			assert.Equal(t, http.StatusForbidden, p.Status)
			assert.Equal(t, authn.CodeCrossOrigin, p.Code)
			assert.Equal(t, 1, events.Count(audit.CrossOriginRefused))
		})
	}
}
