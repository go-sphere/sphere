package redis

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-sphere/sphere/internal/redistest"
	redisv9 "github.com/redis/go-redis/v9"
)

func newTestCache(t *testing.T) *ByteCache {
	t.Helper()
	c := NewByteCache(redistest.NewTestRedisClient(t))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestCloseOwnership pins the two ownership modes: an injected client survives
// Close (it may be shared with an mq driver), while a client built by this
// package is closed with the cache.
func TestCloseOwnership(t *testing.T) {
	t.Run("injected client stays open", func(t *testing.T) {
		client := redistest.NewTestRedisClient(t)
		c := NewByteCache(client)
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := client.Ping(context.Background()).Err(); err != nil {
			t.Fatalf("injected client was closed by cache.Close: %v", err)
		}
	})

	t.Run("owned client is closed", func(t *testing.T) {
		server := miniredis.RunT(t)
		c := NewByteCacheWithOptions(&redisv9.Options{Addr: server.Addr()})
		if err := c.Set(context.Background(), "key", []byte("value")); err != nil {
			t.Fatalf("Set: %v", err)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := c.client.Ping(context.Background()).Err(); err == nil {
			t.Fatal("owned client should be closed after cache.Close")
		}
	})
}

// TestCloseIsIdempotent pins that closing an owned cache twice is not an
// error, as for the other drivers: a shutdown that retries Close must not
// report a failure for a cache that is already closed.
func TestCloseIsIdempotent(t *testing.T) {
	mr := miniredis.RunT(t)
	c := NewByteCacheWithOptions(&redisv9.Options{Addr: mr.Addr()})
	for i := range 2 {
		if err := c.Close(); err != nil {
			t.Fatalf("Close #%d = %v, want nil", i+1, err)
		}
	}
}

func TestKeys(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)

	if err := c.MultiSet(ctx, map[string][]byte{
		"a:1": []byte("1"),
		"a:2": []byte("2"),
		"b:1": []byte("3"),
	}); err != nil {
		t.Fatalf("MultiSet: %v", err)
	}

	got, err := c.Keys(ctx, "a:")
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	slices.Sort(got)
	want := []string{"a:1", "a:2"}
	if !slices.Equal(got, want) {
		t.Fatalf("Keys mismatch: got=%v want=%v", got, want)
	}
}

func TestKeysGlobEscaping(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)

	if err := c.MultiSet(ctx, map[string][]byte{
		"weird*ns:1": []byte("1"),
		"weird*ns:2": []byte("2"),
		"weirdXns:3": []byte("3"),
	}); err != nil {
		t.Fatalf("MultiSet: %v", err)
	}

	got, err := c.Keys(ctx, "weird*ns:")
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	slices.Sort(got)
	want := []string{"weird*ns:1", "weird*ns:2"}
	if !slices.Equal(got, want) {
		t.Fatalf("Keys mismatch: got=%v want=%v (weirdXns:3 must not match)", got, want)
	}
}

func TestEscapeGlob(t *testing.T) {
	cases := map[string]string{
		"":            "",
		"plain":       "plain",
		"a*b":         `a\*b`,
		"a?b":         `a\?b`,
		"a[bc]":       `a\[bc\]`,
		`a\b`:         `a\\b`,
		"users:":      "users:",
		"weird*ns":    `weird\*ns`,
		"\xff*a?\xfe": "\xff\\*a\\?\xfe",
	}
	for in, want := range cases {
		if got := escapeGlob(in); got != want {
			t.Errorf("escapeGlob(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFlushDBOnlyClearsSelectedDatabase(t *testing.T) {
	ctx := context.Background()
	mini := miniredis.RunT(t)
	db0 := redisv9.NewClient(&redisv9.Options{Addr: mini.Addr(), DB: 0})
	db1 := redisv9.NewClient(&redisv9.Options{Addr: mini.Addr(), DB: 1})
	t.Cleanup(func() {
		_ = db0.Close()
		_ = db1.Close()
	})

	c := NewByteCache(db0)
	if err := c.Set(ctx, "cache-key", []byte("cache-value")); err != nil {
		t.Fatalf("Set DB 0: %v", err)
	}
	if err := db1.Set(ctx, "shared-key", "must-survive", 0).Err(); err != nil {
		t.Fatalf("Set DB 1: %v", err)
	}

	if err := c.FlushDB(ctx); err != nil {
		t.Fatalf("FlushDB: %v", err)
	}
	if exists, err := c.Exists(ctx, "cache-key"); err != nil || exists {
		t.Fatalf("DB 0 key after FlushDB: exists=%v err=%v", exists, err)
	}
	if got, err := db1.Get(ctx, "shared-key").Result(); err != nil || got != "must-survive" {
		t.Fatalf("DB 1 key was modified: value=%q err=%v", got, err)
	}
}

func TestSubMillisecondTTLRoundsUpToOneMillisecond(t *testing.T) {
	ctx := t.Context()
	mini := miniredis.RunT(t)
	client := redisv9.NewClient(&redisv9.Options{Addr: mini.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	c := NewByteCache(client)
	if err := c.SetWithTTL(ctx, "subms", []byte("v"), 500*time.Microsecond); err != nil {
		t.Fatalf("SetWithTTL(500us): %v", err)
	}
	if ttl := mini.TTL("subms"); ttl != time.Millisecond {
		t.Fatalf("miniredis TTL = %v, want 1ms (must not round down to permanent or expired)", ttl)
	}
}
