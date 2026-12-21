package llmclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// providerRecorder stands in for OpenRouter: it keeps each request's
// "provider" object (absent: nil) and answers with status and body.
func providerRecorder(t *testing.T, status int, body string) (*httptest.Server, *[]json.RawMessage) {
	t.Helper()
	var got []json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &req))
		got = append(got, req["provider"])
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

const okBody = `{"choices":[{"message":{"content":"{\"a\":\"b\"}"}}]}`

func TestOpenRouter_RequestCarriesTheDataPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy *DataPolicy
		want   string
	}{
		{"strict", StrictDataPolicy("azure"), `{"zdr":true,"data_collection":"deny","only":["azure"]}`},
		{"several providers", StrictDataPolicy("azure/eu", "amazon-bedrock"), `{"zdr":true,"data_collection":"deny","only":["azure/eu","amazon-bedrock"]}`},
		{"zdr alone", &DataPolicy{ZeroDataRetention: true}, `{"zdr":true}`},
		{"no collection alone", &DataPolicy{DenyDataCollection: true}, `{"data_collection":"deny"}`},
		{"allow-list alone", &DataPolicy{Providers: []string{"azure"}}, `{"only":["azure"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := providerRecorder(t, http.StatusOK, okBody)
			c := NewOpenRouterCompleter(srv.URL, "k", "openai/m", WithDataPolicy(tc.policy))
			_, err := c.Complete(context.Background(), testRequest())
			require.NoError(t, err)
			require.Len(t, *got, 1)
			assert.JSONEq(t, tc.want, string((*got)[0]))
		})
	}
}

func TestOpenRouter_NoDataPolicySendsNoProviderPreferences(t *testing.T) {
	for name, opts := range map[string][]Option{
		"not given":    nil,
		"nil":          {WithDataPolicy(nil)},
		"all off":      {WithDataPolicy(&DataPolicy{})},
		"empty allows": {WithDataPolicy(&DataPolicy{Providers: []string{}})},
	} {
		t.Run(name, func(t *testing.T) {
			srv, got := providerRecorder(t, http.StatusOK, okBody)
			c := NewOpenRouterCompleter(srv.URL, "k", "m", opts...)
			_, err := c.Complete(context.Background(), testRequest())
			require.NoError(t, err)
			require.Len(t, *got, 1)
			assert.Nil(t, (*got)[0])
			assert.Equal(t, "none", c.Info().DataPolicy)
		})
	}
}

// OpenRouter's answer when no provider is left once the policy filters
// apply. Its message is OpenRouter's own, but bodies aren't read into
// errors (see ProviderError), so the test puts a request echo in it too.
const noProviderBody = `{"error":{"code":404,"message":"No endpoints found matching your data policy (Zero data retention). about her travel plans"}}`

func TestOpenRouter_NoProviderUnderThePolicyFailsClearly(t *testing.T) {
	srv, got := providerRecorder(t, http.StatusNotFound, noProviderBody)
	c := NewOpenRouterCompleter(srv.URL, "k", "openai/m", WithDataPolicy(StrictDataPolicy("openai")))

	_, err := c.Complete(context.Background(), testRequest())

	require.Len(t, *got, 1, "one request, no retry without the policy")
	assert.JSONEq(t, `{"zdr":true,"data_collection":"deny","only":["openai"]}`, string((*got)[0]))
	require.ErrorIs(t, err, ErrNoProviderForDataPolicy)
	var pe *ProviderError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, http.StatusNotFound, pe.Status)
	assert.Contains(t, err.Error(), "openai/m")
	assert.Contains(t, err.Error(), "zdr data_collection=deny only=openai")
	// One word of the request, so a partial echo fails too.
	assert.NotContains(t, err.Error(), "travel")
}

// Without a policy a 404 is just OpenRouter's (an unknown model, say), not
// blamed on a policy the request didn't carry.
func TestOpenRouter_NotFoundWithoutAPolicyIsAPlainProviderError(t *testing.T) {
	srv, _ := providerRecorder(t, http.StatusNotFound, `{"error":{"code":404,"message":"No endpoints found for m"}}`)
	c := NewOpenRouterCompleter(srv.URL, "k", "m")

	_, err := c.Complete(context.Background(), testRequest())

	var pe *ProviderError
	require.ErrorAs(t, err, &pe)
	assert.False(t, errors.Is(err, ErrNoProviderForDataPolicy))
}

// Other failures under a policy stay what they are.
func TestOpenRouter_OtherFailuresUnderAPolicyAreNotBlamedOnIt(t *testing.T) {
	srv, _ := providerRecorder(t, http.StatusBadGateway, `{"error":{"code":502}}`)
	c := NewOpenRouterCompleter(srv.URL, "k", "m", WithDataPolicy(StrictDataPolicy("azure")))

	_, err := c.Complete(context.Background(), testRequest())

	var pe *ProviderError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, http.StatusBadGateway, pe.Status)
	assert.False(t, errors.Is(err, ErrNoProviderForDataPolicy))
}

func TestOpenRouter_InvalidPolicyIsNeverSent(t *testing.T) {
	for name, providers := range map[string][]string{
		"upper case":  {"Azure"},
		"empty slug":  {""},
		"spaces":      {"azure eu"},
		"duplicate":   {"azure", "azure"},
		"two slashes": {"azure/eu/x"},
		"too long":    {strings.Repeat("a", 65)},
	} {
		t.Run(name, func(t *testing.T) {
			srv, got := providerRecorder(t, http.StatusOK, okBody)
			c := NewOpenRouterCompleter(srv.URL, "k", "m", WithDataPolicy(StrictDataPolicy(providers...)))
			_, err := c.Complete(context.Background(), testRequest())
			require.Error(t, err)
			assert.Empty(t, *got)
		})
	}
}

func TestOpenRouter_InfoNamesThePolicy(t *testing.T) {
	c := NewOpenRouterCompleter("http://x.test", "k", "m", WithDataPolicy(StrictDataPolicy("azure", "azure/eu")))
	assert.Equal(t, "zdr data_collection=deny only=azure,azure/eu", c.Info().DataPolicy)
}

func TestDataPolicy_Strict(t *testing.T) {
	assert.True(t, StrictDataPolicy("azure").Strict())
	assert.False(t, StrictDataPolicy().Strict(), "no allow-list")
	assert.False(t, (&DataPolicy{ZeroDataRetention: true, Providers: []string{"azure"}}).Strict())
	assert.False(t, (&DataPolicy{DenyDataCollection: true, Providers: []string{"azure"}}).Strict())
	assert.False(t, (*DataPolicy)(nil).Strict())
}

func TestOllama_RefusesADataPolicy(t *testing.T) {
	_, err := NewOllamaCompleter("http://localhost:11434", "m", WithDataPolicy(StrictDataPolicy("azure")))
	assert.ErrorContains(t, err, "data policy")
}

// The completer keeps its own copy: a caller changing its policy later
// changes nothing sent.
func TestOpenRouter_DataPolicyIsCopied(t *testing.T) {
	srv, got := providerRecorder(t, http.StatusOK, okBody)
	policy := StrictDataPolicy("azure")
	c := NewOpenRouterCompleter(srv.URL, "k", "m", WithDataPolicy(policy))
	policy.Providers[0] = "openai"
	policy.ZeroDataRetention = false

	_, err := c.Complete(context.Background(), testRequest())
	require.NoError(t, err)
	assert.JSONEq(t, `{"zdr":true,"data_collection":"deny","only":["azure"]}`, string((*got)[0]))
}

func TestDataPolicy_StringNamesOnlyWhatIsSet(t *testing.T) {
	for want, p := range map[string]*DataPolicy{
		"zdr":                  {ZeroDataRetention: true},
		"data_collection=deny": {DenyDataCollection: true},
		"only=azure":           {Providers: []string{"azure"}},
		"none":                 {},
	} {
		assert.Equal(t, want, p.String())
	}
}

func TestDataPolicy_ProviderSlugLength(t *testing.T) {
	assert.NoError(t, (&DataPolicy{Providers: []string{strings.Repeat("a", 64)}}).Validate())
	assert.Error(t, (&DataPolicy{Providers: []string{strings.Repeat("a", 65)}}).Validate())
}
