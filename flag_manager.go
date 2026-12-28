package zenmanage

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// rulesCacheKey is where the rules are cached. It is not the key releases before
// 2.1.0 used (zenmanage_rules): a file cached by this release can hold hashed
// identifiers, which an older release would compare with raw ones if an app
// went back to it. Those releases never read this key, and this one never reads
// theirs, so the first load after an upgrade fetches the rules once.
const rulesCacheKey = "zenmanage_rules_v2"

// flagIndex pairs a loaded RulesResponse with a key->FlagData lookup map
// built once from it, so repeated Single() calls against the same loaded
// rules don't each re-scan the flag list. On duplicate keys within a
// payload, the first occurrence wins, matching the previous linear-scan
// behavior. The fields don't change once a manager uses the index, so a
// *flagIndex can be shared across FlagManager clones (see clone()) without
// copying.
type flagIndex struct {
	rules RulesResponse
	byKey map[string]FlagData
	// load is the number of the API load the rules are from (see ruleLoads), or 0
	// when they were read from the cache.
	load uint64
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

// ruleLoads numbers the API loads of a manager and of every copy made from it,
// in the order they start. Loads can overlap, and the numbers keep one that ends
// late from replacing the rules of a load that started after it, in a manager or
// in the cache they share.
type ruleLoads struct {
	started atomic.Uint64

	mu     sync.Mutex // held while the cache entry is replaced
	cached uint64     // the last load to replace the cache entry
}

// FlagManager handles rule loading and flag evaluation.
type FlagManager struct {
	apiClient  *APIClient
	cache      Cache
	ruleEngine *RuleEngine
	cacheTTL   time.Duration
	logger     Logger
	loads      *ruleLoads // shared with every clone

	mu       sync.RWMutex
	rules    *flagIndex
	context  *Context
	defaults *DefaultsCollection

	// warned tracks which skipped flags have already been logged: unrecognized
	// FlagType values ("type:") and keys of flags with no value ("value:"), so
	// each produces one warning, not one per lookup/evaluation. It's a pointer
	// shared across every clone derived from the same root manager (via
	// WithContext/WithDefaults) so the convenience methods on Zenmanage, which
	// clone a fresh FlagManager per call, still dedupe.
	warned *sync.Map
}

// NewFlagManager creates a flag manager.
func NewFlagManager(apiClient *APIClient, cache Cache, ruleEngine *RuleEngine, cacheTTL time.Duration, logger Logger) *FlagManager {
	return &FlagManager{
		apiClient:  apiClient,
		cache:      cache,
		ruleEngine: ruleEngine,
		cacheTTL:   cacheTTL,
		logger:     logger,
		loads:      &ruleLoads{},
		warned:     &sync.Map{},
	}
}

// clone builds a new flag manager sharing the receiver's dependencies,
// warning dedup state, and cached rules. It's the shared base for
// WithContext/WithDefaults, which are called on every request in typical
// per-request middleware usage, so unlike NewFlagManager it doesn't
// allocate a fresh warned map just to immediately replace it.
func (m *FlagManager) clone() *FlagManager {
	m.mu.RLock()
	rules := m.rules
	m.mu.RUnlock()
	clone := &FlagManager{
		apiClient:  m.apiClient,
		cache:      m.cache,
		ruleEngine: m.ruleEngine,
		cacheTTL:   m.cacheTTL,
		logger:     m.logger,
		loads:      m.loads,
		warned:     m.warned,
	}
	clone.rules = rules
	return clone
}

// WithContext returns a new flag manager that shares rules/cache with the receiver but uses a different context.
func (m *FlagManager) WithContext(ctx Context) *FlagManager {
	clone := m.clone()
	clone.context = &ctx
	clone.defaults = m.defaults
	return clone
}

// WithDefaults returns a new flag manager that shares rules/cache with the receiver but uses a different defaults collection.
func (m *FlagManager) WithDefaults(defaults *DefaultsCollection) *FlagManager {
	clone := m.clone()
	clone.context = m.context
	clone.defaults = defaults
	return clone
}

// RefreshRules loads the rules from the API now, without looking at the cache.
//
// The rules in use and the cached copy are replaced only when the load works.
// If it fails, RefreshRules returns the error and both stay as they were, so
// flags keep the values they had. Evaluations that run during a refresh use the
// old rules and don't wait for it.
func (m *FlagManager) RefreshRules(ctx context.Context) error {
	_, err := m.fetchRules(ctx)
	return err
}

// All returns all evaluated flags.
func (m *FlagManager) All(ctx context.Context) ([]Flag, error) {
	idx, err := m.loadRules(ctx)
	if err != nil {
		return nil, err
	}
	contextValue := m.getContext()
	out := make([]Flag, 0, len(idx.rules.Flags))
	for _, f := range idx.rules.Flags {
		if !isKnownFlagType(f.Type) {
			m.warnUnknownFlagType(f.Key, f.Type)
			continue
		}
		flag, ok, err := m.evaluateFlag(f, contextValue, idx.rules.IdentifierHash)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, flag)
		}
	}
	return out, nil
}

// Single returns one evaluated flag by key.
func (m *FlagManager) Single(ctx context.Context, key string, inlineDefault ...any) (Flag, error) {
	idx := m.loadRulesOrFallBackToDefaults(ctx)
	contextValue := m.getContext()
	if f, ok := idx.byKey[key]; ok {
		if !isKnownFlagType(f.Type) {
			// A flag type this SDK release doesn't recognize yet (e.g. a
			// future type served to an older release) can't be evaluated
			// meaningfully — degrade to the caller's default exactly as if
			// the flag were absent, rather than returning a zero-value/
			// garbage result for an unrecognized type.
			m.warnUnknownFlagType(f.Key, f.Type)
		} else {
			flag, ok, err := m.evaluateFlag(f, contextValue, idx.rules.IdentifierHash)
			if err != nil {
				return Flag{}, err
			}
			// A flag with no value for this context is a missing flag.
			if ok {
				m.reportUsageAsync(key, contextValue, m.resolveEffectiveDefault(key, inlineDefault...))
				return flag, nil
			}
		}
	}

	if len(inlineDefault) > 0 {
		flag := newDefaultFlag(key, inlineDefault[0])
		m.reportUsageAsync(key, contextValue, inlineDefault[0])
		return flag, nil
	}
	if m.defaults != nil {
		if v, ok := m.defaults.Get(key); ok {
			flag := newDefaultFlag(key, v)
			m.reportUsageAsync(key, contextValue, v)
			return flag, nil
		}
	}
	return Flag{}, &EvaluationError{Message: "flag not found and no default provided: " + key}
}

// ReportUsage manually reports flag usage to the API, using the manager's
// current context (if any). Single already reports usage automatically on
// every evaluation; call this directly only when usage needs to be recorded
// outside of a Single/All evaluation path, matching the explicit reportUsage
// method exposed by the JavaScript, PHP, and Python SDKs.
func (m *FlagManager) ReportUsage(ctx context.Context, key string, defaultValue any) error {
	return m.apiClient.ReportUsage(ctx, key, m.getContext(), defaultValue)
}

// resolveEffectiveDefault returns the default value that would be used for key,
// preferring the inline default and falling back to a DefaultsCollection entry.
func (m *FlagManager) resolveEffectiveDefault(key string, inlineDefault ...any) any {
	if len(inlineDefault) > 0 {
		return inlineDefault[0]
	}
	if m.defaults != nil {
		if v, ok := m.defaults.Get(key); ok {
			return v
		}
	}
	return nil
}

func (m *FlagManager) getContext() *Context {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.context == nil {
		return nil
	}
	ctx := *m.context
	return &ctx
}

// evaluateFlag resolves the value of a flag for a context. The second result is
// false when the flag has no value to serve that context, and is then to be
// treated as missing: the rules file has no usable target for it, its only
// value is in a rollout that the context is outside of, or the value that the
// rollout and the rules chose for the context is one this release can't read.
//
// identifierHash is the marker of the rules file the flag is from, or nil when
// its identifiers are not hashed. Rollout bucketing never uses it: it hashes the
// raw identifier of the context, as it always has.
func (m *FlagManager) evaluateFlag(data FlagData, ctx *Context, identifierHash *IdentifierHash) (Flag, bool, error) {
	activeTarget := data.Target
	activeRules := data.Rules

	// A rollout with nothing in its value is ignored, rules and all. One whose
	// value can't be read is not: it is the value of the contexts inside it.
	rollout := data.Rollout
	if rollout != nil && !rollout.Target.Value.hasContent() {
		rollout = nil
	}
	if rollout != nil && ctx != nil && ctx.Identifier() != "" {
		if IsInBucket(rollout.Salt, ctx.Identifier(), rollout.Percentage) {
			activeTarget = rollout.Target
			activeRules = rollout.Rules
		}
	}

	// A target with nothing in it has no value for the rules to replace.
	if !activeTarget.Value.hasContent() {
		if rollout == nil {
			m.warnFlagWithoutValue(data.Key)
		}
		return Flag{}, false, nil
	}

	if len(activeRules) > 0 {
		contextValue := Context{}
		if ctx != nil {
			contextValue = *ctx
		}
		ruleValue, err := m.ruleEngine.evaluate(rulesWithContent(activeRules), contextValue, identifierHash)
		if err != nil {
			return Flag{}, false, err
		}
		if ruleValue != nil {
			activeTarget.Value = *ruleValue
		}
	}

	// The value is checked after the rollout and the rules have chosen it. A
	// context that is served one this release can't read gets the flag as
	// missing; it is not served the next rule's value or the flag's own.
	if !activeTarget.Value.hasValueOf(data.Type) {
		m.logger.Debug("flag has a value this release can't read for this context; treating it as missing", map[string]any{"flag": data.Key})
		return Flag{}, false, nil
	}

	return newFlag(data, activeTarget, activeRules), true, nil
}

// rulesWithContent returns the rules that have a value to serve. A rule with
// nothing in its value is passed over, so that the rules after it still apply.
// A rule whose value can't be read stays: when it matches, the flag is missing.
func rulesWithContent(rules []Rule) []Rule {
	usable := make([]Rule, 0, len(rules))
	for _, rule := range rules {
		if rule.Value.hasContent() {
			usable = append(usable, rule)
		}
	}
	return usable
}

// indexRules indexes a loaded rules file, and warns once if its identifier hash
// marker is one this release can't use. Context and segment rules then match
// nothing; attribute rules, rollouts and the flags' own values still work.
func (m *FlagManager) indexRules(rules RulesResponse) *flagIndex {
	if rules.IdentifierHash != nil && !rules.IdentifierHash.usable() {
		if _, alreadyWarned := m.warned.LoadOrStore("identifier_hash", true); !alreadyWarned {
			m.logger.Warn("the rules hash their identifiers in a way this release can't read; context and segment rules will not match", map[string]any{
				"algorithm": rules.IdentifierHash.Algorithm,
			})
		}
	}
	return newFlagIndex(rules)
}

// warnFlagWithoutValue logs once per flag key that a flag was skipped because
// the rules file has no value for it.
func (m *FlagManager) warnFlagWithoutValue(key string) {
	if _, alreadyWarned := m.warned.LoadOrStore("value:"+key, true); alreadyWarned {
		return
	}
	m.logger.Warn("skipping flag with no value; falling back to the caller's default", map[string]any{"flag": key})
}

// loadRulesOrFallBackToDefaults loads the current rules, but — unlike
// loadRules — never propagates a load failure to the caller. If the
// environment is totally unreachable (e.g. an invalid key producing an HTTP
// 401), it logs a warning and returns an empty index instead, so Single()
// falls through to its existing not-found handling and serves the caller's
// own default. Mirrors the PHP reference SDK's
// loadFlagsOrFallBackToDefaults().
func (m *FlagManager) loadRulesOrFallBackToDefaults(ctx context.Context) *flagIndex {
	idx, err := m.loadRules(ctx)
	if err != nil {
		m.logger.Warn("failed to load rules, falling back to configured default", map[string]any{"error": err.Error()})
		return &flagIndex{byKey: map[string]FlagData{}}
	}
	return idx
}

// loadRules returns the rules in use. When there are none yet, it reads them from
// the cache, or else from the API.
func (m *FlagManager) loadRules(ctx context.Context) (*flagIndex, error) {
	m.mu.RLock()
	idx := m.rules
	m.mu.RUnlock()
	if idx != nil {
		return idx, nil
	}

	if raw, found, err := m.cache.Get(rulesCacheKey); err == nil && found {
		var cached RulesResponse
		unmarshalErr := json.Unmarshal([]byte(raw), &cached)
		if unmarshalErr == nil {
			return m.useRules(m.indexRules(cached)), nil
		}
		m.logger.Warn("failed to decode cached rules", map[string]any{"error": unmarshalErr.Error()})
	}

	return m.fetchRules(ctx)
}

// fetchRules loads the rules from the API, uses them and caches them. When the
// load fails, it changes nothing.
func (m *FlagManager) fetchRules(ctx context.Context) (*flagIndex, error) {
	load := m.loads.started.Add(1)
	fresh, err := m.apiClient.FetchRules(ctx)
	if err != nil {
		return nil, err
	}

	idx := m.indexRules(fresh)
	idx.load = load
	inUse := m.useRules(idx)
	m.cacheRules(idx)
	return inUse, nil
}

// useRules puts loaded rules in use, unless the manager already has the rules of
// a later load, and returns the ones in use. Rules read from the cache never
// replace any: a refresh may have ended since they were read.
func (m *FlagManager) useRules(idx *flagIndex) *flagIndex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rules == nil || idx.load > m.rules.load {
		m.rules = idx
	}
	return m.rules
}

// cacheRules replaces the cache entry with loaded rules, unless a later load
// already did.
//
// When the entry can't be written it is deleted and written again, in case the
// old entry is in the way, such as a read-only file. If that fails too, the cache
// is left without an entry, so that a restart asks the API and doesn't bring back
// rules that were replaced. Only a cache that can't delete either keeps the old
// one, until it expires.
func (m *FlagManager) cacheRules(idx *flagIndex) {
	m.loads.mu.Lock()
	defer m.loads.mu.Unlock()
	if idx.load < m.loads.cached {
		return
	}
	m.loads.cached = idx.load

	err := m.writeCache(idx.rules)
	if err != nil {
		if deleteErr := m.cache.Delete(rulesCacheKey); deleteErr != nil {
			err = errors.Join(err, deleteErr)
		} else {
			err = m.writeCache(idx.rules)
		}
	}
	if err != nil {
		m.logger.Warn("failed to persist rules cache", map[string]any{"error": err.Error()})
	}
}

func (m *FlagManager) writeCache(rules RulesResponse) error {
	serialized, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	return m.cache.Set(rulesCacheKey, string(serialized), m.cacheTTL)
}

// warnUnknownFlagType logs once (per distinct unrecognized FlagType value,
// for the lifetime of the root manager and every manager cloned from it via
// WithContext/WithDefaults) that a flag was skipped because this SDK
// release doesn't know its type.
func (m *FlagManager) warnUnknownFlagType(key string, flagType FlagType) {
	if _, alreadyWarned := m.warned.LoadOrStore("type:"+string(flagType), true); alreadyWarned {
		return
	}
	m.logger.Warn("skipping flag with unrecognized type; falling back to the caller's default", map[string]any{
		"flag": key,
		"type": string(flagType),
	})
}

func (m *FlagManager) reportUsageAsync(key string, contextValue *Context, defaultValue any) {
	if key == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := m.apiClient.ReportUsage(ctx, key, contextValue, defaultValue); err != nil {
			m.logger.Debug("usage reporting failed", map[string]any{"flag": key, "error": err.Error()})
		}
	}()
}
