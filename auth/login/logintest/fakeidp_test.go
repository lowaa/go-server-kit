package logintest_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/auth/login/logintest"
)

const callback = "http://127.0.0.1/auth/callback"

func authorize(t *testing.T, idp *logintest.Server, redirectURI string) *http.Response {
	t.Helper()
	q := url.Values{
		"client_id": {"app"}, "response_type": {"code"}, "redirect_uri": {redirectURI}, "state": {"st"},
		"code_challenge": {"challenge"}, "code_challenge_method": {"S256"}, "nonce": {"n"},
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(idp.URL + "/authorize?" + q.Encode())
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp
}

func TestAuthorizeRedirectsToTheRegisteredURI(t *testing.T) {
	idp := logintest.New(t, "app", "secret", "http://127.0.0.1/other", callback)

	resp := authorize(t, idp, callback)
	require.Equal(t, http.StatusFound, resp.StatusCode)
	loc, err := resp.Location()
	require.NoError(t, err)
	assert.Equal(t, "st", loc.Query().Get("state"))
	assert.NotEmpty(t, loc.Query().Get("code"))
	loc.RawQuery = ""
	assert.Equal(t, callback, loc.String())
}

func TestAuthorizeRefusesAnUnregisteredRedirect(t *testing.T) {
	idp := logintest.New(t, "app", "secret", callback)
	for _, uri := range []string{"https://evil.example/cb", callback + "/", callback + "?x=1", ""} {
		resp := authorize(t, idp, uri)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, uri)
		assert.Empty(t, resp.Header.Get("Location"), uri)
	}
}

// authorizeQuery is a request authorize accepts, for a test to spoil.
func authorizeQuery(verifier string) url.Values {
	sum := sha256.Sum256([]byte(verifier))
	return url.Values{
		"client_id": {"app"}, "response_type": {"code"}, "redirect_uri": {callback}, "state": {"st"},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"}, "nonce": {"n"},
	}
}

func TestAuthorizeRefusesEachBadParameterAlone(t *testing.T) {
	idp := logintest.New(t, "app", "secret", callback)
	for name, value := range map[string]string{
		"client_id": "other", "response_type": "token", "code_challenge": "", "code_challenge_method": "plain", "nonce": "",
	} {
		q := authorizeQuery("verifier")
		q.Set(name, value)
		resp, err := http.Get(idp.URL + "/authorize?" + q.Encode())
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
	}
}

// exchange posts form to the token endpoint, with the client's credentials
// in the form.
func exchange(t *testing.T, idp *logintest.Server, form url.Values) (status int, body map[string]any) {
	t.Helper()
	resp, err := http.PostForm(idp.URL+"/token", form)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return resp.StatusCode, body
}

func tokenForm(t *testing.T, idp *logintest.Server) url.Values {
	t.Helper()
	code, _ := idp.Authorize(t, idp.URL+"/authorize?"+authorizeQuery("verifier").Encode())
	return url.Values{
		"client_id": {"app"}, "client_secret": {"secret"}, "grant_type": {"authorization_code"},
		"code": {code}, "redirect_uri": {callback}, "code_verifier": {"verifier"},
	}
}

func TestTokenExchangesACodeOnce(t *testing.T) {
	idp := logintest.New(t, "app", "secret", callback)
	idp.SetUser(map[string]any{"sub": "u-1"})
	form := tokenForm(t, idp)

	status, body := exchange(t, idp, form)
	require.Equal(t, http.StatusOK, status, body)
	assert.NotEmpty(t, body["access_token"])
	parts := strings.Split(body["id_token"].(string), ".")
	require.Len(t, parts, 3)
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims struct {
		Iss, Aud, Sub, Nonce string
		Iat, Exp             int64
	}
	require.NoError(t, json.Unmarshal(payload, &claims))
	assert.Equal(t, idp.URL, claims.Iss)
	assert.Equal(t, "app", claims.Aud)
	assert.Equal(t, "u-1", claims.Sub)
	assert.Equal(t, "n", claims.Nonce)
	assert.Equal(t, int64(300), claims.Exp-claims.Iat)

	status, body = exchange(t, idp, form)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_grant", body["error"])
}

func TestTokenRefusesEachBadParameterAlone(t *testing.T) {
	idp := logintest.New(t, "app", "secret", callback)
	for name, tc := range map[string]struct {
		value, code string
		status      int
	}{
		"client_id":     {"other", "invalid_client", http.StatusUnauthorized},
		"client_secret": {"wrong", "invalid_client", http.StatusUnauthorized},
		"grant_type":    {"refresh_token", "unsupported_grant_type", http.StatusBadRequest},
		"code":          {"unknown", "invalid_grant", http.StatusBadRequest},
		"redirect_uri":  {"http://127.0.0.1/other", "invalid_grant", http.StatusBadRequest},
		"code_verifier": {"another", "invalid_grant", http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			form := tokenForm(t, idp)
			form.Set(name, tc.value)
			status, body := exchange(t, idp, form)
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.code, body["error"])
		})
	}
}
