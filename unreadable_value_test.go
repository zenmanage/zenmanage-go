package zenmanage

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// A flag of a known type can hold a value this release can't read, such as
// {"duration": "PT5S"} in a string flag. The value is checked after the rollout
// and the rules have chosen it: a context that is served an unreadable value gets
// the flag as missing, and every other context is served as before.

const (
	unreadableValue = `{"value":{"duration":"PT5S"}}`
	readableRule    = `{"criteria":{"selector":"context","comparer":"equal","values":[{"identifier":"alice"}]},"value":{"value":{"string":"ruled"}}}`
	aliceRule       = `"criteria":{"selector":"context","comparer":"equal","values":[{"identifier":"alice"}]}`
)

func stringFlag(target, rules, rollout string) string {
	flag := `{"version":"1","type":"string","key":"odd","name":"Odd"`
	if target != "" {
		flag += `,"target":{"value":` + target + `}`
	}
	if rules != "" {
		flag += `,"rules":[` + rules + `]`
	}
	if rollout != "" {
		flag += `,"rollout":` + rollout
	}
	return flag + `}`
}

func rolloutOf(value string, percentage string, rules string) string {
	return `{"target":{"value":` + value + `},"rules":[` + rules + `],"percentage":` + percentage + `,"salt":"s","status":"active"}`
}

var (
	alice = SingleContext("user", "alice", "")
	bob   = SingleContext("user", "bob", "")
)

// unreadableValues are what a value can hold that this release can't read, for a
// string flag.
var unreadableValues = map[string]string{
	"an unknown wrapper":                 `{"value":{"duration":"PT5S"}}`,
	"a value of another type":            `{"value":{"boolean":true}}`,
	"a known wrapper of the wrong shape": `{"value":{"string":7}}`,
	"a wrapper that is not an object":    `{"value":5}`,
	"an envelope that is not an object":  `[]`,
}

func assertMissing(t *testing.T, manager *FlagManager, key string) {
	t.Helper()
	assertString(t, manager, key, "default")
	flags, err := manager.All(context.Background())
	if err != nil {
		t.Fatalf("all: %v", err)
	}
	for _, flag := range flags {
		if flag.Key() == key {
			t.Errorf("expected %s to be left out of All(), got %q", key, flag.AsString())
		}
	}
}

func TestUnreadableBaseValueIsMissing(t *testing.T) {
	for name, value := range unreadableValues {
		t.Run(name, func(t *testing.T) {
			manager := managerWithRules(t, stringFlag(value, "", "")+","+goodFlag, bob)

			assertMissing(t, manager, "odd")
			assertString(t, manager, "good", "live")
			assertAllKeys(t, manager, "good")

			withCollection := manager.WithDefaults(DefaultsFromMap(map[string]any{"odd": "collected"}))
			flag, err := withCollection.Single(context.Background(), "odd")
			if err != nil || flag.AsString() != "collected" {
				t.Errorf("expected the collection default, got %q (%v)", flag.AsString(), err)
			}
			if _, err := manager.Single(context.Background(), "odd"); err == nil {
				t.Errorf("expected an error with no default")
			}
		})
	}
}

func TestReadableRuleOverAnUnreadableBaseValue(t *testing.T) {
	flag := stringFlag(unreadableValue, readableRule, "")

	assertString(t, managerWithRules(t, flag, alice), "odd", "ruled")
	assertMissing(t, managerWithRules(t, flag, bob), "odd")
}

func TestReadableRolloutOverAnUnreadableBaseValue(t *testing.T) {
	flag := stringFlag(unreadableValue, "", rolloutOf(`{"value":{"string":"rolled"}}`, "100", ""))

	assertString(t, managerWithRules(t, flag, alice), "odd", "rolled")
	// Without an identifier a context is never inside the rollout.
	assertMissing(t, managerWithRules(t, flag, SingleContext("anonymous", "", "")), "odd")
}

func TestUnreadableValueOfAMatchingRuleIsMissing(t *testing.T) {
	for name, value := range unreadableValues {
		t.Run(name, func(t *testing.T) {
			next := `{` + aliceRule + `,"value":{"value":{"string":"second"}}}`
			odd := `{` + aliceRule + `,"value":` + value + `}`
			base := `{"value":{"string":"base"}}`

			// The context that matches the rule is not served the rule after it, or the base value.
			flag := stringFlag(base, odd+","+next, "")
			assertMissing(t, managerWithRules(t, flag, alice), "odd")
			// Another context is served as before.
			assertString(t, managerWithRules(t, flag, bob), "odd", "base")
			assertAllKeys(t, managerWithRules(t, flag, bob), "odd")
		})
	}
}

func TestUnreadableRolloutValueIsMissingInsideTheRollout(t *testing.T) {
	base := `{"value":{"string":"base"}}`

	inside := stringFlag(base, "", rolloutOf(unreadableValue, "100", ""))
	assertMissing(t, managerWithRules(t, inside, alice), "odd")

	outside := stringFlag(base, "", rolloutOf(unreadableValue, "0", ""))
	assertString(t, managerWithRules(t, outside, alice), "odd", "base")
	assertAllKeys(t, managerWithRules(t, outside, alice), "odd")
}

func TestUnreadableValueOfARolloutRuleIsMissing(t *testing.T) {
	base := `{"value":{"string":"base"}}`
	rolled := `{"value":{"string":"rolled"}}`
	odd := `{` + aliceRule + `,"value":` + unreadableValue + `}`
	flag := stringFlag(base, "", rolloutOf(rolled, "100", odd))

	assertMissing(t, managerWithRules(t, flag, alice), "odd")
	assertString(t, managerWithRules(t, flag, bob), "odd", "rolled")
}

func TestRuleWithNothingInItsValueIsStillSkipped(t *testing.T) {
	empty := `{` + aliceRule + `,"value":{"value":{}}}`
	next := `{` + aliceRule + `,"value":{"value":{"string":"second"}}}`
	flag := stringFlag(`{"value":{"string":"base"}}`, empty+","+next, "")

	assertString(t, managerWithRules(t, flag, alice), "odd", "second")
}

func TestJSONFlagValueMustBeAnObjectOrAnArray(t *testing.T) {
	jsonFlag := func(value string) string {
		return `{"version":"1","type":"json","key":"config","name":"Config","target":{"value":{"value":{"json":` + value + `}}}}`
	}

	for _, value := range []string{`{"a":1}`, `[1,2]`, `{}`, `[]`} {
		manager := managerWithRules(t, jsonFlag(value), bob)
		flag, err := manager.Single(context.Background(), "config", map[string]any{"fallback": true})
		if err != nil {
			t.Fatalf("single %s: %v", value, err)
		}
		if got, ok := flag.AsJSON().(map[string]any); ok && got["fallback"] == true {
			t.Errorf("%s: expected the flag's own value, got the default", value)
		}
	}

	for _, value := range []string{`5`, `"text"`, `true`} {
		manager := managerWithRules(t, jsonFlag(value), bob)
		flag, err := manager.Single(context.Background(), "config", map[string]any{"fallback": true})
		if err != nil {
			t.Fatalf("single %s: %v", value, err)
		}
		if got, _ := flag.AsJSON().(map[string]any); got["fallback"] != true {
			t.Errorf("%s: expected the default, got %v", value, flag.AsJSON())
		}
		assertAllKeys(t, manager)
	}
}

func TestOddValuesDoNotFailTheRulesFile(t *testing.T) {
	// A known wrapper holding the wrong shape used to make the whole file fail to load.
	odd := stringFlag(`{"value":{"string":7}}`, "", "")
	manager := managerWithRules(t, odd+","+goodFlag, bob)

	assertString(t, manager, "good", "live")
	assertAllKeys(t, manager, "good")
}

func TestUnreadableValueSurvivesTheCache(t *testing.T) {
	file := `{"version":"1","flags":[` + stringFlag(`{"value":{"string":"base"}}`, `{`+aliceRule+`,"value":`+unreadableValue+`}`, "") + `]}`
	var parsed RulesResponse
	if err := json.Unmarshal([]byte(file), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	cached, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// What this release can't read is written back as it arrived, so a release that
	// does understand it can still recover it from a cache this one wrote.
	if !strings.Contains(string(cached), `{"value":{"duration":"PT5S"}}`) {
		t.Fatalf("expected the original payload in the cached rules, got %s", cached)
	}
	var recovered RulesResponse
	if err := json.Unmarshal(cached, &recovered); err != nil {
		t.Fatalf("unmarshal cached rules: %v", err)
	}
	if !recovered.Flags[0].Rules[0].Value.hasContent() || recovered.Flags[0].Rules[0].Value.hasValueOf(FlagTypeString) {
		t.Fatalf("expected the cached rule value to still be unreadable")
	}

	cache := NewInMemoryCache()
	if err := cache.Set(rulesCacheKey, string(cached), 0); err != nil {
		t.Fatalf("set: %v", err)
	}
	// A nil API client panics if the SDK throws the cached file away and fetches.
	manager := NewFlagManager(nil, cache, NewRuleEngine(), 0, NullLogger{})

	// The rule that matches alice is still unreadable, so the flag is missing for her and served to bob.
	forAlice, err := manager.WithContext(alice).All(context.Background())
	if err != nil || len(forAlice) != 0 {
		t.Fatalf("expected no flags for alice from the cached rules, got %v (%v)", forAlice, err)
	}
	forBob, err := manager.WithContext(bob).All(context.Background())
	if err != nil || len(forBob) != 1 || forBob[0].AsString() != "base" {
		t.Fatalf("expected the base value for bob from the cached rules, got %v (%v)", forBob, err)
	}
}

func TestUnreadableValueReportsUsageWithTheDefault(t *testing.T) {
	var mu sync.Mutex
	var defaults []string
	reported := make(chan struct{}, 4)
	server := startMockRulesServer(t, `{"version":"1","flags":[`+stringFlag(unreadableValue, "", "")+`]}`, func(r *http.Request) {
		mu.Lock()
		defaults = append(defaults, r.Header.Get("X-ZEN-DEFAULT-VALUE"))
		mu.Unlock()
		reported <- struct{}{}
	})
	cfg, err := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	flag, err := New(cfg).Flags().Single(context.Background(), "odd", "fallback")
	if err != nil || flag.AsString() != "fallback" {
		t.Fatalf("expected the default, got %q (%v)", flag.AsString(), err)
	}

	select {
	case <-reported:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for usage report")
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(defaults) != 1 || defaults[0] != `{"odd":"fallback"}` {
		t.Errorf("expected one usage report with the default, got %v", defaults)
	}
}

type recordingLogger struct {
	NullLogger
	mu       sync.Mutex
	messages []string
}

func (l *recordingLogger) Debug(message string, meta map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages = append(l.messages, message+" "+toString(meta["flag"]))
}

func toString(v any) string {
	s, _ := v.(string)
	return s
}

func TestUnreadableValueIsLoggedAtDebugWithTheFlagKey(t *testing.T) {
	logger := &recordingLogger{}
	server := startMockRulesServer(t, `{"version":"1","flags":[`+stringFlag(unreadableValue, "", "")+`]}`, nil)
	cfg, err := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		WithUsageReporting(false).
		WithLogger(logger).
		Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	if _, err := New(cfg).Flags().Single(context.Background(), "odd", "fallback"); err != nil {
		t.Fatalf("single: %v", err)
	}

	logger.mu.Lock()
	defer logger.mu.Unlock()
	for _, message := range logger.messages {
		if strings.Contains(message, "can't read") && strings.HasSuffix(message, " odd") {
			return
		}
	}
	t.Errorf("expected a debug message naming the flag, got %v", logger.messages)
}
