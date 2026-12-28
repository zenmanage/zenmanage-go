package zenmanage

import (
	"context"
	"slices"
	"sync"
	"time"
)

// FlagManager handles rule loading and flag evaluation.
//
// The rules are loaded by the first evaluation, and again by the first one after
// the cache TTL. Each of these calls waits for the new rules, until its context
// ends; other evaluations during a reload use the old ones. When a load fails,
// evaluations use the old rules, or the defaults if there are none, and don't ask
// the API again for 30 seconds, or for the cache TTL if that is shorter.
//
// A manager and every copy made from it with WithContext and WithDefaults share the
// rules and all of this, whichever of them loads. All methods can be called from
// several goroutines at once.
type FlagManager struct {
	apiClient  *APIClient
	ruleEngine *RuleEngine
	logger     Logger
	store      *ruleStore // shared with every copy

	context  *Context
	defaults *DefaultsCollection

	// warned tracks which skipped flags have already been logged: unrecognized
	// FlagType values ("type:") and keys of flags with no value ("value:"), so
	// each produces one warning, not one per lookup/evaluation. It's a pointer
	// shared across every copy derived from the same root manager (via
	// WithContext/WithDefaults) so the convenience methods on Zenmanage, which
	// make a fresh FlagManager per call, still dedupe.
	warned *sync.Map
}

// NewFlagManager creates a flag manager.
func NewFlagManager(apiClient *APIClient, cache Cache, ruleEngine *RuleEngine, cacheTTL time.Duration, logger Logger) *FlagManager {
	if logger == nil {
		// A load logs from a goroutine of its own, where using nil would end the app.
		logger = NullLogger{}
	}
	return &FlagManager{
		apiClient:  apiClient,
		ruleEngine: ruleEngine,
		logger:     logger,
		store:      newRuleStore(apiClient, cache, cacheTTL, logger),
		warned:     &sync.Map{},
	}
}

// WithContext returns a copy of the manager that evaluates flags for ctx. It shares
// the rules with the manager: when either loads them, both have them.
func (m *FlagManager) WithContext(ctx Context) *FlagManager {
	clone := *m
	clone.context = &ctx
	return &clone
}

// WithDefaults returns a copy of the manager that uses another defaults collection.
// It shares the rules with the manager: when either loads them, both have them.
func (m *FlagManager) WithDefaults(defaults *DefaultsCollection) *FlagManager {
	clone := *m
	clone.defaults = defaults
	return &clone
}

// RefreshRules loads the rules from the API now, for this manager and all that share
// its rules. It doesn't look at the cache, and doesn't wait after a failed load as
// evaluations do.
//
// The rules in use and the cached copy are replaced only when the load works. If it
// fails, RefreshRules returns the error and both stay as they were, so flags keep the
// values they had. Evaluations then don't load the rules for the next 30 seconds, or
// for the cache TTL if that is shorter. Evaluations that run during a refresh use the
// old rules and don't wait for it. If there are none yet, they do wait.
//
// The request for the rules is always made after the call. If a load is in progress,
// RefreshRules waits for it and then makes its own; calls that wait at the same time
// share one.
//
// When ctx ends first, RefreshRules returns the error of ctx. A load that has started
// by then goes on, since others may be waiting for it, and its rules are used if it
// works. A load that hasn't started is left out, unless another call waits for it.
func (m *FlagManager) RefreshRules(ctx context.Context) error {
	return m.store.refresh(ctx)
}

// All returns all evaluated flags.
//
// When there are no rules, because they were never loaded and can't be, it returns the
// entries of the defaults collection, sorted by key and typed as Single serves them, or
// an empty list if there is no collection. When there are rules, a default is never
// added for a flag they don't have. Use RefreshRules to learn that a load failed.
func (m *FlagManager) All(ctx context.Context) ([]Flag, error) {
	idx := m.store.current(ctx)
	if idx == nil {
		return m.defaultFlags(), nil
	}
	out := make([]Flag, 0, len(idx.rules.Flags))
	for _, f := range idx.rules.Flags {
		if !isKnownFlagType(f.Type) {
			m.warnUnknownFlagType(f.Key, f.Type)
			continue
		}
		flag, ok, err := m.evaluateFlag(f, m.context, idx.rules.IdentifierHash)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, flag)
		}
	}
	return out, nil
}

// defaultFlags returns the entries of the defaults collection as flags.
func (m *FlagManager) defaultFlags() []Flag {
	keys := m.defaults.Keys()
	slices.Sort(keys)
	flags := make([]Flag, 0, len(keys))
	for _, key := range keys {
		if value, ok := m.defaults.Get(key); ok {
			flags = append(flags, newDefaultFlag(key, value))
		}
	}
	return flags
}

// Single returns one evaluated flag by key. When the rules don't have the flag, or
// there are no rules because they can't be loaded, it serves the inline default, or else
// the entry of the defaults collection. It returns an error if there is neither.
func (m *FlagManager) Single(ctx context.Context, key string, inlineDefault ...any) (Flag, error) {
	idx := m.store.current(ctx)
	if f, ok := idx.flag(key); ok {
		if !isKnownFlagType(f.Type) {
			// A flag type this SDK release doesn't recognize yet (e.g. a
			// future type served to an older release) can't be evaluated
			// meaningfully — degrade to the caller's default exactly as if
			// the flag were absent, rather than returning a zero-value/
			// garbage result for an unrecognized type.
			m.warnUnknownFlagType(f.Key, f.Type)
		} else {
			flag, ok, err := m.evaluateFlag(f, m.context, idx.rules.IdentifierHash)
			if err != nil {
				return Flag{}, err
			}
			// A flag with no value for this context is a missing flag.
			if ok {
				m.reportUsageAsync(key, m.context, m.resolveEffectiveDefault(key, inlineDefault...))
				return flag, nil
			}
		}
	}

	if len(inlineDefault) > 0 {
		flag := newDefaultFlag(key, inlineDefault[0])
		m.reportUsageAsync(key, m.context, inlineDefault[0])
		return flag, nil
	}
	if m.defaults != nil {
		if v, ok := m.defaults.Get(key); ok {
			flag := newDefaultFlag(key, v)
			m.reportUsageAsync(key, m.context, v)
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
	return m.apiClient.ReportUsage(ctx, key, m.context, defaultValue)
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

// warnFlagWithoutValue logs once per flag key that a flag was skipped because
// the rules file has no value for it.
func (m *FlagManager) warnFlagWithoutValue(key string) {
	if _, alreadyWarned := m.warned.LoadOrStore("value:"+key, true); alreadyWarned {
		return
	}
	m.logger.Warn("skipping flag with no value; falling back to the caller's default", map[string]any{"flag": key})
}

// warnUnknownFlagType logs once (per distinct unrecognized FlagType value,
// for the lifetime of the root manager and every copy made from it via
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
