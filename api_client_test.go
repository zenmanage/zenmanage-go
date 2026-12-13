package zenmanage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestAPIClientFetchRulesAndReportUsage(t *testing.T) {
	var usageCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/flag-json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{"cdn": serverURL(t, r), "path": "/rules.json"},
			})
		case "/rules.json":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "1", "flags": []any{}})
		case "/v1/flags/test-flag/usage":
			usageCount.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	cfg, err := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		Build()
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	client := NewAPIClient(cfg)
	if _, err := client.FetchRules(context.Background()); err != nil {
		t.Fatalf("fetch rules failed: %v", err)
	}
	ctx := SingleContext("user", "u-1", "")
	if err := client.ReportUsage(context.Background(), "test-flag", &ctx, nil); err != nil {
		t.Fatalf("report usage failed: %v", err)
	}
	if usageCount.Load() != 1 {
		t.Fatalf("expected one usage report")
	}
}

func TestAPIClientReportUsageSendsDefaultValueHeader(t *testing.T) {
	usageHeaders := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/flags/new-ui/usage" {
			usageHeaders <- r.Header.Clone()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg, err := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		Build()
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	client := NewAPIClient(cfg)
	if err := client.ReportUsage(context.Background(), "new-ui", nil, true); err != nil {
		t.Fatalf("report usage failed: %v", err)
	}

	select {
	case h := <-usageHeaders:
		if got := h.Get("X-ZEN-DEFAULT-VALUE"); got != `{"new-ui":true}` {
			t.Fatalf("expected default-value header, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for usage report")
	}
}

func TestAPIClientReportUsageSendsNonBooleanDefaultValueHeader(t *testing.T) {
	usageHeaders := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/flags/num-flag/usage" {
			usageHeaders <- r.Header.Clone()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg, _ := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		Build()

	client := NewAPIClient(cfg)
	if err := client.ReportUsage(context.Background(), "num-flag", nil, 42); err != nil {
		t.Fatalf("report usage failed: %v", err)
	}

	select {
	case h := <-usageHeaders:
		if got := h.Get("X-ZEN-DEFAULT-VALUE"); got != `{"num-flag":42}` {
			t.Fatalf("expected default-value header, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for usage report")
	}
}

func TestAPIClientReportUsageOmitsDefaultValueHeaderWhenNotProvided(t *testing.T) {
	usageHeaders := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/flags/new-ui/usage" {
			usageHeaders <- r.Header.Clone()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg, _ := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		Build()

	client := NewAPIClient(cfg)
	if err := client.ReportUsage(context.Background(), "new-ui", nil, nil); err != nil {
		t.Fatalf("report usage failed: %v", err)
	}

	select {
	case h := <-usageHeaders:
		if got := h.Get("X-ZEN-DEFAULT-VALUE"); got != "" {
			t.Fatalf("expected no default-value header, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for usage report")
	}
}

func TestAPIClientReportUsageSendsBothContextAndDefaultValueHeaders(t *testing.T) {
	usageHeaders := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/flags/num-flag/usage" {
			usageHeaders <- r.Header.Clone()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg, _ := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		Build()

	client := NewAPIClient(cfg)
	ctx := SingleContext("user", "u-1", "")
	if err := client.ReportUsage(context.Background(), "num-flag", &ctx, 42); err != nil {
		t.Fatalf("report usage failed: %v", err)
	}

	select {
	case h := <-usageHeaders:
		if got := h.Get("X-ZEN-DEFAULT-VALUE"); got != `{"num-flag":42}` {
			t.Fatalf("expected default-value header, got %q", got)
		}
		if h.Get("X-ZEN-CONTEXT") == "" {
			t.Fatalf("expected context header to be present")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for usage report")
	}
}

func TestAPIClientRetriesServerErrors(t *testing.T) {
	var attempts atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/flag-json" {
			if attempts.Add(1) < 3 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{"cdn": server.URL, "path": "/rules.json"},
			})
			return
		}
		if r.URL.Path == "/rules.json" {
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "1", "flags": []any{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	cfg, _ := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		Build()

	client := NewAPIClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := client.FetchRules(ctx)
	if err != nil {
		t.Fatalf("expected retries to eventually succeed: %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected three attempts, got %d", attempts.Load())
	}
}

// statusClient returns a client for a test server that answers each request
// with the status respond returns for its 1-based position. A 200 serves the
// metadata or the rules, whichever was asked for.
func statusClient(t *testing.T, respond func(position int32) int) (*APIClient, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status := respond(requests.Add(1)); status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		if r.URL.Path == "/rules.json" {
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "1", "flags": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]string{"cdn": server.URL, "path": "/rules.json"},
		})
	}))
	t.Cleanup(server.Close)

	cfg, err := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		WithUsageReporting(true).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	return NewAPIClient(cfg), requests
}

func requireFetchStatus(t *testing.T, err error, status int) {
	t.Helper()
	var fetchErr *FetchRulesError
	if !errors.As(err, &fetchErr) || fetchErr.StatusCode != status {
		t.Fatalf("expected FetchRulesError with status %d, got %v", status, err)
	}
}

func TestAPIClientRetriesRateLimitOnBothRulesRequests(t *testing.T) {
	client, requests := statusClient(t, func(position int32) int {
		if position == 1 || position == 3 {
			return http.StatusTooManyRequests
		}
		return http.StatusOK
	})

	if _, err := client.FetchRules(context.Background()); err != nil {
		t.Fatalf("expected the retries to succeed: %v", err)
	}
	if requests.Load() != 4 {
		t.Fatalf("expected four requests, got %d", requests.Load())
	}
}

func TestAPIClientGivesUpOnRateLimitAfterThreeAttempts(t *testing.T) {
	t.Run("metadata", func(t *testing.T) {
		client, requests := statusClient(t, func(int32) int { return http.StatusTooManyRequests })

		_, err := client.FetchRules(context.Background())

		requireFetchStatus(t, err, http.StatusTooManyRequests)
		if requests.Load() != 3 {
			t.Fatalf("expected three attempts, got %d", requests.Load())
		}
	})

	t.Run("rules file", func(t *testing.T) {
		client, requests := statusClient(t, func(position int32) int {
			if position == 1 {
				return http.StatusOK
			}
			return http.StatusTooManyRequests
		})

		_, err := client.FetchRules(context.Background())

		requireFetchStatus(t, err, http.StatusTooManyRequests)
		if requests.Load() != 4 {
			t.Fatalf("expected one metadata request and three rules requests, got %d", requests.Load())
		}
	})
}

func TestAPIClientDoesNotRetryRejectedRulesRequests(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		client, requests := statusClient(t, func(int32) int { return status })

		_, err := client.FetchRules(context.Background())

		requireFetchStatus(t, err, status)
		if requests.Load() != 1 {
			t.Fatalf("status %d: expected one attempt, got %d", status, requests.Load())
		}
	}
}

func TestAPIClientReportUsageDoesNotRetryRateLimit(t *testing.T) {
	client, requests := statusClient(t, func(int32) int { return http.StatusTooManyRequests })

	err := client.ReportUsage(context.Background(), "flag", nil, nil)

	requireFetchStatus(t, err, http.StatusTooManyRequests)
	if requests.Load() != 1 {
		t.Fatalf("expected one attempt, got %d", requests.Load())
	}
}

func serverURL(t *testing.T, r *http.Request) string {
	t.Helper()
	if r.TLS != nil {
		return fmt.Sprintf("https://%s", r.Host)
	}
	return fmt.Sprintf("http://%s", r.Host)
}
