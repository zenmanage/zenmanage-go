package zenmanage

import (
	"context"
	"testing"
)

// A rules file can hold things this release doesn't understand, or flags with
// nothing to serve. Only the odd rule or flag is affected.

const goodFlag = `{"version":"1","type":"string","key":"good","name":"Good","target":{"value":{"value":{"string":"live"}}},"rules":[]}`

func managerWithRules(t *testing.T, flags string, evaluation Context) *FlagManager {
	t.Helper()
	server := startMockRulesServer(t, `{"version":"1","flags":[`+flags+`]}`, nil)
	cfg, err := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		WithUsageReporting(false).
		Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return New(cfg).Flags().WithContext(evaluation)
}

func assertString(t *testing.T, manager *FlagManager, key, want string) {
	t.Helper()
	flag, err := manager.Single(context.Background(), key, "default")
	if err != nil {
		t.Fatalf("single %s: %v", key, err)
	}
	if got := flag.AsString(); got != want {
		t.Errorf("%s: expected %q, got %q", key, want, got)
	}
}

func assertAllKeys(t *testing.T, manager *FlagManager, want ...string) {
	t.Helper()
	flags, err := manager.All(context.Background())
	if err != nil {
		t.Fatalf("all: %v", err)
	}
	got := map[string]bool{}
	for _, flag := range flags {
		got[flag.Key()] = true
	}
	if len(flags) != len(want) {
		t.Errorf("expected flags %v, got %v", want, got)
		return
	}
	for _, key := range want {
		if !got[key] {
			t.Errorf("expected flags %v, got %v", want, got)
		}
	}
}

func TestUnknownComparerRuleDoesNotMatch(t *testing.T) {
	alice := NewContext("user", "alice", "", []Attribute{NewAttribute("country", []string{"US"})})
	noCountry := SingleContext("user", "alice", "")
	const nextRule = `{"criteria":{"selector":"attribute","selector_subtype":"country","comparer":"equal","values":["US"]},"value":{"value":{"string":"second"}}}`

	for _, selector := range []string{
		`"selector":"attribute","selector_subtype":"country","values":["US"]`,
		`"selector":"context","values":[{"identifier":"alice","type":"user"}]`,
		`"selector":"segment","values":[{"identifier":"alice","type":"user"}]`,
	} {
		for _, comparer := range []string{"sounds_like", "not_sounds_like"} {
			flag := `{"version":"1","type":"string","key":"ruled","name":"Ruled","target":{"value":{"value":{"string":"base"}}},` +
				`"rules":[{"criteria":{` + selector + `,"comparer":"` + comparer + `"},"value":{"value":{"string":"odd"}}},` + nextRule + `]}`
			t.Run(selector+" "+comparer, func(t *testing.T) {
				// The rule after the odd one still applies.
				assertString(t, managerWithRules(t, flag+","+goodFlag, alice), "ruled", "second")
				assertAllKeys(t, managerWithRules(t, flag+","+goodFlag, alice), "ruled", "good")
				// With nothing else matching, the flag's normal value is served.
				assertString(t, managerWithRules(t, flag, noCountry), "ruled", "base")
			})
		}
	}
}

func TestRuleWithoutAValueIsSkipped(t *testing.T) {
	const criteria = `"criteria":{"selector":"context","comparer":"equal","values":[{"identifier":"alice"}]}`
	values := map[string]string{
		"no value":              ``,
		"empty envelope":        `,"value":{"value":{}}`,
		"value of another type": `,"value":{"value":{"boolean":true}}`,
	}

	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			odd := `{` + criteria + value + `}`
			next := `{` + criteria + `,"value":{"value":{"string":"second"}}}`
			flag := func(rules string) string {
				return `{"version":"1","type":"string","key":"ruled","name":"Ruled",` +
					`"target":{"value":{"value":{"string":"base"}}},"rules":[` + rules + `]}`
			}
			alice := SingleContext("user", "alice", "")

			assertString(t, managerWithRules(t, flag(odd+","+next), alice), "ruled", "second")
			assertString(t, managerWithRules(t, flag(odd), alice), "ruled", "base")
		})
	}
}

func TestFlagWithoutAValueIsMissing(t *testing.T) {
	targets := map[string]string{
		"no target":                ``,
		"empty array target":       `,"target":[]`,
		"null target":              `,"target":null`,
		"target without a value":   `,"target":{"version":"tar_1"}`,
		"value of another type":    `,"target":{"value":{"value":{"boolean":true}}}`,
		"value with nothing in it": `,"target":{"value":{"value":{}}}`,
	}
	rules := `,"rules":[{"criteria":{"selector":"context","comparer":"equal","values":[{"identifier":"alice"}]},"value":{"value":{"string":"ruled"}}}]`

	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			broken := `{"version":"1","type":"string","key":"broken","name":"Broken"` + target + rules + `}`
			manager := managerWithRules(t, broken+","+goodFlag, SingleContext("user", "alice", ""))

			assertString(t, manager, "broken", "default")
			assertString(t, manager, "good", "live")
			assertAllKeys(t, manager, "good")

			withCollection := manager.WithDefaults(DefaultsFromMap(map[string]any{"broken": "collected"}))
			flag, err := withCollection.Single(context.Background(), "broken")
			if err != nil || flag.AsString() != "collected" {
				t.Errorf("expected the collection default, got %q (%v)", flag.AsString(), err)
			}
			if _, err := manager.Single(context.Background(), "broken"); err == nil {
				t.Errorf("expected an error with no default")
			}
		})
	}
}

func TestFlagWithOnlyARolloutValue(t *testing.T) {
	flag := func(percentage string) string {
		return `{"version":"1","type":"string","key":"rolling","name":"Rolling","target":[],"rules":[],` +
			`"rollout":{"target":{"value":{"value":{"string":"new"}}},"rules":[],"percentage":` + percentage + `,"salt":"s","status":"active"}}`
	}
	alice := SingleContext("user", "alice", "")

	inside := managerWithRules(t, flag("100"), alice)
	assertString(t, inside, "rolling", "new")
	assertAllKeys(t, inside, "rolling")

	outside := managerWithRules(t, flag("0"), alice)
	assertString(t, outside, "rolling", "default")
	assertAllKeys(t, outside)

	anonymous := managerWithRules(t, flag("100"), SingleContext("anonymous", "", ""))
	assertString(t, anonymous, "rolling", "default")
}

func TestRolloutWithoutAValueIsIgnored(t *testing.T) {
	flag := `{"version":"1","type":"string","key":"steady","name":"Steady","target":{"value":{"value":{"string":"base"}}},"rules":[],` +
		`"rollout":{"target":[],"rules":[],"percentage":100,"salt":"s","status":"active"}}`
	assertString(t, managerWithRules(t, flag, SingleContext("user", "alice", "")), "steady", "base")
}

func TestCachedRulesFileWithAnEmptyTargetIsUsed(t *testing.T) {
	cache := NewInMemoryCache()
	file := `{"version":"1","flags":[{"version":"1","type":"string","key":"broken","name":"Broken","target":[]},` + goodFlag + `]}`
	if err := cache.Set(rulesCacheKey, file, 0); err != nil {
		t.Fatalf("set: %v", err)
	}
	// A nil API client panics if the SDK throws the cached file away and fetches.
	manager := NewFlagManager(nil, cache, NewRuleEngine(), 0, NullLogger{})

	flags, err := manager.All(context.Background())
	if err != nil || len(flags) != 1 || flags[0].Key() != "good" {
		t.Fatalf("expected only the good flag, got %v (%v)", flags, err)
	}
}
