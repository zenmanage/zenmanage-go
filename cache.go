package zenmanage

import "time"

// Cache is the cache backend contract.
//
// A manager and the copies made from it make one call at a time, from a goroutine of
// their own. A load of the rules waits for these calls, so they must not block for long.
//
// Set gets the rules with a ttl of 30 days more than the one of WithCacheTTL, so that an
// app that restarts while the API is down can use the rules it last saved. Rules that are
// older than the TTL are still loaded from the API first, so a cache doesn't have to do
// anything about that. A ttl of 0 means that the entry never expires.
type Cache interface {
	Get(key string) (value string, found bool, err error)
	Set(key, value string, ttl time.Duration) error
	Delete(key string) error
	Clear() error
}
