package fileserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sphere/httpx/httpxmock"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/cache/mcache"
	"github.com/go-sphere/sphere/cache/memory"
	"github.com/go-sphere/sphere/storage"
	"github.com/go-sphere/sphere/storage/storageerr"
)

type noopStorage struct{}

func (noopStorage) UploadFile(ctx context.Context, file io.Reader, key string) (string, error) {
	return key, nil
}

func (noopStorage) UploadLocalFile(ctx context.Context, file string, key string) (string, error) {
	return key, nil
}

func (noopStorage) IsFileExists(ctx context.Context, key string) (bool, error) {
	return false, nil
}

func (noopStorage) DownloadFile(ctx context.Context, key string) (storage.DownloadResult, error) {
	return storage.DownloadResult{
		Reader: io.NopCloser(strings.NewReader("")),
		MIME:   "application/octet-stream",
		Size:   0,
	}, nil
}

func (noopStorage) DeleteFile(ctx context.Context, key string) error {
	return nil
}

func (noopStorage) MoveFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	return nil
}

func (noopStorage) CopyFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	return nil
}

func TestNewCDNAdapter_ValidateDependencies(t *testing.T) {
	newCache := func(t *testing.T) cache.ByteCache {
		t.Helper()
		c := memory.NewByteCache()
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	t.Run("empty config", func(t *testing.T) {
		_, err := NewCDNAdapter(Config{}, newCache(t), noopStorage{})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("nil cache", func(t *testing.T) {
		_, err := NewCDNAdapter(Config{
			PutBase: "https://example.com",
			GetBase: "https://example.com",
		}, nil, noopStorage{})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		var typedNil *mcache.Map[string, []byte]
		_, err = NewCDNAdapter(Config{
			PutBase: "https://example.com",
			GetBase: "https://example.com",
		}, typedNil, noopStorage{}, WithOwnedCache())
		if err == nil {
			t.Fatal("expected error for typed-nil cache, got nil")
		}
	})

	t.Run("nil store", func(t *testing.T) {
		_, err := NewCDNAdapter(Config{
			PutBase: "https://example.com",
			GetBase: "https://example.com",
		}, newCache(t), nil)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		var typedNilStore *FileServer
		_, err = NewCDNAdapter(Config{
			PutBase: "https://example.com",
			GetBase: "https://example.com",
		}, newCache(t), typedNilStore)
		if err == nil {
			t.Fatal("expected error for typed-nil store, got nil")
		}
	})

	t.Run("empty put base", func(t *testing.T) {
		_, err := NewCDNAdapter(Config{GetBase: "https://example.com"}, newCache(t), noopStorage{})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("empty get base", func(t *testing.T) {
		_, err := NewCDNAdapter(Config{PutBase: "https://example.com"}, newCache(t), noopStorage{})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("relative get base", func(t *testing.T) {
		_, err := NewCDNAdapter(Config{PutBase: "https://example.com", GetBase: "files"}, newCache(t), noopStorage{})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	for _, base := range []string{"files", "//example.com/files", "ftp://example.com", "://bad", "https://example.com/up?a=b"} {
		t.Run("invalid put base "+base, func(t *testing.T) {
			_, err := NewCDNAdapter(Config{PutBase: base, GetBase: "https://example.com"}, newCache(t), noopStorage{})
			if err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}

	t.Run("owned cache closed on error", func(t *testing.T) {
		c := memory.NewByteCache()
		_, err := NewCDNAdapter(Config{PutBase: "https://example.com", GetBase: "files"}, c, noopStorage{}, nil, WithOwnedCache())
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if err := c.Set(context.Background(), "k", []byte("v")); !errors.Is(err, cache.ErrClosed) {
			t.Fatalf("cache.Set after failed NewCDNAdapter = %v, want cache.ErrClosed", err)
		}
	})

	t.Run("nil option ignored and negative key ttl normalized", func(t *testing.T) {
		c := newCache(t)
		adapter, err := NewCDNAdapter(Config{
			PutBase: "https://example.com/put",
			GetBase: "https://example.com/get",
			KeyTTL:  -time.Second,
		}, c, noopStorage{}, nil)
		if err != nil {
			t.Fatalf("NewCDNAdapter: %v", err)
		}
		if adapter.config.KeyTTL != defaultKeyTTL {
			t.Fatalf("KeyTTL = %v, want %v", adapter.config.KeyTTL, defaultKeyTTL)
		}
	})
}

func TestFileServerCloseOwnsCacheOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	newAdapter := func(t *testing.T, c cache.ByteCache, opts ...Option) *FileServer {
		t.Helper()
		a, err := NewCDNAdapter(Config{
			PutBase: "https://example.com/put",
			GetBase: "https://example.com",
		}, c, noopStorage{}, opts...)
		if err != nil {
			t.Fatalf("NewCDNAdapter: %v", err)
		}
		return a
	}

	t.Run("owned cache is closed", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		c := memory.NewByteCache()
		adapter := newAdapter(t, c, WithOwnedCache())

		// Repeated and concurrent Close calls must all succeed: a task's Stop
		// can run more than once, and tasktest exercises concurrent Stops.
		const closers = 8
		errs := make(chan error, closers)
		var wg sync.WaitGroup
		wg.Add(closers)
		for range closers {
			go func() {
				defer wg.Done()
				errs <- adapter.Close()
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("Close() = %v, want nil", err)
			}
		}

		if err := c.Set(ctx, "token", []byte("key")); !errors.Is(err, cache.ErrClosed) {
			t.Fatalf("cache.Set after Close = %v, want cache.ErrClosed", err)
		}
		if err := adapter.Close(); err != nil {
			t.Fatalf("Close() after Close = %v, want nil", err)
		}
	})

	t.Run("injected cache is left alone", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		c := memory.NewByteCache()
		defer func() { _ = c.Close() }()
		adapter := newAdapter(t, c)

		if err := adapter.Close(); err != nil {
			t.Fatalf("Close() = %v, want nil", err)
		}
		if err := c.Set(ctx, "token", []byte("key")); err != nil {
			t.Fatalf("cache.Set = %v, want nil: the caller still owns the cache", err)
		}
	})
}

// TestUploadSuccessEnvelopeHasSuccessTrue pins that the default upload success
// writer reports the envelope's Success field as true. DataResponse.Success
// serializes without omitempty, so forgetting to set it made every successful
// upload come back as success:false.
func TestUploadSuccessEnvelopeHasSuccessTrue(t *testing.T) {
	ctx := httpxmock.New(nil)
	if err := defaultUploadSuccessWithData(ctx, "abc", "https://example.com/abc"); err != nil {
		t.Fatalf("defaultUploadSuccessWithData: %v", err)
	}
	body := ctx.Body()
	var resp struct {
		Success bool         `json:"success"`
		Data    UploadResult `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("unmarshal body %q: %v", body, err)
	}
	if !resp.Success {
		t.Fatalf("success = false, want true (body %s)", body)
	}
	if resp.Data.Key != "abc" || resp.Data.URL != "https://example.com/abc" {
		t.Fatalf("data = %+v, want key=abc url=https://example.com/abc", resp.Data)
	}
}

func TestGenerateUploadAuth_RejectEmptyFileName(t *testing.T) {
	c := memory.NewByteCache()
	t.Cleanup(func() { _ = c.Close() })
	server, err := NewCDNAdapter(
		Config{
			PutBase: "https://example.com",
			GetBase: "https://example.com",
		},
		c,
		noopStorage{},
	)
	if err != nil {
		t.Fatalf("NewCDNAdapter() error = %v", err)
	}

	_, err = server.GenerateUploadAuth(context.Background(), storage.UploadAuthRequest{
		FileName: "",
		Dir:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestGenerateUploadAuth_UsesSeparatedPutAndGetBase(t *testing.T) {
	c := memory.NewByteCache()
	t.Cleanup(func() { _ = c.Close() })
	server, err := NewCDNAdapter(
		Config{
			PutBase:      "https://upload.example.com",
			GetBase:      "https://cdn.example.com",
			Dir:          "base",
			UploadNaming: storage.UploadNamingStrategyOriginal,
		},
		c,
		noopStorage{},
	)
	if err != nil {
		t.Fatalf("NewCDNAdapter() error = %v", err)
	}

	result, err := server.GenerateUploadAuth(context.Background(), storage.UploadAuthRequest{
		FileName: "avatar.png",
		Dir:      "users",
	})
	if err != nil {
		t.Fatalf("GenerateUploadAuth() error = %v", err)
	}

	if !strings.HasPrefix(result.Authorization.Value, "https://upload.example.com/") {
		t.Fatalf("uploadURL = %q, want prefix %q", result.Authorization.Value, "https://upload.example.com/")
	}
	if result.Authorization.Type != storage.UploadAuthorizationTypeURL {
		t.Fatalf("auth type = %q, want %q", result.Authorization.Type, storage.UploadAuthorizationTypeURL)
	}
	if result.File.Key != "base/users/avatar.png" {
		t.Fatalf("key = %q, want %q", result.File.Key, "base/users/avatar.png")
	}
	if result.File.URL != "https://cdn.example.com/base/users/avatar.png" {
		t.Fatalf("publicURL = %q, want %q", result.File.URL, "https://cdn.example.com/base/users/avatar.png")
	}
}

// TestGenerateUploadAuth_TokenTTL pins that a token lives for Config.KeyTTL and
// that a request may shorten that but not extend it.
func TestGenerateUploadAuth_PathBaseGivesSameOriginURLs(t *testing.T) {
	tokens := memory.NewByteCache()
	t.Cleanup(func() { _ = tokens.Close() })
	adapter, err := NewCDNAdapter(Config{
		PutBase:      "/f",
		GetBase:      "/f",
		UploadNaming: storage.UploadNamingStrategyOriginal,
	}, tokens, noopStorage{}, WithCreateFileKey(func(context.Context) (string, error) { return "token", nil }))
	if err != nil {
		t.Fatalf("NewCDNAdapter: %v", err)
	}
	auth, err := adapter.GenerateUploadAuth(context.Background(), storage.UploadAuthRequest{Dir: "avatar", FileName: "a.png"})
	if err != nil {
		t.Fatalf("GenerateUploadAuth: %v", err)
	}
	if auth.Authorization.Value != "/f/token" {
		t.Errorf("upload URL = %q, want /f/token", auth.Authorization.Value)
	}
	if auth.File.URL != "/f/avatar/a.png" {
		t.Errorf("download URL = %q, want /f/avatar/a.png", auth.File.URL)
	}
	if key := adapter.ExtractKeyFromURL(auth.File.URL); key != auth.File.Key {
		t.Errorf("ExtractKeyFromURL(%q) = %q, want %q", auth.File.URL, key, auth.File.Key)
	}
}

func TestGenerateUploadAuth_TokenTTL(t *testing.T) {
	for _, tc := range []struct{ request, want time.Duration }{
		{0, time.Minute},
		{10 * time.Second, 10 * time.Second},
		{time.Hour, time.Minute},
	} {
		t.Run(tc.request.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := mcache.NewByteCache()
				defer func() { _ = c.Close() }()
				server, err := NewCDNAdapter(Config{
					PutBase: "https://example.com",
					GetBase: "https://example.com",
					KeyTTL:  time.Minute,
				}, c, noopStorage{}, WithCreateFileKey(func(context.Context) (string, error) { return "token", nil }))
				if err != nil {
					t.Fatalf("NewCDNAdapter: %v", err)
				}
				if _, err := server.GenerateUploadAuth(t.Context(), storage.UploadAuthRequest{FileName: "a.png", TTL: tc.request}); err != nil {
					t.Fatalf("GenerateUploadAuth: %v", err)
				}
				time.Sleep(tc.want - time.Second)
				if ok, err := server.cache.Exists(t.Context(), "token"); err != nil || !ok {
					t.Errorf("token before %v = %v, %v; want it valid", tc.want, ok, err)
				}
				time.Sleep(2 * time.Second)
				if ok, err := server.cache.Exists(t.Context(), "token"); err != nil || ok {
					t.Errorf("token after %v = %v, %v; want it expired", tc.want, ok, err)
				}
			})
		})
	}
}

func TestNormalizeWildcardParam(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "leading slash", in: "/a/b/c.png", want: "a/b/c.png"},
		{name: "repeated leading slashes", in: "///a/b/c.png", want: "a/b/c.png"},
		{name: "no leading slash", in: "a/b/c.png", want: "a/b/c.png"},
		{name: "root slash", in: "/", want: ""},
		{name: "root slashes", in: "///", want: ""},
		{name: "empty", in: "", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeWildcardParam(tc.in)
			if got != tc.want {
				t.Fatalf("normalizeWildcardParam(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestUploadTokensAreNamespaced pins that the token cache the public PUT route
// redeems from cannot reach other entries of a shared cache: a URL segment
// naming an unrelated key must neither read nor delete it.
func TestUploadTokensAreNamespaced(t *testing.T) {
	ctx := context.Background()
	shared := mcache.NewByteCache()
	t.Cleanup(func() { _ = shared.Close() })
	if err := shared.Set(ctx, "session:abc", []byte("victim")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	server, err := NewCDNAdapter(Config{PutBase: "https://upload.example.com", GetBase: "https://cdn.example.com"}, shared, noopStorage{},
		WithCreateFileKey(func(context.Context) (string, error) { return "tok", nil }))
	if err != nil {
		t.Fatalf("NewCDNAdapter: %v", err)
	}

	if _, found, err := server.cache.GetDel(ctx, "session:abc"); err != nil || found {
		t.Fatalf("GetDel(session:abc) found=%v err=%v, want not found", found, err)
	}
	if _, found, _ := shared.Get(ctx, "session:abc"); !found {
		t.Fatal("unrelated shared entry was deleted")
	}

	result, err := server.GenerateUploadAuth(ctx, storage.UploadAuthRequest{FileName: "a.png"})
	if err != nil {
		t.Fatalf("GenerateUploadAuth: %v", err)
	}
	if _, found, _ := shared.Get(ctx, "tok"); found {
		t.Fatal("token stored without namespace")
	}
	key, found, err := server.cache.GetDel(ctx, "tok")
	if err != nil || !found || string(key) != result.File.Key {
		t.Fatalf("redeem token = %q found=%v err=%v, want %q", key, found, err, result.File.Key)
	}
}

func TestGenerateUploadAuth_RejectsInvalidCustomTokens(t *testing.T) {
	for _, badToken := range []string{"", ".", "..", "a/b", "a\\b", "tok?x=1", "tok#frag", "tok%20", "bad tok", "tok\x00", "tok\u00e9"} {
		c := mcache.NewByteCache()
		server, err := NewCDNAdapter(
			Config{PutBase: "https://upload.example.com", GetBase: "https://cdn.example.com"},
			c,
			noopStorage{},
			WithCreateFileKey(func(context.Context) (string, error) { return badToken, nil }),
		)
		if err != nil {
			_ = c.Close()
			t.Fatalf("NewCDNAdapter(%q): %v", badToken, err)
		}
		if _, err := server.GenerateUploadAuth(context.Background(), storage.UploadAuthRequest{FileName: "a.png"}); err == nil {
			_ = c.Close()
			t.Fatalf("GenerateUploadAuth(token=%q) succeeded, want error", badToken)
		}
		if keys, err := c.Keys(context.Background(), "*"); err != nil || len(keys) != 0 {
			_ = c.Close()
			t.Fatalf("Keys after rejected token %q = %v (err=%v), want empty", badToken, keys, err)
		}
		_ = c.Close()
	}
}

type maxBytesFailStore struct {
	noopStorage
}

func (maxBytesFailStore) UploadFile(context.Context, io.Reader, string) (string, error) {
	return "", &http.MaxBytesError{Limit: 4}
}

func TestLimitedBodyMaxInt64AndMaxBytesErrorStatus(t *testing.T) {
	lb := &limitedBody{r: bytes.NewReader([]byte("hello")), remaining: math.MaxInt64}
	buf := make([]byte, 16)
	n, err := lb.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("limitedBody(MaxInt64).Read = (%d, %v)", n, err)
	}
	if string(buf[:n]) != "hello" {
		t.Fatalf("limitedBody(MaxInt64) read = %q, want hello", buf[:n])
	}

	c := mcache.NewByteCache()
	t.Cleanup(func() { _ = c.Close() })
	srv, err := NewCDNAdapter(Config{
		PutBase: "https://upload.example.com",
		GetBase: "https://cdn.example.com",
	}, c, maxBytesFailStore{}, WithCreateFileKey(func(context.Context) (string, error) {
		return "tok-max", nil
	}))
	if err != nil {
		t.Fatalf("NewCDNAdapter: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	if _, err := srv.GenerateUploadAuth(t.Context(), storage.UploadAuthRequest{FileName: "a.txt"}); err != nil {
		t.Fatalf("GenerateUploadAuth: %v", err)
	}

	engine := stdx.New()
	httpHandler := engine.(http.Handler)
	srv.RegisterFileUploader(engine.Group("/upload"))

	req := httptest.NewRequest(http.MethodPut, "/upload/tok-max", strings.NewReader("payload"))
	rec := httptest.NewRecorder()
	httpHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("uploader with MaxBytesError status = %d, want %d (body %s)", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
	}
}

// trackedBody records whether a download reader was read or closed.
type trackedBody struct {
	io.Reader
	read, closed bool
}

func (b *trackedBody) Read(p []byte) (int, error) { b.read = true; return b.Reader.Read(p) }
func (b *trackedBody) Close() error               { b.closed = true; return nil }

type bodyStorage struct {
	noopStorage
	body *trackedBody
	err  error
}

func (s bodyStorage) DownloadFile(context.Context, string) (storage.DownloadResult, error) {
	if s.err != nil {
		return storage.DownloadResult{}, s.err
	}
	return storage.DownloadResult{Reader: s.body, MIME: "text/plain", Size: 5}, nil
}

// TestDownloaderAnswersHeadWithoutReadingTheBody pins that HEAD gets the same
// headers as GET, Content-Length included, and that the stored object is
// closed without being read: clients such as iOS's installer ask HEAD for a
// download's size before they fetch it.
func TestDownloaderAnswersHeadWithoutReadingTheBody(t *testing.T) {
	serve := func(t *testing.T, store bodyStorage, method string) *httptest.ResponseRecorder {
		t.Helper()
		c := memory.NewByteCache()
		t.Cleanup(func() { _ = c.Close() })
		fs, err := NewCDNAdapter(Config{PutBase: "https://example.com/put", GetBase: "https://example.com/files"}, c, store)
		if err != nil {
			t.Fatal(err)
		}
		engine := stdx.New()
		fs.RegisterFileDownloader(engine.Group("/files"))
		rec := httptest.NewRecorder()
		engine.(http.Handler).ServeHTTP(rec, httptest.NewRequest(method, "/files/docs/hello.txt", nil))
		return rec
	}

	get := &trackedBody{Reader: strings.NewReader("hello")}
	rec := serve(t, bodyStorage{body: get}, http.MethodGet)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" || rec.Header().Get("Content-Length") != "5" {
		t.Fatalf("GET = %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}

	head := &trackedBody{Reader: strings.NewReader("hello")}
	rec = serve(t, bodyStorage{body: head}, http.MethodHead)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD = %d with %d body bytes, want 200 and none", rec.Code, rec.Body.Len())
	}
	for key, want := range map[string]string{
		"Content-Length":         "5",
		"Content-Type":           "text/plain",
		"Content-Disposition":    "attachment; filename=hello.txt",
		"X-Content-Type-Options": "nosniff",
	} {
		if got := rec.Header().Get(key); got != want {
			t.Errorf("HEAD %s = %q, want %q", key, got, want)
		}
	}
	if head.read || !head.closed {
		t.Errorf("HEAD read = %t, closed = %t, want the object closed without being read", head.read, head.closed)
	}

	rec = serve(t, bodyStorage{err: storageerr.ErrNotFound}, http.MethodHead)
	if rec.Code != http.StatusNotFound {
		t.Errorf("HEAD of a missing key = %d, want 404", rec.Code)
	}
}
