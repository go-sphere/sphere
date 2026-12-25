package urlhandler

import (
	"errors"
	"net/url"
	"testing"
)

func TestNewHandler(t *testing.T) {
	tests := []struct {
		name      string
		publicURL string
		wantErr   bool
		wantBase  string
		wantHost  string
		wantPath  string
	}{
		{
			name:      "valid HTTP URL",
			publicURL: "http://localhost:8080",
			wantErr:   false,
			wantBase:  "http://localhost:8080",
			wantHost:  "localhost:8080",
			wantPath:  "",
		},
		{
			name:      "valid HTTPS URL",
			publicURL: "https://cdn.example.com",
			wantErr:   false,
			wantBase:  "https://cdn.example.com",
			wantHost:  "cdn.example.com",
			wantPath:  "",
		},
		{
			name:      "URL with trailing slash",
			publicURL: "http://localhost:8080/",
			wantErr:   false,
			wantBase:  "http://localhost:8080",
			wantHost:  "localhost:8080",
			wantPath:  "",
		},
		{
			name:      "URL with multiple trailing slashes",
			publicURL: "http://localhost:8080///",
			wantErr:   false,
			wantBase:  "http://localhost:8080",
			wantHost:  "localhost:8080",
			wantPath:  "",
		},
		{
			name:      "URL with base path",
			publicURL: "http://localhost:8080/storage",
			wantErr:   false,
			wantBase:  "http://localhost:8080/storage",
			wantHost:  "localhost:8080",
			wantPath:  "storage",
		},
		{
			name:      "invalid URL",
			publicURL: "://invalid",
			wantErr:   true,
		},
		{name: "empty base", publicURL: "", wantErr: true},
		{name: "path base", publicURL: "/files/", wantBase: "/files", wantPath: "files"},
		{name: "root path base", publicURL: "/", wantBase: "", wantPath: ""},
		{name: "path base with query", publicURL: "/files?v=1", wantErr: true},
		{name: "relative path base", publicURL: "files", wantErr: true},
		{name: "protocol-relative base", publicURL: "//cdn.example.com/assets", wantErr: true},
		{name: "base without scheme", publicURL: "cdn.example.com/assets", wantErr: true},
		{name: "non-http scheme", publicURL: "ftp://cdn.example.com/assets", wantErr: true},
		{name: "http scheme without host", publicURL: "https:///assets", wantErr: true},
		{name: "base with query", publicURL: "https://cdn.example.com/assets?v=1", wantErr: true},
		{name: "base with fragment", publicURL: "https://cdn.example.com/assets#top", wantErr: true},
		{
			name:      "canonicalizes dot segments in base path",
			publicURL: "https://cdn.example.com/assets/./v1/",
			wantErr:   false,
			wantBase:  "https://cdn.example.com/assets/v1",
			wantHost:  "cdn.example.com",
			wantPath:  "assets/v1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, err := NewHandler(tt.publicURL)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewHandler() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if handler.publicURLBase != tt.wantBase {
					t.Errorf("publicURLBase = %v, want %v", handler.publicURLBase, tt.wantBase)
				}
				if handler.publicURL.Host != tt.wantHost {
					t.Errorf("publicURL.Host = %v, want %v", handler.publicURL.Host, tt.wantHost)
				}
				if handler.basePath != tt.wantPath {
					t.Errorf("basePath = %v, want %v", handler.basePath, tt.wantPath)
				}
			}
		})
	}
}

func TestHandler_GenerateURL(t *testing.T) {
	handler, err := NewHandler("http://localhost:8080")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		key  string
		want string
	}{
		{
			name: "simple key",
			key:  "test.jpg",
			want: "http://localhost:8080/test.jpg",
		},
		{
			name: "key with path",
			key:  "images/test.jpg",
			want: "http://localhost:8080/images/test.jpg",
		},
		{
			name: "key with leading slash",
			key:  "/test.jpg",
			want: "http://localhost:8080/test.jpg",
		},
		{
			name: "empty key",
			key:  "",
			want: "",
		},
		{
			name: "slash-only key",
			key:  "///",
			want: "",
		},
		{
			name: "key is already full URL",
			key:  "http://other.com/test.jpg",
			want: "http://other.com/test.jpg",
		},
		{
			name: "key is HTTPS URL",
			key:  "https://other.com/test.jpg",
			want: "https://other.com/test.jpg",
		},
		{
			name: "dotdot key is refused instead of folding outside the base",
			key:  "../secret.png",
			want: "",
		},
		{
			name: "dotdot nested key is refused",
			key:  "images/../../secret.png",
			want: "",
		},
		{
			name: "dot key is refused",
			key:  ".",
			want: "",
		},
		// Keys are put in the normalized form the drivers store them under, so
		// the URL of "images/./a.png" is the URL of "images/a.png".
		{
			name: "dot segment is normalized",
			key:  "images/./a.png",
			want: "http://localhost:8080/images/a.png",
		},
		{
			name: "repeated separators are normalized",
			key:  "images//a.png",
			want: "http://localhost:8080/images/a.png",
		},
		{
			name: "dotdot segment is refused",
			key:  "images/../a.png",
			want: "",
		},
		{
			name: "nul byte key is refused",
			key:  "images/a\x00.png",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := handler.GenerateURL(tt.key)
			if got != tt.want {
				t.Errorf("GenerateURL() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandler_GenerateURLIgnoreQueryParams(t *testing.T) {
	handler, err := NewHandler("http://localhost:8080")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("append query to relative key", func(t *testing.T) {
		got := handler.GenerateURL("images/test.jpg", nil)
		want := "http://localhost:8080/images/test.jpg"
		if got != want {
			t.Errorf("GenerateURL() = %v, want %v", got, want)
		}
	})

	t.Run("keep full url query unchanged", func(t *testing.T) {
		got := handler.GenerateURL("https://cdn.example.com/a.jpg?x=1", nil)
		want := "https://cdn.example.com/a.jpg?x=1"
		if got != want {
			t.Errorf("GenerateURL() = %v, want %v", got, want)
		}
	})
}

func TestHandler_GenerateURLs(t *testing.T) {
	handler, err := NewHandler("http://localhost:8080")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		keys []string
		want []string
	}{
		{
			name: "multiple keys",
			keys: []string{"test1.jpg", "test2.jpg", "images/test3.jpg"},
			want: []string{
				"http://localhost:8080/test1.jpg",
				"http://localhost:8080/test2.jpg",
				"http://localhost:8080/images/test3.jpg",
			},
		},
		{
			name: "empty array",
			keys: []string{},
			want: []string{},
		},
		{
			name: "contains empty string",
			keys: []string{"test.jpg", "", "other.jpg"},
			want: []string{"http://localhost:8080/test.jpg", "", "http://localhost:8080/other.jpg"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := handler.GenerateURLs(tt.keys)
			if len(got) != len(tt.want) {
				t.Errorf("GenerateURLs() length = %v, want %v", len(got), len(tt.want))
				return
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("GenerateURLs()[%d] = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestHandler_GenerateURLsIgnoreQueryParams(t *testing.T) {
	handler, err := NewHandler("http://localhost:8080")
	if err != nil {
		t.Fatal(err)
	}

	got := handler.GenerateURLs([]string{"a.jpg", "b.jpg"}, nil)
	want := []string{
		"http://localhost:8080/a.jpg",
		"http://localhost:8080/b.jpg",
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("GenerateURLs()[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestHandler_ExtractKeyFromURLWithMode(t *testing.T) {
	tests := []struct {
		name      string
		publicURL string
		uri       string
		strict    bool
		want      string
		wantErr   bool
	}{
		{
			name:      "full URL - strict mode",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/test.jpg",
			strict:    true,
			want:      "test.jpg",
			wantErr:   false,
		},
		{
			name:      "URL with query params - strict mode",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/test.jpg?width=100&height=200",
			strict:    true,
			want:      "test.jpg",
			wantErr:   false,
		},
		{
			name:      "URL with fragment - strict mode",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/test.jpg#section",
			strict:    true,
			want:      "test.jpg",
			wantErr:   false,
		},
		{
			name:      "URL with path - strict mode",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/images/test.jpg",
			strict:    true,
			want:      "images/test.jpg",
			wantErr:   false,
		},
		{
			name:      "wrong host - strict mode",
			publicURL: "http://localhost:8080",
			uri:       "http://other.com/test.jpg",
			strict:    true,
			want:      "",
			wantErr:   true,
		},
		{
			name:      "wrong host - non-strict mode",
			publicURL: "http://localhost:8080",
			uri:       "http://other.com/test.jpg",
			strict:    false,
			want:      "test.jpg",
			wantErr:   false,
		},
		{
			name:      "relative path",
			publicURL: "http://localhost:8080",
			uri:       "test.jpg",
			strict:    true,
			want:      "test.jpg",
			wantErr:   false,
		},
		{
			name:      "relative path with leading slash",
			publicURL: "http://localhost:8080",
			uri:       "/test.jpg",
			strict:    true,
			want:      "test.jpg",
			wantErr:   false,
		},
		{
			name:      "empty string",
			publicURL: "http://localhost:8080",
			uri:       "",
			strict:    true,
			want:      "",
			wantErr:   false,
		},
		{
			name:      "slashes only",
			publicURL: "http://localhost:8080",
			uri:       "///",
			strict:    true,
			want:      "",
			wantErr:   false,
		},
		{
			name:      "full URL with trailing slashes only",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080///",
			strict:    true,
			want:      "",
			wantErr:   false,
		},
		{
			name:      "full URL with repeated slashes after base path",
			publicURL: "http://localhost:8080/storage",
			uri:       "http://localhost:8080/storage///a.txt",
			strict:    true,
			want:      "a.txt",
			wantErr:   false,
		},
		{
			name:      "invalid URL",
			publicURL: "http://localhost:8080",
			uri:       "http://[invalid",
			strict:    false,
			want:      "",
			wantErr:   true,
		},
		{
			name:      "default port allowed in strict mode",
			publicURL: "https://cdn.example.com/static",
			uri:       "https://cdn.example.com:443/static/image.jpg",
			strict:    true,
			want:      "image.jpg",
			wantErr:   false,
		},
		{
			name:      "mismatched base path in strict mode",
			publicURL: "https://cdn.example.com/static",
			uri:       "https://cdn.example.com/staticx/image.jpg",
			strict:    true,
			want:      "",
			wantErr:   true,
		},
		{
			name:      "mismatched base path in non-strict mode",
			publicURL: "https://cdn.example.com/static",
			uri:       "https://cdn.example.com/staticx/image.jpg",
			strict:    false,
			want:      "staticx/image.jpg",
			wantErr:   false,
		},
		{
			name:      "encoded path is unescaped",
			publicURL: "https://cdn.example.com/static",
			uri:       "https://cdn.example.com/static/images%2Fphoto.jpg",
			strict:    true,
			want:      "images/photo.jpg",
			wantErr:   false,
		},
		{
			name:      "dotdot segment rejected in strict mode",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/../secret.png",
			strict:    true,
			want:      "",
			wantErr:   true,
		},
		{
			name:      "encoded dotdot segment rejected",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/%2e%2e/secret.png",
			strict:    true,
			want:      "",
			wantErr:   true,
		},
		{
			name:      "dotdot segment under base path rejected",
			publicURL: "https://cdn.example.com/static",
			uri:       "https://cdn.example.com/static/../secret.png",
			strict:    true,
			want:      "",
			wantErr:   true,
		},
		{
			name:      "http scheme with explicit default port",
			publicURL: "http://localhost",
			uri:       "http://localhost:80/test.png",
			strict:    true,
			want:      "test.png",
			wantErr:   false,
		},
		{
			name:      "same host with another HTTP scheme",
			publicURL: "https://localhost:8080",
			uri:       "http://localhost:8080/test.jpg",
			strict:    true,
			want:      "test.jpg",
			wantErr:   false,
		},
		// The extracted key equals what UploadFile returned for the object.
		{
			name:      "dot segment is normalized",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/./test.png",
			strict:    true,
			want:      "test.png",
		},
		{
			name:      "repeated separators and trailing slash are normalized",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/a//b/",
			strict:    true,
			want:      "a/b",
		},
		{
			name:      "key without a URL is normalized",
			publicURL: "http://localhost:8080",
			uri:       "/a//b/",
			want:      "a/b",
		},
		{
			name:      "encoded NUL byte rejected",
			publicURL: "http://localhost:8080",
			uri:       "http://localhost:8080/a%00b.png",
			strict:    true,
			want:      "",
			wantErr:   true,
		},
		{
			name:      "mismatched explicit default port for https rejected",
			publicURL: "https://cdn.example.com",
			uri:       "https://cdn.example.com:80/test.png",
			strict:    true,
			want:      "",
			wantErr:   true,
		},
		{
			name:      "cross-scheme default port accepted via each scheme",
			publicURL: "http://cdn.example.com",
			uri:       "https://cdn.example.com:443/test.png",
			strict:    true,
			want:      "test.png",
			wantErr:   false,
		},
		{
			name:      "ftp scheme rejected in non-strict mode",
			publicURL: "https://cdn.example.com",
			uri:       "ftp://cdn.example.com/a.jpg",
			strict:    false,
			wantErr:   true,
		},
		{
			name:      "file scheme rejected in strict mode",
			publicURL: "https://cdn.example.com",
			uri:       "file:///etc/passwd",
			strict:    true,
			wantErr:   true,
		},
		{
			name:      "s3 scheme rejected in non-strict mode",
			publicURL: "https://cdn.example.com",
			uri:       "s3://bucket/a.jpg",
			strict:    false,
			wantErr:   true,
		},
		{
			name:      "protocol-relative URL rejected in strict mode",
			publicURL: "https://cdn.example.com",
			uri:       "//evil.com/a.jpg",
			strict:    true,
			wantErr:   true,
		},
		{
			name:      "protocol-relative URL rejected in non-strict mode",
			publicURL: "https://cdn.example.com",
			uri:       "//evil.com/a.jpg",
			strict:    false,
			wantErr:   true,
		},
		{
			name:      "http URL with empty host rejected in non-strict mode",
			publicURL: "https://cdn.example.com",
			uri:       "https:///a.jpg",
			strict:    false,
			wantErr:   true,
		},
		{
			name:      "relative key with colon allowed",
			publicURL: "https://cdn.example.com",
			uri:       "user:1/a.jpg",
			strict:    true,
			want:      "user:1/a.jpg",
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, err := NewHandler(tt.publicURL)
			if err != nil {
				t.Fatalf("NewHandler() error = %v", err)
			}

			got, err := handler.ExtractKeyFromURLWithMode(tt.uri, tt.strict)
			if (err != nil) != tt.wantErr {
				t.Errorf("ExtractKeyFromURLWithMode() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("ExtractKeyFromURLWithMode() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandler_ExtractKeyFromURL(t *testing.T) {
	handler, err := NewHandler("http://localhost:8080")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		uri  string
		want string
	}{
		{
			name: "normal URL",
			uri:  "http://localhost:8080/test.jpg",
			want: "test.jpg",
		},
		{
			name: "URL with query params",
			uri:  "http://localhost:8080/test.jpg?width=100",
			want: "test.jpg",
		},
		{
			name: "wrong host (should return empty)",
			uri:  "http://other.com/test.jpg",
			want: "",
		},
		{
			name: "relative path",
			uri:  "test.jpg",
			want: "test.jpg",
		},
		{
			name: "empty string",
			uri:  "",
			want: "",
		},
		{
			name: "invalid URL (should return empty)",
			uri:  "http://[invalid",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := handler.ExtractKeyFromURL(tt.uri)
			if got != tt.want {
				t.Errorf("ExtractKeyFromURL() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasHttpScheme(t *testing.T) {
	tests := []struct {
		name string
		uri  string
		want bool
	}{
		{
			name: "HTTP scheme",
			uri:  "http://example.com",
			want: true,
		},
		{
			name: "HTTPS scheme",
			uri:  "https://example.com",
			want: true,
		},
		{
			name: "uppercase scheme",
			uri:  "HTTPS://example.com",
			want: true,
		},
		{
			name: "relative path",
			uri:  "test.jpg",
			want: false,
		},
		{
			name: "absolute path",
			uri:  "/test.jpg",
			want: false,
		},
		{
			name: "FTP scheme",
			uri:  "ftp://example.com",
			want: false,
		},
		{
			name: "empty string",
			uri:  "",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hasHttpScheme(tt.uri)
			if got != tt.want {
				t.Errorf("hasHttpScheme() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSameHost(t *testing.T) {
	tests := []struct {
		name     string
		baseURL  string
		target   string
		wantSame bool
	}{
		{
			name:     "identical host without ports",
			baseURL:  "https://cdn.example.com",
			target:   "https://cdn.example.com/image.jpg",
			wantSame: true,
		},
		{
			name:     "identical host with explicit default port",
			baseURL:  "https://cdn.example.com",
			target:   "https://cdn.example.com:443/image.jpg",
			wantSame: true,
		},
		{
			name:     "base without port matches http default port",
			baseURL:  "http://localhost",
			target:   "http://localhost:80/image.jpg",
			wantSame: true,
		},
		{
			name:     "base with port requires explicit match",
			baseURL:  "http://localhost:8080",
			target:   "http://localhost:8080/image.jpg",
			wantSame: true,
		},
		{
			name:     "base with port does not match missing port",
			baseURL:  "http://localhost:8080",
			target:   "http://localhost/image.jpg",
			wantSame: false,
		},
		{
			name:     "different host",
			baseURL:  "https://cdn.example.com",
			target:   "https://other.example.com/image.jpg",
			wantSame: false,
		},
		{
			name:     "different port value",
			baseURL:  "https://cdn.example.com:8443",
			target:   "https://cdn.example.com:443/image.jpg",
			wantSame: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, err := NewHandler(tt.baseURL)
			if err != nil {
				t.Fatalf("NewHandler() error = %v", err)
			}
			targetURL, err := url.Parse(tt.target)
			if err != nil {
				t.Fatalf("url.Parse() error = %v", err)
			}

			got := sameHost(targetURL, handler.publicURL)
			if got != tt.wantSame {
				t.Errorf("sameHost() = %v, want %v", got, tt.wantSame)
			}
		})
	}
}

func TestHandler_WithBasePathURL(t *testing.T) {
	// Test URL handling with base path
	handler, err := NewHandler("http://localhost:8080/storage")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("generated URL should include base path", func(t *testing.T) {
		got := handler.GenerateURL("test.jpg")
		want := "http://localhost:8080/storage/test.jpg"
		if got != want {
			t.Errorf("GenerateURL() = %v, want %v", got, want)
		}
	})

	t.Run("extract key should handle base path correctly", func(t *testing.T) {
		got, err := handler.ExtractKeyFromURLWithMode("http://localhost:8080/storage/test.jpg", true)
		if err != nil {
			t.Fatal(err)
		}
		want := "test.jpg"
		if got != want {
			t.Errorf("ExtractKeyFromURLWithMode() = %v, want %v", got, want)
		}
	})
}

// TestHandler_PathBase covers files served from the page's own origin: URLs have
// no host, and must still map back to the key they were made from.
func TestHandler_PathBase(t *testing.T) {
	for _, base := range []string{"/f", "/"} {
		h, err := NewHandler(base)
		if err != nil {
			t.Fatalf("NewHandler(%q): %v", base, err)
		}
		// "f/a.png" and "f" look like the base, but have no leading slash.
		for _, key := range []string{"a.png", "dir/100% done?#.png", "f/a.png", "f"} {
			u := h.GenerateURL(key)
			for _, uri := range []string{u, u + "?v=1", key} {
				if got, err := h.ExtractKeyFromURLWithMode(uri, true); err != nil || got != key {
					t.Errorf("base %q: ExtractKeyFromURLWithMode(%q) = %q, %v; want %q", base, uri, got, err, key)
				}
			}
		}
		for _, strict := range []bool{true, false} {
			if _, err := h.ExtractKeyFromURLWithMode(h.GenerateURL("a")+"/%2e%2e/b", strict); !errors.Is(err, ErrInvalidKeyPath) {
				t.Errorf("base %q: dotdot error = %v, want ErrInvalidKeyPath", base, err)
			}
		}
		if _, err := h.ExtractKeyFromURLWithMode("https://other.example.com/f/a.png", true); !errors.Is(err, ErrHostVerificationFailed) {
			t.Errorf("base %q: foreign host error = %v, want ErrHostVerificationFailed", base, err)
		}
	}

	h, err := NewHandler("/f")
	if err != nil {
		t.Fatal(err)
	}
	if got := h.GenerateURL("a.png"); got != "/f/a.png" {
		t.Errorf("GenerateURL = %q, want /f/a.png", got)
	}
	if got, err := h.ExtractKeyFromURLWithMode("/f", true); err != nil || got != "" {
		t.Errorf("the base itself = %q, %v; want an empty key", got, err)
	}
	if got := h.ExtractKeyFromURL("/other/a.png"); got != "other/a.png" {
		t.Errorf("key with a leading slash = %q, want other/a.png", got)
	}
}

// TestHandler_GenerateURLEscapesReservedCharacters pins that keys carrying
// "%" and other reserved characters produce a URL that ExtractKeyFromURL maps
// back to the same key. url.JoinPath alone decoded "%41" to "A" and rejected
// "100% done.png".
func TestHandler_GenerateURLEscapesReservedCharacters(t *testing.T) {
	h, err := NewHandler("https://cdn.example.com/assets")
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	for _, key := range []string{"a%41.png", "dir/100% done.png", "q?x#y.png", "a b/c+d.png"} {
		u := h.GenerateURL(key)
		if u == "" {
			t.Fatalf("GenerateURL(%q) = \"\"", key)
		}
		if got := h.ExtractKeyFromURL(u); got != key {
			t.Errorf("ExtractKeyFromURL(GenerateURL(%q)) = %q (url %q)", key, got, u)
		}
	}
}
