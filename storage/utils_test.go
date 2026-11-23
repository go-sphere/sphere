package storage

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-sphere/sphere/storage/storageerr"
)

func TestResolveUploadTTL(t *testing.T) {
	t.Parallel()

	const (
		configTTL  = 10 * time.Minute
		defaultTTL = time.Hour
	)
	tests := []struct {
		name      string
		reqTTL    time.Duration
		configTTL time.Duration
		want      time.Duration
	}{
		{name: "unset request uses config", reqTTL: 0, configTTL: configTTL, want: configTTL},
		{name: "unset request and config use default", reqTTL: 0, configTTL: 0, want: defaultTTL},
		{name: "shorter request is honored", reqTTL: time.Minute, configTTL: configTTL, want: time.Minute},
		// The ceiling is what keeps a client-supplied TTL from widening the window.
		{name: "longer request is clamped to config", reqTTL: 24 * time.Hour, configTTL: configTTL, want: configTTL},
		{name: "longer request is clamped to default", reqTTL: 24 * time.Hour, configTTL: 0, want: defaultTTL},
		{name: "negative request uses ceiling", reqTTL: -time.Minute, configTTL: configTTL, want: configTTL},
		{name: "request equal to ceiling stays", reqTTL: configTTL, configTTL: configTTL, want: configTTL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := ResolveUploadTTL(tt.reqTTL, tt.configTTL, defaultTTL); got != tt.want {
				t.Fatalf("ResolveUploadTTL(%v, %v, %v) = %v, want %v", tt.reqTTL, tt.configTTL, defaultTTL, got, tt.want)
			}
		})
	}
}

// TestInvalidUploadNamesMatchErrFileNameInvalid pins that an invalid
// client-supplied name or directory matches storageerr.ErrFileNameInvalid, so an
// upload authorization built from client input renders as 400 and not as a 500,
// while a bad deployment-configured prefix_dir stays a plain error.
func TestInvalidUploadNamesMatchErrFileNameInvalid(t *testing.T) {
	_, nameErr := BuildUploadFileName("../x.png", UploadNamingStrategyOriginal)
	_, blankErr := BuildUploadFileName("  ", UploadNamingStrategyOriginal)
	_, absErr := JoinUploadKey("", "", "/abs.png")
	_, bizErr := JoinUploadKey("", "../up", "a.png")
	_, bizAbsErr := JoinUploadKey("", "/abs", "a.png")
	for name, err := range map[string]error{"traversal": nameErr, "blank": blankErr, "absolute": absErr, "biz_dir parent": bizErr, "biz_dir absolute": bizAbsErr} {
		if !errors.Is(err, storageerr.ErrFileNameInvalid) {
			t.Errorf("%s: error %v does not match ErrFileNameInvalid", name, err)
		}
	}
	if err := nameErr; err == nil || err.Error() != "invalid file_name" {
		t.Errorf("message = %v, want the original text", err)
	}
	if _, err := JoinUploadKey("../prefix", "", "a.png"); err == nil || errors.Is(err, storageerr.ErrFileNameInvalid) {
		t.Errorf("a bad prefix_dir is configuration, not a client error: %v", err)
	}
	if _, err := BuildUploadFileName("a.png", UploadNamingStrategy("nope")); err == nil || errors.Is(err, storageerr.ErrFileNameInvalid) {
		t.Errorf("an unknown strategy is configuration, not a client error: %v", err)
	}
}

func TestBuildUploadFileName(t *testing.T) {
	t.Run("default strategy is random ext", func(t *testing.T) {
		name1, err := BuildUploadFileName("avatar.png", "")
		if err != nil {
			t.Fatalf("BuildUploadFileName() error = %v", err)
		}
		name2, err := BuildUploadFileName("avatar.png", "")
		if err != nil {
			t.Fatalf("BuildUploadFileName() error = %v", err)
		}
		if !strings.HasSuffix(name1, ".png") || !strings.HasSuffix(name2, ".png") {
			t.Fatalf("unexpected ext: %q, %q", name1, name2)
		}
		if name1 == name2 {
			t.Fatalf("random names should differ, got %q", name1)
		}
	})

	t.Run("hash ext is stable", func(t *testing.T) {
		name1, err := BuildUploadFileName("avatar.png", UploadNamingStrategyHashExt)
		if err != nil {
			t.Fatalf("BuildUploadFileName() error = %v", err)
		}
		name2, err := BuildUploadFileName("avatar.png", UploadNamingStrategyHashExt)
		if err != nil {
			t.Fatalf("BuildUploadFileName() error = %v", err)
		}
		prefixed, err := BuildUploadFileName("user/avatar.png", UploadNamingStrategyHashExt)
		if err != nil {
			t.Fatalf("BuildUploadFileName(prefixed) error = %v", err)
		}
		if name1 != "4a301072dec6b6a49050e5b294cd7983.png" {
			t.Fatalf("hash name = %q, want %q", name1, "4a301072dec6b6a49050e5b294cd7983.png")
		}
		if name1 != name2 {
			t.Fatalf("hash names should match: %q != %q", name1, name2)
		}
		if prefixed != name1 {
			t.Fatalf("prefixed hash name = %q, want base hash %q", prefixed, name1)
		}
	})

	t.Run("original strategy sanitizes basename", func(t *testing.T) {
		name, err := BuildUploadFileName("user/avatar.png", UploadNamingStrategyOriginal)
		if err != nil {
			t.Fatalf("BuildUploadFileName() error = %v", err)
		}
		if name != "avatar.png" {
			t.Fatalf("name = %q, want %q", name, "avatar.png")
		}
	})

	t.Run("reject invalid input", func(t *testing.T) {
		for _, bad := range []string{"", "   ", ".", "..", "dir/", "dir/.", "dir/..", "a/../b.png", "a\x00b.png"} {
			for _, strategy := range []UploadNamingStrategy{UploadNamingStrategyRandomExt, UploadNamingStrategyHashExt, UploadNamingStrategyOriginal} {
				if _, err := BuildUploadFileName(bad, strategy); err == nil {
					t.Errorf("BuildUploadFileName(%q, %q) = nil error, want rejection", bad, strategy)
				}
			}
		}
		_, err := BuildUploadFileName("avatar.png", UploadNamingStrategy("bad"))
		if err == nil {
			t.Fatal("expected error for unsupported strategy, got nil")
		}
	})

	t.Run("trims whitespace around file name", func(t *testing.T) {
		got, err := BuildUploadFileName("  avatar.png  ", UploadNamingStrategyOriginal)
		if err != nil {
			t.Fatalf("BuildUploadFileName() error = %v", err)
		}
		if got != "avatar.png" {
			t.Fatalf("got = %q, want %q", got, "avatar.png")
		}
		hashed, err := BuildUploadFileName("  avatar.png  ", UploadNamingStrategyHashExt)
		if err != nil {
			t.Fatalf("BuildUploadFileName(hash) error = %v", err)
		}
		if hashed != "4a301072dec6b6a49050e5b294cd7983.png" {
			t.Fatalf("hashed = %q, want trimmed hash", hashed)
		}
	})
}

func TestNormalizeKey(t *testing.T) {
	if _, err := NormalizeKey("a\x00b.txt"); err == nil {
		t.Fatal("expected error for key with NUL byte")
	}
	if _, err := NormalizeKey("  / "); err != nil {
		t.Fatalf("unexpected error for whitespace path segment: %v", err)
	}
}

func TestJoinUploadKey(t *testing.T) {
	key, err := JoinUploadKey("/prefix", "users", "a.png")
	if err != nil {
		t.Fatalf("JoinUploadKey() error = %v", err)
	}
	if key != "prefix/users/a.png" {
		t.Fatalf("key = %q, want %q", key, "prefix/users/a.png")
	}

	key, err = JoinUploadKey("", "users", "a.png")
	if err != nil {
		t.Fatalf("JoinUploadKey() error = %v", err)
	}
	if key != "users/a.png" {
		t.Fatalf("key = %q, want %q", key, "users/a.png")
	}

	_, err = JoinUploadKey("prefix", "/users", "a.png")
	if err == nil {
		t.Fatal("expected error for absolute biz dir, got nil")
	}

	_, err = JoinUploadKey("prefix", "../users", "a.png")
	if err == nil {
		t.Fatal("expected error for parent biz dir, got nil")
	}

	_, err = JoinUploadKey("prefix", "a/../../users", "a.png")
	if err == nil {
		t.Fatal("expected error for traversal biz dir, got nil")
	}

	_, err = JoinUploadKey("prefix", "a/../users", "a.png")
	if err == nil {
		t.Fatal("expected error for cleaned-away dotdot in biz dir, got nil")
	}

	_, err = JoinUploadKey("prefix/../escape", "users", "a.png")
	if err == nil {
		t.Fatal("expected error for cleaned-away dotdot in prefix dir, got nil")
	}

	_, err = JoinUploadKey("prefix", "users", "a/../b.png")
	if err == nil {
		t.Fatal("expected error for cleaned-away dotdot in file name, got nil")
	}

	_, err = JoinUploadKey("prefix", "users", "dir/.")
	if err == nil {
		t.Fatal("expected error for trailing dot segment in file name, got nil")
	}
}
