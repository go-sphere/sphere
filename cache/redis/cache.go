package redis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/go-sphere/sphere/cache"
	"github.com/redis/go-redis/v9"
)

const scanBatchSize = 256

// ByteCache is a Redis-backed cache implementation for storing raw byte data.
// It provides direct access to Redis operations without any encoding/decoding overhead.
//
// ByteCache implements cache.ByteCache and cache.KeyLister and is safe for
// concurrent use (go-redis clients are). Network and Redis errors are returned
// as go-redis reports them; a missing key is a miss (found=false, nil error),
// not an error.
type ByteCache struct {
	client *redis.Client
	// owned reports whether this cache created the underlying client and is
	// therefore responsible for closing it. Injected clients are not owned.
	owned bool
}

// NewByteCache creates a new Redis byte cache using the provided Redis client.
// The client is injected, not owned: it is not created here, so Close does not
// close it. The caller keeps ownership and must close the client itself (this
// lets a single client be shared with, e.g., an mq driver).
func NewByteCache(client *redis.Client) *ByteCache {
	return &ByteCache{client: client, owned: false}
}

// NewByteCacheWithOptions creates a new Redis byte cache from connection options,
// building the client here. The client is owned by this cache, so Close closes it.
// Use NewByteCache instead when the client is shared with other components.
func NewByteCacheWithOptions(opts *redis.Options) *ByteCache {
	return &ByteCache{client: redis.NewClient(opts), owned: true}
}

func (c *ByteCache) Set(ctx context.Context, key string, val []byte) error {
	// expiration 0 issues SET without EX/PX, which clears any existing TTL so
	// the key never expires (per the TTL contract in the cache package).
	return c.SetWithTTL(ctx, key, val, 0)
}

func normalizeRedisTTL(expiration time.Duration) time.Duration {
	if expiration <= 0 {
		return expiration
	}
	if rem := expiration % time.Millisecond; rem != 0 {
		if expiration > math.MaxInt64-(time.Millisecond-rem) {
			return (expiration / time.Millisecond) * time.Millisecond
		}
		return expiration + (time.Millisecond - rem)
	}
	return expiration
}

func (c *ByteCache) SetWithTTL(ctx context.Context, key string, val []byte, expiration time.Duration) error {
	if expiration < 0 {
		return cache.ErrInvalidTTL
	}
	return c.client.Set(ctx, key, val, normalizeRedisTTL(expiration)).Err()
}

func (c *ByteCache) MultiSet(ctx context.Context, valMap map[string][]byte) error {
	return c.MultiSetWithTTL(ctx, valMap, 0)
}

func (c *ByteCache) MultiSetWithTTL(ctx context.Context, valMap map[string][]byte, expiration time.Duration) error {
	if expiration < 0 {
		return cache.ErrInvalidTTL
	}
	if len(valMap) == 0 {
		return nil
	}
	ttl := normalizeRedisTTL(expiration)
	pipe := c.client.Pipeline()
	for k, v := range valMap {
		pipe.Set(ctx, k, v, ttl)
	}
	_, err := pipe.Exec(ctx)
	return err
}

func (c *ByteCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	val, err := c.client.Get(ctx, key).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return val, true, nil
}

func (c *ByteCache) GetDel(ctx context.Context, key string) ([]byte, bool, error) {
	val, err := c.client.GetDel(ctx, key).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return val, true, nil
}

func (c *ByteCache) MultiGet(ctx context.Context, keys []string) (map[string][]byte, error) {
	// Redis MGET rejects a zero-argument call ("wrong number of arguments"),
	// while the other drivers return an empty result for empty input. Return
	// early to keep behavior consistent and avoid the protocol error.
	if len(keys) == 0 {
		return make(map[string][]byte), nil
	}
	vals, err := c.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}

	result := make(map[string][]byte, len(keys))
	for i, key := range keys {
		if vals[i] != nil {
			raw, ok := vals[i].(string)
			if !ok {
				// go-redis decodes MGET elements as string or nil, so this is
				// a defensive guard against a protocol change.
				return nil, fmt.Errorf("cache/redis: unexpected MGET element type %T for key %q", vals[i], key)
			}
			result[key] = []byte(raw)
		}
		// A nil element means the key is missing or holds a non-string value:
		// Redis reports both the same way, so both are a miss.
	}
	return result, nil
}

func (c *ByteCache) Del(ctx context.Context, key string) error {
	return c.client.Del(ctx, key).Err()
}

func (c *ByteCache) MultiDel(ctx context.Context, keys []string) error {
	// Redis DEL rejects a zero-argument call ("wrong number of arguments"),
	// while the other drivers treat an empty key set as a no-op. Return early
	// to keep behavior consistent and avoid the protocol error.
	if len(keys) == 0 {
		return nil
	}
	return c.client.Del(ctx, keys...).Err()
}

// DelAll returns cache.ErrNotSupported and deletes nothing: this cache cannot
// tell its keys from others in the same Redis database. Wrap it in
// nscache.NSCache, whose DelAll deletes one namespace, or call FlushDB.
func (c *ByteCache) DelAll(ctx context.Context) error {
	return cache.ErrNotSupported
}

// FlushDB deletes every key in the selected Redis database, including those
// that other components such as an mq driver stored there. It does not touch
// other databases (it is not FLUSHALL).
func (c *ByteCache) FlushDB(ctx context.Context) error {
	return c.client.FlushDB(ctx).Err()
}

func (c *ByteCache) Exists(ctx context.Context, key string) (bool, error) {
	exists, err := c.client.Exists(ctx, key).Result()
	if err != nil {
		return false, err
	}
	return exists > 0, nil
}

// Keys returns every key in the selected database whose name starts with prefix.
// It drains SCAN with a glob-escaped MATCH pattern so metacharacters in the
// prefix (*, ?, [, ], \) are treated literally. If any SCAN batch fails the
// partial result is discarded and the error is returned.
//
// SCAN only guarantees that a key present for the whole iteration is returned
// at least once: it may return the same key in several batches (for example
// while the keyspace is rehashing), so the result is de-duplicated to honour
// the KeyLister uniqueness rule. Order remains unspecified.
func (c *ByteCache) Keys(ctx context.Context, prefix string) ([]string, error) {
	pattern := escapeGlob(prefix) + "*"
	var (
		cursor uint64
		keys   []string
		// Allocated unconditionally: a lazily-created map makes the write below
		// look reachable with a nil map to nilaway, which cannot see that an
		// empty batch skips the loop body.
		seen = make(map[string]struct{})
	)
	for {
		batch, next, err := c.client.Scan(ctx, cursor, pattern, scanBatchSize).Result()
		if err != nil {
			return nil, err
		}
		for _, key := range batch {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
		cursor = next
		if cursor == 0 {
			return keys, nil
		}
	}
}

// escapeGlob quotes Redis glob metacharacters so the input matches literally.
// See https://redis.io/commands/keys for the supported pattern syntax.
func escapeGlob(s string) string {
	if !strings.ContainsAny(s, `*?[]\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := range len(s) {
		c := s[i]
		switch c {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Close releases resources owned by this cache. When the Redis client was
// injected (not owned), Close is a no-op and leaves the client open for its
// owner to close; only a client created by this cache is closed here. Close
// is idempotent.
func (c *ByteCache) Close() error {
	if c.owned {
		if err := c.client.Close(); err != nil && !errors.Is(err, redis.ErrClosed) {
			return err
		}
	}
	return nil
}
