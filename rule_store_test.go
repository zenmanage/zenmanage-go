package zenmanage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// What a manager and its copies do when the rules are loaded, reloaded and
// refreshed, and when that fails. These tests run on the fake clock of
// testing/synctest: time passes at once when everything waits, and a test fails
// if it leaves a goroutine that never ends.

// fakeAPI is the API and the CDN, as the transport of an HTTP client. Every
// rules file it gives out has the flag "color", whose value is how often the API
// had been asked for the rules by then: "1" for the first request, and so on.
type fakeAPI struct {
	mu         sync.Mutex
	status     int                  // answers requests for the rules with an error, when set
	statusFor  func() int           // the same, asked for each request
	gate       chan struct{}        // holds requests until it is closed, when set
	latency    func() time.Duration // how long an answer takes, when set
	asked      int                  // requests for where the rules file is, which every try to load it starts with
	open       int                  // requests without an answer
	fetching   bool                 // a rules file was asked for and not given out yet
	overlapped bool                 // two loads ran at the same time
	contexts   []context.Context    // of the requests
}

func (api *fakeAPI) RoundTrip(request *http.Request) (*http.Response, error) {
	number, isFile := strings.CutPrefix(request.URL.Path, "/rules/")
	api.mu.Lock()
	if !isFile {
		api.asked++
		number = strconv.Itoa(api.asked)
	}
	api.open++
	api.overlapped = api.overlapped || api.open > 1 || (api.fetching && !isFile)
	api.contexts = append(api.contexts, request.Context())
	gate, latency := api.gate, api.latency
	api.mu.Unlock()
	defer func() {
		api.mu.Lock()
		api.open--
		api.mu.Unlock()
	}()

	if gate != nil {
		select {
		case <-gate:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	}
	if latency != nil {
		select {
		case <-time.After(latency()):
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	}

	api.mu.Lock()
	defer api.mu.Unlock()
	status := api.status
	if api.statusFor != nil {
		status = api.statusFor()
	}
	api.fetching = !isFile && status == 0
	body := `{"data":{"cdn":"https://cdn.test","path":"/rules/` + number + `"}}`
	if isFile {
		body = colorFile(number)
	}
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

// answer sets the status of the answers from now on. With 403 a load that fails
// is one request, since the SDK doesn't try again. With 500 it is three.
func (api *fakeAPI) answer(status int) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.status = status
}

// hold makes requests wait until the returned function is called.
func (api *fakeAPI) hold() (release func()) {
	api.mu.Lock()
	defer api.mu.Unlock()
	gate := make(chan struct{})
	api.gate = gate
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		close(gate)
		api.gate = nil
	}
}

func (api *fakeAPI) requests() int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.asked
}

// ranTwoLoadsAtOnce reports if a request came while another load was not done.
func (api *fakeAPI) ranTwoLoadsAtOnce() bool {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.overlapped
}

func (api *fakeAPI) manager(t testing.TB, options ...func(*ConfigBuilder)) *FlagManager {
	t.Helper()
	builder := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithUsageReporting(false).
		WithHTTPClient(&http.Client{Transport: api, Timeout: 10 * time.Second})
	for _, option := range options {
		option(builder)
	}
	cfg, err := builder.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return New(cfg).Flags()
}

// useRules puts rules in use without a load.
func useRules(manager *FlagManager, rules RulesResponse) {
	manager.store.state.Store(&ruleState{rules: newFlagIndex(rules), due: time.Now().Add(time.Hour)})
}

func cacheTTL(ttl time.Duration) func(*ConfigBuilder) {
	return func(b *ConfigBuilder) { b.WithCacheTTL(ttl) }
}

func using(cache Cache) func(*ConfigBuilder) {
	return func(b *ConfigBuilder) { b.WithCache(cache) }
}

func loggingTo(logger Logger) func(*ConfigBuilder) {
	return func(b *ConfigBuilder) { b.WithLogger(logger) }
}

// problemLog keeps what is logged at warning level or above, with the reason.
type problemLog struct {
	NullLogger
	mu      sync.Mutex
	entries []string
}

func (l *problemLog) keep(message string, meta map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprintf("%s: %v", message, meta["error"]))
}

func (l *problemLog) Warn(message string, meta map[string]any)  { l.keep(message, meta) }
func (l *problemLog) Error(message string, meta map[string]any) { l.keep(message, meta) }

func (l *problemLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.entries)
}

// inTime runs a test on the fake clock.
func inTime(t *testing.T, name string, test func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}

// copiesOf makes a manager's copies: with a context, with defaults, and a copy of
// a copy.
func copiesOf(manager *FlagManager) []*FlagManager {
	return []*FlagManager{
		manager.WithContext(alice),
		manager.WithDefaults(NewDefaultsCollection()),
		manager.WithContext(bob).WithDefaults(NewDefaultsCollection()),
	}
}

// managersOf is a manager and new copies of it.
func managersOf(manager *FlagManager) []*FlagManager {
	return append(copiesOf(manager), manager)
}

// colorFor is what Single() serves a caller with this context.
func colorFor(ctx context.Context, manager *FlagManager) string {
	flag, err := manager.Single(ctx, "color", "default")
	if err != nil {
		return "error: " + err.Error()
	}
	return flag.AsString()
}

func assertColors(t *testing.T, managers []*FlagManager, want, when string) {
	t.Helper()
	for i, manager := range managers {
		if got := colorFor(context.Background(), manager); got != want {
			t.Errorf("%s: manager %d: expected %q, got %q", when, i, want, got)
		}
	}
}

func assertRequests(t *testing.T, api *fakeAPI, want int, when string) {
	t.Helper()
	if got := api.requests(); got != want {
		t.Errorf("%s: expected %d requests for the rules so far, got %d", when, want, got)
	}
}

// atOnce makes calls at the same time and gives their results.
func atOnce(calls int, call func(i int) string) []string {
	results := make([]string, calls)
	var all sync.WaitGroup
	for i := range calls {
		all.Go(func() { results[i] = call(i) })
	}
	all.Wait()
	return results
}

func assertAll(t *testing.T, got []string, want, when string) {
	t.Helper()
	for i, value := range got {
		if value != want {
			t.Errorf("%s: call %d: expected %q, got %q", when, i, want, value)
		}
	}
}

// pending is a call that runs beside the test.
type pending[T any] struct {
	value T
	done  chan struct{}
}

// begin starts a call and returns once it waits for something, or has ended.
func begin[T any](call func() T) *pending[T] {
	p := &pending[T]{done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.value = call()
	}()
	synctest.Wait()
	return p
}

func (p *pending[T]) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *pending[T]) result() T {
	<-p.done
	return p.value
}

func beginColor(ctx context.Context, manager *FlagManager) *pending[string] {
	return begin(func() string { return colorFor(ctx, manager) })
}

func beginRefresh(ctx context.Context, manager *FlagManager) *pending[error] {
	return begin(func() error { return manager.RefreshRules(ctx) })
}

func forbidden(err error) bool { return fetchError(http.StatusForbidden)(err) }

// --- 1. A manager and its copies share the rules, and everything about them ---

func TestAManagerAndItsCopiesShareTheRules(t *testing.T) {
	bg := context.Background()

	inTime(t, "one load serves copies made before and after it", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t)
		early := copiesOf(manager)

		assertColors(t, early, "1", "copies made before the load, one of which loads")
		assertColors(t, managersOf(manager), "1", "the manager and new copies")
		assertRequests(t, api, 1, "after 7 evaluations")
	})

	inTime(t, "a reload by any of them serves all", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t, cacheTTL(time.Minute))
		early := copiesOf(manager)
		assertColors(t, managersOf(manager), "1", "the first load")

		time.Sleep(61 * time.Second)

		assertColors(t, early, "2", "after the TTL, in copies made before the first load")
		assertColors(t, managersOf(manager), "2", "after the TTL, in the manager and new copies")
		assertRequests(t, api, 2, "after the reload")
	})

	inTime(t, "a refresh of any of them serves all", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t)
		everyone := append(copiesOf(manager), managersOf(manager)...)
		assertColors(t, everyone, "1", "the first load")

		for i, refreshed := range everyone {
			if err := refreshed.RefreshRules(bg); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			assertColors(t, everyone, strconv.Itoa(i+2), "after a refresh")
		}
	})

	inTime(t, "a failed load by any of them makes all wait", func(t *testing.T) {
		api := &fakeAPI{status: http.StatusInternalServerError}
		manager := api.manager(t)
		early := copiesOf(manager)

		assertColors(t, early, "default", "copies made before the load")
		assertColors(t, managersOf(manager), "default", "the manager and new copies")
		assertRequests(t, api, 3, "after 7 evaluations: the tries of one load")
	})

	inTime(t, "a failed reload by any of them makes all wait", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t, cacheTTL(time.Minute))
		early := copiesOf(manager)
		assertColors(t, []*FlagManager{manager}, "1", "the first load")
		api.answer(http.StatusInternalServerError)

		time.Sleep(61 * time.Second)

		assertColors(t, early, "1", "copies made before the first load")
		assertColors(t, managersOf(manager), "1", "the manager and new copies")
		assertRequests(t, api, 4, "after the tries of one reload")
	})
}

// --- 2. One load at a time ---

func TestOneLoadAtATime(t *testing.T) {
	bg := context.Background()

	inTime(t, "evaluations share the first load", func(t *testing.T) {
		api := &fakeAPI{latency: func() time.Duration { return time.Second }}
		managers := managersOf(api.manager(t))

		got := atOnce(12, func(i int) string { return colorFor(bg, managers[i%len(managers)]) })

		assertAll(t, got, "1", "12 at once")
		assertRequests(t, api, 1, "after 12 at once")
	})

	inTime(t, "evaluations share a first load that fails", func(t *testing.T) {
		api := &fakeAPI{status: http.StatusInternalServerError}
		managers := managersOf(api.manager(t))

		got := atOnce(12, func(i int) string { return colorFor(bg, managers[i%len(managers)]) })

		assertAll(t, got, "default", "12 at once")
		assertRequests(t, api, 3, "after 12 at once: the tries of one load")
	})

	inTime(t, "evaluations during a reload get the old rules at once", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t, cacheTTL(time.Minute))
		assertColors(t, []*FlagManager{manager}, "1", "the first load")
		time.Sleep(61 * time.Second)

		release := api.hold()
		reload := beginColor(bg, manager)
		started := time.Now()
		assertColors(t, managersOf(manager), "1", "during the reload")
		if waited := time.Since(started); waited != 0 {
			t.Errorf("expected nobody to wait for the reload, but it took %s", waited)
		}
		release()

		if got := reload.result(); got != "2" {
			t.Errorf("the evaluation that found the rules due: expected %q, got %q", "2", got)
		}
		assertColors(t, managersOf(manager), "2", "after the reload")
		assertRequests(t, api, 2, "after the reload")
	})

	// The refreshes were called after the load asked for its rules, so those are not
	// new enough for them. One more load is, for all of them.
	for name, load := range map[string]struct {
		loaded int // how many loads there were before
		by     func(*FlagManager) *pending[string]
	}{
		"a first load": {0, func(m *FlagManager) *pending[string] { return beginColor(bg, m) }},
		"a reload":     {1, func(m *FlagManager) *pending[string] { return beginColor(bg, m) }},
		"a refresh": {1, func(m *FlagManager) *pending[string] {
			return begin(func() string { return fmt.Sprint(m.RefreshRules(bg)) })
		}},
		"a refresh that is the first load": {0, func(m *FlagManager) *pending[string] {
			return begin(func() string { return fmt.Sprint(m.RefreshRules(bg)) })
		}},
	} {
		inTime(t, "refreshes during "+name+" wait and then ask again", func(t *testing.T) {
			api := &fakeAPI{}
			manager := api.manager(t, cacheTTL(time.Minute))
			if load.loaded > 0 {
				assertColors(t, []*FlagManager{manager}, "1", "the first load")
				time.Sleep(61 * time.Second)
			}

			release := api.hold()
			first := load.by(manager)
			refreshes := make([]*pending[error], 0, 4)
			for _, m := range managersOf(manager) {
				refreshes = append(refreshes, beginRefresh(bg, m))
			}
			assertRequests(t, api, load.loaded+1, "while the load is held")
			for _, refresh := range refreshes {
				if refresh.ended() {
					t.Error("a refresh did not wait for the load before it")
				}
			}
			release()

			for _, refresh := range refreshes {
				if err := refresh.result(); err != nil {
					t.Errorf("refresh: %v", err)
				}
			}
			assertColors(t, managersOf(manager), strconv.Itoa(load.loaded+2), "after the refreshes")
			assertRequests(t, api, load.loaded+2, "the load, and one for 4 refreshes")
			first.result()
			if api.ranTwoLoadsAtOnce() {
				t.Error("two loads ran at the same time")
			}
		})
	}

	inTime(t, "a refresh after the first load failed gets rules", func(t *testing.T) {
		api := &fakeAPI{status: http.StatusForbidden}
		manager := api.manager(t)

		release := api.hold()
		evaluation := beginColor(bg, manager)
		refresh := beginRefresh(bg, manager)
		var once sync.Once
		api.statusFor = func() int { // only the first load fails
			status := 0
			once.Do(func() { status = http.StatusForbidden })
			return status
		}
		release()

		if got := evaluation.result(); got != "default" {
			t.Errorf("the evaluation shares the failed load: expected the default, got %q", got)
		}
		if err := refresh.result(); err != nil {
			t.Errorf("refresh: %v", err)
		}
		assertColors(t, managersOf(manager), "2", "after the refresh")
	})
}

// A load can end between an evaluation's look at the rules and its turn to start one.
func TestAnEvaluationThatComesTooLateForALoad(t *testing.T) {
	inTime(t, "starts no other", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t)
		assertColors(t, []*FlagManager{manager}, "1", "the load")
		if load := manager.store.loadIfDue(context.Background()); load != nil {
			t.Error("expected nothing to wait for")
		}
		synctest.Wait()
		assertRequests(t, api, 1, "afterwards")
	})
}

// --- 3. The wait after a failed load ---

func TestTheWaitAfterAFailedLoad(t *testing.T) {
	bg := context.Background()
	for name, wait := range map[string]struct {
		ttl          time.Duration
		still, again time.Duration
	}{
		"30 seconds with a TTL of an hour":        {time.Hour, 29 * time.Second, 31 * time.Second},
		"30 seconds with rules that never expire": {0, 29 * time.Second, 31 * time.Second},
		"the TTL when that is shorter":            {10 * time.Second, 9 * time.Second, 11 * time.Second},
	} {
		// The clock starts when the load ends. assert expects it to have just failed.
		assertWait := func(t *testing.T, api *fakeAPI, manager *FlagManager, served string) {
			t.Helper()
			asked := api.requests()
			assertColors(t, managersOf(manager), served, "right after the failed load")
			time.Sleep(wait.still)
			assertColors(t, managersOf(manager), served, "during the wait")
			if _, err := manager.All(bg); err != nil {
				t.Errorf("All: %v", err)
			}
			assertRequests(t, api, asked, "during the wait")
			time.Sleep(wait.again - wait.still)
			assertColors(t, managersOf(manager), served, "after the wait")
			assertRequests(t, api, asked+1, "after the wait")

			// That one failed as well, so there is another wait, and then it works.
			api.answer(0)
			time.Sleep(wait.still)
			assertColors(t, managersOf(manager), served, "during the second wait")
			assertRequests(t, api, asked+1, "during the second wait")
			time.Sleep(wait.again - wait.still)
			assertColors(t, managersOf(manager), strconv.Itoa(asked+2), "once a load works")
			assertRequests(t, api, asked+2, "once a load works")
		}

		inTime(t, name+"/after a first load", func(t *testing.T) {
			api := &fakeAPI{status: http.StatusForbidden}
			manager := api.manager(t, cacheTTL(wait.ttl))
			assertColors(t, []*FlagManager{manager}, "default", "the failed load")
			assertWait(t, api, manager, "default")
		})

		if wait.ttl > 0 {
			inTime(t, name+"/after a reload", func(t *testing.T) {
				api := &fakeAPI{}
				manager := api.manager(t, cacheTTL(wait.ttl))
				assertColors(t, []*FlagManager{manager}, "1", "the first load")
				time.Sleep(wait.ttl + time.Second)
				api.answer(http.StatusForbidden)
				assertColors(t, []*FlagManager{manager}, "1", "the failed reload")
				assertRequests(t, api, 2, "after the failed reload")
				assertWait(t, api, manager, "1")
			})
		}

		inTime(t, name+"/after a refresh", func(t *testing.T) {
			api := &fakeAPI{}
			manager := api.manager(t, cacheTTL(wait.ttl))
			assertColors(t, []*FlagManager{manager}, "1", "the first load")
			api.answer(http.StatusForbidden)
			if err := manager.RefreshRules(bg); !forbidden(err) {
				t.Errorf("expected the refresh to fail with the 403, got %v", err)
			}
			assertWait(t, api, manager, "1")
		})

		inTime(t, name+"/after a refresh during the wait, from that moment", func(t *testing.T) {
			api := &fakeAPI{status: http.StatusForbidden}
			manager := api.manager(t, cacheTTL(wait.ttl))
			assertColors(t, []*FlagManager{manager}, "default", "the failed load")
			time.Sleep(wait.still)
			if err := manager.RefreshRules(bg); !forbidden(err) {
				t.Errorf("expected the refresh to ask and fail with the 403, got %v", err)
			}
			assertRequests(t, api, 2, "after the refresh")
			assertWait(t, api, manager, "default")
		})
	}

	inTime(t, "a refresh that works ends it", func(t *testing.T) {
		api := &fakeAPI{status: http.StatusForbidden}
		manager := api.manager(t)
		assertColors(t, []*FlagManager{manager}, "default", "the failed load")
		api.answer(0)

		if err := manager.RefreshRules(bg); err != nil {
			t.Fatalf("refresh: %v", err)
		}

		assertColors(t, managersOf(manager), "2", "after the refresh")
		time.Sleep(59 * time.Minute)
		assertColors(t, managersOf(manager), "2", "for the whole TTL")
		assertRequests(t, api, 2, "for the whole TTL")
	})
}

// --- 4. Reloading after the cache TTL ---

func TestReloadingAfterTheTTL(t *testing.T) {
	bg := context.Background()

	for name, cache := range map[string]func(*testing.T) Cache{
		"memory":                       func(*testing.T) Cache { return NewInMemoryCache() },
		"file system":                  func(t *testing.T) Cache { return NewFileSystemCache(t.TempDir()) },
		"null":                         func(*testing.T) Cache { return NewNullCache() },
		"a cache that ignores the TTL": func(*testing.T) Cache { return foreverCache{NewInMemoryCache()} },
	} {
		inTime(t, "asks the API, with the cache: "+name, func(t *testing.T) {
			api := &fakeAPI{}
			manager := api.manager(t, cacheTTL(10*time.Second), using(cache(t)))
			for load := 1; load <= 3; load++ {
				assertColors(t, managersOf(manager), strconv.Itoa(load), "after a load")
				time.Sleep(9 * time.Second)
				assertColors(t, managersOf(manager), strconv.Itoa(load), "before the TTL is over")
				assertRequests(t, api, load, "before the TTL is over")
				time.Sleep(time.Second) // exactly the TTL
			}
		})
	}

	inTime(t, "never happens with a TTL of 0", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t, cacheTTL(0))
		assertColors(t, managersOf(manager), "1", "the first load")
		time.Sleep(1000 * time.Hour)
		assertColors(t, managersOf(manager), "1", "much later")
		assertRequests(t, api, 1, "much later")
	})

	// The cache still has the rules that the refresh was to replace, and they are
	// well within their TTL.
	inTime(t, "a failed refresh is followed by a load from the API, not from the cache", func(t *testing.T) {
		api := &fakeAPI{}
		cache := NewInMemoryCache()
		manager := api.manager(t, using(cache))
		assertColors(t, []*FlagManager{manager}, "1", "the first load")
		time.Sleep(time.Minute)
		api.answer(http.StatusForbidden)
		if err := manager.RefreshRules(bg); !forbidden(err) {
			t.Errorf("expected the 403, got %v", err)
		}
		if _, found, _ := cache.Get(rulesCacheKey); !found {
			t.Error("expected the refresh to leave the cache alone")
		}

		time.Sleep(31 * time.Second)
		assertColors(t, managersOf(manager), "1", "the load after the wait, which fails")
		assertRequests(t, api, 3, "after the wait")
		api.answer(0)
		time.Sleep(31 * time.Second)
		assertColors(t, managersOf(manager), "4", "the load after the second wait")
	})

	// Rules that another process saved are newer than the ones in memory here, but the
	// refresh asked for newer ones still.
	inTime(t, "a failed refresh keeps loads away from the cache until the API answers", func(t *testing.T) {
		api := &fakeAPI{}
		shared := NewInMemoryCache()
		one, other := api.manager(t, using(shared)), api.manager(t, using(shared))
		assertColors(t, []*FlagManager{one}, "1", "the first load")
		time.Sleep(time.Minute)
		if err := other.RefreshRules(bg); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		api.answer(http.StatusForbidden)
		if err := one.RefreshRules(bg); !forbidden(err) {
			t.Errorf("expected the 403, got %v", err)
		}

		for failed := 4; failed <= 5; failed++ {
			time.Sleep(31 * time.Second)
			assertColors(t, managersOf(one), "1", "after a wait, in the outage")
			assertRequests(t, api, failed, "after a wait, in the outage")
		}
		api.answer(0)
		time.Sleep(31 * time.Second)
		assertColors(t, managersOf(one), "6", "after the outage")
	})

	// An app can refresh before it evaluates anything. The rules an earlier run
	// saved are then the old rules.
	inTime(t, "a failed refresh as the first load serves the saved rules, then asks the API", func(t *testing.T) {
		api := &fakeAPI{}
		cache := NewInMemoryCache()
		assertColors(t, []*FlagManager{api.manager(t, using(cache))}, "1", "the earlier run")
		time.Sleep(time.Minute)

		log := &problemLog{}
		restarted := api.manager(t, using(cache), loggingTo(log))
		api.answer(http.StatusForbidden)
		if err := restarted.RefreshRules(bg); !forbidden(err) {
			t.Errorf("expected the 403, got %v", err)
		}
		assertColors(t, managersOf(restarted), "1", "during the wait")
		assertRequests(t, api, 2, "during the wait")
		assertOneWarning(t, log, "old rules", "403")

		api.answer(0)
		time.Sleep(31 * time.Second)
		assertColors(t, managersOf(restarted), "3", "after the wait")
	})

	inTime(t, "rules from the cache are used for the rest of their TTL", func(t *testing.T) {
		api := &fakeAPI{}
		cache := NewInMemoryCache()
		assertColors(t, []*FlagManager{api.manager(t, using(cache))}, "1", "the earlier run")
		time.Sleep(50 * time.Minute)

		restarted := api.manager(t, using(cache))
		assertColors(t, managersOf(restarted), "1", "from the cache")
		time.Sleep(9 * time.Minute)
		assertColors(t, managersOf(restarted), "1", "59 minutes old")
		assertRequests(t, api, 1, "59 minutes old")
		time.Sleep(2 * time.Minute)
		assertColors(t, managersOf(restarted), "2", "61 minutes old")
	})

	inTime(t, "newer rules that another process saved are used", func(t *testing.T) {
		api := &fakeAPI{}
		shared := NewInMemoryCache()
		one, other := api.manager(t, using(shared)), api.manager(t, using(shared))
		assertColors(t, []*FlagManager{one}, "1", "the first load")
		time.Sleep(30 * time.Minute)
		if err := other.RefreshRules(bg); err != nil {
			t.Fatalf("refresh: %v", err)
		}

		time.Sleep(31 * time.Minute)
		assertColors(t, managersOf(one), "2", "after the TTL")
		assertRequests(t, api, 2, "after the TTL")
	})

	// The SDK didn't write such an entry. An app may have, to start from a rules file
	// of its own. It is good for one TTL, and never replaces rules in memory.
	inTime(t, "an entry that doesn't say how old it is counts as new", func(t *testing.T) {
		api := &fakeAPI{}
		cache := foreverCache{NewInMemoryCache()}
		_ = cache.Set(rulesCacheKey, colorFile("seeded"), 0)
		manager := api.manager(t, using(cache))
		assertColors(t, managersOf(manager), "seeded", "the first load")
		time.Sleep(61 * time.Minute)
		assertColors(t, managersOf(manager), "1", "after the TTL")
	})
}

// foreverCache is a custom cache that doesn't look at the TTL it is given.
type foreverCache struct{ Cache }

func (c foreverCache) Set(key, value string, _ time.Duration) error {
	return c.Cache.Set(key, value, 0)
}

// readOnlyCache is a cache that can't be changed, such as files without write access.
type readOnlyCache struct{ Cache }

func (readOnlyCache) Set(string, string, time.Duration) error { return errors.New("read-only") }
func (readOnlyCache) Delete(string) error                     { return errors.New("read-only") }

// setLog is a cache that remembers the lifetimes it was given.
type setLog struct {
	Cache
	lifetimes []time.Duration
}

func (c *setLog) Set(key, value string, ttl time.Duration) error {
	c.lifetimes = append(c.lifetimes, ttl)
	return c.Cache.Set(key, value, ttl)
}

// The cache keeps the rules for 30 days past the TTL, for an app that restarts
// while the API is down. They are used only when the API fails.
func TestSavedRulesPastTheirTTL(t *testing.T) {
	bg := context.Background()
	const day = 24 * time.Hour

	// saveRules is an earlier run of the app, with a TTL of an hour.
	saveRules := func(t *testing.T, api *fakeAPI, cache Cache) {
		t.Helper()
		assertColors(t, []*FlagManager{api.manager(t, using(cache))}, "1", "the earlier run")
	}

	for name, newBackend := range cacheBackends {
		for age, wait := range map[string]time.Duration{
			"just past the TTL":        time.Hour + time.Second,
			"almost 30 days past that": time.Hour + 30*day - time.Minute,
		} {
			inTime(t, "serve a restart in an outage, "+age+", "+name, func(t *testing.T) {
				api, open := &fakeAPI{}, newBackend(t)
				saveRules(t, api, open())
				time.Sleep(wait)
				api.answer(http.StatusInternalServerError)

				log := &problemLog{}
				restarted := api.manager(t, using(open()), loggingTo(log))
				assertColors(t, managersOf(restarted), "1", "after the restart")
				assertRequests(t, api, 4, "after the restart: the API was asked first, three times")
				assertOneWarning(t, log, "old rules", "500")

				api.answer(0)
				time.Sleep(29 * time.Second)
				assertColors(t, managersOf(restarted), "1", "during the wait")
				assertRequests(t, api, 4, "during the wait")
				time.Sleep(2 * time.Second)
				assertColors(t, managersOf(restarted), "5", "after the wait")
			})
		}

		inTime(t, "don't serve a restart when the API works, "+name, func(t *testing.T) {
			api, open := &fakeAPI{}, newBackend(t)
			saveRules(t, api, open())
			time.Sleep(time.Hour + time.Second)
			assertColors(t, managersOf(api.manager(t, using(open()))), "2", "after the restart")
		})

		inTime(t, "are gone after 30 days, "+name, func(t *testing.T) {
			api, open := &fakeAPI{}, newBackend(t)
			saveRules(t, api, open())
			time.Sleep(time.Hour + 30*day + time.Second)
			api.answer(http.StatusForbidden)

			log := &problemLog{}
			assertColors(t, managersOf(api.manager(t, using(open()), loggingTo(log))), "default", "after the restart")
			assertOneWarning(t, log, "defaults", "403")
		})

		inTime(t, "don't get old with a TTL of 0, "+name, func(t *testing.T) {
			api, open := &fakeAPI{}, newBackend(t)
			assertColors(t, []*FlagManager{api.manager(t, using(open()), cacheTTL(0))}, "1", "the earlier run")
			time.Sleep(365 * day)
			assertColors(t, managersOf(api.manager(t, using(open()), cacheTTL(0))), "1", "a year later")
			assertRequests(t, api, 1, "a year later")
		})

		// Release 2.1.0 uses what it finds under its key, however old, and never loads
		// again. An app that goes back to it must not get rules that were kept.
		inTime(t, "are not where release 2.1.0 looks, "+name, func(t *testing.T) {
			open := newBackend(t)
			saveRules(t, &fakeAPI{}, open())
			for _, key := range []string{"zenmanage_rules_v2", "zenmanage_rules"} {
				if entry, found, err := open().Get(key); found || err != nil {
					t.Errorf("%s: expected no entry, got %q, %v", key, entry, err)
				}
			}
		})
	}

	for name, lifetime := range map[string]struct{ ttl, want time.Duration }{
		"an hour":     {time.Hour, time.Hour + 30*day},
		"ten seconds": {10 * time.Second, 10*time.Second + 30*day},
		"0":           {0, 0},
		"the longest": {math.MaxInt64, math.MaxInt64},
	} {
		inTime(t, "how long the cache is told to keep them with a TTL of "+name, func(t *testing.T) {
			cache := &setLog{Cache: NewInMemoryCache()}
			manager := (&fakeAPI{}).manager(t, using(cache), cacheTTL(lifetime.ttl))
			assertColors(t, []*FlagManager{manager}, "1", "the first load")
			if !slices.Equal(cache.lifetimes, []time.Duration{lifetime.want}) {
				t.Errorf("expected one entry for %s, got %s", lifetime.want, cache.lifetimes)
			}
		})
	}

	// Processes can share a cache. Of the old rules in memory and in the cache, the
	// newer ones are served. Otherwise a process with few requests would serve values
	// from long ago, though newer ones are at hand.
	inTime(t, "replace older rules in memory when a reload fails", func(t *testing.T) {
		api, shared := &fakeAPI{}, NewInMemoryCache()
		process := func() *FlagManager { return api.manager(t, using(shared), cacheTTL(10*time.Second)) }
		quiet, refreshing, busy := process(), process(), process()
		assertColors(t, []*FlagManager{quiet, refreshing}, "1", "the first load")
		time.Sleep(time.Hour)
		assertColors(t, []*FlagManager{busy}, "2", "another process, an hour later")
		time.Sleep(11 * time.Second)
		api.answer(http.StatusForbidden)

		log := &problemLog{}
		quiet.store.logger = log
		assertColors(t, managersOf(quiet), "2", "after a failed reload")
		assertRequests(t, api, 3, "after a failed reload")
		assertOneWarning(t, log, "old rules", "403")

		if err := refreshing.RefreshRules(bg); !forbidden(err) {
			t.Errorf("expected the 403, got %v", err)
		}
		assertColors(t, managersOf(refreshing), "1", "after a failed refresh, which changes nothing")
	})

	inTime(t, "don't replace newer rules in memory when a reload fails", func(t *testing.T) {
		api, cache := &fakeAPI{}, NewInMemoryCache()
		saveRules(t, api, cache)
		time.Sleep(time.Hour + time.Second)
		manager := api.manager(t, using(readOnlyCache{cache}))
		assertColors(t, managersOf(manager), "2", "a load that can't be saved")
		time.Sleep(time.Hour + time.Second)
		api.answer(http.StatusForbidden)
		assertColors(t, managersOf(manager), "2", "after a failed reload")
	})
}

// --- 5. All() without rules ---

func TestAllWithoutRules(t *testing.T) {
	bg := context.Background()
	values := map[string]any{
		"a-bool":   true,
		"b-string": "text",
		"c-int":    7,
		"d-float":  1.5,
		"e-object": map[string]any{"mode": "dark"},
		"f-array":  []any{"x"},
		"g-typed":  map[string]string{"k": "v"},
		"h-nil":    nil,
	}
	describe := func(flag Flag) string {
		return fmt.Sprintf("%s %s %s %s %#v", flag.Key(), flag.Name(), flag.Version(), flag.Type(), flag.Value())
	}

	inTime(t, "serves the defaults as Single does", func(t *testing.T) {
		api := &fakeAPI{status: http.StatusForbidden}
		manager := api.manager(t).WithDefaults(DefaultsFromMap(values))

		for _, when := range []string{"the failed load", "during the wait"} {
			flags, err := manager.All(bg)
			if err != nil {
				t.Fatalf("%s: %v", when, err)
			}
			got, want := make([]string, 0), make([]string, 0)
			for _, flag := range flags {
				got = append(got, describe(flag))
			}
			for _, key := range []string{"a-bool", "b-string", "c-int", "d-float", "e-object", "f-array", "g-typed", "h-nil"} {
				flag, err := manager.Single(bg, key)
				if err != nil {
					t.Fatalf("Single(%q): %v", key, err)
				}
				want = append(want, describe(flag))
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: expected\n%q, got\n%q", when, want, got)
			}
		}
		assertRequests(t, api, 1, "after both")
	})

	for name, defaults := range map[string]*DefaultsCollection{"no collection": nil, "an empty collection": NewDefaultsCollection()} {
		inTime(t, "is empty with "+name, func(t *testing.T) {
			manager := (&fakeAPI{status: http.StatusForbidden}).manager(t).WithDefaults(defaults)
			for range 2 {
				if flags, err := manager.All(bg); err != nil || flags == nil || len(flags) != 0 {
					t.Errorf("expected an empty list, got %v (error: %v)", flags, err)
				}
			}
		})
	}

	inTime(t, "never adds defaults to rules", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t, cacheTTL(time.Minute)).WithDefaults(DefaultsFromMap(values))
		for _, status := range []int{0, http.StatusForbidden} {
			api.answer(status)
			flags, err := manager.All(bg)
			if err != nil || len(flags) != 1 || flags[0].AsString() != "1" {
				t.Errorf("status %d: expected only the flag in the rules, got %v (error: %v)", status, flags, err)
			}
			time.Sleep(61 * time.Second)
		}
	})

	// An environment without flags has rules: they say that there is none.
	inTime(t, "never adds defaults to rules without flags", func(t *testing.T) {
		cache := NewInMemoryCache()
		_ = cache.Set(rulesCacheKey, `{"version":"1","flags":[]}`, time.Minute)
		api := &fakeAPI{status: http.StatusForbidden}
		manager := api.manager(t, using(cache), cacheTTL(time.Minute)).WithDefaults(DefaultsFromMap(values))
		for _, when := range []string{"loaded", "after a failed reload"} {
			if flags, err := manager.All(bg); err != nil || len(flags) != 0 {
				t.Errorf("%s: expected no flags, got %v (error: %v)", when, flags, err)
			}
			time.Sleep(61 * time.Second)
		}
	})

	inTime(t, "still returns other errors", func(t *testing.T) {
		cache := NewInMemoryCache()
		_ = cache.Set(rulesCacheKey, `{"version":"1","flags":[{"version":"1","type":"string","key":"color","target":{"value":{"value":{"string":"x"}}},"rules":[`+
			`{"clauses":[{"attribute":"country","operator":"regex","value":"("}],"value":{"value":{"string":"y"}}}]}]}`, time.Hour)
		manager := (&fakeAPI{}).manager(t, using(cache)).
			WithContext(NewContext("user", "u-1", "", []Attribute{NewAttribute("country", []string{"US"})})).
			WithDefaults(DefaultsFromMap(values))
		var invalid *EvaluationError
		if flags, err := manager.All(bg); !errors.As(err, &invalid) || flags != nil {
			t.Errorf("expected only the evaluation error, got %v (error: %v)", flags, err)
		}
	})
}

// --- 6. One warning for each failed load ---

// assertOneWarning expects one entry, that says that the load failed, why, and
// what is served instead.
func assertOneWarning(t *testing.T, log *problemLog, served, reason string) {
	t.Helper()
	entries := log.all()
	if len(entries) != 1 {
		t.Errorf("expected one warning, got %d: %q", len(entries), entries)
		return
	}
	for _, part := range []string{"failed", "rules", served, reason} {
		if !strings.Contains(entries[0], part) {
			t.Errorf("expected the warning to have %q, got %q", part, entries[0])
		}
	}
}

func TestOneWarningForAFailedLoad(t *testing.T) {
	bg := context.Background()
	evaluations := map[string]func(*FlagManager) []string{
		"three in turn": func(m *FlagManager) []string {
			return []string{colorFor(bg, m), colorFor(bg, m), colorFor(bg, m)}
		},
		"twelve at once, on copies too": func(m *FlagManager) []string {
			managers := managersOf(m)
			return atOnce(12, func(i int) string { return colorFor(bg, managers[i%len(managers)]) })
		},
	}
	for name, evaluate := range evaluations {
		inTime(t, name+"/without old rules", func(t *testing.T) {
			log := &problemLog{}
			manager := (&fakeAPI{status: http.StatusInternalServerError}).manager(t, loggingTo(log))
			assertAll(t, evaluate(manager), "default", name)
			_, _ = manager.All(bg)
			assertOneWarning(t, log, "defaults", "500")
		})
		inTime(t, name+"/with old rules", func(t *testing.T) {
			log := &problemLog{}
			api := &fakeAPI{}
			manager := api.manager(t, loggingTo(log), cacheTTL(time.Minute))
			assertColors(t, []*FlagManager{manager}, "1", "the first load")
			time.Sleep(61 * time.Second)
			api.answer(http.StatusInternalServerError)
			assertAll(t, evaluate(manager), "1", name)
			assertOneWarning(t, log, "old rules", "500")
		})
	}

	inTime(t, "refreshes that share a load", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{}
		manager := api.manager(t, loggingTo(log))
		assertColors(t, []*FlagManager{manager}, "1", "the first load")

		release := api.hold()
		first := beginRefresh(bg, manager)
		waiting := []*pending[error]{beginRefresh(bg, manager), beginRefresh(bg, manager.WithContext(alice))}
		release()
		if err := first.result(); err != nil {
			t.Errorf("the first refresh: %v", err)
		}
		_ = waiting[0].result()
		_ = waiting[1].result()
		if entries := log.all(); len(entries) != 0 {
			t.Errorf("expected no warnings, got %q", entries)
		}

		api.answer(http.StatusForbidden)
		if err := manager.RefreshRules(bg); !forbidden(err) {
			t.Errorf("expected the 403, got %v", err)
		}
		assertOneWarning(t, log, "old rules", "403")
	})

	inTime(t, "one more for each load after the wait", func(t *testing.T) {
		log := &problemLog{}
		manager := (&fakeAPI{status: http.StatusForbidden}).manager(t, loggingTo(log))
		for range 4 {
			assertColors(t, managersOf(manager), "default", "in an outage")
			time.Sleep(31 * time.Second)
		}
		if entries := log.all(); len(entries) != 4 {
			t.Errorf("expected 4 warnings for 4 failed loads, got %q", entries)
		}
	})
}

// --- The caller's context ---

type traceKey struct{}

func TestTheCallersContext(t *testing.T) {
	bg := context.Background()

	inTime(t, "a caller that leaves doesn't take the load with it", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{}
		manager := api.manager(t, loggingTo(log))
		release := api.hold()
		ctx, cancel := context.WithCancel(bg)
		starter, sharer := beginColor(ctx, manager), beginColor(bg, manager.WithContext(alice))

		cancel()
		if got := starter.result(); got != "default" {
			t.Errorf("the caller that left: expected the default, got %q", got)
		}
		synctest.Wait()
		if sharer.ended() {
			t.Error("the other caller stopped waiting")
		}
		release()
		if got := sharer.result(); got != "1" {
			t.Errorf("the other caller: expected the rules, got %q", got)
		}
		assertRequests(t, api, 1, "after both")
		if entries := log.all(); len(entries) != 0 {
			t.Errorf("expected no warnings, got %q", entries)
		}
	})

	inTime(t, "a caller that shares a load can leave", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t)
		release := api.hold()
		starter := beginColor(bg, manager)
		ctx, cancel := context.WithTimeout(bg, time.Second)
		defer cancel()

		started := time.Now()
		if got := colorFor(ctx, manager); got != "default" {
			t.Errorf("the caller that left: expected the default, got %q", got)
		}
		if waited := time.Since(started); waited != time.Second {
			t.Errorf("expected it to leave when its context ended, after 1s, got %s", waited)
		}
		release()
		if got := starter.result(); got != "1" {
			t.Errorf("the other caller: expected the rules, got %q", got)
		}
	})

	inTime(t, "a load that nobody waits for goes on", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{}
		manager := api.manager(t, loggingTo(log))
		release := api.hold()
		ctx, cancel := context.WithCancel(bg)
		starter := beginColor(ctx, manager)
		all := begin(func() string {
			flags, err := manager.WithDefaults(DefaultsFromMap(map[string]any{"color": "collection"})).All(ctx)
			if err != nil || len(flags) != 1 {
				return fmt.Sprintf("%v (error: %v)", flags, err)
			}
			return flags[0].AsString()
		})
		cancel()
		if got := starter.result(); got != "default" {
			t.Errorf("Single: expected the default, got %q", got)
		}
		if got := all.result(); got != "collection" {
			t.Errorf("All: expected the defaults collection, got %q", got)
		}
		release()
		synctest.Wait()

		assertColors(t, managersOf(manager), "1", "afterwards")
		assertRequests(t, api, 1, "afterwards")
		if entries := log.all(); len(entries) != 0 {
			t.Errorf("expected no warnings, got %q", entries)
		}
	})

	inTime(t, "a reload whose caller leaves goes on", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{}
		manager := api.manager(t, loggingTo(log), cacheTTL(time.Minute))
		assertColors(t, []*FlagManager{manager}, "1", "the first load")
		time.Sleep(61 * time.Second)

		release := api.hold()
		ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
		defer cancel()
		started := time.Now()
		if got := colorFor(ctx, manager); got != "1" {
			t.Errorf("the caller that left: expected the old rules, got %q", got)
		}
		if waited := time.Since(started); waited != 50*time.Millisecond {
			t.Errorf("expected it to leave after 50ms, got %s", waited)
		}
		release()
		synctest.Wait()
		assertColors(t, managersOf(manager), "2", "afterwards")
		assertRequests(t, api, 2, "afterwards")
		if entries := log.all(); len(entries) != 0 {
			t.Errorf("expected no warnings, got %q", entries)
		}
	})

	inTime(t, "a refresh whose caller leaves goes on", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{}
		manager := api.manager(t, loggingTo(log))
		assertColors(t, []*FlagManager{manager}, "1", "the first load")

		release := api.hold()
		ctx, cancel := context.WithCancel(bg)
		refresh := beginRefresh(ctx, manager)
		cancel()
		if err := refresh.result(); err != context.Canceled {
			t.Errorf("expected the error of the context, got %v", err)
		}
		assertColors(t, managersOf(manager), "1", "while it goes on")
		release()
		synctest.Wait()
		assertColors(t, managersOf(manager), "2", "afterwards")
		assertRequests(t, api, 2, "afterwards")
		if entries := log.all(); len(entries) != 0 {
			t.Errorf("expected no warnings, got %q", entries)
		}
	})

	inTime(t, "a refresh that never got its turn makes no request", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t)
		release := api.hold()
		load := beginColor(bg, manager)
		ctx, cancel := context.WithTimeout(bg, time.Second)
		defer cancel()
		if err := manager.RefreshRules(ctx); err != context.DeadlineExceeded {
			t.Errorf("expected the error of the context, got %v", err)
		}
		release()
		if got := load.result(); got != "1" {
			t.Errorf("the load before it: expected the rules, got %q", got)
		}
		synctest.Wait()
		assertRequests(t, api, 1, "afterwards")
	})

	inTime(t, "a refresh that others wait for keeps its turn", func(t *testing.T) {
		api := &fakeAPI{}
		manager := api.manager(t)
		release := api.hold()
		load := beginColor(bg, manager)
		ctx, cancel := context.WithCancel(bg)
		leaves, stays := beginRefresh(ctx, manager), beginRefresh(bg, manager)
		cancel()
		if err := leaves.result(); err != context.Canceled {
			t.Errorf("expected the error of the context, got %v", err)
		}
		release()
		load.result()
		if err := stays.result(); err != nil {
			t.Errorf("the refresh that stayed: %v", err)
		}
		assertColors(t, managersOf(manager), "2", "afterwards")
	})

	inTime(t, "a context that is over asks for nothing", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{}
		manager := api.manager(t, loggingTo(log), cacheTTL(time.Minute))
		over, cancel := context.WithCancel(bg)
		cancel()
		calls := func(want string) {
			t.Helper()
			if got := colorFor(over, manager); got != want {
				t.Errorf("Single: expected %q, got %q", want, got)
			}
			if _, err := manager.All(over); err != nil {
				t.Errorf("All: %v", err)
			}
			if err := manager.RefreshRules(over); err != context.Canceled {
				t.Errorf("RefreshRules: expected the error of the context, got %v", err)
			}
			synctest.Wait()
		}

		calls("default")
		assertRequests(t, api, 0, "without rules")
		assertColors(t, managersOf(manager), "1", "with a context that isn't over: no wait was started")
		time.Sleep(61 * time.Second)
		calls("1")
		assertRequests(t, api, 1, "with old rules")
		if entries := log.all(); len(entries) != 0 {
			t.Errorf("expected no warnings, got %q", entries)
		}
	})

	inTime(t, "its values are kept for the requests", func(t *testing.T) {
		api := &fakeAPI{latency: func() time.Duration { return time.Second }}
		manager := api.manager(t)
		ctx, cancel := context.WithTimeout(context.WithValue(bg, traceKey{}, "trace-1"), time.Millisecond)
		defer cancel()
		colorFor(ctx, manager)
		assertColors(t, []*FlagManager{manager}, "1", "the load")

		if len(api.contexts) != 2 {
			t.Fatalf("expected 2 requests, got %d", len(api.contexts))
		}
		for i, seen := range api.contexts {
			if got := seen.Value(traceKey{}); got != "trace-1" {
				t.Errorf("request %d: expected the value of the caller's context, got %v", i, got)
			}
		}
	})

	// A client with a timeout ends each request itself. This one never would.
	inTime(t, "a load ends even if the HTTP client has no timeout", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{}
		release := api.hold()
		defer release()
		manager := api.manager(t, loggingTo(log), func(b *ConfigBuilder) { b.WithHTTPClient(&http.Client{Transport: api}) })

		started := time.Now()
		err := manager.RefreshRules(bg)
		if waited := time.Since(started); waited > 2*time.Minute {
			t.Errorf("the load took %s", waited)
		}
		if !fetchError(0)(err) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected the SDK's fetch error, since this context has no deadline, got %T %v", err, err)
		}
		assertColors(t, managersOf(manager), "default", "after it")
		assertOneWarning(t, log, "defaults", "")
	})

	inTime(t, "a nil context is no reason to panic", func(t *testing.T) {
		manager := (&fakeAPI{}).manager(t, cacheTTL(time.Minute))
		var none context.Context
		assertColors(t, []*FlagManager{manager}, "1", "the first load")
		time.Sleep(61 * time.Second)
		if got := colorFor(none, manager); got != "2" {
			t.Errorf("expected the rules, got %q", got)
		}
	})
}

// --- Loads that end in a way of their own ---

// brokenCache panics where a method is named, as a custom cache with a bug does.
type brokenCache struct {
	Cache
	in string
}

func (c brokenCache) Get(key string) (string, bool, error) {
	if c.in == "Get" {
		panic("a bug in Get")
	}
	return c.Cache.Get(key)
}

func (c brokenCache) Set(key, value string, ttl time.Duration) error {
	if c.in == "Set" {
		panic("a bug in Set")
	}
	return c.Cache.Set(key, value, ttl)
}

// A load doesn't run on the goroutine of the request that needs it, where an HTTP
// server would recover from a panic. It must not end the app instead, nor leave
// the callers waiting.
func TestALoadThatPanics(t *testing.T) {
	bg := context.Background()
	assertLogged := func(t *testing.T, log *problemLog, want ...string) {
		t.Helper()
		entries := log.all()
		if len(entries) != len(want) {
			t.Fatalf("expected %d entries, got %q", len(want), entries)
		}
		for i, part := range want {
			if !strings.Contains(entries[i], part) || !strings.Contains(entries[i], "rules") || !strings.Contains(entries[i], "a bug") {
				t.Errorf("expected %q, with the cause and the word rules, got %q", part, entries[i])
			}
		}
	}

	inTime(t, "reading the cache", func(t *testing.T) {
		log := &problemLog{}
		manager := (&fakeAPI{}).manager(t, loggingTo(log), using(brokenCache{NewInMemoryCache(), "Get"}))
		assertColors(t, managersOf(manager), "1", "from the API")
		assertLogged(t, log, "panic")
	})

	inTime(t, "writing the cache", func(t *testing.T) {
		log := &problemLog{}
		api, cache := &fakeAPI{}, NewInMemoryCache()
		assertColors(t, []*FlagManager{api.manager(t, using(cache))}, "1", "an earlier run, which saves its rules")
		manager := api.manager(t, loggingTo(log), using(brokenCache{cache, "Set"}))
		if err := manager.RefreshRules(bg); err != nil {
			t.Errorf("the new rules are in use, so expected no error, got %v", err)
		}
		assertColors(t, managersOf(manager), "2", "with the new rules")
		assertLogged(t, log, "panic", "panic", "persist") // it tries to write twice
		if _, found, _ := cache.Get(rulesCacheKey); found {
			t.Error("the rules that were replaced are still in the cache, where a restart would find them")
		}
	})

	inTime(t, "asking the API", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{statusFor: func() int { panic("a bug in the transport") }}
		// Without a timeout, for which net/http has a goroutine that a panic leaves behind.
		manager := api.manager(t, loggingTo(log), func(b *ConfigBuilder) { b.WithHTTPClient(&http.Client{Transport: api}) })
		assertColors(t, managersOf(manager), "default", "without rules")
		assertLogged(t, log, "panic", "default")
		var asError Error
		if err := manager.RefreshRules(bg); !errors.As(err, &asError) {
			t.Errorf("expected an error of the SDK, got %T %v", err, err)
		}
	})

	// A fake transport that calls t.Fatal does this.
	inTime(t, "ending the goroutine", func(t *testing.T) {
		api := &fakeAPI{statusFor: func() int { runtime.Goexit(); return 0 }}
		manager := api.manager(t, func(b *ConfigBuilder) { b.WithHTTPClient(&http.Client{Transport: api}) })
		var asError Error
		if err := manager.RefreshRules(bg); !errors.As(err, &asError) {
			t.Errorf("expected an error of the SDK, got %T %v", err, err)
		}
		assertColors(t, managersOf(manager), "default", "without rules")
	})
}

// --- Everything at once ---

// random returns a number from 0 up to, but not including, limit.
func random[T ~int | ~int64](limit T) T {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(limit)))
	if err != nil {
		panic(err)
	}
	return T(n.Int64())
}

// Evaluations, refreshes and callers that leave, while the API fails now and
// then. What must hold for each call is checked against what was known when it
// was made.
func TestLoadsUnderStress(t *testing.T) {
	for round := range 5 {
		inTime(t, strconv.Itoa(round), func(t *testing.T) {
			api := &fakeAPI{
				latency: func() time.Duration { return random(300 * time.Millisecond) },
				statusFor: func() int {
					return []int{0, 0, 0, http.StatusForbidden, http.StatusInternalServerError, http.StatusTooManyRequests}[random(6)]
				},
			}
			manager := api.manager(t, cacheTTL(2*time.Second))
			var inUse sync.Mutex
			var newest atomic.Int64 // the newest rules that an evaluation got, written under inUse
			var refreshed, left, served atomic.Int64

			evaluate := func(ctx context.Context, m *FlagManager, atLeast int64) {
				atLeast = max(atLeast, newest.Load())
				color := colorFor(ctx, m)
				got, err := strconv.ParseInt(color, 10, 64)
				if err != nil {
					if color != "default" || atLeast > 0 {
						t.Errorf("got %q, though rules %d were in memory", color, atLeast)
					}
					return
				}
				served.Add(1)
				if got < atLeast {
					t.Errorf("got rules %d, though %d were in memory", got, atLeast)
				}
				inUse.Lock()
				newest.Store(max(newest.Load(), got))
				inUse.Unlock()
			}

			var all sync.WaitGroup
			for range 40 {
				all.Go(func() {
					for range 100 {
						time.Sleep(random(200 * time.Millisecond))
						m := managersOf(manager)[random(4)]
						ctx, cancel := context.Background(), context.CancelFunc(func() {})
						if random(3) == 0 {
							ctx, cancel = context.WithTimeout(ctx, random(200*time.Millisecond))
						}
						if random(8) > 0 {
							evaluate(ctx, m, 0)
							cancel()
							continue
						}
						called := int64(api.requests())
						switch err := m.RefreshRules(ctx); {
						case err == nil:
							refreshed.Add(1)
							evaluate(context.Background(), m, called+1)
						case ctx.Err() != nil && errors.Is(err, ctx.Err()):
							left.Add(1)
						case !fetchError(http.StatusForbidden)(err) && !fetchError(http.StatusInternalServerError)(err) && !fetchError(http.StatusTooManyRequests)(err):
							t.Errorf("unexpected error of a refresh: %T %v", err, err)
						}
						cancel()
					}
				})
			}
			all.Wait()
			time.Sleep(time.Minute) // a load that nobody waits for any more may still have to end

			if api.ranTwoLoadsAtOnce() {
				t.Error("two loads ran at the same time")
			}
			if refreshed.Load() == 0 || left.Load() == 0 || served.Load() == 0 {
				t.Errorf("expected some of each: %d refreshed, %d left, %d evaluations served from rules", refreshed.Load(), left.Load(), served.Load())
			}
		})
	}
}

// --- IsEnabled and the others on Zenmanage, which make a copy for each call ---

func TestTheClientInAnOutage(t *testing.T) {
	bg := context.Background()
	ask := func(client *Zenmanage) []string {
		return atOnce(12, func(i int) string {
			if i%2 == 0 {
				enabled, err := client.IsEnabled(bg, "color", "user-"+strconv.Itoa(i))
				return fmt.Sprint(enabled, err)
			}
			color, err := client.GetString(bg, "color", "user-"+strconv.Itoa(i), "default")
			if err != nil || color != "default" && color != "1" {
				return fmt.Sprint(color, err)
			}
			return fmt.Sprint(false, nil)
		})
	}

	inTime(t, "from the start", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{status: http.StatusInternalServerError}
		client := &Zenmanage{flagManager: api.manager(t, loggingTo(log))}
		for range 3 {
			assertAll(t, ask(client), fmt.Sprint(false, nil), "in an outage")
		}
		assertRequests(t, api, 3, "after 36 calls: the tries of one load")
		assertOneWarning(t, log, "defaults", "500")
	})

	inTime(t, "after the TTL", func(t *testing.T) {
		log := &problemLog{}
		api := &fakeAPI{}
		client := &Zenmanage{flagManager: api.manager(t, loggingTo(log), cacheTTL(time.Minute))}
		_, _ = client.IsEnabled(bg, "color", "user-1")
		time.Sleep(61 * time.Second)
		api.answer(http.StatusInternalServerError)
		for range 3 {
			color, err := client.GetString(bg, "color", "user-1", "default")
			if err != nil || color != "1" {
				t.Errorf("expected the old rules, got %q (error: %v)", color, err)
			}
			assertAll(t, ask(client), fmt.Sprint(false, nil), "in an outage")
		}
		assertRequests(t, api, 4, "after 39 calls: the first load, and the tries of one more")
		assertOneWarning(t, log, "old rules", "500")
	})
}
