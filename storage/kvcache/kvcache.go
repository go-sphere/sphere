package kvcache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"os"
	"path"
	"reflect"
	"time"

	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/storage"
	"github.com/go-sphere/sphere/storage/storageerr"
)

// Config holds optional TTL applied on Set. A nil Expires means the entry
// never expires.
type Config struct {
	// Expires, when non-nil, is the TTL applied to every object written by
	// UploadFile, UploadLocalFile, CopyFile, and MoveFile (the destination gets
	// a fresh TTL). nil stores objects without expiry.
	Expires *time.Duration `json:"expires" yaml:"expires"`
}

// Client stores blobs in a cache.ByteCache as storage.Storage. MIME type
// comes from the file extension, not from bytes. Create it with NewClient.
// Concurrency safety and durability are those of the underlying cache; the
// cache stays owned by the caller, and Client has no Close.
type Client struct {
	config Config
	cache  cache.ByteCache
}

// NewClient creates a new cache-based storage client with the provided configuration and cache backend.
// If no expiration time is specified, files are cached indefinitely.
// It returns an error when cache is nil (including a typed nil). The caller
// keeps ownership of cache and closes it.
func NewClient(conf Config, cache cache.ByteCache) (*Client, error) {
	if isNilCache(cache) {
		return nil, errors.New("kvcache: cache is required")
	}
	return &Client{
		config: conf,
		cache:  cache,
	}, nil
}

func isNilCache(c cache.ByteCache) bool {
	if c == nil {
		return true
	}
	v := reflect.ValueOf(c)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return v.IsNil()
	default:
		return false
	}
}

// UploadFile reads file fully into memory and stores it in the cache under
// the normalized key, applying Config.Expires. It returns the normalized key.
func (c *Client) UploadFile(ctx context.Context, file io.Reader, key string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return "", err
	}
	if file == nil {
		return "", errors.New("kvcache: nil file reader")
	}
	all, err := io.ReadAll(file)
	if err != nil {
		return "", err
	}
	if c.config.Expires != nil {
		err = c.cache.SetWithTTL(ctx, key, all, *c.config.Expires)
	} else {
		err = c.cache.Set(ctx, key, all)
	}
	if err != nil {
		return "", err
	}
	return key, nil
}

// UploadLocalFile reads a local file and stores it in the cache with the specified key.
func (c *Client) UploadLocalFile(ctx context.Context, file string, key string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	raw, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = raw.Close()
	}()
	return c.UploadFile(ctx, raw, key)
}

// IsFileExists checks whether a file exists in the cache storage.
// A missing or expired key reports (false, nil).
func (c *Client) IsFileExists(ctx context.Context, key string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return false, err
	}
	return c.cache.Exists(ctx, key)
}

// memoryReader adds a no-op Close to a bytes.Reader. io.NopCloser would hide
// its Seek.
type memoryReader struct{ *bytes.Reader }

func (memoryReader) Close() error { return nil }

// DownloadFile retrieves file data from the cache storage. A missing or
// expired key fails with storageerr.ErrNotFound. The reader is backed by the
// in-memory value; closing it is a no-op but still expected by the contract.
// Returns the file content reader, MIME type based on file extension, and content size.
// MIME is empty for a key whose extension is missing or unknown to mime.TypeByExtension;
// callers that need a Content-Type have to sniff the bytes or supply their own.
func (c *Client) DownloadFile(ctx context.Context, key string) (storage.DownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return storage.DownloadResult{}, err
	}
	data, found, err := c.cache.Get(ctx, key)
	if err != nil {
		return storage.DownloadResult{}, err
	}
	if !found {
		return storage.DownloadResult{}, storageerr.ErrNotFound
	}
	return storage.DownloadResult{
		Reader: memoryReader{bytes.NewReader(data)},
		MIME:   mime.TypeByExtension(path.Ext(key)),
		Size:   int64(len(data)),
	}, nil
}

// DeleteFile removes a file from the cache storage. Whether deleting a
// missing key succeeds depends on the cache's Del; the drivers in the cache
// packages treat it as a no-op.
func (c *Client) DeleteFile(ctx context.Context, key string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return err
	}
	return c.cache.Del(ctx, key)
}

// MoveFile relocates a file from source to destination key within cache storage.
// This operation copies the file content and then deletes the source.
//
// The two steps are not atomic: when the delete fails after the copy succeeded
// the object is readable at both keys and the error is reported for a move that
// half happened. A retry is safe — the copy is idempotent — but a caller must
// not read the error as "the destination was not written".
func (c *Client) MoveFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sourceKey, err := storage.NormalizeKey(sourceKey)
	if err != nil {
		return err
	}
	destinationKey, err = storage.NormalizeKey(destinationKey)
	if err != nil {
		return err
	}
	// A move onto itself is a no-op, and must not run copy-then-delete: the
	// delete would remove the very entry the copy just wrote, reporting success
	// while destroying the object.
	if sourceKey == destinationKey {
		exists, err := c.IsFileExists(ctx, sourceKey)
		if err != nil {
			return err
		}
		if !exists {
			return storageerr.ErrNotFound
		}
		return nil
	}
	err = c.CopyFile(ctx, sourceKey, destinationKey, overwrite)
	if err != nil {
		return err
	}
	return c.cache.Del(ctx, sourceKey)
}

// CopyFile duplicates a file from source to destination key within cache storage,
// applying Config.Expires to the destination. A missing source fails with
// storageerr.ErrNotFound, even when the destination exists; an existing
// destination with overwrite false fails with storageerr.ErrDestExists.
//
// The overwrite check is best-effort: ByteCache has no compare-and-set, so a
// concurrent writer can create the destination between Exists and Set and have
// its entry replaced even though overwrite is false. The guarantee holds
// against a single writer; concurrent writers need external coordination.
func (c *Client) CopyFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sourceKey, err := storage.NormalizeKey(sourceKey)
	if err != nil {
		return err
	}
	destinationKey, err = storage.NormalizeKey(destinationKey)
	if err != nil {
		return err
	}
	if sourceKey == destinationKey {
		found, err := c.cache.Exists(ctx, sourceKey)
		if err != nil {
			return err
		}
		if !found {
			return storageerr.ErrNotFound
		}
		if !overwrite {
			return storageerr.ErrDestExists
		}
		return nil
	}
	value, found, err := c.cache.Get(ctx, sourceKey)
	if err != nil {
		return err
	}
	if !found {
		return storageerr.ErrNotFound
	}
	if !overwrite {
		found, err := c.cache.Exists(ctx, destinationKey)
		if err != nil {
			return err
		}
		if found {
			return storageerr.ErrDestExists
		}
	}
	if c.config.Expires != nil {
		err = c.cache.SetWithTTL(ctx, destinationKey, value, *c.config.Expires)
	} else {
		err = c.cache.Set(ctx, destinationKey, value)
	}
	return err
}
