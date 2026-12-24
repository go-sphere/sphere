package cache_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sphere/confstore/codec"
	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/cache/mcache"
	"golang.org/x/sync/singleflight"
)

// TestGetJsonExSharedBuildReturnsCopies pins that callers sharing a build get
// independent values, as they do from a cache hit.
func TestGetJsonExSharedBuildReturnsCopies(t *testing.T) {
	type user struct {
		Name  string
		Roles []string
	}
	synctest.Test(t, func(t *testing.T) {
		c := mcache.NewByteCache()
		var group singleflight.Group
		results := make([]*user, 8)
		var wg sync.WaitGroup
		for i := range results {
			wg.Go(func() {
				got, found, err := cache.GetJsonEx(t.Context(), c, "k", func(context.Context) (*user, error) {
					time.Sleep(time.Second)
					return &user{Name: "ada", Roles: []string{"admin"}}, nil
				}, cache.WithSingleflight(&group))
				if err != nil || !found || got == nil {
					t.Errorf("GetJsonEx = (%v, %v, %v)", got, found, err)
					return
				}
				results[i] = got
			})
		}
		wg.Wait()
		if t.Failed() {
			return
		}

		results[0].Name = "changed"
		results[0].Roles[0] = "changed"
		for i, got := range results[1:] {
			if got.Name != "ada" || !slices.Equal(got.Roles, []string{"admin"}) {
				t.Fatalf("caller %d sees another caller's change: %+v", i+1, got)
			}
		}
	})
}

// TestGetObjectExSharesValueItCannotCopy covers a codec that fails in one
// direction: the build succeeded, so every caller still gets its value.
func TestGetObjectExSharesValueItCannotCopy(t *testing.T) {
	fail := errors.New("codec failed")
	for _, tc := range []struct {
		name      string
		marshal   func(any) ([]byte, error)
		unmarshal func([]byte, any) error
	}{
		{"marshal", func(any) ([]byte, error) { return nil, fail }, json.Unmarshal},
		{"unmarshal", json.Marshal, func([]byte, any) error { return fail }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := mcache.NewByteCache()
				var group singleflight.Group
				var wg sync.WaitGroup
				for range 3 {
					wg.Go(func() {
						got, found, err := cache.GetObjectEx(t.Context(), c, codec.DecoderFunc(tc.unmarshal), codec.EncoderFunc(tc.marshal), "k",
							func(context.Context) (int, error) {
								time.Sleep(time.Second)
								return 42, nil
							}, cache.WithSingleflight(&group))
						if err != nil || !found || got != 42 {
							t.Errorf("GetObjectEx = (%d, %v, %v), want (42, true, nil)", got, found, err)
						}
					})
				}
				wg.Wait()
			})
		})
	}
}

// lateReplyCache delays the reply of the first Get, like a slow network does:
// the value was read before the delay.
type lateReplyCache struct {
	cache.ByteCache
	once sync.Once
}

func (c *lateReplyCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	val, found, err := c.ByteCache.Get(ctx, key)
	c.once.Do(func() { time.Sleep(time.Second) })
	return val, found, err
}

// TestGetExSingleflightUsesValueStoredMeanwhile pins the second read: a caller
// whose miss is outdated by the time it arrives must not build again.
func TestGetExSingleflightUsesValueStoredMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c := &lateReplyCache{ByteCache: mcache.NewByteCache()}
		var group singleflight.Group
		load := func(built string) string {
			got, found, err := cache.GetEx(ctx, c, "k", func(context.Context) ([]byte, error) {
				return []byte(built), nil
			}, cache.WithSingleflight(&group))
			if err != nil || !found {
				t.Errorf("GetEx = (%q, %v, %v)", got, found, err)
			}
			return string(got)
		}

		late := make(chan string)
		go func() { late <- load("second") }()
		synctest.Wait()
		if err := c.Set(ctx, "k", []byte("first")); err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got := <-late; got != "first" {
			t.Fatalf("late caller got %q, want the stored value", got)
		}
	})
}

// secondGetFails fails every Get but the first.
type secondGetFails struct {
	cache.ByteCache
	gets int
}

func (c *secondGetFails) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if c.gets++; c.gets > 1 {
		return nil, false, errors.New("backend down")
	}
	return c.ByteCache.Get(ctx, key)
}

func TestGetExSingleflightBuildsWhenSecondReadFails(t *testing.T) {
	c := &secondGetFails{ByteCache: mcache.NewByteCache()}
	got, found, err := cache.GetEx(t.Context(), c, "k", func(context.Context) ([]byte, error) {
		return []byte("built"), nil
	}, cache.WithSingleflight(&singleflight.Group{}))
	if err != nil || !found || string(got) != "built" {
		t.Fatalf("GetEx = (%q, %v, %v), want the built value", got, found, err)
	}
}

// stuckCache never answers a write, or a read after the first, until ctx ends.
type stuckCache struct {
	cache.ByteCache
	gets int
}

func (c *stuckCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if c.gets++; c.gets > 1 {
		<-ctx.Done()
		return nil, false, ctx.Err()
	}
	return c.ByteCache.Get(ctx, key)
}

func (c *stuckCache) Set(ctx context.Context, _ string, _ []byte) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestGetExSingleflightBoundsCacheCalls pins that a backend that stops
// answering delays a shared build but does not block it for good.
func TestGetExSingleflightBoundsCacheCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		c := &stuckCache{ByteCache: mcache.NewByteCache()}
		got, found, err := cache.GetEx(t.Context(), c, "k", func(context.Context) ([]byte, error) {
			return []byte("built"), nil
		}, cache.WithSingleflight(&singleflight.Group{}))
		if err != nil || !found || string(got) != "built" {
			t.Fatalf("GetEx = (%q, %v, %v), want the built value", got, found, err)
		}
		if elapsed := time.Since(start); elapsed != time.Minute {
			t.Fatalf("GetEx took %v, want 30s for each of the two cache calls", elapsed)
		}
	})
}

// TestGetJsonDecodeErrorReturnsZero pins that a partly decoded value is not
// returned along with the error.
func TestGetJsonDecodeErrorReturnsZero(t *testing.T) {
	type pair struct{ A, B int }
	c := mcache.NewByteCache()
	if err := c.Set(t.Context(), "k", []byte(`{"A":1,"B":"x"}`)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, found, err := cache.GetJson[pair](t.Context(), c, "k")
	if !errors.Is(err, cache.ErrDecode) || found || got != (pair{}) {
		t.Fatalf("GetJson = (%+v, %v, %v), want the zero value and ErrDecode", got, found, err)
	}
}
