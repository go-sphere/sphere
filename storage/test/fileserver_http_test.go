package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/cache/memory"
	"github.com/go-sphere/sphere/server/httpz"
	"github.com/go-sphere/sphere/storage"
	"github.com/go-sphere/sphere/storage/fileserver"
	"github.com/go-sphere/sphere/storage/local"
)

// newEngine returns a stdx engine and the http.Handler it is. stdx is the
// adapter these tests drive because it needs no framework and its Engine
// serves net/http directly, so the routes the file server registers are
// matched by a real router rather than by a stand-in written here.
func newEngine(t *testing.T) (httpx.Engine, http.Handler) {
	t.Helper()
	engine := stdx.New()
	handler, ok := engine.(http.Handler)
	if !ok {
		t.Fatalf("stdx engine %T is not an http.Handler", engine)
	}
	return engine, handler
}

func TestFileServerUploadAndDownloadOverHTTP(t *testing.T) {
	engine, handler := newEngine(t)
	server := httptest.NewServer(handler)
	defer server.Close()

	tokenCache := memory.NewByteCache()
	t.Cleanup(func() { _ = tokenCache.Close() })
	memStorage := newInMemoryStorage(t)

	fileServer, err := fileserver.NewCDNAdapter(
		fileserver.Config{
			PutBase:      server.URL + "/upload",
			GetBase:      server.URL + "/files",
			UploadNaming: storage.UploadNamingStrategyOriginal,
		},
		tokenCache,
		memStorage,
	)
	if err != nil {
		t.Fatalf("NewCDNAdapter() error = %v", err)
	}
	fileServer.RegisterFileUploader(engine.Group("/upload"))
	fileServer.RegisterFileDownloader(engine.Group("/files"))

	tokenData, err := fileServer.GenerateUploadAuth(context.Background(), storage.UploadAuthRequest{
		FileName: "avatar.txt",
		Dir:      "users",
	})
	if err != nil {
		t.Fatalf("GenerateUploadAuth() error = %v", err)
	}
	uploadURL := tokenData.Authorization.Value
	key := tokenData.File.Key
	downloadURL := tokenData.File.URL
	if key != "users/avatar.txt" {
		t.Fatalf("key = %q, want %q", key, "users/avatar.txt")
	}

	payload := []byte("hello over http")
	putReq, err := http.NewRequest(http.MethodPut, uploadURL, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new PUT request: %v", err)
	}
	putResp, err := server.Client().Do(putReq)
	if err != nil {
		t.Fatalf("PUT upload request failed: %v", err)
	}
	defer func() { _ = putResp.Body.Close() }()
	if putResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(putResp.Body)
		t.Fatalf("upload status = %d, want %d, body = %s", putResp.StatusCode, http.StatusOK, string(body))
	}
	var putResult httpz.DataResponse[fileserver.UploadResult]
	if err = json.NewDecoder(putResp.Body).Decode(&putResult); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if putResult.Data.Key != key {
		t.Fatalf("upload response key = %q, want %q", putResult.Data.Key, key)
	}
	if putResult.Data.URL != downloadURL {
		t.Fatalf("upload response url = %q, want %q", putResult.Data.URL, downloadURL)
	}

	getResp, err := server.Client().Get(downloadURL)
	if err != nil {
		t.Fatalf("GET download request failed: %v", err)
	}
	defer func() { _ = getResp.Body.Close() }()
	if getResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(getResp.Body)
		t.Fatalf("download status = %d, want %d, body = %s", getResp.StatusCode, http.StatusOK, string(body))
	}
	all, err := io.ReadAll(getResp.Body)
	if err != nil {
		t.Fatalf("read download body: %v", err)
	}
	if string(all) != string(payload) {
		t.Fatalf("download body = %q, want %q", string(all), string(payload))
	}
}

// TestFileServerDownloadIsNotRenderable pins the response headers that keep an
// uploaded document from executing as script on the origin serving GetBase.
// The content type is derived from the key's extension, so a .html or .svg
// upload comes back as text/html or image/svg+xml; without nosniff and an
// attachment disposition the browser renders it and any embedded script runs
// with the origin's cookies. The repo's own file service wires PutBase and
// GetBase to the same base URL, so that origin is routinely the application's.
func TestFileServerDownloadIsNotRenderable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		key     string
		payload string
	}{
		{name: "html", key: "payload.html", payload: "<script>alert(document.domain)</script>"},
		{name: "svg", key: "payload.svg", payload: `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, handler := newEngine(t)
			server := httptest.NewServer(handler)
			defer server.Close()

			tokenCache := memory.NewByteCache()
			t.Cleanup(func() { _ = tokenCache.Close() })

			fileServer, err := fileserver.NewCDNAdapter(
				fileserver.Config{
					PutBase:      server.URL + "/upload",
					GetBase:      server.URL + "/files",
					UploadNaming: storage.UploadNamingStrategyOriginal,
				},
				tokenCache,
				newInMemoryStorage(t),
			)
			if err != nil {
				t.Fatalf("NewCDNAdapter() error = %v", err)
			}
			fileServer.RegisterFileDownloader(engine.Group("/files"))

			if _, err = fileServer.UploadFile(context.Background(), strings.NewReader(tc.payload), tc.key); err != nil {
				t.Fatalf("UploadFile() error = %v", err)
			}

			resp, err := server.Client().Get(server.URL + "/files/" + tc.key)
			if err != nil {
				t.Fatalf("GET download request failed: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want %q", got, "nosniff")
			}
			disposition := resp.Header.Get("Content-Disposition")
			if !strings.HasPrefix(disposition, "attachment") {
				t.Errorf("Content-Disposition = %q, want an attachment disposition", disposition)
			}
		})
	}
}

// TestFileServerDownloadWithoutKnownTypeIsOctetStream pins that a key whose
// extension names no type is served as application/octet-stream. With no
// Content-Type set, net/http sniffs the body and labels uploaded HTML as
// text/html on the server side, where nosniff cannot help; with
// WithInlineDownload it would then render on the serving origin.
func TestFileServerDownloadWithoutKnownTypeIsOctetStream(t *testing.T) {
	engine, handler := newEngine(t)
	server := httptest.NewServer(handler)
	defer server.Close()

	tokenCache := memory.NewByteCache()
	t.Cleanup(func() { _ = tokenCache.Close() })
	fileServer, err := fileserver.NewCDNAdapter(
		fileserver.Config{
			PutBase:      server.URL + "/upload",
			GetBase:      server.URL + "/files",
			UploadNaming: storage.UploadNamingStrategyOriginal,
		},
		tokenCache,
		newInMemoryStorage(t),
		fileserver.WithInlineDownload(),
	)
	if err != nil {
		t.Fatalf("NewCDNAdapter() error = %v", err)
	}
	fileServer.RegisterFileDownloader(engine.Group("/files"))

	for _, key := range []string{"blob", "page.unknownext"} {
		if _, err = fileServer.UploadFile(context.Background(), strings.NewReader("<html><script>alert(1)</script></html>"), key); err != nil {
			t.Fatalf("UploadFile(%q) error = %v", key, err)
		}
		resp, err := server.Client().Get(server.URL + "/files/" + key)
		if err != nil {
			t.Fatalf("GET %q: %v", key, err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Content-Type"); got != "application/octet-stream" {
			t.Errorf("Content-Type for %q = %q, want application/octet-stream", key, got)
		}
	}
}

// TestFileServerInlineDownloadOptOut pins that the attachment default is
// escapable for deployments that serve GetBase from a session-free origin.
func TestFileServerInlineDownloadOptOut(t *testing.T) {
	engine, handler := newEngine(t)
	server := httptest.NewServer(handler)
	defer server.Close()

	tokenCache := memory.NewByteCache()
	t.Cleanup(func() { _ = tokenCache.Close() })

	fileServer, err := fileserver.NewCDNAdapter(
		fileserver.Config{
			PutBase:      server.URL + "/upload",
			GetBase:      server.URL + "/files",
			UploadNaming: storage.UploadNamingStrategyOriginal,
		},
		tokenCache,
		newInMemoryStorage(t),
		fileserver.WithInlineDownload(),
	)
	if err != nil {
		t.Fatalf("NewCDNAdapter() error = %v", err)
	}
	fileServer.RegisterFileDownloader(engine.Group("/files"))

	if _, err = fileServer.UploadFile(context.Background(), strings.NewReader("body"), "photo.png"); err != nil {
		t.Fatalf("UploadFile() error = %v", err)
	}

	resp, err := server.Client().Get(server.URL + "/files/photo.png")
	if err != nil {
		t.Fatalf("GET download request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if got := resp.Header.Get("Content-Disposition"); got != "" {
		t.Errorf("Content-Disposition = %q, want none when inline is enabled", got)
	}
	// nosniff is not part of the opt-out: it never prevents a legitimate
	// content type from rendering, it only blocks type upgrades.
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want %q", got, "nosniff")
	}
}

type unknownSizeStorage struct{ storage.Storage }

func (s unknownSizeStorage) DownloadFile(ctx context.Context, key string) (storage.DownloadResult, error) {
	result, err := s.Storage.DownloadFile(ctx, key)
	result.Size = -1
	return result, err
}

func TestFileServerDownloadUnknownSize(t *testing.T) {
	engine, handler := newEngine(t)
	tokens := memory.NewByteCache()
	t.Cleanup(func() { _ = tokens.Close() })
	store := unknownSizeStorage{newInMemoryStorage(t)}
	if _, err := store.UploadFile(t.Context(), strings.NewReader("payload"), "a.txt"); err != nil {
		t.Fatal(err)
	}
	adapter, err := fileserver.NewCDNAdapter(fileserver.Config{
		PutBase: "http://localhost/upload", GetBase: "http://localhost/files",
	}, tokens, store)
	if err != nil {
		t.Fatal(err)
	}
	adapter.RegisterFileDownloader(engine.Group("/files"))
	// A range cannot be resolved without a size, so it is ignored.
	for _, rangeHeader := range []string{"", "bytes=0-2"} {
		req := httptest.NewRequest(http.MethodGet, "/files/a.txt", nil)
		req.Header.Set("Range", rangeHeader)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "payload" {
			t.Fatalf("download with Range %q = %d %q, want 200 payload", rangeHeader, rec.Code, rec.Body.String())
		}
	}
}

// streamOnlyStorage hides Seek, as the drivers that stream from a remote do.
type streamOnlyStorage struct{ storage.Storage }

func (s streamOnlyStorage) DownloadFile(ctx context.Context, key string) (storage.DownloadResult, error) {
	result, err := s.Storage.DownloadFile(ctx, key)
	result.Reader = struct{ io.ReadCloser }{result.Reader}
	return result, err
}

// TestFileServerDownloadRange pins that a store whose reader can seek serves
// byte ranges, and that one whose reader cannot serves the whole object.
func TestFileServerDownloadRange(t *testing.T) {
	localStore, err := local.NewClient(local.Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	stores := []struct {
		name     string
		store    storage.Storage
		seekable bool
	}{
		{"local", localStore, true},
		{"kvcache", newInMemoryStorage(t), true},
		{"stream only", streamOnlyStorage{newInMemoryStorage(t)}, false},
	}
	requests := []struct {
		name, method, rangeHeader string
		status                    int
		body, contentRange        string
		contentLength             string
	}{
		{"first bytes", http.MethodGet, "bytes=0-2", http.StatusPartialContent, "pay", "bytes 0-2/7", "3"},
		{"suffix", http.MethodGet, "bytes=-4", http.StatusPartialContent, "load", "bytes 3-6/7", "4"},
		{"head", http.MethodHead, "bytes=0-2", http.StatusPartialContent, "", "bytes 0-2/7", "3"},
		{"beyond the end", http.MethodGet, "bytes=7-", http.StatusRequestedRangeNotSatisfiable, "", "bytes */7", ""},
		{"no range", http.MethodGet, "", http.StatusOK, "payload", "", "7"},
	}
	for _, s := range stores {
		t.Run(s.name, func(t *testing.T) {
			engine, handler := newEngine(t)
			tokens := memory.NewByteCache()
			t.Cleanup(func() { _ = tokens.Close() })
			if _, err := s.store.UploadFile(t.Context(), strings.NewReader("payload"), "a.txt"); err != nil {
				t.Fatal(err)
			}
			adapter, err := fileserver.NewCDNAdapter(fileserver.Config{
				PutBase: "http://localhost/upload", GetBase: "http://localhost/files",
			}, tokens, s.store)
			if err != nil {
				t.Fatal(err)
			}
			adapter.RegisterFileDownloader(engine.Group("/files"))

			for _, r := range requests {
				t.Run(r.name, func(t *testing.T) {
					want := r
					if !s.seekable {
						want.status, want.contentRange, want.contentLength = http.StatusOK, "", "7"
						if r.method == http.MethodGet {
							want.body = "payload"
						}
					}
					req := httptest.NewRequest(r.method, "/files/a.txt", nil)
					if r.rangeHeader != "" {
						req.Header.Set("Range", r.rangeHeader)
					}
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					if rec.Code != want.status || rec.Body.String() != want.body {
						t.Errorf("response = %d %q, want %d %q", rec.Code, rec.Body.String(), want.status, want.body)
					}
					if got := rec.Header().Get("Content-Range"); got != want.contentRange {
						t.Errorf("Content-Range = %q, want %q", got, want.contentRange)
					}
					if got := rec.Header().Get("Content-Length"); want.contentLength != "" && got != want.contentLength {
						t.Errorf("Content-Length = %q, want %q", got, want.contentLength)
					}
				})
			}
		})
	}
}

// TestFileServerMaxUploadSize pins WithMaxUploadSize over a real server: a
// declared Content-Length over the limit is refused with 413 without spending
// the token, a chunked body that streams past the limit is cut off with 413
// and leaves no object, and a body at the limit is stored.
func TestFileServerMaxUploadSize(t *testing.T) {
	const limit = 16
	engine, handler := newEngine(t)
	server := httptest.NewServer(handler)
	defer server.Close()

	tokenCache := memory.NewByteCache()
	t.Cleanup(func() { _ = tokenCache.Close() })
	memStorage := newInMemoryStorage(t)
	fileServer, err := fileserver.NewCDNAdapter(
		fileserver.Config{
			PutBase:      server.URL + "/upload",
			GetBase:      server.URL + "/files",
			UploadNaming: storage.UploadNamingStrategyOriginal,
		},
		tokenCache,
		memStorage,
		fileserver.WithMaxUploadSize(limit),
	)
	if err != nil {
		t.Fatalf("NewCDNAdapter() error = %v", err)
	}
	fileServer.RegisterFileUploader(engine.Group("/upload"))

	ctx := context.Background()
	put := func(url string, body io.Reader) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, url, body)
		if err != nil {
			t.Fatalf("new PUT request: %v", err)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("PUT: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	auth := func(name string) storage.UploadAuthResult {
		t.Helper()
		res, err := fileServer.GenerateUploadAuth(ctx, storage.UploadAuthRequest{FileName: name})
		if err != nil {
			t.Fatalf("GenerateUploadAuth: %v", err)
		}
		return res
	}

	declared := auth("declared.bin")
	if got := put(declared.Authorization.Value, bytes.NewReader(make([]byte, limit+1))); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared oversize status = %d, want 413", got)
	}
	if got := put(declared.Authorization.Value, bytes.NewReader(make([]byte, limit))); got != http.StatusOK {
		t.Fatalf("retry at the limit with the same token = %d, want 200", got)
	}

	streamed := auth("streamed.bin")
	// Hiding the reader's length makes the client send a chunked body with no
	// Content-Length, so only the streaming check can catch it.
	chunked := io.MultiReader(bytes.NewReader(make([]byte, 4*limit)))
	if got := put(streamed.Authorization.Value, chunked); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("streamed oversize status = %d, want 413", got)
	}
	if ok, err := memStorage.IsFileExists(ctx, streamed.File.Key); err != nil || ok {
		t.Fatalf("truncated object stored: exists=%v err=%v", ok, err)
	}
}

type cancelOnOversizeStore struct {
	storage.Storage
	cancel           context.CancelFunc
	deleteCalled     bool
	deleteCtxErr     error
	uploadIgnoreRead bool
}

func (s *cancelOnOversizeStore) UploadFile(ctx context.Context, file io.Reader, key string) (string, error) {
	_, _ = io.ReadAll(file)
	if s.cancel != nil {
		s.cancel()
	}
	if s.uploadIgnoreRead {
		return key, nil
	}
	return key, nil
}

func (s *cancelOnOversizeStore) DeleteFile(ctx context.Context, key string) error {
	s.deleteCalled = true
	s.deleteCtxErr = ctx.Err()
	return nil
}

func TestFileServerOversizeCleanupUsesUncanceledContext(t *testing.T) {
	engine, handler := newEngine(t)
	tokenCache := memory.NewByteCache()
	t.Cleanup(func() { _ = tokenCache.Close() })

	store := &cancelOnOversizeStore{Storage: newInMemoryStorage(t), uploadIgnoreRead: true}
	fs, err := fileserver.NewCDNAdapter(
		fileserver.Config{PutBase: "http://localhost/upload", GetBase: "http://localhost/files"},
		tokenCache,
		store,
		fileserver.WithMaxUploadSize(4),
	)
	if err != nil {
		t.Fatalf("NewCDNAdapter: %v", err)
	}
	fs.RegisterFileUploader(engine.Group("/upload"))

	res, err := fs.GenerateUploadAuth(context.Background(), storage.UploadAuthRequest{FileName: "big.bin"})
	if err != nil {
		t.Fatalf("GenerateUploadAuth: %v", err)
	}
	token := strings.TrimPrefix(res.Authorization.Value, "http://localhost/upload/")

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store.cancel = cancel

	req := httptest.NewRequest(http.MethodPut, "/upload/"+token, io.MultiReader(bytes.NewReader(make([]byte, 16)))).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if !store.deleteCalled {
		t.Fatal("expected DeleteFile cleanup call on oversize ignored read")
	}
	if store.deleteCtxErr != nil {
		t.Fatalf("DeleteFile ctx.Err() = %v, want nil (WithoutCancel)", store.deleteCtxErr)
	}
}

type failingUploadStorage struct {
	storage.Storage
	err error
}

// UploadFile fails after reading the whole body, as a failed flush does.
func (s failingUploadStorage) UploadFile(_ context.Context, file io.Reader, _ string) (string, error) {
	_, err := io.Copy(io.Discard, file)
	return "", errors.Join(err, s.err)
}

// TestFileServerUploadFailureStatus pins who is blamed for an upload that is
// not stored: 400 when the request is at fault, 500 when the store is.
func TestFileServerUploadFailureStatus(t *testing.T) {
	localStore, err := local.NewClient(local.Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	broken := iotest.ErrReader(io.ErrUnexpectedEOF)
	tests := []struct {
		name     string
		store    storage.Storage
		fileName string
		body     io.Reader
		status   int
	}{
		{"body breaks off", localStore, "a.txt", io.MultiReader(strings.NewReader("part"), broken), http.StatusBadRequest},
		{"body breaks off on another driver", newInMemoryStorage(t), "a.txt", io.MultiReader(strings.NewReader("part"), broken), http.StatusBadRequest},
		{"name reserved by the store", localStore, ".sphere-tmp-a", strings.NewReader("x"), http.StatusBadRequest},
		{"name too long for the store", localStore, strings.Repeat("a", 300), strings.NewReader("x"), http.StatusBadRequest},
		{"store fails", failingUploadStorage{localStore, errors.New("disk full")}, "a.txt", strings.NewReader("x"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine, handler := newEngine(t)
			tokens := memory.NewByteCache()
			t.Cleanup(func() { _ = tokens.Close() })
			adapter, err := fileserver.NewCDNAdapter(fileserver.Config{
				PutBase:      "http://localhost/upload",
				GetBase:      "http://localhost/files",
				UploadNaming: storage.UploadNamingStrategyOriginal,
			}, tokens, tt.store)
			if err != nil {
				t.Fatal(err)
			}
			adapter.RegisterFileUploader(engine.Group("/upload"))
			auth, err := adapter.GenerateUploadAuth(t.Context(), storage.UploadAuthRequest{FileName: tt.fileName})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, auth.Authorization.Value, tt.body))
			if rec.Code != tt.status {
				t.Errorf("status = %d %s, want %d", rec.Code, rec.Body, tt.status)
			}
		})
	}
	if keys, _, err := localStore.ListFiles(t.Context(), "", "", 0); err != nil || len(keys) != 0 {
		t.Errorf("stored keys after failed uploads = %v, %v; want none", keys, err)
	}
}

// TestFileServerDownloadInvalidKey pins that a key no store accepts is the
// client's error, not a 500.
func TestFileServerDownloadInvalidKey(t *testing.T) {
	engine, handler := newEngine(t)
	tokens := memory.NewByteCache()
	t.Cleanup(func() { _ = tokens.Close() })
	adapter, err := fileserver.NewCDNAdapter(fileserver.Config{
		PutBase: "http://localhost/upload", GetBase: "http://localhost/files",
	}, tokens, newInMemoryStorage(t))
	if err != nil {
		t.Fatal(err)
	}
	adapter.RegisterFileDownloader(engine.Group("/files"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/%2e%2e/secret", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d %s, want 400", rec.Code, rec.Body)
	}
}
