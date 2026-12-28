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

If the rules were never loaded and can't be, `All` returns the entries of your
defaults collection, or an empty list if you have none, and no error. Once there are
rules, it returns the flags in them and never adds defaults.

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

`RefreshRules` loads the rules from the API now and replaces the ones in use, also
in every manager made with `WithContext` or `WithDefaults`, before or after. If the
load fails, it returns the error, and flags keep the values they had. The cached copy
stays too, so an app that restarts can still start from it. Evaluations that run during a
refresh use the old rules and don't wait for it.

The rules it gets are always requested after you called it. If another load is in
progress, `RefreshRules` waits for that one first. Calls that wait at the same time share
one request.

### Manual Usage Reporting

`Single` reports usage automatically on every evaluation. Call `ReportUsage`
directly only when you need to record usage outside of a `Single`/`All`
evaluation path (for example, after evaluating a flag some other way):

~~~go
err := client.Flags().ReportUsage(context.Background(), "new-dashboard", false)
~~~

## Loading the Rules

The first evaluation loads the rules, and the first one after the cache TTL loads them
again. The TTL is an hour unless you set it with `WithCacheTTL`. It counts from when the
API was asked for the rules, also if they come from the cache. With a TTL of 0 the rules
never expire, and only `RefreshRules` replaces them.

The call that loads the rules waits for them. During a reload, all other calls use the
old rules and don't wait. There is never more than one load at a time.

A manager and every copy made from it with `WithContext` or `WithDefaults` share the
rules, so one load serves them all. `IsEnabled`, `GetString` and the other helpers make a
copy for each call, and the middleware makes one for each request with a user ID.

### When the API Can't Be Reached

- Flags keep the values they had. If there are no rules yet, `Single` serves your default
  and `All` returns the defaults collection. Neither returns an error because a load
  failed.
- After a failed load, no evaluation asks the API again for 30 seconds, or for the cache
  TTL if that is shorter. `RefreshRules` doesn't wait. If it fails, the 30 seconds start
  again.
- Each failed load logs one warning to your `Logger`. It gives the reason, and says if the
  old rules or the defaults are served.
- An app that restarts uses the rules it last saved, also if they are older than the cache
  TTL. The API is still asked first. This needs a cache that survives a restart, such as
  the filesystem cache. The default in-memory cache is empty after a restart.
- The call that tries again waits for the result. If the API accepts connections but never
  answers, that takes about 30 seconds: three tries of 10 seconds. Pass a context with a
  deadline if your callers can't wait that long.

### What the Cache Keeps

The cache keeps the rules for 30 days past the TTL, for a restart while the API can't be
reached. A custom `Cache` gets that longer time as the `ttl` in `Set`. It doesn't have to
check how old the rules are, because the entry says when they were loaded. With a TTL of
0, `Set` gets 0, and the entry should never expire.

The rules are cached under the key `zenmanage_rules_v3`. Release 2.1.0 used
`zenmanage_rules_v2`, and those before it `zenmanage_rules`. The SDK doesn't read the old
keys, so the first load after upgrading fetches the rules once. An app that goes back to an
older release doesn't read the new one, so it never gets rules that were kept past the TTL.

### Contexts

When the context you pass to `Single` or `All` ends, the call stops waiting and serves the
old rules, or your default if there are none. `RefreshRules` returns the context's error.
The load itself goes on, because other calls may be waiting for it, and its rules are used
when it works. A canceled call never counts as a failed load.

The requests for the rules keep the values of the context that started the load, for
example for tracing. They can still be read after your request has ended, so pass the
request's own context (`c.Request.Context()` in Gin), not an object that your framework
reuses for the next request.

A load ends after the timeout of your HTTP client and three tries. If you pass a client
without a `Timeout`, it ends after a minute.

## Rules Files the SDK Doesn't Fully Understand

One odd entry in the rules file doesn't affect the other flags:

- A rule with a comparer this release doesn't know doesn't match, negated or not. The same goes for a rule with no value of the flag's type. The rules after it still apply, otherwise the flag's normal value is served.
- A flag with no value, or of a type this release doesn't know, is treated as missing: `Single` serves your default and `All` leaves it out. A flag whose only value is in a rollout is still served to contexts inside the rollout.
- A rollout percentage below 0 means nobody, and above 100 means everyone with an identifier.

## Hashed Identifiers

Zenmanage can write the identifiers that context and segment rules list (emails, user IDs) as digests in the rules file, so the list of targeted users can't be read from it. The file then carries an `identifier_hash` marker with the algorithm (`sha256`) and a salt. The SDK sees it and hashes the identifier of the context you evaluate with, the same way, before comparing: SHA-256 of the salt, a colon and the identifier, as lowercase hex, with the identifier exactly as you gave it. You don't configure anything, and rules files without the marker work as before.

- Percentage rollouts still bucket on the raw identifier of your context.
- A marker this release can't use (an algorithm it doesn't know, or no salt) makes every context and segment rule not match, `notequal` and `notin` included, and logs one warning. Attribute rules, rollouts and the flags' own values still work.
- Releases before 2.1.0 can't match hashed identifiers. They keep their rules under another cache key, so an app that goes back to one never reads hashed rules.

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
errors from other errors with `errors.As`. The one exception is `RefreshRules`,
which returns the error of your context when that ends first.

~~~go
import (
    "errors"

    "github.com/zenmanage/zenmanage-go/v2"
)

flag, err := client.Flags().Single(ctx, "unknown-flag")
if err != nil {
    var evalErr *zenmanage.EvaluationError
    if errors.As(err, &evalErr) {
        log.Println("flag not found:", evalErr.Message)
    }
}

// Or pass an inline default to avoid the "not found" error entirely.
flag, err = client.Flags().Single(ctx, "unknown-flag", false)

// Only RefreshRules returns an error when the rules can't be loaded.
if err := client.Flags().RefreshRules(ctx); err != nil {
    var fetchErr *zenmanage.FetchRulesError
    var zmErr zenmanage.Error
    switch {
    case errors.As(err, &fetchErr):
        log.Println("failed to fetch rules:", fetchErr.Message, fetchErr.StatusCode)
    case errors.As(err, &zmErr):
        log.Println("SDK error:", zmErr)
    default:
        log.Println("stopped waiting:", err)
    }
}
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
