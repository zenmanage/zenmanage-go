package zenmanage

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestRuleEngineEqualsAndIn(t *testing.T) {
	engine := NewRuleEngine()
	ctx := NewContext("user", "u-1", "", []Attribute{
		NewAttribute("country", []string{"US"}),
	})

	str := "enabled"
	rules := []Rule{
		{
			Clauses: []RuleCondition{{Attribute: "country", Operator: "equal", Value: "US"}},
			Value: ValueEnvelope{Value: struct {
				Boolean *bool    `json:"boolean,omitempty"`
				String  *string  `json:"string,omitempty"`
				Number  *float64 `json:"number,omitempty"`
				JSON    any      `json:"json,omitempty"`
			}{String: &str}},
		},
	}

	v, err := engine.Evaluate(rules, ctx)
	if err != nil || v == nil || v.Value.String == nil || *v.Value.String != "enabled" {
		t.Fatalf("expected matching equals rule")
	}
}

func TestRuleEngineNumericComparison(t *testing.T) {
	engine := NewRuleEngine()
	ctx := NewContext("user", "u-1", "", []Attribute{NewAttribute("age", []string{"21"})})

	rule := Rule{Clauses: []RuleCondition{{Attribute: "age", Operator: "gte", Value: "18"}}}
	ok, err := engine.matchesRule(rule, ctx)
	if err != nil || !ok {
		t.Fatalf("expected gte match")
	}
}

func TestRuleEngineRegexAndUnsupported(t *testing.T) {
	engine := NewRuleEngine()
	ctx := NewContext("user", "u-1", "", []Attribute{NewAttribute("email", []string{"a@b.com"})})

	ok, err := engine.matchesCondition(RuleCondition{Attribute: "email", Operator: "regex", Value: `.+@.+`}, ctx)
	if err != nil || !ok {
		t.Fatalf("expected regex to match")
	}

	_, err = engine.matchesCondition(RuleCondition{Attribute: "email", Operator: "made_up", Value: "x"}, ctx)
	if err == nil {
		t.Fatalf("expected unsupported operator error")
	}
}

func TestRuleEngineContextTarget(t *testing.T) {
	engine := NewRuleEngine()
	typ := "user"
	ctx := SingleContext("user", "u-1", "")

	value := []any{map[string]any{"identifier": "u-1", "type": typ}}
	ok, err := engine.matchesCondition(RuleCondition{Attribute: "context", Operator: "equal", Value: value}, ctx)
	if err != nil || !ok {
		t.Fatalf("expected context target match")
	}
}

// ruleFromJSON decodes a rule condition in the flag JSON wire format.
func ruleFromJSON(t *testing.T, raw string) RuleCondition {
	t.Helper()
	var condition RuleCondition
	if err := json.Unmarshal([]byte(raw), &condition); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return condition
}

func assertCondition(t *testing.T, condition RuleCondition, context Context, want bool) {
	t.Helper()
	got, err := NewRuleEngine().matchesCondition(condition, context)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != want {
		t.Errorf("expected %v, got %v", want, got)
	}
}

var negatedComparers = []string{"notequal", "notin", "notcontains", "notstartswith", "notendswith"}

func TestAttributeRulesConsiderEveryContextValue(t *testing.T) {
	ctx := NewContext("user", "u-1", "", []Attribute{NewAttribute("groups", []string{"staff", "beta"})})

	cases := []struct {
		comparer string
		values   []any
		want     bool
	}{
		{"in", []any{"staff"}, true},
		{"notin", []any{"staff"}, false},
		{"notin", []any{"ops"}, true},
		{"notin", []any{"ops", "beta"}, false},
		{"equal", []any{"staff"}, true},
		{"equal", []any{"beta"}, true},
		{"equal", []any{"ops"}, false},
		{"notequal", []any{"staff"}, false},
		{"notequal", []any{"beta"}, false},
		{"notequal", []any{"ops"}, true},
		{"not_equal", []any{"beta"}, false},
		{"contains", []any{"bet"}, true},
		{"notcontains", []any{"bet"}, false},
		{"notcontains", []any{"ops"}, true},
		{"startswith", []any{"be"}, true},
		{"notstartswith", []any{"be"}, false},
		{"notstartswith", []any{"op"}, true},
		{"endswith", []any{"ta"}, true},
		{"notendswith", []any{"ta"}, false},
		{"notendswith", []any{"ps"}, true},
		{"regex", []any{"^bet"}, true},
		{"regex", []any{"^ops"}, false},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s %v", tc.comparer, tc.values), func(t *testing.T) {
			assertCondition(t, RuleCondition{Attribute: "groups", Operator: tc.comparer, Value: tc.values}, ctx, tc.want)
		})
	}
}

func TestAttributeRulesWithoutAttributeValues(t *testing.T) {
	contexts := map[string]Context{
		"missing attribute": SingleContext("user", "u-1", ""),
		"empty value list":  NewContext("user", "u-1", "", []Attribute{NewAttribute("groups", nil)}),
	}
	expected := map[string]bool{"isnull": true, "notnull": false}
	for _, comparer := range negatedComparers {
		expected[comparer] = true
	}
	for _, comparer := range []string{"equal", "in", "contains", "startswith", "endswith", "regex", "gt", "gte", "lt", "lte"} {
		expected[comparer] = false
	}

	for name, ctx := range contexts {
		for comparer, want := range expected {
			t.Run(name+" "+comparer, func(t *testing.T) {
				assertCondition(t, RuleCondition{Attribute: "groups", Operator: comparer, Value: []any{"staff"}}, ctx, want)
			})
		}
	}
}

func TestAttributeRulesWithoutRuleValuesReadTheFirstAttributeValueForEqual(t *testing.T) {
	ctx := NewContext("user", "u-1", "", []Attribute{NewAttribute("groups", []string{"staff", ""})})

	for _, values := range []any{nil, []any{}, []string{}} {
		assertCondition(t, RuleCondition{Attribute: "groups", Operator: "equal", Value: values}, ctx, false)
		assertCondition(t, RuleCondition{Attribute: "groups", Operator: "notequal", Value: values}, ctx, true)
	}
}

func TestContextRules(t *testing.T) {
	const alice = `[{"identifier":"alice","type":"user"}]`
	const aliceAndBob = `[{"identifier":"alice","type":"user"},{"identifier":"bob","type":"user"}]`
	const untypedAlice = `[{"identifier":"alice","type":null}]`

	cases := []struct {
		name            string
		targets         string
		typ, id         string
		equal, notEqual bool
	}{
		{"listed", alice, "user", "alice", true, false},
		{"not listed", alice, "user", "bob", false, true},
		{"no applicable target", alice, "organization", "acme", false, true},
		{"listed identifier of another type", alice, "organization", "alice", false, true},
		{"no identifier", alice, "user", "", false, false},
		{"no identifier and no applicable target", alice, "organization", "", false, false},
		{"empty targets", `[]`, "user", "alice", false, false},
		{"empty targets and no identifier", `[]`, "user", "", false, false},
		{"unreadable targets", `[{"id":"alice"},7,null]`, "user", "alice", false, false},
		{"empty target identifier", `[{"identifier":""}]`, "user", "alice", false, false},
		{"first of several", aliceAndBob, "user", "alice", true, false},
		{"second of several", aliceAndBob, "user", "bob", true, false},
		{"none of several", aliceAndBob, "user", "carol", false, true},
		{"untyped target", untypedAlice, "organization", "alice", true, false},
	}

	for _, tc := range cases {
		for comparer, want := range map[string]bool{"equal": tc.equal, "in": tc.equal, "notequal": tc.notEqual, "notin": tc.notEqual} {
			t.Run(tc.name+" "+comparer, func(t *testing.T) {
				condition := ruleFromJSON(t, `{"selector":"context","comparer":"`+comparer+`","values":`+tc.targets+`}`)
				assertCondition(t, condition, SingleContext(tc.typ, tc.id, ""), want)
			})
		}
	}
}

func TestContextAndSegmentRulesWithoutTargetsNeverMatch(t *testing.T) {
	for _, selector := range []string{"context", "segment"} {
		for _, comparer := range []string{"equal", "in", "notequal", "notin"} {
			for name, values := range map[string]string{"missing": ``, "null": `,"values":null`} {
				t.Run(selector+" "+comparer+" "+name, func(t *testing.T) {
					condition := ruleFromJSON(t, `{"selector":"`+selector+`","comparer":"`+comparer+`"`+values+`}`)
					assertCondition(t, condition, SingleContext("user", "alice", ""), false)
				})
			}
			t.Run(selector+" "+comparer+" legacy format without value", func(t *testing.T) {
				assertCondition(t, RuleCondition{Attribute: selector, Operator: comparer}, SingleContext("user", "alice", ""), false)
			})
		}
	}
}

func TestOtherComparersOnContextRulesNeedAnApplicableTarget(t *testing.T) {
	const targets = `[{"identifier":"alice","type":"user"}]`

	for _, comparer := range []string{"contains", "notcontains", "startswith", "notstartswith", "endswith", "notendswith"} {
		t.Run(comparer, func(t *testing.T) {
			condition := ruleFromJSON(t, `{"selector":"context","comparer":"`+comparer+`","values":`+targets+`}`)
			assertCondition(t, condition, SingleContext("organization", "acme", ""), false)
			assertCondition(t, condition, SingleContext("user", "", ""), false)
		})
	}
}

func TestContextTargetsBesideAnUnreadableEntry(t *testing.T) {
	const targets = `[{"identifier":"alice","type":"user"},{"identifier":"bob","type":5},null]`

	for comparer, listed := range map[string]bool{"equal": true, "in": true, "notequal": false, "notin": false} {
		t.Run(comparer, func(t *testing.T) {
			condition := ruleFromJSON(t, `{"selector":"context","comparer":"`+comparer+`","values":`+targets+`}`)
			assertCondition(t, condition, SingleContext("user", "alice", ""), listed)
			// The unreadable type doesn't make bob a target of every type.
			assertCondition(t, condition, SingleContext("user", "bob", ""), !listed)
		})
	}
}

func TestSegmentRules(t *testing.T) {
	const members = `[{"identifier":"alice","type":"user"},{"identifier":"bob","type":null}]`

	cases := []struct {
		name              string
		members           string
		typ, id           string
		member, notMember bool
	}{
		{"typed member", members, "user", "alice", true, false},
		{"untyped member", members, "organization", "bob", true, false},
		{"stranger", members, "user", "carol", false, true},
		{"member of another type", members, "organization", "alice", false, true},
		{"empty segment", `[]`, "user", "alice", false, true},
		{"no identifier", members, "user", "", false, false},
		{"no identifier and empty segment", `[]`, "user", "", false, false},
		{"unreadable list", `[7]`, "user", "alice", false, false},
		{"entry without identifier", `[{"id":"alice"}]`, "user", "alice", false, false},
		{"partly unreadable list", `[{"identifier":"bob"},null]`, "user", "alice", false, false},
		{"member with an unreadable type", `[{"identifier":"alice","type":5}]`, "user", "alice", false, false},
	}

	for _, tc := range cases {
		for comparer, want := range map[string]bool{"equal": tc.member, "in": tc.member, "notequal": tc.notMember, "notin": tc.notMember} {
			t.Run(tc.name+" "+comparer, func(t *testing.T) {
				condition := ruleFromJSON(t, `{"selector":"segment","comparer":"`+comparer+`","values":`+tc.members+`}`)
				assertCondition(t, condition, SingleContext(tc.typ, tc.id, ""), want)
			})
		}
	}
}

func TestMissingAndEmptyTargetListsSurviveTheRulesCache(t *testing.T) {
	cases := map[string]bool{
		`{"selector":"segment","comparer":"notin","values":[]}`: true,
		`{"selector":"segment","comparer":"notin"}`:             false,
	}

	for raw, want := range cases {
		cached, err := json.Marshal(ruleFromJSON(t, raw))
		if err != nil {
			t.Fatalf("encode %s: %v", raw, err)
		}
		assertCondition(t, ruleFromJSON(t, string(cached)), SingleContext("user", "alice", ""), want)
	}
}
