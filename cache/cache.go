package cache

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotSupported is returned by optional operations that a given driver does
// not implement. For example, NSCache.DelAll returns it when the wrapped
// cache does not implement KeyLister, and so does the redis driver's DelAll.
var ErrNotSupported = errors.New("cache: operation not supported")

// ErrInvalidTTL is returned by SetWithTTL/MultiSetWithTTL when the caller
// passes a negative expiration. A negative TTL has no consistent meaning
// across drivers, so it is rejected instead of being silently stored or
// dropped. Use a zero expiration for entries that never expire.
var ErrInvalidTTL = errors.New("cache: negative TTL is invalid")

// ErrClosed is returned by operations invoked after Close on drivers that
// honor it (currently the ristretto-backed memory driver). Close may run
// concurrently with any other method — a task group stops the members
// of a stage concurrently, so an in-flight request can still be writing while
// the cache is torn down — and those drivers must report that as an error rather than
// deadlocking or panicking. redis and badgerdb surface their own
// closed-connection error when the owned client or DB was closed. mcache and
// nocache Close are no-ops.
var ErrClosed = errors.New("cache: cache is closed")

// KeyLister is an optional capability that returns every key whose name
// starts with prefix (pass "" to list all keys). Drivers that can scan
// their keyspace cheaply implement this: mcache, badgerdb, redis, and
// nocache (always empty). The ristretto-backed memory driver does not.
//
// The wrappers (CodecCache and nscache.NSCache) implement it too, forwarding
// to the cache they wrap and returning ErrNotSupported when that cache has no
// KeyLister. That is what keeps NSCache.DelAll working through a layer of
// wrapping instead of degrading to ErrNotSupported.
//
// Implementations may load the full key set into the returned slice and
// must honour ctx cancellation. The returned keys are unique; their order is
// unspecified.
type KeyLister interface {
	Keys(ctx context.Context, prefix string) ([]string, error)
}

// Core provides basic methods for single key-value operations in the cache.
//
// Value ownership: for byte-slice caches (ByteCache and the []byte instantiation
// of any driver), stored and returned values are independent copies. A caller
// may reuse an encoding buffer after Set and may append to a value returned by
// Get without disturbing what is cached. A named byte-slice type (for example
// `type Payload []byte` used as Cache[Payload]) is a distinct type, not the
// []byte instantiation, and falls under the rule below.
//
// For every other value type the cache stores whatever it is given: a driver
// backed by an in-process map keeps the caller's own value, so mutating a value
// after Set — or mutating one returned by Get — mutates the cache. Cache values
// of other types should be treated as immutable once handed over.
type Core[S any] interface {
	// Set stores a key-value pair in the cache without expiration.
	Set(ctx context.Context, key string, val S) error
	// Get retrieves a value from the cache by key, returning the value, whether it was found, and any error.
	Get(ctx context.Context, key string) (S, bool, error)
	// GetDel retrieves a value from the cache by key and deletes the key, returning the value, whether it was found, and any error.
	GetDel(ctx context.Context, key string) (S, bool, error)
	// Del removes a single key from the cache.
	Del(ctx context.Context, key string) error
	// Exists checks whether a key exists in the cache.
	Exists(ctx context.Context, key string) (bool, error)
}

// Bulk provides methods for batch operations on multiple key-value pairs.
//
// Batch operations are not atomic. A non-nil error means at least one entry
// failed; entries that succeeded before it may already be visible and are not
// rolled back, so callers must not assume the cache is unchanged after a
// failure. Compensating for a failed write by deleting what it "would have"
// written is therefore unsafe — the batch may be half applied.
//
// Some drivers do apply a batch atomically (mcache holds a single lock, and
// badgerdb writes one transaction while the batch fits within badger's
// transaction size limit), but that is an implementation detail: badgerdb
// splits a larger batch across several transactions, redis pipelines the
// commands and cannot roll back the ones already sent, and the
// ristretto-backed memory driver may decline to keep an individual entry, with
// no way to undo the rest.
type Bulk[S any] interface {
	// MultiSet stores multiple key-value pairs in the cache without expiration.
	MultiSet(ctx context.Context, valMap map[string]S) error
	// MultiGet retrieves multiple values from the cache by their keys, returning a map of found key-value pairs.
	// When err is non-nil the returned map is unspecified and must be ignored.
	// A key missing from a nil-error result is not proof that it is absent from
	// the backend: wrappers may skip an entry they cannot decode (see
	// CodecCache.MultiGet).
	MultiGet(ctx context.Context, keys []string) (map[string]S, error)
	// MultiDel removes multiple keys from the cache.
	MultiDel(ctx context.Context, keys []string) error
}

// TTL provides methods to set cache entries with a specified Time To Live (TTL).
//
// The expiration argument shares the same semantics across all drivers:
//   - expiration > 0: the entry expires after the given duration.
//   - expiration == 0: the entry never expires; it persists until an explicit
//     Del (any existing TTL on the key is cleared).
//   - expiration < 0: invalid; the call returns ErrInvalidTTL and writes
//     nothing.
type TTL[S any] interface {
	// SetWithTTL stores a key-value pair in the cache with a specified expiration duration.
	SetWithTTL(ctx context.Context, key string, val S, expiration time.Duration) error
	// MultiSetWithTTL stores multiple key-value pairs in the cache with a specified expiration duration.
	MultiSetWithTTL(ctx context.Context, valMap map[string]S, expiration time.Duration) error
}

// Evictor clears the cache. DelAll removes every entry of the cache it is called
// on: memory, mcache and badgerdb clear the whole instance, NSCache only its
// namespace.
//
// A driver whose keys may share a store with other data must not delete that
// data: redis cannot tell its own keys apart, so its DelAll returns
// ErrNotSupported and deletes nothing. Wrap it in NSCache to make it clearable.
type Evictor interface {
	// DelAll removes every entry, or returns ErrNotSupported.
	DelAll(ctx context.Context) error
}

// ExpirableCache is Core plus TTL, without Bulk, Evictor, or Close. Loader
// helpers (Set, GetEx) accept this narrower surface.
type ExpirableCache[S any] interface {
	Core[S]
	TTL[S]
}

// Cache is the full driver contract: Core, Bulk, TTL, Evictor, and io.Closer.
type Cache[S any] interface {
	Core[S]
	Bulk[S]
	TTL[S]
	Evictor
	io.Closer
}

// ByteCache is a specialized cache for storing byte slices, commonly used for serialized data or raw content.
type ByteCache = Cache[[]byte]

// ExpirableByteCache is a specialized expirable cache for storing byte slices with TTL support.
type ExpirableByteCache = ExpirableCache[[]byte]
