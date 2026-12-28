package echomiddleware_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"
	echomiddleware "github.com/zenmanage/zenmanage-go/middleware/echo/v2"
)

// Each request makes a copy of the flag manager. The copies must share the rules,
// and the wait after a load that failed, or every request in an outage would ask the
// API again.
func TestAnOutage(t *testing.T) {
	for name, test := range map[string]func(*testing.T, *rulesAPI, func(context.Context) string){
		"from the start": func(t *testing.T, api *rulesAPI, request func(context.Context) string) {
			api.down.Store(true)
			for range 10 {
				if got := request(t.Context()); got != "false <nil>" {
					t.Errorf("expected the default, got %q", got)
				}
			}
			if asked := api.asked.Load(); asked != 3 {
				t.Errorf("expected only the 3 tries of one load, got %d", asked)
			}

			api.down.Store(false)
			time.Sleep(31 * time.Second)
			if got := request(t.Context()); got != "true <nil>" {
				t.Errorf("after the wait: expected the rules, got %q", got)
			}
		},
		"after the TTL": func(t *testing.T, api *rulesAPI, request func(context.Context) string) {
			if got := request(t.Context()); got != "true <nil>" {
				t.Errorf("the first load: expected the rules, got %q", got)
			}
			api.down.Store(true)
			time.Sleep(61 * time.Second)
			for range 10 {
				if got := request(t.Context()); got != "true <nil>" {
					t.Errorf("expected the old rules, got %q", got)
				}
			}
			if asked := api.asked.Load(); asked != 4 {
				t.Errorf("expected the first load and the 3 tries of one more, got %d", asked)
			}
		},
		"no outage, but a request that is canceled": func(t *testing.T, api *rulesAPI, request func(context.Context) string) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			defer cancel()
			if got := request(ctx); got != "false <nil>" {
				t.Errorf("the canceled request: expected the default, got %q", got)
			}
			if got := request(t.Context()); got != "true <nil>" {
				t.Errorf("the next request: expected the rules, got %q", got)
			}
			if asked := api.asked.Load(); asked != 1 {
				t.Errorf("expected both to share one load, got %d", asked)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := &rulesAPI{}
				var got string
				router := echo.New()
				router.Use(echomiddleware.InjectFlags(api.client(t)))
				router.GET("/", func(c echo.Context) error {
					enabled, err := echomiddleware.IsEnabled(c, "feat")
					got = fmt.Sprint(enabled, err)
					return nil
				})
				users := 0
				test(t, api, func(ctx context.Context) string {
					users++
					r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
					r.Header.Set("X-User-ID", "user-"+strconv.Itoa(users))
					router.ServeHTTP(httptest.NewRecorder(), r)
					return got
				})
			})
		})
	}
}
