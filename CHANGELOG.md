# Changelog

All notable changes to this project are documented in this file.

The format follows Keep a Changelog and Semantic Versioning.

## [Unreleased]

## [2.2.0] - 2026-12-28

### Changed

- The rules are loaded again after the cache TTL, which is an hour unless you set it. Before, a manager that had loaded its rules kept them until you called `RefreshRules()` or restarted the app. The first call after the TTL waits for the new rules, and other calls use the old ones in the meantime. Rules read from the cache are used for the rest of their TTL. With a TTL of 0 the rules still never expire (ZEN-1763).
- A manager and every copy made from it with `WithContext()` or `WithDefaults()` now share one set of rules. A refresh or reload by one of them reaches all of them, also copies made before. Before, a copy kept the rules it was made with, and a copy made before the first load loaded its own (ZEN-1763).
- `All()` no longer returns an error when the rules can't be loaded. It returns the entries of your defaults collection, typed as `Single()` serves them, or an empty list if you have none. If you relied on that error to notice an outage, call `RefreshRules()`, which still returns it. When there are rules, `All()` never adds defaults to them (ZEN-1763).
- The cache keeps the rules for 30 days past the cache TTL. If you use a custom `Cache`, `Set` now gets that longer time as its `ttl`. With a TTL of 0 it still gets 0 (ZEN-1763).
- The rules are cached under a new key, `zenmanage_rules_v3`. The first load after upgrading fetches the rules once, because a cache written by an older release is not read. An app that goes back to 2.1.0 doesn't read the new key, so it never gets rules that were kept past the TTL, which that release would use without loading them again. If you use a custom `Cache` that expects the key `zenmanage_rules_v2`, update it (ZEN-1763).
- When the context you pass to `Single()`, `All()` or `RefreshRules()` ends, only your call stops. The load goes on, and its rules are used when it works. `Single()` and `All()` return at that moment with the old rules or your defaults, and `RefreshRules()` returns the context's error (ZEN-1763).

### Fixed

- An app that restarts while the API is down now uses the rules it last saved, also when they are older than the cache TTL. Before, the cache dropped them when the TTL passed, so the app got your defaults. The API is still asked first, and the saved rules are used only when that fails. This needs a cache that survives a restart, such as the filesystem cache (ZEN-1763).
- After a failed load, evaluations wait 30 seconds before they ask the API again, or the cache TTL if that is shorter. Until then they use the old rules, or your defaults if there are none. Before, every call to `Single()` in an outage made its own requests, up to three of them, and waited for them. This also goes for `IsEnabled()` and the other helpers, and for the middleware (ZEN-1763).
- There is never more than one load of the rules at a time. Calls that need the first rules share one load, and a refresh waits for a load in progress before it makes its own request (ZEN-1763).
- A failed load logs one warning, however many calls it serves. The warning says why the load failed, and if the old rules or the defaults are served. Before, every call logged one (ZEN-1763).
- A load can no longer run forever with an `http.Client` that has no `Timeout`. It ends after a minute (ZEN-1763).
- A failed `RefreshRules()` no longer throws away the rules you had. It still returns the error, but your flags keep their values, and the cached copy stays, so an app that restarts can still start from it. Before, the old rules and the cached copy were deleted before the new ones were fetched, so after a failed refresh `Single()` served your default for every flag and `All()` returned an error until a later load worked. Flags evaluated during a refresh now use the old rules too. Before, each of those calls fetched the rules itself (ZEN-2549).
- `RefreshRules()` no longer leaves you with older rules while reporting success. Before, that could happen when two loads overlapped and the one that started first finished last, or when the cached copy couldn't be deleted and was loaded again. Now a refresh always asks the API, and loads take turns (ZEN-2549).

## [2.1.0] - 2026-12-20

### Added

- The SDK matches hashed identifiers. When the rules file lists the identifiers of its context and segment rules as digests, which it says with an `identifier_hash` marker, the SDK hashes the identifier of your context the same way (SHA-256 of the salt, a colon and the identifier, as lowercase hex) and compares digests. Rules files without the marker work as before, and percentage rollouts still bucket on the raw identifier. A marker the SDK can't use, such as an unknown algorithm or a missing salt, makes every context and segment rule not match, `notequal` and `notin` included, and logs one warning; attribute rules, rollouts and the flags' own values still work (ZEN-2247).

### Changed

- The SDK caches its rules under a new key, `zenmanage_rules_v2`, together with the hashing marker. The first load after upgrading fetches the rules once, because a cache written by an older release is not read. A cache written by this release is not read by an older one, which keeps an app that goes back from comparing raw identifiers with digests. If you use a custom `Cache` that expects the key `zenmanage_rules`, update it (ZEN-2247).

### Fixed

- A flag whose value the SDK can't read, such as a string flag whose value is `{"duration": "PT5S"}`, a value of another type, or a json flag whose value is a bare scalar, is now treated as missing: `Single()` serves your default and `All()` leaves it out. Before, a rule or a rollout with such a value was served as an empty value, or the flag's normal value, instead. The value is checked after the rollout and the rules have chosen it, so only a context that is served it is affected, and the rule after it and the flag's normal value are not used for that context. A flag with an unreadable normal value still serves a readable value from a matching rule or rollout (ZEN-2731).
- A value with the wrong shape, such as `{"string": 7}`, no longer makes the whole rules file fail to load. Before, every flag served its default and `All()` returned an error.

## [2.0.2] - 2026-12-14

### Fixed

- A targeting rule with a comparer the SDK doesn't know now doesn't match, negated or not, and the rules after it still apply. Before, `Single()` returned `EvaluationError: unsupported operator` even when you gave a default, and `All()` returned it instead of any flags (ZEN-2614).
- A `context` or `segment` rule with a comparer other than `equal`, `notequal`, `in` or `notin` now matches nothing. Before, it matched every listed context (ZEN-2614).
- A matching rule with no value of the flag's type is now passed over, so the rules after it apply, otherwise the flag's normal value. Before, it was served as an empty value (ZEN-2615).
- A flag with no value in the rules file is now treated as missing: `Single()` serves your default and `All()` leaves it out. Before, it was served as an empty value (`""`, `0` or `false`). A flag whose only value is rolling out still serves that value to contexts inside the rollout; contexts outside it used to get the empty value too (ZEN-2615).
- One flag with `"target": []`, which the API sends for a flag with no published value, no longer makes the whole rules file fail to load. Before, every flag then served its default and `All()` returned an error (ZEN-2616).

## [2.0.1] - 2026-12-13

### Fixed

- A rules request that answers 429 (rate limited) is now tried up to 3 times, as server errors and failed connections already were. Before, the first 429 gave the app its saved rules or the defaults. Usage reports are not retried on a 429 (ZEN-2548).

## [2.0.0] - 2026-12-04

### Changed

- **Breaking:** the module path is now `github.com/zenmanage/zenmanage-go/v2`. Update your imports and run `go get github.com/zenmanage/zenmanage-go/v2`. This is a Go requirement for any major version above 1; the exported API is otherwise unchanged. The `middleware` package inside this module moves with it, to `github.com/zenmanage/zenmanage-go/v2/middleware` (ZEN-2295).
- **Breaking:** `Flag.AsString()` now returns `""` for boolean, number and json flags, and `Flag.AsNumber()` now returns `0` for boolean, string and json flags. Before, `AsString()` converted booleans and numbers (`true` became `"true"`, `42` became `"42"`) and `AsNumber()` converted booleans and numeric strings (`true` became `1`, `"42"` became `42`). The accessors now match the cross-SDK coercion table: only the accessor for the flag's own type returns its value. The `GetString` and `GetNumber` helpers on `Zenmanage` and in the `middleware` package change with them, so `GetString` on a number flag returns `""`. To keep the old output, convert yourself, for example `strconv.FormatFloat(flag.AsNumber(), 'f', -1, 64)` for a number flag or `strconv.FormatBool(flag.AsBool())` for a boolean one (ZEN-2295).

### Fixed

- Negated targeting rules are now the exact opposite of their positive form whenever there is something to compare. Some flags will evaluate differently after upgrading (ZEN-2318):
  - On attributes with several values, `equal` and `regex` now match when any value satisfies them, and `notequal` matches only when none equals the rule's value. They used to look at the first value only.
  - `context` and `segment` rules never match a context without an identifier, which includes evaluating with no context at all. `notequal` and `notin` used to match it.
  - A `context` rule with a missing or empty target list matches nothing. `notequal` and `notin` used to match every context.
  - A `segment` rule whose member list is missing or can't be read, including a list with any unreadable entry, matches nothing. An empty list (`[]`) is still an empty segment, so `notequal` and `notin` match every context with an identifier.

## [middleware/gin 2.0.0] - 2026-12-04

### Changed

- **Breaking:** the module path is now `github.com/zenmanage/zenmanage-go/middleware/gin/v2` and the module depends on `github.com/zenmanage/zenmanage-go/v2`. Its exported functions take types from the `/v2` root module, so a client built with the v1 root can't be passed to them. Update both imports together (ZEN-2295).
- **Breaking:** `GetString` returns `""` for a non-string flag and `GetNumber` returns `0` for a non-number flag (ZEN-2295).
- **Breaking:** requires Go 1.26.11 or newer (was 1.25.12). The indirect `golang.org/x` modules moved to `crypto` v0.59.0, `net` v0.63.0, `sys` v0.50.0 and `text` v0.44.0, which clear the reported vulnerabilities in the previous versions and require Go 1.26 (ZEN-2220).

### Fixed

- Includes the targeting rule fixes listed under [2.0.0]. Some flags will evaluate differently after upgrading (ZEN-2318).

## [middleware/echo 2.0.0] - 2026-12-04

### Changed

- **Breaking:** the module path is now `github.com/zenmanage/zenmanage-go/middleware/echo/v2` and the module depends on `github.com/zenmanage/zenmanage-go/v2`. Its exported functions take types from the `/v2` root module, so a client built with the v1 root can't be passed to them. Update both imports together (ZEN-2295).
- **Breaking:** `GetString` returns `""` for a non-string flag and `GetNumber` returns `0` for a non-number flag (ZEN-2295).
- **Breaking:** requires Go 1.26.11 or newer (was 1.25.12). `github.com/labstack/echo/v4` moved from v4.12.0 to v4.16.6, which requires Go 1.26, and the indirect `golang.org/x` modules moved to `crypto` v0.59.0, `net` v0.63.0, `sys` v0.50.0 and `text` v0.44.0 (ZEN-2219).

### Fixed

- Includes the targeting rule fixes listed under [2.0.0]. Some flags will evaluate differently after upgrading (ZEN-2318).

## [middleware/gin 1.1.2] - 2026-11-21

### Changed

- Updated `github.com/gin-gonic/gin` to v1.12.0 and `github.com/quic-go/quic-go` to v0.59.1 in the `middleware/gin` module. No changes to the middleware's API or behavior. The root module is unchanged.

## [1.1.1] - 2026-10-30

### Fixed

- `Flag.AsBool()` now returns `true` unconditionally for every non-boolean flag type (`number`, `string`, and `json`), per the documented cross-SDK coercion contract. Previously only `json` fell through to `false`; `number`/`string` were already value-dependent (e.g. `0` or `""` incorrectly returned `false`) even before `json` support existed (ZEN-1752).
- `FlagManager.Single()` returned an error instead of the caller's provided default when the environment was totally unreachable (e.g. an invalid key producing an HTTP 401 on the rules fetch). `Single()` now catches a rules-fetch failure and falls through to the caller's inline default or `DefaultsCollection` entry, matching the `zenmanage-php` reference SDK's `loadFlagsOrFallBackToDefaults()` pattern (ZEN-1754).

## [1.1.0] - 2026-09-24

### Added

- `Flag.AsJSON() any` — the SDK now supports the `json` flag type, exposing structured (`map[string]any`/`[]any`) flag values alongside the existing `AsBool()`/`AsString()`/`AsNumber()` accessors. `map[string]any`/`[]any` default values passed to `Single()` are now typed as `json` (previously stringified). `GetJSON()` convenience methods are also available on `Zenmanage` and the `middleware`/`middleware/gin`/`middleware/echo` packages, matching `GetString`/`GetNumber`. See the README's "Value Types & Cross-Type Coercion" section for the full coercion reference.

## [1.0.1] - 2026-09-23

### Fixed

- `FlagManager.Single()`/`GetString()`/`GetNumber()` silently returned a zero-value result (empty string, `0`) instead of the caller's own default when a flag's `type` wasn't one of `boolean`/`string`/`number` — the value wrapper (e.g. an upcoming `json`-typed flag's `{"json": ...}` payload) didn't populate any of the known value fields, so the coerced value came back empty rather than falling back to the caller's default. `Single()` and `All()` now treat a flag with an unrecognized type as if it were absent (falling back to the caller's inline default or `DefaultsCollection` entry, and logging a warning once) instead of returning a wrong/garbage value. This keeps the SDK forward compatible with new flag types the API adds before this SDK has a release that understands them (ZEN-1667).

## [1.0.0] - 2026-09-05

### Added

- `zenmanage.Error` interface, implemented by every error type this SDK returns (`ConfigurationError`, `EvaluationError`, `FetchRulesError`, `InvalidRulesError`), matching the shared error base class in the JavaScript, PHP, and Python SDKs. Use `errors.As(err, &zmErr)` to distinguish SDK errors from other errors.
- `FlagManager.ReportUsage()` — an explicit, manually-callable usage reporting method, matching the JavaScript/PHP/Python SDKs. `Single()` continues to report usage automatically; this is for reporting usage outside of a `Single`/`All` evaluation path.
- Cross-SDK CRC32B/rollout-bucketing test vectors (`rollout_test.go`), matching the fixed spec vectors used in `zenmanage-php`'s `RolloutBucketTest.php` and `zenmanage-javascript`'s `rollout.test.ts`, to lock in deterministic rollout bucketing across languages explicitly.
- Test suites for the `middleware/gin` and `middleware/echo` submodules (previously untested).
- CI now builds and tests `middleware/gin` and `middleware/echo` as part of the standard test matrix, and enforces a per-module code coverage threshold.
- README: "Key Compatibility", "Error Handling", "Fetch All Flags", and "Manual Usage Reporting" sections, and `examples/README.md` now lists `middleware.go`.

### Fixed

- `middleware/gin` and `middleware/echo` referenced `zenmanage-go v0.1.0` from the Go module proxy, but that version was never tagged, so both submodules failed to resolve their dependency and could not build or be tested at all. Each submodule's `go.mod` now carries a `replace` directive pointing at the sibling module source, which only takes effect when building that submodule directly (ignored by downstream consumers) — this unblocks local development and CI until a real tagged release exists.
- `FlagManager.All()` no longer reports per-flag usage as it evaluates the collection. Usage reporting stays on the `Single()` path, matching every other SDK — `All()` is a retrieval, not a usage signal.
- `FlagManager.Single()` now reports the effective default value (inline parameter, falling back to a `DefaultsCollection` entry) on every usage report, including when the flag is found and evaluated normally. Previously the default was only sent on the fallback paths.

### Changed

- Renamed request headers to use a consistent `X-ZEN-` prefix, matching the server-side convention and the JavaScript/PHP SDKs: `X-API-Key` → `X-ZEN-API-KEY`, `X-ZENMANAGE-CONTEXT` → `X-ZEN-CONTEXT`, and `X-Default-Value` → `X-ZEN-DEFAULT-VALUE`. The API still accepts the old header names as legacy aliases, so this is non-breaking.

## [0.1.0] - 2026-05-07

### Added

- Initial Zenmanage Go SDK implementation
- Config builder with environment loading support
- API client with retry logic and usage reporting
- Flag manager with cache-backed rule loading
- Rule engine with parity operators and context targeting
- Percentage rollout bucketing via CRC32B
- In-memory, filesystem, and null cache backends
- Default value collection and fallback precedence
- Full parity examples aligned with other SDKs
- High-coverage unit test suite
- Publishing guide for public distribution
