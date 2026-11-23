package reverseproxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/core/safe"
	"github.com/go-sphere/sphere/storage"
	"github.com/go-sphere/sphere/storage/storageerr"
)

const cacheFileKeyForReverseProxyBody = "X-Cache-ReverseProxy-Body"

// ErrCacheNotFound is returned when no cache entry exists for the requested key.
// It marks an expected cache miss, distinguishing it from an actual cache-layer failure.
var ErrCacheNotFound = errors.New("no cache found")

// Cache persists reverse-proxy response headers and bodies.
// Save stores both; Load returns headers and a body reader; Header returns
// headers only, with the internal body-pointer entry already removed.
//
// Exists and Load report ErrCacheNotFound for a missing header or body pointer.
// Storage errors are returned unchanged.
//
// The proxy calls Save from a background goroutine while other requests call
// Load, so implementations must be safe for concurrent use. Save should read
// reader until it reports EOF or an error; a reader error means the body is
// incomplete and the entry must not be stored. ServeCacheReverseProxy relies on
// errors.Is(err, ErrCacheNotFound) to tell a miss from a failure.
type Cache interface {
	Exists(ctx context.Context, key string) (bool, error)
	Delete(ctx context.Context, key string) error
	Save(ctx context.Context, key string, header http.Header, reader io.Reader) error
	Load(ctx context.Context, key string) (http.Header, io.ReadCloser, error)
	Header(ctx context.Context, key string) (http.Header, error)
}

// CommonCache stores response headers in a ByteCache and bodies in Storage.
// Each entry is a JSON header blob under the cache key plus a body object named
// by the SHA-256 of the key. Construct it with NewByteCache. Its locking keeps
// a miss's body cleanup (see NewByteCache) off a key this CommonCache is saving
// and bounds how often and how many cleanups run; otherwise it is as safe for
// concurrent use as its backends. The guard is per process: instances sharing
// backends can still clean up a body another instance is saving, which leaves
// that entry unreadable until it is saved again. It never closes its backends.
type CommonCache struct {
	cache           cache.ByteCache
	storage         storage.Storage
	setCacheOptions []cache.Option

	mu       sync.Mutex
	keyLocks map[string]*keyLock // per-key Save/cleanup guards in use

	cleanups orphanCleanups
}

// Limits on the orphan-body cleanup a miss schedules: a key is cleaned at most
// once per orphanCleanupWindow, at most orphanCleanupMaxKeys keys are
// remembered for that, at most orphanCleanupMaxRunning cleanups run at once
// (a miss beyond that skips its cleanup), and each is bounded by
// orphanCleanupTimeout.
var (
	orphanCleanupWindow     = time.Minute
	orphanCleanupMaxKeys    = 4096
	orphanCleanupMaxRunning = 8
	orphanCleanupTimeout    = 10 * time.Second
)

// orphanCleanups records which keys had a cleanup scheduled recently and how
// many cleanups are running.
type orphanCleanups struct {
	mu      sync.Mutex
	recent  map[string]struct{}
	order   []scheduledCleanup // the keys in recent, oldest first
	running int
}

type scheduledCleanup struct {
	key string
	at  time.Time
}

// claim reports whether a cleanup of key may start now. On true it records key
// and counts the cleanup as running; the caller must call done when it ends.
func (o *orphanCleanups) claim(key string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	// order is sorted by time, so the expired records form a prefix.
	for len(o.order) > 0 && now.Sub(o.order[0].at) >= orphanCleanupWindow {
		o.dropOldest()
	}
	if _, ok := o.recent[key]; ok || o.running >= orphanCleanupMaxRunning {
		return false
	}
	for len(o.order) > 0 && len(o.order) >= orphanCleanupMaxKeys {
		o.dropOldest()
	}
	if o.recent == nil {
		o.recent = make(map[string]struct{})
	}
	o.recent[key] = struct{}{}
	o.order = append(o.order, scheduledCleanup{key: key, at: now})
	o.running++
	return true
}

func (o *orphanCleanups) dropOldest() {
	delete(o.recent, o.order[0].key)
	o.order = slices.Delete(o.order, 0, 1)
}

func (o *orphanCleanups) done() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.running--
}

// keyLock orders Save and Delete against each other and against orphan cleanup
// for one key: Save and Delete hold it exclusively, cleanup tries exclusively.
// refs counts holders so the map entry is dropped when the key is idle. It is a
// one-slot channel rather than a sync.Mutex so that a waiter can give up when
// its context ends: Save holds the lock for as long as the body takes to
// arrive, and a Delete queued behind it must not wait that long.
type keyLock struct {
	slot chan struct{}
	refs int
}

// lock acquires the key exclusively, or reports ctx.Err() if ctx ends first.
func (l *keyLock) lock(ctx context.Context) error {
	if l.tryLock() {
		return nil
	}
	select {
	case l.slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *keyLock) tryLock() bool {
	select {
	case l.slot <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l *keyLock) unlock() { <-l.slot }

func (c *CommonCache) acquireKeyLock(key string) *keyLock {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keyLocks == nil {
		c.keyLocks = make(map[string]*keyLock)
	}
	l := c.keyLocks[key]
	if l == nil {
		l = &keyLock{slot: make(chan struct{}, 1)}
		c.keyLocks[key] = l
	}
	l.refs++
	return l
}

func (c *CommonCache) releaseKeyLock(key string, l *keyLock) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l.refs--
	if l.refs == 0 {
		delete(c.keyLocks, key)
	}
}

// NewByteCache returns a CommonCache. setCacheOptions apply when saving header blobs.
// Use them (for example cache.WithExpiration) to bound how long an entry is
// replayed. Storage has no expiry of its own, so a body object outlives its
// expired header blob until the key is next looked up or saved. A miss on key
// in Exists, Load, or Header returns at once and deletes the body object
// best-effort in the background, at most once a minute per key and skipped
// while too many such deletes are already running; a miss in Delete deletes it
// before returning. Neither removes the body of a Save of key in progress, and
// a later Save overwrites it. A body whose key is never looked up or saved
// again stays until the storage removes it.
// The caller keeps ownership of cache and storage.
func NewByteCache(cache cache.ByteCache, storage storage.Storage, setCacheOptions ...cache.Option) *CommonCache {
	return &CommonCache{
		cache:           cache,
		storage:         storage,
		setCacheOptions: slices.Clone(setCacheOptions),
	}
}

// Exists reports whether key has stored headers and its body object exists.
// A missing header blob, or one without a body pointer, returns an error
// matching ErrCacheNotFound; a missing body object returns false, nil.
func (c *CommonCache) Exists(ctx context.Context, key string) (bool, error) {
	header, err := c.header(ctx, key)
	if err != nil {
		return false, err
	}
	cacheFileKey := header.Get(cacheFileKeyForReverseProxyBody)
	if cacheFileKey == "" {
		// The key exists but its stored headers carry no body pointer, so there
		// is no body to serve: a miss, not a cache-layer failure. Callers key on
		// ErrCacheNotFound to tell the two apart — ServeCacheReverseProxy logs
		// anything else at ERROR level for every request.
		return false, fmt.Errorf("reverseproxy: cache entry %q has no stored body: %w", key, ErrCacheNotFound)
	}
	return c.storage.IsFileExists(ctx, cacheFileKey)
}

// Delete removes the header blob for key and, when it names one, the stored
// body object. It returns ErrCacheNotFound when key has no header blob, after
// deleting any body object left behind by an expired blob. A corrupt blob is
// still removed; errors from both deletions are joined. A Save of key in
// progress holds the key, so Delete waits for it, or returns ctx.Err() if ctx
// ends first.
func (c *CommonCache) Delete(ctx context.Context, key string) error {
	l := c.acquireKeyLock(key)
	defer c.releaseKeyLock(key, l)
	if err := l.lock(ctx); err != nil {
		return err
	}
	defer l.unlock()
	headerRaw, found, err := c.cache.Get(ctx, key)
	if err != nil {
		return err
	}
	if !found {
		_ = c.storage.DeleteFile(ctx, storageObjectName(key))
		return ErrCacheNotFound
	}
	// Best-effort parse: a corrupt or degenerate header blob must still be
	// removable through the public API — fall back to the deterministic body
	// object name when the stored pointer cannot be read so no body object is
	// left behind.
	var cacheFileKey string
	header := http.Header{}
	if jErr := json.Unmarshal(headerRaw, &header); jErr == nil {
		cacheFileKey = header.Get(cacheFileKeyForReverseProxyBody)
	}
	if cacheFileKey == "" {
		cacheFileKey = storageObjectName(key)
	}
	return errors.Join(
		c.cache.Del(ctx, key),
		c.storage.DeleteFile(ctx, cacheFileKey),
	)
}

// storageObjectName turns a cache key (often a RequestURI such as "/") into a
// filename every storage driver will accept. NormalizeKey("/") is invalid, so
// the raw URI must never be passed to UploadFile.
func storageObjectName(cacheKey string) string {
	sum := sha256.Sum256([]byte(cacheKey))
	return hex.EncodeToString(sum[:])
}

// Save uploads reader as the body object for key, then stores a copy of header
// (plus the internal body pointer) under key. header is not modified. If the
// header blob cannot be stored, the uploaded body is deleted on a best-effort
// basis and the error is returned.
func (c *CommonCache) Save(ctx context.Context, key string, header http.Header, reader io.Reader) error {
	l := c.acquireKeyLock(key)
	defer c.releaseKeyLock(key, l)
	if err := l.lock(ctx); err != nil {
		return err
	}
	defer l.unlock()
	filename := storageObjectName(key)
	cacheFileKey, err := c.storage.UploadFile(ctx, reader, filename)
	if err != nil {
		return err
	}
	// Clone header to avoid modifying the original
	headerCopy := header.Clone()
	headerCopy.Set(cacheFileKeyForReverseProxyBody, cacheFileKey)
	headerRaw, err := json.Marshal(headerCopy)
	if err != nil {
		// Clean up uploaded file on marshal error
		c.cleanupUploadedFile(ctx, cacheFileKey)
		return err
	}
	err = cache.Set(ctx, c.cache, key, headerRaw, c.setCacheOptions...)
	if err != nil {
		// Clean up uploaded file on cache set error
		c.cleanupUploadedFile(ctx, cacheFileKey)
		return err
	}
	return nil
}

func (c *CommonCache) cleanupUploadedFile(ctx context.Context, cacheFileKey string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orphanCleanupTimeout)
	defer cancel()
	_ = c.storage.DeleteFile(cleanupCtx, cacheFileKey)
}

// Load returns the stored headers (without the internal body pointer) and a
// reader for the body; the caller must close the reader. A missing header blob
// or body pointer returns an error matching ErrCacheNotFound; so does a missing
// body object, which also matches storageerr.ErrNotFound, and its dangling
// header blob is removed in the background. Other storage errors are returned
// unchanged.
func (c *CommonCache) Load(ctx context.Context, key string) (http.Header, io.ReadCloser, error) {
	header, err := c.header(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	cacheFileKey := header.Get(cacheFileKeyForReverseProxyBody)
	if cacheFileKey == "" {
		// See Exists: a stored entry without a body pointer is a miss.
		return nil, nil, fmt.Errorf("reverseproxy: cache entry %q has no stored body: %w", key, ErrCacheNotFound)
	}
	header.Del(cacheFileKeyForReverseProxyBody)
	result, err := c.storage.DownloadFile(ctx, cacheFileKey)
	if err != nil {
		if errors.Is(err, storageerr.ErrNotFound) {
			// The headers outlived their body, as another instance's cleanup
			// leaves them. That is a miss, so the proxy fetches upstream instead
			// of logging a failure for every request, and the dangling header is
			// removed in the background.
			c.scheduleDanglingCleanup(ctx, key, cacheFileKey)
			return nil, nil, fmt.Errorf("reverseproxy: cache entry %q lost its body: %w: %w", key, ErrCacheNotFound, err)
		}
		return nil, nil, err
	}
	return header, result.Reader, nil
}

// Header returns the stored response headers for key, without the internal
// body-pointer entry. That entry names the storage object holding the body —
// an implementation detail callers replaying these headers to a client must
// not publish — so it is stripped here rather than left to the caller.
func (c *CommonCache) Header(ctx context.Context, key string) (http.Header, error) {
	header, err := c.header(ctx, key)
	if err != nil {
		return nil, err
	}
	header.Del(cacheFileKeyForReverseProxyBody)
	return header, nil
}

// header returns the stored header blob as-is, internal entries included. A
// miss also schedules cleanup of the body object an expired blob may have left
// behind.
func (c *CommonCache) header(ctx context.Context, key string) (http.Header, error) {
	headerRaw, found, err := c.cache.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if !found {
		c.scheduleOrphanCleanup(ctx, key)
		return nil, ErrCacheNotFound
	}
	header := http.Header{}
	err = json.Unmarshal(headerRaw, &header)
	if err != nil {
		return nil, err
	}
	return header, nil
}

// scheduleOrphanCleanup runs deleteOrphanBody for key in the background, on a
// context detached from ctx and bounded by orphanCleanupTimeout, unless the
// orphanCleanups limits skip it.
func (c *CommonCache) scheduleOrphanCleanup(ctx context.Context, key string) {
	if !c.cleanups.claim(key) {
		return
	}
	safe.Go(func() {
		defer c.cleanups.done()
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orphanCleanupTimeout)
		defer cancel()
		c.deleteOrphanBody(cleanupCtx, key)
	})
}

// deleteOrphanBody removes the body object Save would have stored for key. It
// is called when key has no header blob: the header cache expires entries on
// its own but storage does not, so without this the body of every expired
// entry stays in storage for good. Save names the object after the key alone,
// so it can be found without the blob. Errors, including a missing object, are
// ignored: this is cleanup on a path that already reports a miss.
//
// A Save of key in progress has uploaded, or is about to upload, the body it
// will publish, so cleanup is skipped rather than waited for; and because a
// Save may have completed since the caller's miss, the header blob is checked
// again under the lock before deleting.
func (c *CommonCache) deleteOrphanBody(ctx context.Context, key string) {
	l := c.acquireKeyLock(key)
	defer c.releaseKeyLock(key, l)
	if !l.tryLock() {
		return
	}
	defer l.unlock()
	if _, found, err := c.cache.Get(ctx, key); err != nil || found {
		return
	}
	_ = c.storage.DeleteFile(ctx, storageObjectName(key))
}

// scheduleDanglingCleanup removes, in the background and under the same limits
// as the orphan-body cleanup, a header blob whose body object is gone.
func (c *CommonCache) scheduleDanglingCleanup(ctx context.Context, key, cacheFileKey string) {
	if !c.cleanups.claim(key) {
		return
	}
	safe.Go(func() {
		defer c.cleanups.done()
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orphanCleanupTimeout)
		defer cancel()
		c.deleteDanglingHeader(cleanupCtx, key, cacheFileKey)
	})
}

// deleteDanglingHeader removes key's header blob when the body object it names
// no longer exists. Without it an entry whose body another instance's cleanup
// removed stays a failed lookup for every request until it is saved again,
// which never happens for a response that is no longer cacheable. A Save of key
// in progress is skipped, and the body is looked for again under the lock
// because that Save may have completed since the caller's lookup.
func (c *CommonCache) deleteDanglingHeader(ctx context.Context, key, cacheFileKey string) {
	l := c.acquireKeyLock(key)
	defer c.releaseKeyLock(key, l)
	if !l.tryLock() {
		return
	}
	defer l.unlock()
	if exists, err := c.storage.IsFileExists(ctx, cacheFileKey); err != nil || exists {
		return
	}
	_ = c.cache.Del(ctx, key)
}
