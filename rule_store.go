package zenmanage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// rulesCacheKey is where the rules are cached. Older releases have keys of their own,
// because an app that goes back to one must not get what this release saves. Release
// 2.1.0 (zenmanage_rules_v2) uses an entry however old it is, and never loads the
// rules again. Those before it (zenmanage_rules) compare hashed identifiers with raw
// ones. This release doesn't read their keys either, so the first load after an
// upgrade fetches the rules once.
const rulesCacheKey = "zenmanage_rules_v3"

const (
	// failedLoadWait is how long no evaluation asks for the rules after a load
	// failed. It is the cache TTL when that is shorter.
	failedLoadWait = 30 * time.Second

	// keepExpired is how long past the TTL the cache keeps the rules, for an app that
	// restarts while the API is down. It says nothing about when they are loaded
	// again: that goes by the time in the entry.
	keepExpired = 30 * 24 * time.Hour

	// loadLimit ends a load when the HTTP client has no timeout and would wait
	// forever. With the default client a load takes about as long at most: six
	// requests of ten seconds.
	loadLimit = time.Minute
)

// flagIndex pairs a loaded RulesResponse with a key->FlagData lookup map
// built once from it, so repeated Single() calls against the same loaded
// rules don't each re-scan the flag list. On duplicate keys within a
// payload, the first occurrence wins, matching the previous linear-scan
// behavior. Its fields don't change once it is in use, so evaluations read it
// without a lock.
type flagIndex struct {
	rules RulesResponse
	byKey map[string]FlagData
	// askedAt is when the API was asked for the rules, so that of two rules files
	// the newer one can be told. It is zero when a cache entry doesn't say, which
	// one that the SDK wrote always does.
	askedAt time.Time
}

func newFlagIndex(rules RulesResponse) *flagIndex {
	byKey := make(map[string]FlagData, len(rules.Flags))
	for _, f := range rules.Flags {
		if _, exists := byKey[f.Key]; !exists {
			byKey[f.Key] = f
		}
	}
	return &flagIndex{rules: rules, byKey: byKey}
}

// flag returns a flag of the rules. Without rules (nil) there is none.
func (i *flagIndex) flag(key string) (FlagData, bool) {
	if i == nil {
		return FlagData{}, false
	}
	data, ok := i.byKey[key]
	return data, ok
}

// newerThan reports if these are rules, and the API was asked for them later than for
// others. Without others (nil), any rules are newer.
func (i *flagIndex) newerThan(others *flagIndex) bool {
	return i != nil && (others == nil || i.askedAt.After(others.askedAt))
}

// rulesCacheEntry is a rules file, and when the API was asked for it. The time says
// how old rules are that another process saved, or an earlier run of this one.
type rulesCacheEntry struct {
	RulesResponse
	AskedAt time.Time `json:"zenmanage_asked_at"`
}

// ruleStore holds the rules of a manager and of every copy made from it, and loads
// them when they are due.
//
//   - One load runs at a time. It has a goroutine of its own and doesn't end with
//     the context of the caller that started it, because others may need it.
//   - Without rules, evaluations wait for the load in progress. With rules, only the
//     one that starts a reload waits for it. The others use the old rules.
//   - After a failed load, evaluations use the old rules, or the defaults, and
//     don't ask again until a wait is over.
//   - A refresh always asks the API after it was called, so it waits for the load in
//     progress to end. Refreshes that wait at the same time share the next load.
type ruleStore struct {
	apiClient *APIClient
	cache     Cache
	cacheTTL  time.Duration
	logger    Logger

	// state is never nil. Only the load in progress replaces it.
	state atomic.Pointer[ruleState]

	mu      sync.Mutex // never held during a request, a cache call or a log call
	loading *ruleLoad  // the load in progress, or nil
	queued  *ruleLoad  // the refresh that starts when it ends, or nil

	unusableHash sync.Once // the warning about an identifier hash marker
}

// ruleState is what evaluations go by. It is replaced as a whole, never changed.
type ruleState struct {
	rules *flagIndex // nil when there are none
	due   time.Time  // when evaluations load the rules again

	// askAPI keeps the next load away from the cache. A refresh that failed sets it,
	// since the cache still has the rules the refresh was to replace, and a load from
	// the API clears it.
	askAPI bool
}

// ruleLoad is one load of the rules.
type ruleLoad struct {
	ctx     context.Context // the values of a caller's context, without its end
	refresh bool            // asked for by RefreshRules, so not to be answered from the cache
	callers int             // the refreshes waiting for it, counted while it is queued

	done chan struct{} // closed when it has ended
	err  error         // why it failed, to be read after done

	readCache bool       // the cache was read
	saved     *flagIndex // what it had, however old
}

func newRuleStore(apiClient *APIClient, cache Cache, cacheTTL time.Duration, logger Logger) *ruleStore {
	store := &ruleStore{apiClient: apiClient, cache: cache, cacheTTL: cacheTTL, logger: logger}
	store.state.Store(&ruleState{})
	return store
}

func newRuleLoad(ctx context.Context, refresh bool) *ruleLoad {
	return &ruleLoad{ctx: context.WithoutCancel(ctx), refresh: refresh, done: make(chan struct{})}
}

// current returns the rules to evaluate with, or nil when there are none. It loads
// them first when they are due. When ctx ends, it returns what there is by then.
func (s *ruleStore) current(ctx context.Context) *flagIndex {
	state := s.state.Load()
	if time.Now().Before(state.due) {
		return state.rules
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if load := s.loadIfDue(ctx); load != nil {
		select {
		case <-load.done:
		case <-ctx.Done():
		}
	}
	return s.state.Load().rules
}

// loadIfDue returns the load that an evaluation has to wait for, which it starts if
// need be, or nil when there is nothing to wait for.
func (s *ruleStore) loadIfDue(ctx context.Context) *ruleLoad {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state.Load()
	switch {
	case time.Now().Before(state.due): // a load ended in the meantime
		return nil
	case s.loading != nil && state.rules != nil:
		return nil
	case s.loading != nil:
		return s.loading
	case ctx.Err() != nil:
		return nil
	}
	return s.start(newRuleLoad(ctx, false))
}

// refresh loads the rules from the API, with a request made after it was called.
//
// When ctx ends first, it returns the error of ctx. A load that has started then
// goes on, and its rules will be used. One that is still queued is dropped, unless
// another refresh waits for it.
func (s *ruleStore) refresh(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	load := s.startOrQueueRefresh(ctx)
	select {
	case <-load.done:
		return load.err
	case <-ctx.Done():
		s.leave(load)
		return ctx.Err()
	}
}

func (s *ruleStore) startOrQueueRefresh(ctx context.Context) *ruleLoad {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loading == nil {
		return s.start(newRuleLoad(ctx, true))
	}
	if s.queued == nil {
		s.queued = newRuleLoad(ctx, true)
	}
	s.queued.callers++
	return s.queued
}

func (s *ruleStore) leave(load *ruleLoad) {
	s.mu.Lock()
	defer s.mu.Unlock()
	load.callers--
	if s.queued == load && load.callers == 0 {
		s.queued = nil
	}
}

// start runs a load. The caller holds s.mu, and no other load is in progress.
func (s *ruleStore) start(load *ruleLoad) *ruleLoad {
	s.loading = load
	go s.run(load)
	return load
}

func (s *ruleStore) run(load *ruleLoad) {
	defer s.finish(load)
	// This stays when code that isn't the SDK's ends the goroutine (runtime.Goexit).
	load.err = &FetchRulesError{Message: "the load of the rules was cut off"}
	if load.err = s.load(load); load.err != nil {
		s.keepOldRules(load)
	}
}

// finish ends a load, and starts the refresh that waited for it.
func (s *ruleStore) finish(load *ruleLoad) {
	s.mu.Lock()
	s.loading = nil
	if next := s.queued; next != nil {
		s.queued = nil
		s.start(next)
	}
	s.mu.Unlock()
	close(load.done)
}

// load puts rules in use, from the cache if it has newer ones that are still good,
// or else from the API. When it returns an error, it has changed nothing.
func (s *ruleStore) load(load *ruleLoad) error {
	state := s.state.Load()
	if !load.refresh && !state.askAPI {
		saved := s.savedRules(load)
		if saved.newerThan(state.rules) {
			if left := s.timeLeft(saved); left > 0 {
				s.state.Store(&ruleState{rules: saved, due: time.Now().Add(left)})
				return nil
			}
		}
	}

	askedAt := time.Now()
	fresh, err := s.fetch(load.ctx)
	if err != nil {
		return err
	}
	rules := s.index(fresh)
	rules.askedAt = askedAt
	s.state.Store(&ruleState{rules: rules, due: time.Now().Add(s.lifetime())})
	s.save(rules)
	return nil
}

// keepOldRules starts the wait after a load that failed, and logs it. The old rules
// can be the ones in the cache, even if they are past the TTL: when an app starts in
// an outage, or when another process saved newer ones than this one has. When a refresh
// failed, an app that has rules keeps those.
func (s *ruleStore) keepOldRules(load *ruleLoad) {
	state := s.state.Load()
	rules, message := state.rules, "failed to load rules, keeping the old rules"
	if rules == nil || !load.refresh && !state.askAPI {
		if saved := s.savedRules(load); saved.newerThan(rules) {
			rules = saved
		}
	}
	if rules == nil {
		message = "failed to load rules, falling back to the configured defaults"
	}
	s.state.Store(&ruleState{
		rules:  rules,
		due:    time.Now().Add(min(failedLoadWait, s.lifetime())),
		askAPI: state.askAPI || load.refresh,
	})
	s.logger.Warn(message, map[string]any{"error": load.err.Error()})
}

// lifetime is how long rules are used before they are loaded again. Without a TTL
// that is forever, as it is for the entries of the caches in this package.
func (s *ruleStore) lifetime() time.Duration {
	if s.cacheTTL <= 0 {
		return math.MaxInt64
	}
	return s.cacheTTL
}

// keepFor is how long the cache keeps the rules. Without a TTL it is told what the
// user set, which is forever for the caches in this package.
func (s *ruleStore) keepFor() time.Duration {
	if s.cacheTTL <= 0 {
		return s.cacheTTL
	}
	return keepExpired + min(s.cacheTTL, math.MaxInt64-keepExpired)
}

// timeLeft is what is left of the lifetime of rules from the cache. An entry that
// doesn't say how old it is counts as new. An app may have put it there itself.
func (s *ruleStore) timeLeft(saved *flagIndex) time.Duration {
	if saved.askedAt.IsZero() {
		return s.lifetime()
	}
	return s.lifetime() - max(0, time.Since(saved.askedAt))
}

func (s *ruleStore) fetch(ctx context.Context) (rules RulesResponse, err error) {
	err = s.guarded(func() (err error) {
		if s.apiClient.httpClient.Timeout <= 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, loadLimit)
			defer cancel()
		}
		rules, err = s.apiClient.FetchRules(ctx)
		if err != nil && ctx.Err() != nil {
			// Not the error of ctx, which a caller would take for the end of its own.
			err = &FetchRulesError{Message: fmt.Sprintf("the rules did not arrive within %s", loadLimit)}
		}
		return err
	})
	return rules, err
}

// guarded calls code that may not be the SDK's, such as a custom cache or HTTP
// transport, and turns a panic into an error. It would end the app here: only on the
// goroutine of a request does an HTTP server recover from it.
func (s *ruleStore) guarded(call func() error) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = &FetchRulesError{Message: fmt.Sprintf("panic: %v", cause)}
			s.logger.Error("panic while loading the rules", map[string]any{"error": err.Error(), "stack": string(debug.Stack())})
		}
	}()
	return call()
}

// index indexes a rules file, and warns once if its identifier hash marker is one
// this release can't use. Context and segment rules then match nothing; attribute
// rules, rollouts and the flags' own values still work.
func (s *ruleStore) index(rules RulesResponse) *flagIndex {
	if rules.IdentifierHash != nil && !rules.IdentifierHash.usable() {
		s.unusableHash.Do(func() {
			s.logger.Warn("the rules hash their identifiers in a way this release can't read; context and segment rules will not match", map[string]any{
				"algorithm": rules.IdentifierHash.Algorithm,
			})
		})
	}
	return newFlagIndex(rules)
}

// savedRules returns the rules in the cache, or nil when it has none that can be
// read. It reads them once for each load.
func (s *ruleStore) savedRules(load *ruleLoad) *flagIndex {
	if load.readCache {
		return load.saved
	}
	load.readCache = true

	var raw string
	var found bool
	err := s.guarded(func() (err error) {
		raw, found, err = s.cache.Get(rulesCacheKey)
		return err
	})
	if err != nil || !found {
		return nil
	}
	var entry rulesCacheEntry
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		s.logger.Warn("failed to decode cached rules", map[string]any{"error": err.Error()})
		return nil
	}
	load.saved = s.index(entry.RulesResponse)
	load.saved.askedAt = entry.AskedAt
	return load.saved
}

// save replaces the cache entry with loaded rules.
//
// When the entry can't be written it is deleted and written again, in case the
// old entry is in the way, such as a read-only file. If that fails too, the cache
// is left without an entry, so that a restart asks the API and doesn't bring back
// rules that were replaced. Only a cache that can't delete either keeps the old
// one, until it expires.
func (s *ruleStore) save(rules *flagIndex) {
	write := func() error { return s.writeCache(rules) }
	err := s.guarded(write)
	if err != nil {
		deleteErr := s.guarded(func() error { return s.cache.Delete(rulesCacheKey) })
		if deleteErr == nil {
			err = s.guarded(write)
		} else {
			err = errors.Join(err, deleteErr)
		}
	}
	if err != nil {
		s.logger.Warn("failed to persist rules cache", map[string]any{"error": err.Error()})
	}
}

func (s *ruleStore) writeCache(rules *flagIndex) error {
	serialized, err := json.Marshal(rulesCacheEntry{RulesResponse: rules.rules, AskedAt: rules.askedAt})
	if err != nil {
		return err
	}
	return s.cache.Set(rulesCacheKey, string(serialized), s.keepFor())
}
