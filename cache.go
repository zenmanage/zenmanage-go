package zenmanage

import "time"

// Cache is the cache backend contract.
//
// A manager and the copies made from it make one call at a time, from a goroutine of
// their own. A load of the rules waits for these calls, so they must not block for long.
type Cache interface {
	Get(key string) (value string, found bool, err error)
	Set(key, value string, ttl time.Duration) error
	Delete(key string) error
	Clear() error
}
