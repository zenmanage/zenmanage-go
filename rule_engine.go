package zenmanage

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// RuleEngine evaluates flag rules against a context.
type RuleEngine struct{}

// NewRuleEngine creates a rule engine.
func NewRuleEngine() *RuleEngine {
	return &RuleEngine{}
}

// Evaluate finds the first matching rule and returns its value envelope. The
// identifiers that context and segment rules list are compared as they are.
func (e *RuleEngine) Evaluate(rules []Rule, context Context) (*ValueEnvelope, error) {
	return e.evaluate(rules, context, nil)
}

// evaluate is Evaluate for rules from a file that may carry an identifier hash
// marker, which says the identifiers that context and segment rules list are
// digests.
func (e *RuleEngine) evaluate(rules []Rule, context Context, marker *IdentifierHash) (*ValueEnvelope, error) {
	identifiers := newIdentifierMatcher(marker, context.Identifier())
	for i := range rules {
		matched, err := e.matchesRuleWith(rules[i], context, identifiers)
		if err != nil {
			return nil, err
		}
		if matched {
			return &rules[i].Value, nil
		}
	}
	return nil, nil
}

func (e *RuleEngine) matchesRule(rule Rule, context Context) (bool, error) {
	return e.matchesRuleWith(rule, context, newIdentifierMatcher(nil, context.Identifier()))
}

func (e *RuleEngine) matchesRuleWith(rule Rule, context Context, identifiers *identifierMatcher) (bool, error) {
	if len(rule.Clauses) == 0 && rule.Criteria == nil {
		return true, nil
	}
	if rule.Criteria != nil {
		return e.matchesConditionWith(*rule.Criteria, context, identifiers)
	}
	for _, clause := range rule.Clauses {
		ok, err := e.matchesConditionWith(clause, context, identifiers)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func (e *RuleEngine) matchesCondition(condition RuleCondition, context Context) (bool, error) {
	return e.matchesConditionWith(condition, context, newIdentifierMatcher(nil, context.Identifier()))
}

func (e *RuleEngine) matchesConditionWith(condition RuleCondition, context Context, identifiers *identifierMatcher) (bool, error) {
	op := normalizeOperator(condition.Operator)

	if condition.Attribute == "context" || condition.Attribute == "segment" {
		return matchTargetCondition(condition.Attribute, op, condition.Value, context, identifiers), nil
	}

	attr, ok := context.GetAttribute(condition.Attribute)
	if !ok || len(attr.Values) == 0 {
		switch op {
		case "isnull", "notequal", "notin", "notcontains", "notstartswith", "notendswith":
			return true, nil
		default:
			return false, nil
		}
	}

	// candidate is what gt, gte, lt, lte, isnull and notnull compare. The other
	// comparers consider every value.
	candidate := attr.Values[0].Value
	all := make([]string, 0, len(attr.Values))
	for _, v := range attr.Values {
		all = append(all, v.Value)
	}

	return applyOperator(op, candidate, all, condition.Value)
}

func normalizeOperator(op string) string {
	op = strings.TrimSpace(strings.ToLower(op))
	op = strings.ReplaceAll(op, "_", "")
	op = strings.ReplaceAll(op, "-", "")
	return op
}

// matchTargetCondition evaluates a context or segment condition. The values of
// a context condition are the targets it lists, and the values of a segment
// condition are the segment's members.
//
// A context without an identifier never matches, and neither does a condition
// whose list is missing. When the rules file says its identifiers are hashed, the
// context's identifier is hashed the same way before it is compared, and when the
// file's marker can't be used by this release no context or segment condition
// matches, whatever its comparer, because there is nothing to compare. notequal and notin are otherwise the exact opposite of
// equal and in, including when no entry applies to the context's type. Any other
// comparer never matches. A segment can be empty, so
// notequal and notin then match, but a context condition with no readable target
// matches nothing. A segment with any unreadable member matches nothing.
func matchTargetCondition(selector, op string, value any, context Context, identifiers *identifierMatcher) bool {
	// This is checked on the identifier as the caller gave it, before any hashing.
	if context.Identifier() == "" || !identifiers.matchable() {
		return false
	}
	targets, complete := extractContextTargets(value)
	if selector == "segment" {
		if !complete {
			return false
		}
	} else if len(targets) == 0 {
		return false
	}
	switch op {
	case "equal", "in":
		return containsContext(targets, context, identifiers.identifier())
	case "notequal", "notin":
		return !containsContext(targets, context, identifiers.identifier())
	default:
		return false
	}
}

// containsContext reports whether a target lists the identifier, which is the
// context's own, or its digest, and has the context's type or none.
func containsContext(targets []RuleContextTarget, context Context, identifier string) bool {
	for _, target := range targets {
		if target.Identifier != identifier {
			continue
		}
		if target.Type == nil || *target.Type == "" || *target.Type == context.Type() {
			return true
		}
	}
	return false
}

// extractContextTargets returns the readable targets in value. complete is false
// when value is not a target or a list of targets, or when any entry in the list
// has no string identifier or has a type that is neither a string nor null.
func extractContextTargets(value any) (targets []RuleContextTarget, complete bool) {
	var items []any
	switch v := value.(type) {
	case map[string]any:
		items = []any{v}
	case []any:
		items = v
	default:
		return nil, false
	}

	complete = true
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			complete = false
			continue
		}
		if _, ok := m["identifier"].(string); !ok {
			complete = false
			continue
		}
		// An unreadable type must not widen the target to every type.
		if _, ok := m["type"].(string); !ok && m["type"] != nil {
			complete = false
			continue
		}
		if t := toContextTarget(m); t.Identifier != "" {
			targets = append(targets, t)
		}
	}
	return targets, complete
}

func toContextTarget(m map[string]any) RuleContextTarget {
	t := RuleContextTarget{}
	if id, ok := m["identifier"].(string); ok {
		t.Identifier = id
	}
	if typ, ok := m["type"].(string); ok {
		t.Type = &typ
	}
	return t
}

func applyOperator(op, candidate string, allValues []string, rawValue any) (bool, error) {
	switch op {
	case "equal":
		// A rule with no values keeps comparing only the first value.
		if !hasRuleValue(rawValue) {
			return candidate == "", nil
		}
		return slices.Contains(allValues, asString(rawValue)), nil
	case "notequal":
		ok, _ := applyOperator("equal", candidate, allValues, rawValue)
		return !ok, nil
	case "in":
		targets := asStringSlice(rawValue)
		for _, value := range allValues {
			for _, target := range targets {
				if value == target {
					return true, nil
				}
			}
		}
		return false, nil
	case "notin":
		ok, _ := applyOperator("in", candidate, allValues, rawValue)
		return !ok, nil
	case "contains":
		substr := asString(rawValue)
		for _, v := range allValues {
			if strings.Contains(v, substr) {
				return true, nil
			}
		}
		return false, nil
	case "notcontains":
		ok, _ := applyOperator("contains", candidate, allValues, rawValue)
		return !ok, nil
	case "startswith":
		prefix := asString(rawValue)
		for _, v := range allValues {
			if strings.HasPrefix(v, prefix) {
				return true, nil
			}
		}
		return false, nil
	case "notstartswith":
		ok, _ := applyOperator("startswith", candidate, allValues, rawValue)
		return !ok, nil
	case "endswith":
		suffix := asString(rawValue)
		for _, v := range allValues {
			if strings.HasSuffix(v, suffix) {
				return true, nil
			}
		}
		return false, nil
	case "notendswith":
		ok, _ := applyOperator("endswith", candidate, allValues, rawValue)
		return !ok, nil
	case "gt", "gte", "lt", "lte":
		left, err := strconv.ParseFloat(candidate, 64)
		if err != nil {
			return false, nil
		}
		right, err := strconv.ParseFloat(asString(rawValue), 64)
		if err != nil {
			return false, nil
		}
		switch op {
		case "gt":
			return left > right, nil
		case "gte":
			return left >= right, nil
		case "lt":
			return left < right, nil
		default:
			return left <= right, nil
		}
	case "isnull":
		return candidate == "", nil
	case "notnull":
		return candidate != "", nil
	case "regex":
		rx, err := regexp.Compile(asString(rawValue))
		if err != nil {
			return false, &EvaluationError{Message: "invalid regex: " + err.Error()}
		}
		// A rule with no values keeps matching against the first value only.
		if !hasRuleValue(rawValue) {
			return rx.MatchString(candidate), nil
		}
		return slices.ContainsFunc(allValues, rx.MatchString), nil
	default:
		// A comparer added to the API after this release: the rule doesn't
		// match, negated or not, and the rules after it still apply.
		return false, nil
	}
}

func hasRuleValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	default:
		return true
	}
}

func asString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case []any:
		if len(x) > 0 {
			return asString(x[0])
		}
		return ""
	case []string:
		if len(x) > 0 {
			return x[0]
		}
		return ""
	default:
		return ""
	}
}

func asStringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return append([]string{}, x...)
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			out = append(out, asString(item))
		}
		return out
	case string:
		return []string{x}
	default:
		return nil
	}
}
