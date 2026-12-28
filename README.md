# Zenmanage Go SDK

[![CI](https://github.com/zenmanage/zenmanage-go/actions/workflows/ci.yml/badge.svg)](https://github.com/zenmanage/zenmanage-go/actions/workflows/ci.yml) [![Version](https://img.shields.io/github/v/release/zenmanage/zenmanage-go)](https://github.com/zenmanage/zenmanage-go/releases) [![License](https://img.shields.io/github/license/zenmanage/zenmanage-go)](LICENSE) [![Codacy Badge](https://app.codacy.com/project/badge/Grade/e45d035523964569bb95d00e5e2c0a82)](https://app.codacy.com/gh/zenmanage/zenmanage-go/dashboard?utm_source=gh&utm_medium=referral&utm_content=&utm_campaign=Badge_grade) [![Go Reference](https://pkg.go.dev/badge/github.com/zenmanage/zenmanage-go/v2.svg)](https://pkg.go.dev/github.com/zenmanage/zenmanage-go/v2)

Add feature flags to your Go services in minutes. Control feature rollouts, run A/B tests, and manage configuration without redeploying.

## Why Zenmanage?

- Fast local evaluation with cached rules
- Context-aware targeting by user, org, or any attributes
- Deterministic percentage rollouts via CRC32B bucketing
- Safe defaults and defensive error handling
- Testable interfaces and high unit test coverage

## Installation

~~~bash
go get github.com/zenmanage/zenmanage-go/v2
~~~

Requirements:

- Go 1.25+
- Server token prefixed with srv_

## Key Compatibility

- Server runtime only: environment tokens prefixed with `srv_`.
- Client keys (`cli_`) and mobile keys (`mob_`) are rejected by this SDK at
  configuration time via `ConfigurationError` — this is a server-side SDK,
  matching the PHP core SDK's key requirements. Use `zenmanage-javascript` (or
  another browser/mobile SDK) for client- or mobile-key runtimes.

## Quick Start

~~~go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/zenmanage/zenmanage-go/v2"
)

func main() {
    cfg, err := zenmanage.NewConfigBuilder().
        WithEnvironmentToken("srv_your_server_key_here").
        Build()
    if err != nil {
        log.Fatal(err)
    }

    client := zenmanage.New(cfg)

    // Simple one-liner — evaluate a flag for a user ID.
    enabled, err := client.IsEnabled(context.Background(), "new-dashboard", "user-123")
    if err != nil {
        log.Fatal(err)
    }
    fmt.Println("enabled:", enabled)
}
~~~

## Common Use Cases

### Simple API (single-call evaluation)

~~~go
// Boolean flag
enabled, err := client.IsEnabled(ctx, "beta-feature", "user-123")

// String flag
color, err := client.GetString(ctx, "button-color", "user-123", "blue")

// Numeric flag
limit, err := client.GetNumber(ctx, "rate-limit", "user-123", 100)

// JSON flag — decodes to map[string]any for a JSON object, []any for an array
theme, err := client.GetJSON(ctx, "theme-config", "user-123", map[string]any{"mode": "light"})
~~~

Pass an empty string for `userID` to evaluate without user context (e.g. kill-switch flags).

### Advanced API — fluent FlagManager

~~~go
flag, err := client.Flags().
    WithContext(ctx).
    Single(context.Background(), "new-dashboard", false)
if err != nil {
    log.Fatal(err)
}
fmt.Println("enabled:", flag.IsEnabled())
~~~

### Context-Based Targeting

~~~go
ctx := zenmanage.NewContext(
    "user",
    "user-123",
    "Taylor",
    []zenmanage.Attribute{
        zenmanage.NewAttribute("country", []string{"US"}),
        zenmanage.NewAttribute("plan", []string{"pro"}),
    },
)

flag, err := client.Flags().
    WithContext(ctx).
    Single(context.Background(), "beta-program", false)
~~~

### JSON Configuration

~~~go
// Structured configuration values (objects and arrays alike decode to map[string]any/[]any)
flag, err := client.Flags().Single(context.Background(), "theme-config", map[string]any{
    "mode":   "light",
    "accent": "#4f46e5",
})
theme := flag.AsJSON()

rolloutFlag, err := client.Flags().Single(context.Background(), "rollout-plan", []any{})
plan := rolloutFlag.AsJSON()
~~~

### Percentage Rollouts

~~~go
ctx := zenmanage.SingleContext("user", "user-123", "")
flag, err := client.Flags().
    WithContext(ctx).
    Single(context.Background(), "new-checkout-flow", false)
~~~

### Defaults Collection

~~~go
defaults := zenmanage.DefaultsFromMap(map[string]any{
    "new-ui": true,
    "api-version": "v2",
})

flag, err := client.Flags().
    WithDefaults(defaults).
    Single(context.Background(), "new-ui")
~~~

### Fetch All Flags

~~~go
flags, err := client.Flags().All(context.Background())
if err != nil {
    log.Fatal(err)
}
for _, flag := range flags {
    fmt.Println(flag.Key(), flag.Value())
}
~~~

`All` evaluates every flag in the environment against the manager's current
context in one call. Unlike `Single`, it does not report per-flag usage —
usage reporting is a signal tied to a specific evaluation decision, not a bulk
retrieval.

### Refresh the Rules

~~~go
if err := client.Flags().RefreshRules(context.Background()); err != nil {
    log.Println("rules not refreshed, still using the old ones:", err)
}
~~~

`RefreshRules` loads the rules from the API now and replaces the ones in use. If
the load fails, it returns the error, and flags keep the values they had. The
cached copy stays too, so an app that restarts can still start from it.
Evaluations that run during a refresh use the old rules and don't wait for it.

It refreshes the manager you call it on. One you made earlier with `WithContext`
or `WithDefaults` keeps the rules it has, so refresh `client.Flags()` and make
new ones from it.

### Manual Usage Reporting

`Single` reports usage automatically on every evaluation. Call `ReportUsage`
directly only when you need to record usage outside of a `Single`/`All`
evaluation path (for example, after evaluating a flag some other way):

~~~go
err := client.Flags().ReportUsage(context.Background(), "new-dashboard", false)
~~~

## Rules Files the SDK Doesn't Fully Understand

One odd entry in the rules file doesn't affect the other flags:

- A rule with a comparer this release doesn't know doesn't match, negated or not. The same goes for a rule with no value of the flag's type. The rules after it still apply, otherwise the flag's normal value is served.
- A flag with no value, or of a type this release doesn't know, is treated as missing: `Single` serves your default and `All` leaves it out. A flag whose only value is in a rollout is still served to contexts inside the rollout.
- A rollout percentage below 0 means nobody, and above 100 means everyone with an identifier.

## Hashed Identifiers

Zenmanage can write the identifiers that context and segment rules list (emails, user IDs) as digests in the rules file, so the list of targeted users can't be read from it. The file then carries an `identifier_hash` marker with the algorithm (`sha256`) and a salt. The SDK sees it and hashes the identifier of the context you evaluate with, the same way, before comparing: SHA-256 of the salt, a colon and the identifier, as lowercase hex, with the identifier exactly as you gave it. You don't configure anything, and rules files without the marker work as before.

- Percentage rollouts still bucket on the raw identifier of your context.
- A marker this release can't use (an algorithm it doesn't know, or no salt) makes every context and segment rule not match, `notequal` and `notin` included, and logs one warning. Attribute rules, rollouts and the flags' own values still work.
- Rules are cached under the key `zenmanage_rules_v2`. Releases before 2.1.0 used `zenmanage_rules`, so the first load after upgrading fetches the rules once, and an app that goes back to an older release never reads hashed rules.

The salt is public, and SHA-256 is fast, so the digests hide identifiers without protecting them from an offline dictionary attack: a predictable value such as an email address or a sequential ID can be guessed from a list and confirmed against the digests. Hashing stops anyone reading the list of targeted identifiers straight out of the rules file, not someone who already has, or can guess, the identifier. Random IDs (UUIDs, ULIDs) are not practical to guess.

## Value Types & Cross-Type Coercion

A flag's `Type()` is one of `FlagTypeBoolean`, `FlagTypeString`, `FlagTypeNumber`, or `FlagTypeJSON`. Each type has a matching accessor (`AsBool()`, `AsString()`, `AsNumber()`, `AsJSON()`), plus `IsEnabled()` for boolean flags specifically.

**`AsJSON()`** returns the decoded value as `map[string]any` for a JSON object or `[]any` for a JSON array — matching how the rest of the SDK unmarshals API responses via `encoding/json`.

**Calling a mismatched accessor never returns a conversion of another type's value. `AsString()` returns `""` and `AsNumber()` returns `0` unless the flag is that type, and `AsBool()` and `AsJSON()` fall back to their own safe values:**

| Flag type ↓ \ Called → | `AsBool()` | `AsString()` | `AsNumber()` | `AsJSON()` |
|---|---|---|---|---|
| `boolean` | the bool | `""` | `0` | `map[string]any{}` |
| `string` | `true` | the string | `0` | `map[string]any{}` |
| `number` | `true` | `""` | the number | `map[string]any{}` |
| `json` | `true` | `""` | `0` | the decoded `map[string]any`/`[]any` |

The `GetString` and `GetNumber` helpers, including the ones in the `middleware` packages, follow the same rules: `GetString` on a number flag returns `""`, and `GetNumber` on a string flag returns `0`. To read a number as text, format it yourself with `strconv.FormatFloat(flag.AsNumber(), 'f', -1, 64)`.

`AsBool()` returns `true` unconditionally for every non-boolean type, regardless of the underlying value — a `string`/`number`/`json` flag's value is wrapped in a non-empty envelope, and that wrapper is always truthy. This includes a number flag set to `0` or a string flag set to `""`/`"false"`. Only an actual boolean flag returns its real value.

`AsJSON()` on a boolean/string/number flag, or on a json flag with no value, returns an empty `map[string]any{}` rather than attempting to wrap or stringify that value — this is the same "unconditional empty object" fallback the reference PHP/Python SDKs use, regardless of whether the flag is otherwise expected to hold an array. Because `AsJSON()` returns `any`, always use the two-value type assertion (`obj, ok := flag.AsJSON().(map[string]any)`) rather than an unchecked one — an unchecked assertion panics whenever the underlying value's concrete type doesn't match what you asserted, including this empty-map fallback.

**Default values** passed to `Single(key, default)` are typed from the Go value itself: any map or slice/array default — `map[string]any`/`[]any`, or a concretely-typed one like `map[string]string`/`[]int` — becomes a `json`-typed flag (not stringified), and `AsJSON()` on a missing flag returns that default unchanged, preserving its original concrete type. Other values (custom structs, pointers, etc.) fall back to the pre-existing string coercion.

## Configuration

Build configuration with fluent helpers:

- WithEnvironmentToken
- WithCacheTTL
- WithCacheBackend: memory, filesystem, null
- WithCacheDirectory
- WithUsageReporting
- WithAPIEndpoint
- WithLogger
- WithCache
- WithHTTPClient

Or load from environment with ConfigFromEnvironment using:

- ZENMANAGE_ENVIRONMENT_TOKEN
- ZENMANAGE_CACHE_TTL
- ZENMANAGE_CACHE_BACKEND
- ZENMANAGE_CACHE_DIR
- ZENMANAGE_ENABLE_USAGE_REPORTING
- ZENMANAGE_API_ENDPOINT

## Examples

See [examples/README.md](examples/README.md) for parity samples:

- simple_flags.go
- json_flags.go
- context_based_flags.go
- percentage_rollouts.go
- ab_testing.go
- caching.go
- defaults.go
- middleware.go

## Middleware

The `middleware` sub-package provides framework integrations so flag evaluation
fits naturally into HTTP request handling.

### net/http (standard library)

~~~go
import "github.com/zenmanage/zenmanage-go/v2/middleware"

mux := http.NewServeMux()
mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
    enabled, err := middleware.IsEnabled(r.Context(), "new-feature")
    config, err := middleware.GetJSON(r.Context(), "feature-config", map[string]any{})
    ...
})
http.ListenAndServe(":8080", middleware.InjectFlags(zmClient, mux))
~~~

If the request contains an `X-User-ID` header, the middleware automatically
wires up a user context so rollout and targeting rules apply per-request.

### Gin

Requires Go 1.26.11 or newer.

~~~bash
go get github.com/zenmanage/zenmanage-go/middleware/gin/v2
~~~

~~~go
import ginmw "github.com/zenmanage/zenmanage-go/middleware/gin/v2"

r := gin.Default()
r.Use(ginmw.InjectFlags(zmClient))

r.GET("/feature", func(c *gin.Context) {
    enabled, err := ginmw.IsEnabled(c, "new-feature")
    ...
})
~~~

### Echo

Requires Go 1.26.11 or newer.

~~~bash
go get github.com/zenmanage/zenmanage-go/middleware/echo/v2
~~~

~~~go
import echomw "github.com/zenmanage/zenmanage-go/middleware/echo/v2"

e := echo.New()
e.Use(echomw.InjectFlags(zmClient))

e.GET("/feature", func(c echo.Context) error {
    enabled, err := echomw.IsEnabled(c, "new-feature")
    ...
})
~~~

## Error Handling

Every error this SDK returns satisfies the shared `zenmanage.Error` interface,
in addition to the standard `error` interface, so you can distinguish SDK
errors from other errors with `errors.As`:

~~~go
import (
    "errors"

    "github.com/zenmanage/zenmanage-go/v2"
)

flag, err := client.Flags().Single(ctx, "unknown-flag")
if err != nil {
    var evalErr *zenmanage.EvaluationError
    var fetchErr *zenmanage.FetchRulesError
    switch {
    case errors.As(err, &evalErr):
        log.Println("flag not found:", evalErr.Message)
    case errors.As(err, &fetchErr):
        log.Println("failed to fetch rules:", fetchErr.Message, fetchErr.StatusCode)
    default:
        var zmErr zenmanage.Error
        if errors.As(err, &zmErr) {
            log.Println("SDK error:", zmErr)
        }
    }
}

// Or pass an inline default to avoid the "not found" error entirely.
flag, err = client.Flags().Single(ctx, "unknown-flag", false)
~~~

The concrete error types are `ConfigurationError` (invalid SDK setup),
`EvaluationError` (rule/flag evaluation failure), `FetchRulesError` (failure
loading rules from the API, with an optional `StatusCode`), and
`InvalidRulesError` (malformed rules payload).

## Testing

~~~bash
go test ./... -coverprofile=coverage.out
~~~

## Linting

CI runs [golangci-lint](https://golangci-lint.run/) against the root module and
each middleware submodule (`.golangci.yml`). Each is a separate Go module, so
run it in each directory:

~~~bash
golangci-lint run ./...
(cd middleware/gin && golangci-lint run ./...)
(cd middleware/echo && golangci-lint run ./...)
~~~

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

MIT. See [LICENSE](LICENSE).
