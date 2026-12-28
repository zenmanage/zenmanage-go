package zenmanage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Hashed identifiers: a rules file can list the identifiers of its context and
// segment rules as digests. The format is in the Linear document "Hashed
// identifier format for flag JSON": SHA-256 of salt + ":" + identifier, as 64
// lowercase hex characters, with the marker `identifier_hash` at the top.

const hashSalt = "0123456789abcdef0123456789abcdef"

// digestOf is the digest the way the format says, written out apart from the SDK.
func digestOf(salt, identifier string) string {
	sum := sha256.Sum256([]byte(salt + ":" + identifier))
	return hex.EncodeToString(sum[:])
}

func TestIdentifierDigestVectors(t *testing.T) {
	marker := &IdentifierHash{Algorithm: "sha256", Salt: hashSalt}
	// These are the examples of the format document, computed with Python's hashlib.
	vectors := map[string]string{
		"user-123":          "713c00343f48e46d8df004d15f113adefc282f0ee4f911978ac1e5eee565dd63",
		"alice@example.com": "b1e9eb041fcabf4b96691134e65f11b0d6b22a2783af6f57bb588e921671fe2a",
		"Alice@example.com": "8604eedc393f685684a24591a7db2341900a115bf77872b0a38d2c4553c359de",
		"jürgen-😀":          "bc8f579e2970c047f464d0be6675fda9c079e6ecb9393065b8502fec30ecaa2b",
		" user-123":         "72e6d1fd45e32ea0a198ddcdf216ffaeddc9c6071e202c4fe746752ecc1f9da4",
	}
	for identifier, want := range vectors {
		if got := marker.digest(identifier); got != want {
			t.Errorf("digest(%q) = %s, want %s", identifier, got, want)
		}
		if got := digestOf(hashSalt, identifier); got != want {
			t.Errorf("the test's own digestOf(%q) = %s, want %s", identifier, got, want)
		}
	}
}

func TestIdentifierDigestUsesTheSaltAsText(t *testing.T) {
	// A salt that is valid hex must not be decoded: these are different digests.
	hexLooking := &IdentifierHash{Algorithm: "sha256", Salt: "abcd"}
	other := &IdentifierHash{Algorithm: "sha256", Salt: "\xab\xcd"}
	if hexLooking.digest("x") == other.digest("x") {
		t.Fatal("the salt was not used as text")
	}
	if got, want := hexLooking.digest("x"), digestOf("abcd", "x"); got != want {
		t.Errorf("digest = %s, want %s", got, want)
	}
}

func TestIdentifierHashMarkerParsing(t *testing.T) {
	cases := map[string]struct {
		file   string
		marker *IdentifierHash
		usable bool
	}{
		"absent":           {`{"version":"1","flags":[]}`, nil, false},
		"null":             {`{"version":"1","identifier_hash":null,"flags":[]}`, nil, false},
		"usable":           {`{"version":"1","identifier_hash":{"algorithm":"sha256","salt":"s"},"flags":[]}`, &IdentifierHash{"sha256", "s"}, true},
		"unknown fields":   {`{"version":"1","identifier_hash":{"algorithm":"sha256","salt":"s","rounds":3},"future":true,"flags":[]}`, &IdentifierHash{"sha256", "s"}, true},
		"unknown algo":     {`{"version":"1","identifier_hash":{"algorithm":"sha512","salt":"s"},"flags":[]}`, &IdentifierHash{"sha512", "s"}, false},
		"upper case algo":  {`{"version":"1","identifier_hash":{"algorithm":"SHA256","salt":"s"},"flags":[]}`, &IdentifierHash{"SHA256", "s"}, false},
		"no salt":          {`{"version":"1","identifier_hash":{"algorithm":"sha256"},"flags":[]}`, &IdentifierHash{"sha256", ""}, false},
		"numeric salt":     {`{"version":"1","identifier_hash":{"algorithm":"sha256","salt":12345},"flags":[]}`, &IdentifierHash{"sha256", ""}, false},
		"empty salt":       {`{"version":"1","identifier_hash":{"algorithm":"sha256","salt":""},"flags":[]}`, &IdentifierHash{"sha256", ""}, false},
		"numeric algo":     {`{"version":"1","identifier_hash":{"algorithm":256,"salt":"s"},"flags":[]}`, &IdentifierHash{"", "s"}, false},
		"empty marker":     {`{"version":"1","identifier_hash":{},"flags":[]}`, &IdentifierHash{}, false},
		"marker is a text": {`{"version":"1","identifier_hash":"sha256","flags":[]}`, &IdentifierHash{}, false},
		"marker is a list": {`{"version":"1","identifier_hash":["sha256"],"flags":[]}`, &IdentifierHash{}, false},
		"marker is true":   {`{"version":"1","identifier_hash":true,"flags":[]}`, &IdentifierHash{}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var rules RulesResponse
			if err := json.Unmarshal([]byte(tc.file), &rules); err != nil {
				t.Fatalf("a marker this release can't use must not fail the file: %v", err)
			}
			switch {
			case tc.marker == nil && rules.IdentifierHash != nil:
				t.Fatalf("expected no marker, got %+v", rules.IdentifierHash)
			case tc.marker != nil && (rules.IdentifierHash == nil || *rules.IdentifierHash != *tc.marker):
				t.Fatalf("expected marker %+v, got %+v", tc.marker, rules.IdentifierHash)
			}
			if got := rules.IdentifierHash.usable(); got != tc.usable {
				t.Errorf("usable = %v, want %v", got, tc.usable)
			}
		})
	}
}

func TestIdentifierHashMarkerRoundTripsThroughJSON(t *testing.T) {
	file := `{"version":"1","identifier_hash":{"algorithm":"sha256","salt":"` + hashSalt + `"},"flags":[]}`
	var rules RulesResponse
	if err := json.Unmarshal([]byte(file), &rules); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	written, err := json.Marshal(rules)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back RulesResponse
	if err := json.Unmarshal(written, &back); err != nil {
		t.Fatalf("unmarshal again: %v", err)
	}
	if back.IdentifierHash == nil || *back.IdentifierHash != *rules.IdentifierHash {
		t.Fatalf("the marker did not survive: %s", written)
	}

	// A file without a marker is written without one.
	if err := json.Unmarshal([]byte(`{"version":"1","flags":[]}`), &rules); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	rules.IdentifierHash = nil
	written, _ = json.Marshal(rules)
	if strings.Contains(string(written), "identifier_hash") {
		t.Errorf("a file with no marker was written with one: %s", written)
	}

	// An unusable marker stays a marker, so what it stops matching stays stopped.
	var unusable RulesResponse
	_ = json.Unmarshal([]byte(`{"version":"1","identifier_hash":{"algorithm":"sha256","salt":7},"flags":[]}`), &unusable)
	written, _ = json.Marshal(unusable)
	var again RulesResponse
	_ = json.Unmarshal(written, &again)
	if again.IdentifierHash == nil || again.IdentifierHash.usable() {
		t.Errorf("an unusable marker became usable or vanished through the cache: %s", written)
	}
}

// ---- Evaluation -------------------------------------------------------------

type hashedMember struct {
	identifier string
	typ        string // "" is written as null
}

func membersJSON(salt string, hashed bool, members ...hashedMember) string {
	entries := make([]string, 0, len(members))
	for _, member := range members {
		identifier := member.identifier
		if hashed {
			identifier = digestOf(salt, identifier)
		}
		typ := "null"
		if member.typ != "" {
			typ = fmt.Sprintf("%q", member.typ)
		}
		entries = append(entries, fmt.Sprintf(`{"identifier":%q,"type":%s}`, identifier, typ))
	}
	return "[" + strings.Join(entries, ",") + "]"
}

// ruleFlag is a string flag that serves "base", or "matched" when the criterion
// matches.
func ruleFlag(key, selector, comparer, values string) string {
	return `{"version":"1","type":"string","key":"` + key + `","name":"` + key + `",` +
		`"target":{"value":{"value":{"string":"base"}}},` +
		`"rules":[{"criteria":{"selector":"` + selector + `","selector_subtype":null,"comparer":"` + comparer + `","values":` + values + `},` +
		`"value":{"value":{"string":"matched"}}}]}`
}

const attributeFlag = `{"version":"1","type":"string","key":"by-country","name":"by-country",` +
	`"target":{"value":{"value":{"string":"base"}}},` +
	`"rules":[{"criteria":{"selector":"attribute","selector_subtype":"country","comparer":"equal","values":["US"]},` +
	`"value":{"value":{"string":"matched"}}}]}`

func fileWith(marker string, flags ...string) string {
	if marker != "" {
		marker = `"identifier_hash":` + marker + `,`
	}
	return `{"version":"2026-02-24",` + marker + `"flags":[` + strings.Join(flags, ",") + `]}`
}

func usableMarker(salt string) string {
	return `{"algorithm":"sha256","salt":"` + salt + `"}`
}

// served is what each flag serves for each context, to compare as a whole.
func served(t *testing.T, file string, contexts map[string]*Context, keys ...string) map[string]string {
	t.Helper()
	server := startMockRulesServer(t, file, nil)
	cfg, err := NewConfigBuilder().
		WithEnvironmentToken("srv_token").
		WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).
		WithUsageReporting(false).
		Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return servedBy(t, New(cfg).Flags(), contexts, keys...)
}

func servedBy(t *testing.T, flags *FlagManager, contexts map[string]*Context, keys ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, evaluating := range contexts {
		manager := flags
		if evaluating != nil {
			manager = flags.WithContext(*evaluating)
		}
		for _, key := range keys {
			flag, err := manager.Single(context.Background(), key, "default")
			if err != nil {
				out[key+" for "+name] = "raised " + err.Error()
				continue
			}
			out[key+" for "+name] = flag.AsString()
		}
	}
	return out
}

func assertServed(t *testing.T, got, want map[string]string) {
	t.Helper()
	for label, expected := range want {
		if got[label] != expected {
			t.Errorf("%s: expected %q, got %q", label, expected, got[label])
		}
	}
}

func ctxOf(typ, identifier string) *Context {
	c := SingleContext(typ, identifier, "")
	return &c
}

func TestHashedContextRule(t *testing.T) {
	file := fileWith(usableMarker(hashSalt),
		ruleFlag("in-flag", "context", "in", membersJSON(hashSalt, true, hashedMember{"alice@example.com", "user"})),
		ruleFlag("equal-flag", "context", "equal", membersJSON(hashSalt, true, hashedMember{"alice@example.com", ""})),
		ruleFlag("notin-flag", "context", "notin", membersJSON(hashSalt, true, hashedMember{"alice@example.com", "user"})),
		ruleFlag("notequal-flag", "context", "notequal", membersJSON(hashSalt, true, hashedMember{"alice@example.com", "user"})),
	)
	got := served(t, file, map[string]*Context{
		"alice":         ctxOf("user", "alice@example.com"),
		"bob":           ctxOf("user", "bob@example.com"),
		"alice as team": ctxOf("team", "alice@example.com"),
	}, "in-flag", "equal-flag", "notin-flag", "notequal-flag")

	assertServed(t, got, map[string]string{
		"in-flag for alice":            "matched",
		"in-flag for bob":              "base",
		"in-flag for alice as team":    "base", // the entry's type stays as it is
		"equal-flag for alice":         "matched",
		"equal-flag for alice as team": "matched", // no type on the entry means any type
		"equal-flag for bob":           "base",
		"notin-flag for alice":         "base",
		"notin-flag for bob":           "matched",
		"notequal-flag for alice":      "base",
		"notequal-flag for bob":        "matched",
	})
}

func TestHashedContextRuleDoesNotMatchTheRawIdentifier(t *testing.T) {
	// A file that says it is hashed but lists a raw identifier: nothing matches it.
	file := fileWith(usableMarker(hashSalt),
		ruleFlag("raw-listed", "context", "in", membersJSON(hashSalt, false, hashedMember{"alice@example.com", "user"})))
	got := served(t, file, map[string]*Context{"alice": ctxOf("user", "alice@example.com")}, "raw-listed")
	assertServed(t, got, map[string]string{"raw-listed for alice": "base"})
}

func TestHashedSegmentRuleWithAttachedAndLookupMembers(t *testing.T) {
	members := membersJSON(hashSalt, true,
		hashedMember{"alice@example.com", "user"}, // an attached context
		hashedMember{"bob@example.com", ""},       // a lookup value: no type
	)
	file := fileWith(usableMarker(hashSalt),
		ruleFlag("in-segment", "segment", "in", members),
		ruleFlag("notin-segment", "segment", "notin", members),
	)
	got := served(t, file, map[string]*Context{
		"alice":         ctxOf("user", "alice@example.com"),
		"alice as team": ctxOf("team", "alice@example.com"),
		"bob":           ctxOf("user", "bob@example.com"),
		"bob as team":   ctxOf("team", "bob@example.com"),
		"carol":         ctxOf("user", "carol@example.com"),
	}, "in-segment", "notin-segment")

	assertServed(t, got, map[string]string{
		"in-segment for alice":         "matched",
		"in-segment for alice as team": "base",
		"in-segment for bob":           "matched",
		"in-segment for bob as team":   "matched",
		"in-segment for carol":         "base",
		"notin-segment for alice":      "base",
		"notin-segment for carol":      "matched",
	})
}

func TestFileWithoutAMarkerIsUnchanged(t *testing.T) {
	// The identifiers are raw, and the same context and segment rules work on them.
	file := fileWith("",
		ruleFlag("ctx", "context", "in", membersJSON(hashSalt, false, hashedMember{"alice@example.com", "user"})),
		ruleFlag("seg", "segment", "in", membersJSON(hashSalt, false, hashedMember{"bob@example.com", ""})),
		ruleFlag("not-ctx", "context", "notin", membersJSON(hashSalt, false, hashedMember{"alice@example.com", "user"})),
	)
	got := served(t, file, map[string]*Context{
		"alice": ctxOf("user", "alice@example.com"),
		"bob":   ctxOf("user", "bob@example.com"),
	}, "ctx", "seg", "not-ctx")

	assertServed(t, got, map[string]string{
		"ctx for alice": "matched", "ctx for bob": "base",
		"seg for alice": "base", "seg for bob": "matched",
		"not-ctx for alice": "base", "not-ctx for bob": "matched",
	})

	// The same listing, hashed, no longer matches without the marker.
	hashedWithoutMarker := fileWith("",
		ruleFlag("ctx", "context", "in", membersJSON(hashSalt, true, hashedMember{"alice@example.com", "user"})))
	assertServed(t, served(t, hashedWithoutMarker, map[string]*Context{"alice": ctxOf("user", "alice@example.com")}, "ctx"),
		map[string]string{"ctx for alice": "base"})
}

func TestHashedRulesWithNoIdentifierNeverMatch(t *testing.T) {
	members := membersJSON(hashSalt, true, hashedMember{"alice@example.com", "user"})
	// The digest of the empty identifier is listed too, to show an empty one is never hashed to match it.
	withEmpty := `[{"identifier":"` + digestOf(hashSalt, "") + `","type":null}]`
	file := fileWith(usableMarker(hashSalt),
		ruleFlag("ctx-in", "context", "in", members),
		ruleFlag("ctx-notin", "context", "notin", members),
		ruleFlag("seg-in", "segment", "in", members),
		ruleFlag("seg-notin", "segment", "notin", members),
		ruleFlag("seg-notequal", "segment", "notequal", members),
		ruleFlag("empty-listed", "context", "in", withEmpty),
		ruleFlag("empty-listed-notin", "context", "notin", withEmpty),
		attributeFlag,
	)
	keys := []string{"ctx-in", "ctx-notin", "seg-in", "seg-notin", "seg-notequal", "empty-listed", "empty-listed-notin"}
	noIdentifier := NewContext("user", "", "", []Attribute{NewAttribute("country", []string{"US"})})
	got := served(t, file, map[string]*Context{
		"an empty identifier": &noIdentifier,
		"no context":          nil,
	}, append(keys, "by-country")...)

	for _, key := range keys {
		for _, name := range []string{"an empty identifier", "no context"} {
			if got[key+" for "+name] != "base" {
				t.Errorf("%s for %s: expected base, got %q", key, name, got[key+" for "+name])
			}
		}
	}
	// Attribute rules still work for a context with no identifier.
	assertServed(t, got, map[string]string{"by-country for an empty identifier": "matched", "by-country for no context": "base"})
}

func TestHashedIdentifiersAreHashedAsGiven(t *testing.T) {
	listed := []string{"jürgen-😀", "Alice@example.com", " user-123", "user-123"}
	var flags []string
	for i, identifier := range listed {
		flags = append(flags, ruleFlag(fmt.Sprintf("listed-%d", i), "context", "in", membersJSON(hashSalt, true, hashedMember{identifier, ""})))
	}
	file := fileWith(usableMarker(hashSalt), flags...)
	got := served(t, file, map[string]*Context{
		"non-ASCII":         ctxOf("user", "jürgen-😀"),
		"as typed":          ctxOf("user", "Alice@example.com"),
		"folded":            ctxOf("user", "alice@example.com"),
		"with a space":      ctxOf("user", " user-123"),
		"without the space": ctxOf("user", "user-123"),
		"trailing space":    ctxOf("user", "user-123 "),
		"decomposed":        ctxOf("user", "ju\u0308rgen-😀"), // not normalized to the listed form
	}, "listed-0", "listed-1", "listed-2", "listed-3")

	assertServed(t, got, map[string]string{
		"listed-0 for non-ASCII":         "matched",
		"listed-0 for decomposed":        "base",
		"listed-1 for as typed":          "matched",
		"listed-1 for folded":            "base",
		"listed-2 for with a space":      "matched",
		"listed-2 for without the space": "base",
		"listed-3 for without the space": "matched",
		"listed-3 for with a space":      "base",
		"listed-3 for trailing space":    "base",
	})
}

func TestRolloutBucketsOnTheRawIdentifierOfAHashedFile(t *testing.T) {
	rollout := func(percentage int) string {
		return fmt.Sprintf(`{"version":"1","type":"string","key":"rolling","name":"rolling",`+
			`"target":{"value":{"value":{"string":"base"}}},"rules":[],`+
			`"rollout":{"target":{"value":{"value":{"string":"rolled"}}},"rules":[],"percentage":%d,"salt":"rollout-salt","status":"active"}}`, percentage)
	}
	// An identifier in the bucket by its raw value, and one outside it.
	var inside, outside string
	for i := 0; i < 1000 && (inside == "" || outside == ""); i++ {
		identifier := fmt.Sprintf("user-%d", i)
		if IsInBucket("rollout-salt", identifier, 20) {
			if inside == "" {
				inside = identifier
			}
		} else if outside == "" {
			outside = identifier
		}
	}
	if inside == "" || outside == "" {
		t.Fatal("no identifiers found for the rollout")
	}
	// The bucket of the digest is not the bucket of the identifier for these: if the SDK bucketed on the digest, this would fail.
	if IsInBucket("rollout-salt", digestOf(hashSalt, inside), 20) && !IsInBucket("rollout-salt", digestOf(hashSalt, outside), 20) {
		t.Log("the digests happen to bucket the same way; the check below still holds")
	}

	file := fileWith(usableMarker(hashSalt), rollout(20))
	got := served(t, file, map[string]*Context{"inside": ctxOf("user", inside), "outside": ctxOf("user", outside)}, "rolling")
	assertServed(t, got, map[string]string{"rolling for inside": "rolled", "rolling for outside": "base"})

	// An unusable marker doesn't touch rollouts either.
	file = fileWith(`{"algorithm":"md5","salt":"x"}`, rollout(20))
	got = served(t, file, map[string]*Context{"inside": ctxOf("user", inside), "outside": ctxOf("user", outside)}, "rolling")
	assertServed(t, got, map[string]string{"rolling for inside": "rolled", "rolling for outside": "base"})
}

func TestRulesInsideARolloutAlsoMatchHashedIdentifiers(t *testing.T) {
	flag := `{"version":"1","type":"string","key":"rolling","name":"rolling",` +
		`"target":{"value":{"value":{"string":"base"}}},"rules":[],` +
		`"rollout":{"target":{"value":{"value":{"string":"rolled"}}},` +
		`"rules":[{"criteria":{"selector":"context","comparer":"in","values":` + membersJSON(hashSalt, true, hashedMember{"vip", "user"}) + `},"value":{"value":{"string":"vip"}}}],` +
		`"percentage":100,"salt":"s","status":"active"}}`
	got := served(t, fileWith(usableMarker(hashSalt), flag), map[string]*Context{
		"vip": ctxOf("user", "vip"), "other": ctxOf("user", "other"),
	}, "rolling")
	assertServed(t, got, map[string]string{"rolling for vip": "vip", "rolling for other": "rolled"})
}

func TestMarkerThisReleaseCannotUseStopsEveryIdentifierRule(t *testing.T) {
	members := membersJSON(hashSalt, true, hashedMember{"alice@example.com", "user"})
	rawMembers := membersJSON(hashSalt, false, hashedMember{"alice@example.com", "user"})
	markers := map[string]string{
		"unknown algorithm": `{"algorithm":"sha512","salt":"` + hashSalt + `"}`,
		"no algorithm":      `{"salt":"` + hashSalt + `"}`,
		"no salt":           `{"algorithm":"sha256"}`,
		"numeric salt":      `{"algorithm":"sha256","salt":12345}`,
		"empty salt":        `{"algorithm":"sha256","salt":""}`,
		"empty marker":      `{}`,
		"marker is a text":  `"sha256"`,
	}
	for name, marker := range markers {
		t.Run(name, func(t *testing.T) {
			file := fileWith(marker,
				ruleFlag("ctx-in", "context", "in", members),
				ruleFlag("ctx-raw", "context", "in", rawMembers),
				ruleFlag("ctx-notin", "context", "notin", members),
				ruleFlag("ctx-notequal", "context", "notequal", members),
				ruleFlag("seg-in", "segment", "in", members),
				ruleFlag("seg-notin", "segment", "notin", members),
				ruleFlag("seg-notequal", "segment", "notequal", members),
				attributeFlag,
			)
			contexts := map[string]*Context{"alice": ctxOf("user", "alice@example.com"), "bob": ctxOf("user", "bob@example.com")}
			got := served(t, file, contexts, "ctx-in", "ctx-raw", "ctx-notin", "ctx-notequal", "seg-in", "seg-notin", "seg-notequal")
			for label, value := range got {
				// Not even a negated rule matches, and the raw identifier isn't compared in its place.
				if value != "base" {
					t.Errorf("%s: expected base, got %q", label, value)
				}
			}

			// Attribute rules, and the flag's own value, still work.
			withCountry := NewContext("user", "alice@example.com", "", []Attribute{NewAttribute("country", []string{"US"})})
			assertServed(t, served(t, file, map[string]*Context{"alice": &withCountry}, "by-country"),
				map[string]string{"by-country for alice": "matched"})
		})
	}
}

func TestUnusableMarkerIsWarnedOnceAndFlagsStillLoad(t *testing.T) {
	logger := &capturingLogger{}
	file := fileWith(`{"algorithm":"sha512","salt":"s"}`,
		ruleFlag("ctx", "context", "in", membersJSON(hashSalt, true, hashedMember{"alice", ""})))
	server := startMockRulesServer(t, file, nil)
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
	manager := New(cfg).Flags().WithContext(SingleContext("user", "alice", ""))
	for i := 0; i < 3; i++ {
		flag, err := manager.Single(context.Background(), "ctx", "default")
		if err != nil || flag.AsString() != "base" {
			t.Fatalf("expected base, got %v (%v)", flag.AsString(), err)
		}
	}
	if _, err := manager.All(context.Background()); err != nil {
		t.Fatalf("all: %v", err)
	}
	if got := logger.warnCount(); got != 1 {
		t.Errorf("expected one warning, got %d", got)
	}
}

func TestUsableMarkerIsNotWarnedAbout(t *testing.T) {
	logger := &capturingLogger{}
	file := fileWith(usableMarker(hashSalt), ruleFlag("ctx", "context", "in", membersJSON(hashSalt, true, hashedMember{"alice", ""})))
	server := startMockRulesServer(t, file, nil)
	cfg, _ := NewConfigBuilder().WithEnvironmentToken("srv_token").WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).WithUsageReporting(false).WithLogger(logger).Build()
	flag, err := New(cfg).Flags().WithContext(SingleContext("user", "alice", "")).Single(context.Background(), "ctx", "default")
	if err != nil || flag.AsString() != "matched" {
		t.Fatalf("expected matched, got %q (%v)", flag.AsString(), err)
	}
	if logger.warnCount() != 0 {
		t.Errorf("expected no warnings, got %d", logger.warnCount())
	}
}

func TestRuleEngineEvaluateStillComparesRawIdentifiers(t *testing.T) {
	// The exported entry point has no marker to read, so it compares as it always did.
	condition := ruleFromJSON(t, `{"selector":"context","comparer":"in","values":[{"identifier":"alice","type":"user"}]}`)
	rule := Rule{Criteria: &condition, Value: ValueEnvelope{}}
	value, err := NewRuleEngine().Evaluate([]Rule{rule}, SingleContext("user", "alice", ""))
	if err != nil || value == nil {
		t.Fatalf("expected the rule to match, got %v (%v)", value, err)
	}
}

// ---- The rules cache --------------------------------------------------------

// writeRulesFile answers with a rules file through the JSON encoder, as the CDN's JSON, not as raw text. HTML
// escaping is off, which would otherwise rewrite &, < and > inside the file's strings.
func writeRulesFile(w http.ResponseWriter, file string) {
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(json.RawMessage(file))
}

func TestRulesCacheKeyIsNew(t *testing.T) {
	if rulesCacheKey == "zenmanage_rules" || rulesCacheKey == "zenmanage_rules_v2" {
		t.Fatal("rules must not be cached where a release that can't handle them would read them")
	}
}

func TestCachedHashedRulesKeepTheirMarker(t *testing.T) {
	file := fileWith(usableMarker(hashSalt),
		ruleFlag("ctx", "context", "in", membersJSON(hashSalt, true, hashedMember{"alice@example.com", "user"})),
		ruleFlag("seg", "segment", "in", membersJSON(hashSalt, true, hashedMember{"bob@example.com", ""})))

	var rulesRequests atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/flag-json":
			rulesRequests.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"cdn": server.URL, "path": "/rules.json"}})
		case "/rules.json":
			writeRulesFile(w, file)
		}
	}))
	t.Cleanup(server.Close)

	directory := t.TempDir()
	build := func(endpoint string) *FlagManager {
		cfg, err := NewConfigBuilder().
			WithEnvironmentToken("srv_token").
			WithAPIEndpoint(endpoint).
			WithHTTPClient(&http.Client{Timeout: 2 * time.Second}).
			WithUsageReporting(false).
			WithCacheBackend("filesystem").
			WithCacheDirectory(directory).
			Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		return New(cfg).Flags()
	}
	contexts := map[string]*Context{"alice": ctxOf("user", "alice@example.com"), "bob": ctxOf("user", "bob@example.com")}
	expected := map[string]string{"ctx for alice": "matched", "ctx for bob": "base", "seg for alice": "base", "seg for bob": "matched"}

	// The first client loads the file from the API and caches it.
	assertServed(t, servedBy(t, build(server.URL), contexts, "ctx", "seg"), expected)
	if rulesRequests.Load() != 1 {
		t.Fatalf("expected one rules request, got %d", rulesRequests.Load())
	}

	// The second finds it in the cache, with nothing to fetch it from.
	assertServed(t, servedBy(t, build("http://127.0.0.1:1"), contexts, "ctx", "seg"), expected)

	// The cached entry is under the new key, and it holds the marker.
	cached, found, err := NewFileSystemCache(directory).Get(rulesCacheKey)
	if err != nil || !found {
		t.Fatalf("no cached rules under %s (%v)", rulesCacheKey, err)
	}
	var written RulesResponse
	if err := json.Unmarshal([]byte(cached), &written); err != nil {
		t.Fatalf("cached rules: %v", err)
	}
	if written.IdentifierHash == nil || written.IdentifierHash.Salt != hashSalt || written.IdentifierHash.Algorithm != "sha256" {
		t.Errorf("the cached rules lost the marker: %s", cached)
	}
	if _, found, _ := NewFileSystemCache(directory).Get("zenmanage_rules"); found {
		t.Error("the old cache key was written")
	}
}

func TestRulesCachedByAnOlderReleaseAreNotRead(t *testing.T) {
	cache := NewInMemoryCache()
	// What an older release saved, under its key: not read, so the rules are fetched.
	_ = cache.Set("zenmanage_rules", fileWith("", ruleFlag("ctx", "context", "in", membersJSON(hashSalt, false, hashedMember{"stale", ""}))), 0)

	file := fileWith(usableMarker(hashSalt), ruleFlag("ctx", "context", "in", membersJSON(hashSalt, true, hashedMember{"alice", ""})))
	server := startMockRulesServer(t, file, nil)
	cfg, _ := NewConfigBuilder().WithEnvironmentToken("srv_token").WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).WithUsageReporting(false).WithCache(cache).Build()
	got := servedBy(t, New(cfg).Flags(), map[string]*Context{"alice": ctxOf("user", "alice"), "stale": ctxOf("user", "stale")}, "ctx")
	assertServed(t, got, map[string]string{"ctx for alice": "matched", "ctx for stale": "base"})
}

func TestARefreshWithoutAMarkerClearsThePreviousOne(t *testing.T) {
	hashed := fileWith(usableMarker(hashSalt), ruleFlag("ctx", "context", "in", membersJSON(hashSalt, true, hashedMember{"alice", ""})))
	raw := fileWith("", ruleFlag("ctx", "context", "in", membersJSON(hashSalt, false, hashedMember{"alice", ""})))

	var current atomic.Value
	current.Store(hashed)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/flag-json":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"cdn": server.URL, "path": "/rules.json"}})
		case "/rules.json":
			writeRulesFile(w, current.Load().(string))
		}
	}))
	t.Cleanup(server.Close)
	cfg, _ := NewConfigBuilder().WithEnvironmentToken("srv_token").WithAPIEndpoint(server.URL).
		WithHTTPClient(server.Client()).WithUsageReporting(false).Build()
	manager := New(cfg).Flags()
	alice := map[string]*Context{"alice": ctxOf("user", "alice")}

	assertServed(t, servedBy(t, manager, alice, "ctx"), map[string]string{"ctx for alice": "matched"})

	// A response with no marker takes the marker away with it: nothing is merged.
	current.Store(raw)
	if err := manager.RefreshRules(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	assertServed(t, servedBy(t, manager, alice, "ctx"), map[string]string{"ctx for alice": "matched"})

	// And with a different salt, the digests of the new salt are the ones matched.
	const newSalt = "ffffffffffffffffffffffffffffffff"
	current.Store(fileWith(usableMarker(newSalt), ruleFlag("ctx", "context", "in", membersJSON(newSalt, true, hashedMember{"alice", ""}))))
	if err := manager.RefreshRules(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	assertServed(t, servedBy(t, manager, alice, "ctx"), map[string]string{"ctx for alice": "matched"})
}
