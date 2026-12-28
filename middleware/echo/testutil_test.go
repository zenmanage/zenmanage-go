package echomiddleware_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	zenmanage "github.com/zenmanage/zenmanage-go/v2"
)

// Test-only helper. It lives in a _test.go file (rather than an internal
// package) so it stays out of the module's coverage total; the root module's
// internal/testutil can't be imported here because the /v2 path no longer
// prefixes this module's path.

const rulesJSON = `{"version":"1","flags":[` +
	`{"version":"1","type":"boolean","key":"feat","name":"Feature","target":{"value":{"value":{"boolean":true}}},"rules":[]},` +
	`{"version":"1","type":"string","key":"color","name":"Color","target":{"value":{"value":{"string":"hello"}}},"rules":[]},` +
	`{"version":"1","type":"number","key":"count","name":"Count","target":{"value":{"value":{"number":42}}},"rules":[]},` +
	`{"version":"1","type":"json","key":"config","name":"Config","target":{"value":{"value":{"json":{"mode":"dark"}}}},"rules":[]}` +
	`]}`

// buildPreloadedClient sets up a mock HTTP server that returns three flags
// and returns a Zenmanage client pointed at that server.
func buildPreloadedClient(t *testing.T) *zenmanage.Zenmanage {
	t.Helper()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/flag-json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{"cdn": srv.URL, "path": "/rules.json"},
			})
		case "/rules.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(rulesJSON))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)

	cfg, err := zenmanage.NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(srv.URL).
		WithHTTPClient(srv.Client()).
		Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return zenmanage.New(cfg)
}

// rulesAPI answers the SDK's requests in memory, so that a test can run on the fake
// clock of testing/synctest. Each answer takes 100 milliseconds.
type rulesAPI struct {
	down  atomic.Bool  // answers 500
	asked atomic.Int64 // how often it was asked for the rules, with every try of a load
}

// RoundTrip implements http.RoundTripper.
func (api *rulesAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := http.StatusOK, rulesJSON
	if r.URL.Path == "/v1/flag-json" {
		api.asked.Add(1)
		body = `{"data":{"cdn":"https://cdn.test","path":"/rules.json"}}`
	}
	if api.down.Load() {
		status = http.StatusInternalServerError
	}
	select {
	case <-time.After(100 * time.Millisecond):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// client returns a client of this API, with a cache TTL of a minute.
func (api *rulesAPI) client(t *testing.T) *zenmanage.Zenmanage {
	t.Helper()
	cfg, err := zenmanage.NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithCacheTTL(time.Minute).
		WithUsageReporting(false).
		WithHTTPClient(&http.Client{Transport: api, Timeout: 10 * time.Second}).
		Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return zenmanage.New(cfg)
}
