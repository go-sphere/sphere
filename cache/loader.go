package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/go-sphere/confstore/codec"
	"github.com/go-sphere/sphere/log"
	"golang.org/x/sync/singleflight"
)

// ErrDecode wraps the codec error returned when a stored entry exists but
// cannot be decoded into the requested type (an older schema, or another type
// sharing the key). GetObject, GetJson, CodecCache.Get and CodecCache.GetDel
// return it joined with the codec's own error, so errors.Is(err, ErrDecode) and
// errors.As on the codec error type both work. The read-through loaders (GetEx,
// GetObjectEx, GetJsonEx) treat it as a miss.
var ErrDecode = errors.New("cache: undecodable entry")

func decodeError(err error) error {
	return fmt.Errorf("%w: %w", ErrDecode, err)
}

// ErrTTLCalculatorType is returned when a WithDynamicTTL calculator receives a
// value of a different type than its type parameter, or is nil. SetObject hands
// the calculator the original value rather than the encoded bytes, so a
// mismatch means the calculator was instantiated for the wrong type. The write
// is rejected instead of falling back to a plain Set, which would silently store
// an entry that never expires, and instead of panicking on a nil calculator.
var ErrTTLCalculatorType = errors.New("cache: dynamic TTL calculator value type mismatch")

// loadOptions holds configuration settings for cache operations including TTL, singleflight, and dynamic TTL calculation.
type loadOptions struct {
	hasTTL        bool
	expiration    time.Duration
	singleflight  *singleflight.Group
	ttlCalculator func(value any) (bool, time.Duration, error)
}

func newOptions(opts ...Option) *loadOptions {
	defaults := &loadOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(defaults)
		}
	}
	return defaults
}

// Option defines a functional option for configuring cache behavior.
type Option func(o *loadOptions)

// WithExpiration stores via SetWithTTL. A negative duration is rejected by
// the driver as ErrInvalidTTL.
func WithExpiration(expiration time.Duration) Option {
	return func(o *loadOptions) {
		o.hasTTL = true
		o.expiration = expiration
		o.ttlCalculator = nil
	}
}

// WithNeverExpire stores via Set, which never expires and clears any existing TTL.
func WithNeverExpire() Option {
	return func(o *loadOptions) {
		o.hasTTL = false
		o.expiration = 0
		o.ttlCalculator = nil
	}
}

// WithSingleflight merges concurrent loads of the same key: one caller's builder
// runs and the others wait for its result. The cache is read once more before
// the builder runs, so a caller that saw a miss just before another load stored
// the value uses that value instead of building it again.
//
// Callers that share a load get what a cache hit would have given them.
// GetJsonEx and GetObjectEx decode a copy for each. GetEx hands every caller the
// same value, except for []byte, so a pointer, map or slice must not be modified.
//
// A caller whose ctx ends while it waits returns ctx.Err() with found=false;
// the shared build and its cache write keep running for the other callers,
// the write under the starting caller's ctx without its cancellation or
// deadline.
//
// The builder that runs is the starting caller's, on behalf of every caller
// that joins. The ctx it receives carries the starting caller's values but not
// its cancellation or deadline, so one caller leaving does not fail the build
// for the others. Nothing else bounds the build: a builder that can hang should
// put a timeout on that ctx.
//
// Calls are deduplicated by cache key alone, so a group must not be shared
// between loads of different value types (the merged result is asserted to T
// and panics on mismatch) or between different caches (a value built for one
// cache would be returned for the other). Use one group per cache and type.
func WithSingleflight(single *singleflight.Group) Option {
	return func(o *loadOptions) {
		o.singleflight = single
	}
}

// WithDynamicTTL allows setting a dynamic TTL based on the value type T.
// The calculator function should return a boolean indicating whether the TTL is set
// and the duration for which the value should be cached.
//
// T must match the type being stored, and calculator must not be nil. When the
// type does not match or the calculator is nil, the write fails with
// ErrTTLCalculatorType rather than panicking, so a miswired option cannot take
// down a caller's request path.
func WithDynamicTTL[T any](calculator func(value T) (bool, time.Duration)) Option {
	return func(o *loadOptions) {
		o.ttlCalculator = func(value any) (bool, time.Duration, error) {
			if calculator == nil {
				return false, 0, ErrTTLCalculatorType
			}
			typed, ok := value.(T)
			// A nil value has no dynamic type to assert on, but it is a valid T
			// when T is an interface type; typed is then T's zero value, nil.
			if !ok && (value != nil || any(typed) != nil) {
				return false, 0, ErrTTLCalculatorType
			}
			hasTTL, expiration := calculator(typed)
			return hasTTL, expiration, nil
		}
	}
}

// Set writes value through c, applying TTL options. Without one, the entry
// never expires. WithDynamicTTL sees the original value, not encoded bytes.
func Set[T any](ctx context.Context, c ExpirableCache[T], key string, value T, options ...Option) error {
	return setValueWithOptions(ctx, c, key, value, newOptions(options...))
}

// resolveTTL reports whether value is stored with a TTL, and which: the
// dynamic calculator's answer for value when one is set, otherwise the static
// option.
func (o *loadOptions) resolveTTL(value any) (hasTTL bool, expiration time.Duration, err error) {
	if o.ttlCalculator != nil {
		return o.ttlCalculator(value)
	}
	return o.hasTTL, o.expiration, nil
}

func setValueWithOptions[T any](ctx context.Context, c ExpirableCache[T], key string, value T, opts *loadOptions) error {
	hasTTL, expiration, err := opts.resolveTTL(value)
	if err != nil {
		return err
	}
	if hasTTL {
		return c.SetWithTTL(ctx, key, value, expiration)
	}
	return c.Set(ctx, key, value)
}

func setObjectWithOptions[T any](ctx context.Context, c ExpirableByteCache, e codec.Encoder, key string, value T, opts *loadOptions) error {
	if e == nil {
		return errors.New("cache: nil encoder")
	}
	hasTTL, expiration, err := opts.resolveTTL(value)
	if err != nil {
		return err
	}
	if hasTTL && expiration < 0 {
		return ErrInvalidTTL
	}
	data, err := e.Marshal(value)
	if err != nil {
		return err
	}
	if hasTTL {
		return c.SetWithTTL(ctx, key, data, expiration)
	}
	return c.Set(ctx, key, data)
}

// SetObject stores a typed object in a byte cache by encoding it with the provided encoder.
// This is useful for storing structured data that needs to be serialized before caching.
func SetObject[T any](ctx context.Context, c ExpirableByteCache, e codec.Encoder, key string, value T, options ...Option) error {
	return setObjectWithOptions(ctx, c, e, key, value, newOptions(options...))
}

// SetJson stores a typed object in a byte cache by encoding it as JSON.
// This is a convenience function that uses JSON marshaling for serialization.
func SetJson[T any](ctx context.Context, c ExpirableByteCache, key string, value T, options ...Option) error {
	return SetObject[T](ctx, c, codec.EncoderFunc(json.Marshal), key, value, options...)
}

// GetObject retrieves and decodes a typed object from a byte cache using the provided decoder.
// Returns the decoded object, whether it was found, and any error that occurred during retrieval or decoding.
// A decode failure returns found=false and an error wrapping ErrDecode; the entry is left in place.
func GetObject[T any](ctx context.Context, c ExpirableByteCache, d codec.Decoder, key string) (T, bool, error) {
	var value T
	if d == nil {
		return value, false, errors.New("cache: nil decoder")
	}
	data, found, err := c.Get(ctx, key)
	if err != nil {
		return value, false, err
	}
	if !found {
		return value, false, nil
	}
	err = d.Unmarshal(data, &value)
	if err != nil {
		var zero T
		return zero, false, decodeError(err)
	}
	return value, true, nil
}

// GetJson retrieves and decodes a JSON-encoded object from a byte cache.
// This is a convenience function that uses JSON unmarshalling for deserialization.
func GetJson[T any](ctx context.Context, c ExpirableByteCache, key string) (T, bool, error) {
	return GetObject[T](ctx, c, codec.DecoderFunc(json.Unmarshal), key)
}

// FetchCached is a function type that defines a builder for fetching cached objects.
// It should return the object of type T and an error if any occurs during the fetching process.
// If the error is nil, it indicates that the object was successfully fetched or built. So a cache can be set.
// If the object is not found or cannot be built, it should return a zero value of type T and an error.
// Then the cache will not be set.
//
// Use ctx, not one captured from the caller, for the work the builder does. It
// is the ctx passed to the loader, except with WithSingleflight; see there.
type FetchCached[T any] = func(ctx context.Context) (obj T, err error)

// GetEx returns a cached value, or calls builder on a miss and stores the
// result. Without a TTL option the stored entry never expires.
//
// Deleting a key does not stop a load that is already running: a builder that
// read the source before an update still stores the old value after the Del. Set
// a TTL to bound how long such a value can live.
//
// A builder error is returned with found=false and nothing is stored.
// A failed cache write after a successful builder is logged at Warn level and
// otherwise ignored: GetEx still returns (obj, true, nil). A nil builder on a miss returns (zero, false, nil).
//
// A cached entry that the getter reports as undecodable (an error wrapping
// ErrDecode) is logged at Warn level and treated as a miss: builder runs and
// its result overwrites the entry. With a nil builder nothing can replace the
// entry, so the decode error is returned instead. Any other getter error is
// returned without calling builder.
func GetEx[T any](ctx context.Context, c ExpirableCache[T], key string, builder FetchCached[T], options ...Option) (T, bool, error) {
	return load[T](
		ctx,
		key,
		c.Get,
		func(ctx context.Context, k string, v T, opts *loadOptions) error {
			return setValueWithOptions(ctx, c, k, v, opts)
		},
		func(v T) func() T {
			return func() T { return cloneLoadedValue(v) }
		},
		builder,
		options...,
	)
}

// GetObjectEx is GetEx for a byte cache with an explicit decoder/encoder.
// Setter errors after a successful builder are logged and ignored, and an undecodable
// entry is rebuilt and overwritten, same as GetEx.
func GetObjectEx[T any](ctx context.Context, c ExpirableByteCache, d codec.Decoder, e codec.Encoder, key string, builder FetchCached[T], options ...Option) (T, bool, error) {
	return load[T](
		ctx,
		key,
		func(ctx context.Context, k string) (T, bool, error) {
			return GetObject[T](ctx, c, d, k)
		},
		func(ctx context.Context, k string, v T, opts *loadOptions) error {
			return setObjectWithOptions[T](ctx, c, e, k, v, opts)
		},
		func(v T) func() T {
			encode := sync.OnceValues(func() ([]byte, error) { return e.Marshal(v) })
			return func() T {
				// A value the codec cannot round-trip has no copy: the build
				// still succeeded, so callers share the original.
				data, err := encode()
				if err != nil {
					return v
				}
				var copied T
				if err := d.Unmarshal(data, &copied); err != nil {
					return v
				}
				return copied
			}
		},
		builder,
		options...,
	)
}

// GetJsonEx is GetObjectEx with encoding/json.
func GetJsonEx[T any](ctx context.Context, c ExpirableByteCache, key string, builder FetchCached[T], options ...Option) (T, bool, error) {
	return GetObjectEx[T](ctx, c, codec.DecoderFunc(json.Unmarshal), codec.EncoderFunc(json.Marshal), key, builder, options...)
}

// load implements GetEx and GetObjectEx. copier returns a function that yields
// an independent copy of its argument for each caller of a shared load; it may
// be called concurrently.
func load[T any](
	ctx context.Context,
	key string,
	getter func(context.Context, string) (T, bool, error),
	setter func(context.Context, string, T, *loadOptions) error,
	copier func(T) func() T,
	builder FetchCached[T],
	options ...Option,
) (T, bool, error) {
	opts := newOptions(options...)
	obj, found, gErr := getter(ctx, key)
	if gErr != nil {
		if !errors.Is(gErr, ErrDecode) || builder == nil {
			var zero T
			return zero, false, gErr
		}
		log.WarnContext(ctx, "cache: rebuilding undecodable entry",
			log.String("key", key),
			log.Err(gErr),
		)
		found = false
	}
	if found {
		return obj, true, nil
	}
	if builder == nil {
		var zero T
		return zero, false, nil
	}
	if opts.singleflight != nil {
		newObj, err := loadShared(ctx, opts.singleflight, key, getter, setter, copier, builder, opts)
		return newObj, err == nil, err
	}
	newObj, err := builder(ctx)
	if err != nil {
		var zero T
		return zero, false, err
	}
	writeBack(ctx, key, newObj, setter, opts)
	return newObj, true, nil
}

// writeBack stores a freshly built value. The caller already holds the value,
// so a failed write only costs the next reader a rebuild: it is logged at Warn
// level and not returned.
func writeBack[T any](ctx context.Context, key string, obj T, setter func(context.Context, string, T, *loadOptions) error, opts *loadOptions) {
	if err := setter(ctx, key, obj, opts); err != nil {
		log.WarnContext(ctx, "cache: write-back failed",
			log.String("key", key),
			log.Err(err),
		)
	}
}

// sharedCacheTimeout bounds each cache call of a shared build, which runs
// detached from every caller's context.
const sharedCacheTimeout = 30 * time.Second

// loaded is the result of a shared build.
type loaded[T any] struct {
	value T
	copy  func() T
}

// loadShared runs builder at most once per key across concurrent callers of
// group and stores its result. The shared build runs on its own goroutine;
// it and the write use ctx stripped of cancellation and deadline, so a caller whose
// ctx ends stops waiting with ctx.Err() while the build and write still
// complete for the callers that remain. A builder panic is re-raised in every waiting caller.
func loadShared[T any](
	ctx context.Context,
	group *singleflight.Group,
	key string,
	getter func(context.Context, string) (T, bool, error),
	setter func(context.Context, string, T, *loadOptions) error,
	copier func(T) func() T,
	builder FetchCached[T],
	opts *loadOptions,
) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	// The starter's deadline is dropped along with its cancellation: a build
	// that outlasts it would otherwise reach the waiters and still never be
	// stored. The cache calls get a bound of their own instead, so a backend
	// that never answers cannot keep the flight, and every later call for the
	// key, waiting forever.
	shared := context.WithoutCancel(ctx)
	ch := group.DoChan(key, func() (val any, err error) {
		// DoChan re-panics on a fresh goroutine, which no caller can recover,
		// so carry the panic back to the callers instead.
		defer func() {
			if r := recover(); r != nil {
				err = &builderPanic{value: r}
			}
		}()
		// The caller that starts this flight may have read the cache just before
		// the previous flight's write, which has finished by now. An error here
		// is no reason to fail: the build can still answer the callers.
		readCtx, cancelRead := context.WithTimeout(shared, sharedCacheTimeout)
		obj, found, gErr := getter(readCtx, key)
		cancelRead()
		if gErr != nil || !found {
			if obj, err = builder(shared); err != nil {
				return nil, err
			}
			writeCtx, cancelWrite := context.WithTimeout(shared, sharedCacheTimeout)
			defer cancelWrite()
			writeBack(writeCtx, key, obj, setter, opts)
		}
		return &loaded[T]{value: obj, copy: copier(obj)}, nil
	})
	select {
	case res := <-ch:
		if p, ok := res.Err.(*builderPanic); ok {
			panic(p.value)
		}
		if res.Err != nil {
			return zero, res.Err
		}
		obj, ok := res.Val.(*loaded[T])
		if !ok {
			panic(fmt.Sprintf("cache: singleflight value type mismatch: got %T, want %T", res.Val, obj))
		}
		if res.Shared {
			return obj.copy(), nil
		}
		return obj.value, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func cloneLoadedValue[T any](val T) T {
	if _, ok := any((*T)(nil)).(*[]byte); !ok {
		return val
	}
	raw, ok := any(val).([]byte)
	if !ok || raw == nil {
		return val
	}
	if cloned, ok := any(slices.Clone(raw)).(T); ok {
		return cloned
	}
	return val
}

// builderPanic carries a panic out of a shared build so it can be re-raised
// in the calling goroutines.
type builderPanic struct {
	value any
}

func (p *builderPanic) Error() string {
	return fmt.Sprintf("cache: builder panicked: %v", p.value)
}
