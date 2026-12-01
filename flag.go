package zenmanage

import (
	"reflect"
)

// Flag is an evaluated flag object with helper accessors.
type Flag struct {
	version string
	typ     FlagType
	key     string
	name    string
	target  Target
	rules   []Rule
	rollout *RolloutData
}

func newFlag(data FlagData, target Target, rules []Rule) Flag {
	return Flag{
		version: data.Version,
		typ:     data.Type,
		key:     data.Key,
		name:    data.Name,
		target:  target,
		rules:   append([]Rule{}, rules...),
		rollout: data.Rollout,
	}
}

func newDefaultFlag(key string, value any) Flag {
	data := FlagData{Version: "default", Key: key, Name: key}
	var envelope ValueEnvelope
	switch v := value.(type) {
	case bool:
		data.Type = FlagTypeBoolean
		envelope.Value.Boolean = &v
	case string:
		data.Type = FlagTypeString
		envelope.Value.String = &v
	case int:
		data.Type = FlagTypeNumber
		f := float64(v)
		envelope.Value.Number = &f
	case int64:
		data.Type = FlagTypeNumber
		f := float64(v)
		envelope.Value.Number = &f
	case float64:
		data.Type = FlagTypeNumber
		envelope.Value.Number = &v
	case float32:
		data.Type = FlagTypeNumber
		f := float64(v)
		envelope.Value.Number = &f
	default:
		// Any map or slice/array default (map[string]any, []any, and equally
		// a concretely-typed map[string]string, []int, etc.) is treated as a
		// json default and preserved as-is, so GetJSON()/AsJSON() hand the
		// caller back their own default unchanged rather than silently
		// discarding it. Anything else falls through to the pre-existing
		// string coercion below.
		switch reflect.ValueOf(value).Kind() {
		case reflect.Map, reflect.Slice, reflect.Array:
			data.Type = FlagTypeJSON
			envelope.Value.JSON = value
		default:
			// Preserve compatibility by coercing unknown defaults to string.
			s := ""
			data.Type = FlagTypeString
			envelope.Value.String = &s
		}
	}
	return Flag{
		version: data.Version,
		typ:     data.Type,
		key:     data.Key,
		name:    data.Name,
		target:  Target{Value: envelope},
	}
}

// Version returns flag version.
func (f Flag) Version() string { return f.version }

// Type returns flag primitive type.
func (f Flag) Type() FlagType { return f.typ }

// Key returns flag key.
func (f Flag) Key() string { return f.key }

// Name returns display name.
func (f Flag) Name() string { return f.name }

// Target returns raw target.
func (f Flag) Target() Target { return f.target }

// Rules returns the effective rules.
func (f Flag) Rules() []Rule { return append([]Rule{}, f.rules...) }

// Rollout returns rollout metadata if present.
func (f Flag) Rollout() *RolloutData { return f.rollout }

// Value returns the raw typed value.
func (f Flag) Value() any {
	switch f.typ {
	case FlagTypeBoolean:
		if f.target.Value.Value.Boolean != nil {
			return *f.target.Value.Value.Boolean
		}
		return false
	case FlagTypeNumber:
		if f.target.Value.Value.Number != nil {
			return *f.target.Value.Value.Number
		}
		return float64(0)
	case FlagTypeJSON:
		if f.target.Value.Value.JSON != nil {
			return f.target.Value.Value.JSON
		}
		return map[string]any{}
	default:
		if f.target.Value.Value.String != nil {
			return *f.target.Value.Value.String
		}
		return ""
	}
}

// AsBool coerces value to boolean.
func (f Flag) AsBool() bool {
	// Matches the reference (PHP) SDK's coercion table: AsBool() returns true
	// for every non-boolean type, regardless of the underlying value
	// (including a number flag set to 0, a string flag set to "", or a json
	// flag) — the value is wrapped in a non-empty envelope, which is always
	// truthy. Only an actual boolean flag returns its real value.
	if b, ok := f.Value().(bool); ok {
		return b
	}
	return true
}

// AsString returns the flag's value when it is a string flag. For every other
// flag type (boolean, number, json) it returns "" rather than a lossy
// conversion, per the cross-SDK coercion contract.
func (f Flag) AsString() string {
	if f.typ != FlagTypeString {
		return ""
	}
	if s, ok := f.Value().(string); ok {
		return s
	}
	return ""
}

// AsNumber returns the flag's value when it is a number flag. For every other
// flag type (boolean, string, json) it returns 0 rather than a lossy
// conversion, per the cross-SDK coercion contract.
func (f Flag) AsNumber() float64 {
	if f.typ != FlagTypeNumber {
		return 0
	}
	if n, ok := f.Value().(float64); ok {
		return n
	}
	return 0
}

// AsJSON coerces the value to a JSON-decoded structure: typically a
// map[string]any for a JSON object or a []any for a JSON array, but any
// map/slice/array value is returned as-is (this covers a concretely-typed
// default, e.g. map[string]string, passed to Single()/GetJSON()). It only
// recognizes a json-typed flag's own value — calling it on a
// boolean/string/number flag (or on a json flag with no value) returns an
// empty map[string]any, the same safe zero-value fallback
// AsBool/AsString/AsNumber use for a mismatched type, rather than
// attempting a lossy conversion.
func (f Flag) AsJSON() any {
	v := f.Value()
	switch reflect.ValueOf(v).Kind() {
	case reflect.Map, reflect.Slice, reflect.Array:
		return v
	default:
		return map[string]any{}
	}
}

// IsEnabled is true when the flag resolves to boolean true.
func (f Flag) IsEnabled() bool {
	return f.typ == FlagTypeBoolean && f.AsBool()
}
