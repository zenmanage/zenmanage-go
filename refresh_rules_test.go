package zenmanage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// RefreshRules replaces the loaded rules and the cache entry only once it has
// new rules. The rules files in these tests hold one flag, "color", whose value
// says which file it is from.

const (
	metadataPath  = "/v1/flag-json"
	rulesFilePath = "/rules.json"
)

func colorFile(color string) string {
	return `{"version":"1","flags":[{"version":"1","type":"string","key":"color","name":"Color","target":{"value":{"value":{"string":"` + color + `"}}}}]}`
}

// colorAPI is an API and CDN whose rules file changes while a client uses it.
type colorAPI struct {
	*httptest.Server
	color    atomic.Value // the color in the rules file, a string
	requests atomic.Int64

	// intercept, when set, sees each request first and reports if it answered it.
	intercept atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]

	closing chan struct{} // closed at the end of the test, before the server waits for its requests
}

func newColorAPI(t testing.TB, color string) *colorAPI {
	t.Helper()
	api := &colorAPI{closing: make(chan struct{})}
	api.color.Store(color)
	api.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.requests.Add(1)
		if intercept := api.intercept.Load(); intercept != nil && (*intercept)(w, r) {
			return
		}
		if r.URL.Path == rulesFilePath {
			_, _ = io.WriteString(w, colorFile(api.color.Load().(string)))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]string{"cdn": api.URL, "path": rulesFilePath},
		})
	}))
	t.Cleanup(func() {
		close(api.closing)
		api.Close()
	})
	return api
}

func (api *colorAPI) answerWith(intercept func(http.ResponseWriter, *http.Request) bool) {
	api.intercept.Store(&intercept)
}

// holdFirstRulesFile holds the first request for the rules file until release is
// called, and then answers it with the given color. arrived waits for the request.
func (api *colorAPI) holdFirstRulesFile(t *testing.T, color string) (arrived func(), release func()) {
	t.Helper()
	var held atomic.Bool
	arrival, released := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(released) })
	t.Cleanup(release)
	api.answerWith(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != rulesFilePath || !held.CompareAndSwap(false, true) {
			return false
		}
		close(arrival)
		<-released
		_, _ = io.WriteString(w, colorFile(color))
		return true
	})
	return func() { waitFor(t, arrival, "the held request") }, release
}

func (api *colorAPI) manager(t testing.TB, cache Cache, options ...func(*ConfigBuilder)) *FlagManager {
	t.Helper()
	builder := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(api.URL).
		WithUsageReporting(false).
		WithCache(cache)
	for _, option := range options {
		option(builder)
	}
	cfg, err := builder.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return New(cfg).Flags()
}

// managerWithOldRules is a manager that has loaded, and cached, the "old" rules.
func managerWithOldRules(t *testing.T, cache Cache, options ...func(*ConfigBuilder)) (*colorAPI, *FlagManager) {
	t.Helper()
	api := newColorAPI(t, "old")
	manager := api.manager(t, cache, options...)
	assertColor(t, manager, "old")
	return api, manager
}

// restartedOffline is a new manager on a cache that is already there, for an app
// that restarts while the API can't be reached.
func restartedOffline(t *testing.T, cache Cache) *FlagManager {
	t.Helper()
	api := newColorAPI(t, "unreachable")
	api.Close()
	return api.manager(t, cache)
}

// cacheBackends open a cache. Opening it again gives what a restarted app sees.
var cacheBackends = map[string]func(t *testing.T) (open func() Cache){
	"in memory": func(*testing.T) func() Cache {
		cache := NewInMemoryCache()
		return func() Cache { return cache }
	},
	"file system": func(t *testing.T) func() Cache {
		directory := t.TempDir()
		return func() Cache { return NewFileSystemCache(directory) }
	},
}

// faultyCache is a cache whose writes and deletes can be made to fail.
type faultyCache struct {
	Cache
	failSet, failDelete atomic.Bool
}

func (c *faultyCache) Set(key, value string, ttl time.Duration) error {
	if c.failSet.Load() {
		return errors.New("the cache can't be written")
	}
	return c.Cache.Set(key, value, ttl)
}

func (c *faultyCache) Delete(key string) error {
	if c.failDelete.Load() {
		return errors.New("the entry can't be deleted")
	}
	return c.Cache.Delete(key)
}

// slowReadCache holds the first read after it has the entry, as a caller that is
// descheduled there would.
type slowReadCache struct {
	Cache
	held              atomic.Bool
	arrived, released chan struct{}
}

func (c *slowReadCache) Get(key string) (string, bool, error) {
	value, found, err := c.Cache.Get(key)
	if c.held.CompareAndSwap(false, true) {
		close(c.arrived)
		<-c.released
	}
	return value, found, err
}

func waitFor(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// inBackground runs f and returns a function that waits for its result.
func inBackground[T any](t *testing.T, what string, f func() T) (result func() T) {
	t.Helper()
	var value T
	done := make(chan struct{})
	go func() {
		defer close(done)
		value = f()
	}()
	return func() T {
		t.Helper()
		waitFor(t, done, what)
		return value
	}
}

// colorOf is what Single() serves. The time limit is for a call that waits for a
// request it should not have made.
func colorOf(manager *FlagManager) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	flag, err := manager.Single(ctx, "color", "default")
	if err != nil {
		return "error: " + err.Error()
	}
	return flag.AsString()
}

// assertColor checks what both Single() and All() serve.
func assertColor(t *testing.T, manager *FlagManager, want string) {
	t.Helper()
	if got := colorOf(manager); got != want {
		t.Errorf("Single: expected %q, got %q", want, got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	flags, err := manager.All(ctx)
	got := make([]string, 0, len(flags))
	for _, flag := range flags {
		got = append(got, flag.AsString())
	}
	if err != nil || !slices.Equal(got, []string{want}) {
		t.Errorf("All: expected only %q, got %q (error: %v)", want, got, err)
	}
}

func assertRefreshes(t *testing.T, manager *FlagManager) {
	t.Helper()
	if err := manager.RefreshRules(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
}

func fetchError(status int) func(error) bool {
	return func(err error) bool {
		var fetchErr *FetchRulesError
		return errors.As(err, &fetchErr) && fetchErr.StatusCode == status
	}
}

func invalidRulesError(err error) bool {
	var invalid *InvalidRulesError
	return errors.As(err, &invalid)
}

// answer makes the API answer requests for a path with a status and a body.
func answer(path string, status int, body string) func(*colorAPI) {
	return func(api *colorAPI) {
		api.answerWith(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != path {
				return false
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return true
		})
	}
}

// stall makes the API never answer requests for a path. The load goes on when the
// caller has left, so its requests last until the end of the test.
func stall(path string) func(*colorAPI) {
	return func(api *colorAPI) {
		api.answerWith(func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == path {
				select {
				case <-r.Context().Done():
				case <-api.closing:
				}
			}
			return r.URL.Path == path
		})
	}
}

// refreshFailures are the ways a refresh can fail, and the error each returns.
var refreshFailures = map[string]struct {
	fail    func(*colorAPI)
	limit   time.Duration // of the refresh's context; none when 0, already over when negative
	isError func(error) bool
}{
	"connection error":              {fail: func(api *colorAPI) { api.Close() }, isError: fetchError(0)},
	"500 from the API":              {fail: answer(metadataPath, 500, ""), isError: fetchError(500)},
	"500 for the rules file":        {fail: answer(rulesFilePath, 500, ""), isError: fetchError(500)},
	"429":                           {fail: answer(metadataPath, 429, ""), isError: fetchError(429)},
	"401":                           {fail: answer(metadataPath, 401, ""), isError: fetchError(401)},
	"403":                           {fail: answer(metadataPath, 403, ""), isError: fetchError(403)},
	"404 for the rules file":        {fail: answer(rulesFilePath, 404, ""), isError: fetchError(404)},
	"metadata that is not JSON":     {fail: answer(metadataPath, 200, "<html>"), isError: invalidRulesError},
	"metadata without a rules file": {fail: answer(metadataPath, 200, "{}"), isError: invalidRulesError},
	"rules that are not JSON":       {fail: answer(rulesFilePath, 200, `{"version":"1","fl`), isError: invalidRulesError},
	"rules without a version":       {fail: answer(rulesFilePath, 200, `{"flags":[]}`), isError: invalidRulesError},
	"a context already over": {fail: func(*colorAPI) {}, limit: -time.Second,
		isError: func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }},
	"a context that ends at the API": {fail: stall(metadataPath), limit: 50 * time.Millisecond,
		isError: func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }},
	"a context that ends at the rules file": {fail: stall(rulesFilePath), limit: 50 * time.Millisecond,
		isError: func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }},
}

func TestAFailedRefreshKeepsTheOldRules(t *testing.T) {
	for backend, newCache := range cacheBackends {
		for name, failure := range refreshFailures {
			t.Run(backend+"/"+name, func(t *testing.T) {
				t.Parallel()
				open := newCache(t)
				api, manager := managerWithOldRules(t, open())
				saved, _, _ := open().Get(rulesCacheKey)

				api.color.Store("new")
				failure.fail(api)
				ctx := context.Background()
				if failure.limit != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, failure.limit)
					defer cancel()
				}
				err := manager.RefreshRules(ctx)

				if !failure.isError(err) {
					t.Errorf("unexpected error: %T %v", err, err)
				}
				requests := api.requests.Load()
				assertColor(t, manager, "old")
				if made := api.requests.Load() - requests; made != 0 {
					t.Errorf("expected no request after the failed refresh, got %d", made)
				}
				if kept, _, _ := open().Get(rulesCacheKey); saved == "" || kept != saved {
					t.Errorf("expected the cache entry to stay as it was, got %q", kept)
				}
				assertColor(t, restartedOffline(t, open()), "old")
			})
		}
	}
}

func TestAFailedRefreshWithoutACacheKeepsTheOldRules(t *testing.T) {
	api, manager := managerWithOldRules(t, NewNullCache())

	answer(metadataPath, 403, "")(api)
	if err := manager.RefreshRules(context.Background()); !fetchError(403)(err) {
		t.Errorf("unexpected error: %T %v", err, err)
	}

	assertColor(t, manager, "old")
}

func TestACancelledRefreshKeepsTheOldRules(t *testing.T) {
	api, manager := managerWithOldRules(t, NewInMemoryCache())

	api.color.Store("new")
	arrived, _ := api.holdFirstRulesFile(t, "new")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refreshed := inBackground(t, "the refresh", func() error { return manager.RefreshRules(ctx) })
	arrived()
	cancel()

	if err := refreshed(); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %T %v", err, err)
	}
	assertColor(t, manager, "old")
}

func TestARefreshServesAndCachesTheNewRules(t *testing.T) {
	for backend, newCache := range cacheBackends {
		t.Run(backend, func(t *testing.T) {
			open := newCache(t)
			api, manager := managerWithOldRules(t, open())

			api.color.Store("new")
			assertRefreshes(t, manager)

			requests := api.requests.Load()
			assertColor(t, manager, "new")
			if made := api.requests.Load() - requests; made != 0 {
				t.Errorf("expected no request after the refresh, got %d", made)
			}
			assertColor(t, restartedOffline(t, open()), "new")
		})
	}
}

// A refresh always asks the API. It used to be answered from the cache when the
// old entry could not be deleted, and then kept the rules it was to replace.
func TestARefreshIsNotAnsweredFromTheCache(t *testing.T) {
	cache := &faultyCache{Cache: NewInMemoryCache()}
	api, manager := managerWithOldRules(t, cache)

	cache.failDelete.Store(true)
	api.color.Store("new")
	assertRefreshes(t, manager)

	assertColor(t, manager, "new")
}

func TestARefreshAsTheFirstLoad(t *testing.T) {
	t.Run("works", func(t *testing.T) {
		cache := NewInMemoryCache()
		api := newColorAPI(t, "live")
		manager := api.manager(t, cache)

		assertRefreshes(t, manager)

		requests := api.requests.Load()
		assertColor(t, manager, "live")
		if made := api.requests.Load() - requests; made != 0 {
			t.Errorf("expected no request after the refresh, got %d", made)
		}
		assertColor(t, restartedOffline(t, cache), "live")
	})

	// How long evaluations wait is in TestTheWaitAfterAFailedLoad.
	t.Run("fails, and evaluations don't ask again yet", func(t *testing.T) {
		cache := NewInMemoryCache()
		api := newColorAPI(t, "live")
		answer(metadataPath, 403, "")(api)
		manager := api.manager(t, cache)

		if err := manager.RefreshRules(context.Background()); !fetchError(403)(err) {
			t.Errorf("unexpected error: %T %v", err, err)
		}
		if _, found, _ := cache.Get(rulesCacheKey); found {
			t.Error("expected nothing in the cache")
		}
		requests := api.requests.Load()
		if got := colorOf(manager); got != "default" {
			t.Errorf("expected the default, got %q", got)
		}
		if made := api.requests.Load() - requests; made != 0 {
			t.Errorf("expected no request from the evaluation, got %d", made)
		}

		api.intercept.Store(nil)
		assertRefreshes(t, manager)
		assertColor(t, manager, "live")
	})

	t.Run("fails, and an earlier run saved its rules", func(t *testing.T) {
		directory := t.TempDir()
		assertColor(t, newColorAPI(t, "saved").manager(t, NewFileSystemCache(directory)), "saved")

		manager := restartedOffline(t, NewFileSystemCache(directory))
		if err := manager.RefreshRules(context.Background()); !fetchError(0)(err) {
			t.Errorf("unexpected error: %T %v", err, err)
		}

		assertColor(t, manager, "saved")
	})
}

// The new rules are used when they can't be cached. The old entry is then
// removed, as every refresh used to do first, so that a restart asks the API
// rather than going back to rules older than the ones the app was using.
func TestARefreshThatCannotWriteTheCache(t *testing.T) {
	t.Run("removes the old entry", func(t *testing.T) {
		cache := &faultyCache{Cache: NewInMemoryCache()}
		logger := &capturingLogger{}
		api, manager := managerWithOldRules(t, cache, func(b *ConfigBuilder) { b.WithLogger(logger) })

		cache.failSet.Store(true)
		api.color.Store("new")
		assertRefreshes(t, manager)

		assertColor(t, manager, "new")
		if entry, found, _ := cache.Get(rulesCacheKey); found {
			t.Errorf("expected the old entry to be removed, got %q", entry)
		}
		assertColor(t, api.manager(t, cache), "new")
		if len(logger.warns) != 1 || logger.warns[0] != "failed to persist rules cache" {
			t.Errorf("expected one warning about the cache, got %q", logger.warns)
		}
	})

	// Nothing can be done about the entry then, as before. The refresh still
	// worked: the new rules are in use, and the log says why they aren't cached.
	t.Run("and can't remove the old entry", func(t *testing.T) {
		cache := &faultyCache{Cache: NewInMemoryCache()}
		logger := &capturingLogger{}
		api, manager := managerWithOldRules(t, cache, func(b *ConfigBuilder) { b.WithLogger(logger) })

		cache.failSet.Store(true)
		cache.failDelete.Store(true)
		api.color.Store("new")
		assertRefreshes(t, manager)

		assertColor(t, manager, "new")
		assertColor(t, restartedOffline(t, cache), "old")
		if len(logger.warns) != 1 || logger.warns[0] != "failed to persist rules cache" {
			t.Errorf("expected one warning about the cache, got %q", logger.warns)
		}
	})

	// A file that another user wrote can be read-only in a directory the app can
	// write to: it can't be overwritten, but it can be replaced.
	t.Run("until the old entry is out of the way", func(t *testing.T) {
		directory := t.TempDir()
		api, manager := managerWithOldRules(t, NewFileSystemCache(directory))
		if err := os.Chmod(filepath.Join(directory, rulesCacheKey+".json"), 0o444); err != nil {
			t.Fatal(err)
		}

		api.color.Store("new")
		assertRefreshes(t, manager)

		assertColor(t, restartedOffline(t, NewFileSystemCache(directory)), "new")
	})
}

func TestACopyRefreshThatFailsKeepsEveryonesRules(t *testing.T) {
	copies := map[string]func(*FlagManager) *FlagManager{
		"WithContext":  func(m *FlagManager) *FlagManager { return m.WithContext(alice) },
		"WithDefaults": func(m *FlagManager) *FlagManager { return m.WithDefaults(NewDefaultsCollection()) },
	}
	for name, copyOf := range copies {
		t.Run(name, func(t *testing.T) {
			cache := NewInMemoryCache()
			api, parent := managerWithOldRules(t, cache)
			refreshed, other := copyOf(parent), copyOf(parent)

			answer(metadataPath, 403, "")(api)
			if err := refreshed.RefreshRules(context.Background()); !fetchError(403)(err) {
				t.Errorf("unexpected error: %T %v", err, err)
			}

			requests := api.requests.Load()
			for _, manager := range []*FlagManager{refreshed, parent, other, copyOf(refreshed), copyOf(parent)} {
				assertColor(t, manager, "old")
			}
			if made := api.requests.Load() - requests; made != 0 {
				t.Errorf("expected no request after the failed refresh, got %d", made)
			}
			assertColor(t, restartedOffline(t, cache), "old")
		})
	}
}

func TestEvaluationsDuringARefreshKeepTheOldRules(t *testing.T) {
	for name, wantAfter := range map[string]string{"that works": "new", "that fails": "old"} {
		t.Run(name, func(t *testing.T) {
			api, manager := managerWithOldRules(t, NewInMemoryCache())

			body := "new"
			if wantAfter == "old" {
				body = "\n" // a control character in a string: not JSON
			}
			arrived, release := api.holdFirstRulesFile(t, body)
			refreshed := inBackground(t, "the refresh", func() error { return manager.RefreshRules(context.Background()) })
			arrived()

			// Evaluations go on through the end of the refresh.
			var readers sync.WaitGroup
			var stop atomic.Bool
			for range 8 {
				readers.Go(func() {
					for ; !stop.Load(); time.Sleep(time.Millisecond) {
						for _, m := range []*FlagManager{manager, manager.WithContext(bob)} {
							if got := colorOf(m); got != "old" && got != wantAfter {
								t.Errorf("during the refresh: got %q", got)
								return
							}
						}
					}
				})
			}
			requests := api.requests.Load()
			assertColor(t, manager, "old")
			assertColor(t, manager.WithContext(alice), "old")
			release()
			if err := refreshed(); (err == nil) != (wantAfter == "new") {
				t.Errorf("unexpected result of the refresh: %v", err)
			}
			stop.Store(true)
			readers.Wait()

			assertColor(t, manager, wantAfter)
			if made := api.requests.Load() - requests; made != 0 {
				t.Errorf("expected no request from the evaluations, got %d", made)
			}
		})
	}
}

// Loads take turns. A refresh that is called during a load waits for it and then
// makes its own request, so its rules are the ones that stay, in the manager and in
// the cache. An evaluation shares the load that it finds.
func TestALoadDuringALoad(t *testing.T) {
	refresh := func(m *FlagManager) error { return m.RefreshRules(context.Background()) }
	evaluate := func(m *FlagManager) error { colorOf(m); return nil }
	theParent := func(m *FlagManager) *FlagManager { return m }
	aCopy := func(m *FlagManager) *FlagManager { return m.WithContext(alice) }
	type load struct {
		by  func(*FlagManager) *FlagManager
		run func(*FlagManager) error
	}

	for name, loads := range map[string]struct {
		first, second load
		stays         string
	}{
		"two refreshes":                       {load{theParent, refresh}, load{theParent, refresh}, "newer"},
		"a first load, then a refresh":        {load{theParent, evaluate}, load{theParent, refresh}, "newer"},
		"a refresh, then a first load":        {load{theParent, refresh}, load{theParent, evaluate}, "older"},
		"a refresh, then a copy's refresh":    {load{theParent, refresh}, load{aCopy, refresh}, "newer"},
		"a refresh, then a copy's first load": {load{theParent, refresh}, load{aCopy, evaluate}, "older"},
		"a copy's refresh, then a refresh":    {load{aCopy, refresh}, load{theParent, refresh}, "newer"},
		"a copy's first load, then a refresh": {load{aCopy, evaluate}, load{theParent, refresh}, "newer"},
		"two copies' refreshes":               {load{aCopy, refresh}, load{aCopy, refresh}, "newer"},
	} {
		t.Run(name, func(t *testing.T) {
			cache := NewInMemoryCache()
			api := newColorAPI(t, "newer")
			parent := api.manager(t, cache)
			first, second := loads.first.by(parent), loads.second.by(parent)

			arrived, release := api.holdFirstRulesFile(t, "older")
			firstLoad := inBackground(t, "the first load", func() error { return loads.first.run(first) })
			arrived()
			secondLoad := inBackground(t, "the second load", func() error { return loads.second.run(second) })
			time.Sleep(20 * time.Millisecond) // time for a request it should not make yet
			if made := api.requests.Load(); made != 2 {
				t.Errorf("expected only the 2 requests of the first load while it runs, got %d", made)
			}
			release()
			if err := firstLoad(); err != nil {
				t.Errorf("the first load: %v", err)
			}
			if err := secondLoad(); err != nil {
				t.Errorf("the second load: %v", err)
			}

			assertColor(t, first, loads.stays)
			assertColor(t, second, loads.stays)
			assertColor(t, restartedOffline(t, cache), loads.stays)
		})
	}
}

// The old entry stays in the cache during a refresh. A load that is still reading it
// when a refresh is called ends first, so it can't bring the old rules back.
func TestALateCacheReadDoesNotReplaceRefreshedRules(t *testing.T) {
	saved := NewInMemoryCache()
	_ = saved.Set(rulesCacheKey, colorFile("saved"), time.Hour)
	cache := &slowReadCache{Cache: saved, arrived: make(chan struct{}), released: make(chan struct{})}
	api := newColorAPI(t, "new")
	manager := api.manager(t, cache)

	evaluated := inBackground(t, "the evaluation", func() string { return colorOf(manager) })
	waitFor(t, cache.arrived, "the cache read")
	refreshed := inBackground(t, "the refresh", func() error { return manager.RefreshRules(context.Background()) })
	time.Sleep(20 * time.Millisecond) // time for a request it should not make yet
	if made := api.requests.Load(); made != 0 {
		t.Errorf("expected no request during the cache read, got %d", made)
	}
	close(cache.released)

	if err := refreshed(); err != nil {
		t.Errorf("the refresh: %v", err)
	}
	if got := evaluated(); got != "saved" && got != "new" {
		t.Errorf("the evaluation: expected the rules of either load, got %q", got)
	}
	assertColor(t, manager, "new")
	assertColor(t, restartedOffline(t, saved), "new")
}

// After a refresh that worked, the rules in use are never older than the ones
// that were live when it was called, whatever else is loading.
func TestManyRefreshesAndEvaluationsAtOnce(t *testing.T) {
	for backend, newCache := range cacheBackends {
		t.Run(backend, func(t *testing.T) {
			var live, files atomic.Int64
			api := newColorAPI(t, "")
			api.answerWith(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != rulesFilePath {
					return false
				}
				if files.Add(1)%5 == 0 {
					w.WriteHeader(http.StatusForbidden)
					return true
				}
				_, _ = io.WriteString(w, colorFile(strconv.FormatInt(live.Load(), 10)))
				return true
			})
			cache := newCache(t)()
			manager := api.manager(t, cache)
			assertColor(t, manager, "0")

			number := func(m *FlagManager) int64 {
				n, err := strconv.ParseInt(colorOf(m), 10, 64)
				if err != nil {
					t.Errorf("an evaluation got no rules: %v", err)
				}
				return n
			}
			var refreshers, readers sync.WaitGroup
			for i := range 6 {
				refreshers.Go(func() {
					target := manager
					if i%3 == 0 {
						target = manager.WithContext(alice)
					}
					for range 20 {
						called := live.Add(1)
						if err := target.RefreshRules(context.Background()); err != nil {
							continue
						}
						if got := number(target); got < called {
							t.Errorf("refreshed at %d, but serving %d", called, got)
						}
					}
				})
			}
			var stop atomic.Bool
			for range 4 {
				readers.Go(func() {
					for ; !stop.Load(); time.Sleep(time.Millisecond) {
						number(manager)
						number(manager.WithContext(bob))
					}
				})
			}
			refreshers.Wait()
			stop.Store(true)
			readers.Wait()

			if saved, inUse := number(restartedOffline(t, cache)), number(manager); saved < inUse {
				t.Errorf("the cache holds %d, older than %d in use", saved, inUse)
			}
		})
	}
}
