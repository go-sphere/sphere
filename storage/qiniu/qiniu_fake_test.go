package qiniu

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-sphere/sphere/storage"
	"github.com/go-sphere/sphere/storage/internal/fakeqiniu"
	"github.com/go-sphere/sphere/storage/storageerr"
)

// newFakeClient runs the driver, through the real SDK, against the in-process
// Kodo emulation.
func newFakeClient(t *testing.T, conf Config) (*Client, *fakeqiniu.Server) {
	t.Helper()
	fake := fakeqiniu.New(t, "bucket")
	conf.AccessKey = fake.AccessKey
	conf.SecretKey = fake.SecretKey
	conf.Bucket = fake.Bucket
	if conf.PublicBase == "" {
		conf.PublicBase = "https://cdn.example.com"
	}
	client, err := NewClient(conf)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	return client, fake
}

func TestClientObjectLifecycle(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	ctx := t.Context()

	key, err := client.UploadFile(ctx, strings.NewReader("hello"), "/docs//a.txt")
	if err != nil {
		t.Fatalf("UploadFile() error = %v", err)
	}
	if key != "docs/a.txt" {
		t.Fatalf("UploadFile() key = %q, want normalized %q", key, "docs/a.txt")
	}
	if obj, ok := fake.Object(key); !ok || string(obj.Data) != "hello" {
		t.Fatalf("stored object = %q, exists=%v", obj.Data, ok)
	}

	if exists, err := client.IsFileExists(ctx, key); err != nil || !exists {
		t.Fatalf("IsFileExists() = %v, %v; want true, nil", exists, err)
	}
	info, err := client.StatFile(ctx, key)
	if err != nil || info.Size != 5 || !strings.HasPrefix(info.MIME, "text/plain") {
		t.Fatalf("StatFile() = %+v, %v; want size 5 text/plain", info, err)
	}
	result, err := client.DownloadFile(ctx, key)
	if err != nil {
		t.Fatalf("DownloadFile() error = %v", err)
	}
	body, err := io.ReadAll(result.Reader)
	_ = result.Reader.Close()
	if err != nil || string(body) != "hello" || result.Size != 5 || !strings.HasPrefix(result.MIME, "text/plain") {
		t.Fatalf("DownloadFile() = %q size=%d mime=%q err=%v", body, result.Size, result.MIME, err)
	}

	if err := client.DeleteFile(ctx, key); err != nil {
		t.Fatalf("DeleteFile() error = %v", err)
	}
	// Kodo answers 612 for a missing key; the contract makes delete idempotent.
	if err := client.DeleteFile(ctx, key); err != nil {
		t.Fatalf("DeleteFile(missing) error = %v, want nil", err)
	}
	if exists, err := client.IsFileExists(ctx, key); err != nil || exists {
		t.Fatalf("IsFileExists(deleted) = %v, %v; want false, nil", exists, err)
	}
	if _, err := client.StatFile(ctx, key); !errors.Is(err, storageerr.ErrNotFound) {
		t.Fatalf("StatFile(missing) error = %v, want ErrNotFound (612)", err)
	}
	if _, err := client.DownloadFile(ctx, key); !errors.Is(err, storageerr.ErrNotFound) {
		t.Fatalf("DownloadFile(missing) error = %v, want ErrNotFound (HTTP 404)", err)
	}
}

func TestClientUploadLocalFile(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	src := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(src, []byte("jpeg-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := client.UploadLocalFile(t.Context(), src, "img//photo.jpg")
	if err != nil {
		t.Fatalf("UploadLocalFile() error = %v", err)
	}
	if obj, ok := fake.Object(key); key != "img/photo.jpg" || !ok || string(obj.Data) != "jpeg-bytes" {
		t.Fatalf("UploadLocalFile() key=%q stored=%q exists=%v", key, obj.Data, ok)
	}
	if _, err := client.UploadLocalFile(t.Context(), filepath.Join(t.TempDir(), "missing"), "x.txt"); err == nil {
		t.Fatal("UploadLocalFile(missing local file) succeeded, want an error")
	}
}

func TestClientCopyMoveOverwrite(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	ctx := t.Context()
	fake.Put("src.txt", []byte("source"), "text/plain")
	fake.Put("dst.txt", []byte("destination"), "text/plain")

	// Kodo answers 614 when the destination exists and force is off.
	if err := client.CopyFile(ctx, "src.txt", "dst.txt", false); !errors.Is(err, storageerr.ErrDestExists) {
		t.Fatalf("CopyFile(no overwrite) error = %v, want ErrDestExists", err)
	}
	if err := client.MoveFile(ctx, "src.txt", "dst.txt", false); !errors.Is(err, storageerr.ErrDestExists) {
		t.Fatalf("MoveFile(no overwrite) error = %v, want ErrDestExists", err)
	}
	if obj, _ := fake.Object("dst.txt"); string(obj.Data) != "destination" {
		t.Fatalf("destination changed to %q after refused copy/move", obj.Data)
	}
	if _, ok := fake.Object("src.txt"); !ok {
		t.Fatal("refused MoveFile removed the source")
	}

	if err := client.CopyFile(ctx, "src.txt", "dst.txt", true); err != nil {
		t.Fatalf("CopyFile(overwrite) error = %v", err)
	}
	if obj, _ := fake.Object("dst.txt"); string(obj.Data) != "source" {
		t.Fatalf("destination = %q after overwrite copy, want %q", obj.Data, "source")
	}
	fake.Put("dst.txt", []byte("destination"), "text/plain")
	if err := client.MoveFile(ctx, "src.txt", "dst.txt", true); err != nil {
		t.Fatalf("MoveFile(overwrite) error = %v", err)
	}
	if obj, _ := fake.Object("dst.txt"); string(obj.Data) != "source" {
		t.Fatalf("destination = %q after overwrite move, want %q", obj.Data, "source")
	}
	if _, ok := fake.Object("src.txt"); ok {
		t.Fatal("source still exists after MoveFile")
	}

	if err := client.CopyFile(ctx, "missing.txt", "other.txt", true); !errors.Is(err, storageerr.ErrNotFound) {
		t.Fatalf("CopyFile(missing source) error = %v, want ErrNotFound", err)
	}
	if err := client.MoveFile(ctx, "missing.txt", "other.txt", false); !errors.Is(err, storageerr.ErrNotFound) {
		t.Fatalf("MoveFile(missing source) error = %v, want ErrNotFound", err)
	}
}

func TestClientListFilesPaging(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	for _, key := range []string{"list/e", "list/c", "list/a", "list/d", "list/b", "other/x"} {
		fake.Put(key, []byte("x"), "")
	}
	ctx := t.Context()

	var got []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("ListFiles did not terminate")
		}
		// A leading separator on the prefix is tolerated.
		files, next, err := client.ListFiles(ctx, "/list/", cursor, 2)
		if err != nil {
			t.Fatalf("ListFiles() error = %v", err)
		}
		if len(files) > 2 {
			t.Fatalf("ListFiles() returned %d keys, limit 2", len(files))
		}
		got = append(got, fileKeys(files)...)
		if next == "" {
			break
		}
		// The fake's marker is opaque; it must be passed back verbatim.
		if strings.HasPrefix(next, "list/") {
			t.Fatalf("next cursor %q looks like a key, want the backend marker", next)
		}
		cursor = next
	}
	if want := "list/a,list/b,list/c,list/d,list/e"; strings.Join(got, ",") != want {
		t.Fatalf("listed %v, want %s", got, want)
	}

	// Out-of-range limits fall back to Kodo's maximum instead of erroring.
	for _, limit := range []int{0, -1, 5000} {
		files, next, err := client.ListFiles(ctx, "", "", limit)
		if err != nil || len(files) != 6 || next != "" {
			t.Fatalf("ListFiles(limit=%d) = %v, %q, %v", limit, fileKeys(files), next, err)
		}
	}
}

// TestClientGenerateUploadAuthTTL pins the UploadAuthRequest.TTL ceiling on the
// issued token itself: a client-supplied TTL may shorten the token's deadline
// but never extend it past Config.UploadTTL.
func TestClientGenerateUploadAuthTTL(t *testing.T) {
	tests := []struct {
		name      string
		configTTL time.Duration
		reqTTL    time.Duration
		want      time.Duration
	}{
		{name: "request above ceiling is clamped", configTTL: 10 * time.Minute, reqTTL: 24 * time.Hour, want: 10 * time.Minute},
		{name: "shorter request is honoured", configTTL: 10 * time.Minute, reqTTL: time.Minute, want: time.Minute},
		{name: "zero request uses config", configTTL: 10 * time.Minute, want: 10 * time.Minute},
		{name: "unset config uses default", reqTTL: 48 * time.Hour, want: defaultUploadTTL},
		{name: "sub-second request rounds up to one second", configTTL: time.Minute, reqTTL: time.Millisecond, want: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, fake := newFakeClient(t, Config{UploadTTL: tt.configTTL, Dir: "up", UploadNaming: storage.UploadNamingStrategyOriginal})
			before := time.Now().Unix()
			res, err := client.GenerateUploadAuth(t.Context(), storage.UploadAuthRequest{FileName: "a.png", Dir: "u", TTL: tt.reqTTL})
			after := time.Now().Unix()
			if err != nil {
				t.Fatalf("GenerateUploadAuth() error = %v", err)
			}
			policy, err := fake.VerifyUploadToken(res.Authorization.Value)
			if err != nil {
				t.Fatalf("issued token rejected: %v", err)
			}
			ttl := int64(tt.want.Seconds())
			if policy.Deadline < before+ttl || policy.Deadline > after+ttl {
				t.Fatalf("token deadline = now%+ds, want now+%ds", policy.Deadline-before, ttl)
			}
			if res.File.Key != "up/u/a.png" || policy.Scope != "bucket:up/u/a.png" || policy.InsertOnly != 1 {
				t.Fatalf("key=%q policy=%+v, want key-scoped insert-only token", res.File.Key, policy)
			}
			if policy.MimeLimit != DefaultMimeLimit {
				t.Fatalf("mimeLimit = %q, want %q", policy.MimeLimit, DefaultMimeLimit)
			}
			if res.File.URL != "https://cdn.example.com/up/u/a.png" || res.Authorization.Type != storage.UploadAuthorizationTypeToken {
				t.Fatalf("result = %+v", res)
			}
		})
	}
}

// TestClientUploadAuthTokenIsUsable posts a client-side upload with an issued
// token, the way a browser would, and checks the policy the token carries.
func TestClientUploadAuthTokenIsUsable(t *testing.T) {
	client, fake := newFakeClient(t, Config{UploadNaming: storage.UploadNamingStrategyOriginal})
	res, err := client.GenerateUploadAuth(t.Context(), storage.UploadAuthRequest{FileName: "a.png"})
	if err != nil {
		t.Fatalf("GenerateUploadAuth() error = %v", err)
	}
	post := func(key, contentType, body string) int {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("token", res.Authorization.Value)
		_ = mw.WriteField("key", key)
		part, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="file"; filename="a.png"`},
			"Content-Type":        {contentType},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(part, body)
		_ = mw.Close()
		req, err := http.NewRequestWithContext(t.Context(), res.Authorization.Method, fake.UploadURL(), &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post upload: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := post(res.File.Key, "text/html", "<script>"); code == http.StatusOK {
		t.Fatal("default MimeLimit accepted text/html")
	}
	if code := post("elsewhere.png", "image/png", "png"); code == http.StatusOK {
		t.Fatal("token accepted a key outside its scope")
	}
	if code := post(res.File.Key, "image/png", "png"); code != http.StatusOK {
		t.Fatalf("upload with issued token status = %d, want 200", code)
	}
	if obj, ok := fake.Object(res.File.Key); !ok || string(obj.Data) != "png" {
		t.Fatalf("token upload did not land at %q", res.File.Key)
	}
	// InsertOnly: the same token cannot replace what it uploaded.
	if code := post(res.File.Key, "image/png", "other"); code == http.StatusOK {
		t.Fatal("insert-only token overwrote an existing object")
	}
}

func TestClientRejectsInvalidKeys(t *testing.T) {
	client, _ := newFakeClient(t, Config{})
	ctx := t.Context()
	const bad = "../escape"
	checks := map[string]error{
		"UploadFile":      func() error { _, err := client.UploadFile(ctx, strings.NewReader("x"), bad); return err }(),
		"UploadLocalFile": func() error { _, err := client.UploadLocalFile(ctx, "unused", bad); return err }(),
		"StatFile":        func() error { _, err := client.StatFile(ctx, bad); return err }(),
		"IsFileExists":    func() error { _, err := client.IsFileExists(ctx, bad); return err }(),
		"DownloadFile":    func() error { _, err := client.DownloadFile(ctx, bad); return err }(),
		"DeleteFile":      client.DeleteFile(ctx, bad),
		"CopyFile src":    client.CopyFile(ctx, bad, "ok.txt", true),
		"CopyFile dst":    client.CopyFile(ctx, "ok.txt", bad, true),
		"MoveFile src":    client.MoveFile(ctx, bad, "ok.txt", true),
		"MoveFile dst":    client.MoveFile(ctx, "ok.txt", bad, true),
	}
	for name, err := range checks {
		if !errors.Is(err, storageerr.ErrFileNameInvalid) {
			t.Errorf("%s error = %v, want ErrFileNameInvalid", name, err)
		}
	}
	if _, err := client.GenerateUploadAuth(ctx, storage.UploadAuthRequest{FileName: "a.png", Dir: "../.."}); err == nil {
		t.Error("GenerateUploadAuth(dir escaping the root) succeeded, want an error")
	}
}

// TestClientUploadOverwrites pins that server-side uploads replace an existing
// key. With a bucket-only token scope Kodo treats the upload as insert-only and
// rejects different content for an existing key with 614.
func TestClientUploadOverwrites(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	ctx := t.Context()
	if _, err := client.UploadFile(ctx, strings.NewReader("v1"), "doc.txt"); err != nil {
		t.Fatalf("UploadFile(v1) error = %v", err)
	}
	if _, err := client.UploadFile(ctx, strings.NewReader("v2"), "doc.txt"); err != nil {
		t.Fatalf("UploadFile(v2 over v1) error = %v", err)
	}
	src := filepath.Join(t.TempDir(), "v3.txt")
	if err := os.WriteFile(src, []byte("v3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.UploadLocalFile(ctx, src, "doc.txt"); err != nil {
		t.Fatalf("UploadLocalFile(v3 over v2) error = %v", err)
	}
	if obj, _ := fake.Object("doc.txt"); string(obj.Data) != "v3" {
		t.Fatalf("stored = %q, want %q", obj.Data, "v3")
	}
}

// TestClientMoveToSameKey pins that moving a key onto itself is a no-op for
// both overwrite values, and reports ErrNotFound for a missing key.
func TestClientMoveToSameKey(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	ctx := t.Context()
	if err := client.MoveFile(ctx, "missing.txt", "missing.txt", false); !errors.Is(err, storageerr.ErrNotFound) {
		t.Fatalf("MoveFile(missing onto itself) error = %v, want ErrNotFound", err)
	}
	fake.Put("self.txt", []byte("keep"), "text/plain")
	for _, overwrite := range []bool{false, true} {
		if err := client.MoveFile(ctx, "self.txt", "/self.txt", overwrite); err != nil {
			t.Fatalf("MoveFile(onto itself, overwrite=%v) error = %v", overwrite, err)
		}
		if obj, ok := fake.Object("self.txt"); !ok || string(obj.Data) != "keep" {
			t.Fatalf("object changed after self-move (overwrite=%v): %q exists=%v", overwrite, obj.Data, ok)
		}
	}
}

// TestClientDownloadReportsTruncation pins that a download failing after its
// headers surfaces as a read error. The SDK closes its pipe with a nil error
// before reporting the real one, so without a length check the caller saw a
// clean EOF on a short (here: empty) body. Replacing the object between the
// SDK's HEAD and its GET makes the GET fail with an ETag mismatch.
func TestClientDownloadReportsTruncation(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	fake.Put("doc.txt", []byte("0123456789"), "text/plain")
	fake.SetIOHook(func(r *http.Request) {
		if r.Method == http.MethodGet {
			fake.Put("doc.txt", []byte("abcdefghij"), "text/plain")
		}
	})

	result, err := client.DownloadFile(t.Context(), "doc.txt")
	if err != nil {
		t.Fatalf("DownloadFile() error = %v", err)
	}
	defer func() { _ = result.Reader.Close() }()
	body, err := io.ReadAll(result.Reader)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("ReadAll() = %q, %v; want io.ErrUnexpectedEOF for a body short of Size %d", body, err, result.Size)
	}
}

// TestClientDownloadFallsBackToStat covers the path where the download
// response carries no Content-Type and the driver asks Stat for it.
func TestClientDownloadFallsBackToStat(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	fake.Put("blob", []byte("raw"), "")

	result, err := client.DownloadFile(t.Context(), "blob")
	if err != nil {
		t.Fatalf("DownloadFile() error = %v", err)
	}
	body, err := io.ReadAll(result.Reader)
	_ = result.Reader.Close()
	if err != nil || string(body) != "raw" || result.Size != 3 {
		t.Fatalf("DownloadFile() = %q size=%d err=%v", body, result.Size, err)
	}
}

// TestClientUsesHTTPSByDefault points a default client at a fake that only
// speaks http. The SDK must then dial the hosts the region query returns over
// https and fail, instead of sending credentials and tokens in the clear. The
// fake's UC host is an explicit http:// address, which the SDK keeps as given,
// so the region query itself stays plain here; only the hosts it returns are
// covered.
func TestClientUsesHTTPSByDefault(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	client.insecureHTTP = false
	fake.Put("a.txt", []byte("hello"), "text/plain")

	ops := []struct {
		name string
		do   func() error
	}{
		{"stat", func() error { _, err := client.StatFile(t.Context(), "a.txt"); return err }},
		{"list", func() error { _, _, err := client.ListFiles(t.Context(), "", "", 0); return err }},
		{"download", func() error { _, err := client.DownloadFile(t.Context(), "a.txt"); return err }},
		{"upload", func() error { _, err := client.UploadFile(t.Context(), strings.NewReader("x"), "b.txt"); return err }},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			if err := op.do(); err == nil {
				t.Fatal("expected an error: the http-only fake must be unreachable over https")
			}
		})
	}
	if _, ok := fake.Object("b.txt"); ok {
		t.Fatal("upload reached the http-only fake")
	}
}

// UploadFile streams a long body that cannot seek through a multipart upload
// instead of reading it into memory for a form upload; a seekable body or a
// short one is form-uploaded. Either way the upload replaces an existing key.
func TestClientUploadFileStreamsLongBodies(t *testing.T) {
	const partSize = 4 << 20
	multipart := []string{"InitiateMultipartUpload", "UploadPart", "UploadPart", "CompleteMultipartUpload"}
	tests := []struct {
		name     string
		size     int
		seekable bool
		want     []string
	}{
		{name: "empty stream", size: 0, want: []string{"PostObject"}},
		{name: "short stream", size: 10, want: []string{"PostObject"}},
		{name: "stream of exactly one part", size: partSize, want: []string{"PostObject"}},
		{name: "long stream", size: partSize + 1, want: multipart},
		{name: "long seekable body", size: partSize + 1, seekable: true, want: []string{"PostObject"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, fake := newFakeClient(t, Config{})
			fake.Put("doc.txt", []byte("original"), "text/plain")
			data := bytes.Repeat([]byte("0123456789"), tt.size/10+1)[:tt.size]
			var body io.Reader = bytes.NewReader(data)
			if !tt.seekable {
				// io.MultiReader hides Seek, as a request body would.
				body = io.MultiReader(body)
			}

			key, err := client.UploadFile(t.Context(), body, "doc.txt")
			if err != nil {
				t.Fatalf("UploadFile() error = %v", err)
			}
			if key != "doc.txt" {
				t.Fatalf("UploadFile() key = %q", key)
			}
			if got := fake.Ops(); !slices.Equal(got, tt.want) {
				t.Fatalf("upload requests = %v, want %v", got, tt.want)
			}
			if obj, ok := fake.Object("doc.txt"); !ok || !bytes.Equal(obj.Data, data) {
				t.Fatalf("stored object mismatch: ok=%v len=%d, want len %d", ok, len(obj.Data), len(data))
			}
		})
	}
}

// A long stream that fails part way leaves the existing object in place: the
// multipart upload is never completed.
func TestClientUploadFileFailedStreamKeepsObject(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	fake.Put("doc.txt", []byte("original"), "text/plain")

	failing := io.MultiReader(bytes.NewReader(make([]byte, 5<<20)), iotest.ErrReader(errors.New("stream dropped")))
	if _, err := client.UploadFile(t.Context(), failing, "doc.txt"); err == nil {
		t.Fatal("UploadFile(failing reader) succeeded, want an error")
	}
	if slices.Contains(fake.Ops(), "CompleteMultipartUpload") {
		t.Fatalf("upload requests = %v, want no completion", fake.Ops())
	}
	if obj, ok := fake.Object("doc.txt"); !ok || string(obj.Data) != "original" {
		t.Fatalf("stored object = %q exists=%v, want %q", obj.Data, ok, "original")
	}
}

func TestClientCopySameKeyAndFakeSameKeyParity(t *testing.T) {
	client, fake := newFakeClient(t, Config{})
	ctx := t.Context()

	if err := client.CopyFile(ctx, "missing.txt", "missing.txt", true); !errors.Is(err, storageerr.ErrNotFound) {
		t.Fatalf("CopyFile(missing->missing) = %v, want ErrNotFound", err)
	}
	fake.Put("doc.txt", []byte("body"), "text/plain")
	if err := client.CopyFile(ctx, "doc.txt", "doc.txt", false); !errors.Is(err, storageerr.ErrDestExists) {
		t.Fatalf("CopyFile(same, overwrite=false) = %v, want ErrDestExists", err)
	}
	if err := client.CopyFile(ctx, "doc.txt", "doc.txt", true); err != nil {
		t.Fatalf("CopyFile(same, overwrite=true) = %v, want nil", err)
	}
}

func TestQiniuPlainScopedAndValidation(t *testing.T) {
	_, _ = newFakeClient(t, Config{})
	other, err := NewClient(Config{AccessKey: "other-ak", PublicBase: "https://cdn.example.com"})
	if err != nil {
		t.Fatalf("NewClient(other-ak) error = %v", err)
	}
	if other.insecureHTTP {
		t.Fatal("qiniuplain affected a client with a different AccessKey")
	}

	client, fake := newFakeClient(t, Config{})
	if _, err := client.UploadFile(t.Context(), nil, "nil.txt"); err == nil {
		t.Fatal("UploadFile(nil reader) succeeded, want error")
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.UploadFile(canceledCtx, strings.NewReader("x"), "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("UploadFile(canceled) error = %v, want context.Canceled", err)
	}
	if _, err := client.StatFile(canceledCtx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StatFile(canceled) error = %v, want context.Canceled", err)
	}
	if _, _, err := client.ListFiles(canceledCtx, "", "", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListFiles(canceled) error = %v, want context.Canceled", err)
	}
	if _, err := client.IsFileExists(canceledCtx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("IsFileExists(canceled) error = %v, want context.Canceled", err)
	}
	if _, err := client.DownloadFile(canceledCtx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("DownloadFile(canceled) error = %v, want context.Canceled", err)
	}
	if err := client.DeleteFile(canceledCtx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("DeleteFile(canceled) error = %v, want context.Canceled", err)
	}
	if err := client.MoveFile(canceledCtx, "a.txt", "b.txt", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("MoveFile(canceled) error = %v, want context.Canceled", err)
	}
	if err := client.CopyFile(canceledCtx, "a.txt", "b.txt", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("CopyFile(canceled) error = %v, want context.Canceled", err)
	}

	localHTML := filepath.Join(t.TempDir(), "payload.html")
	if err := os.WriteFile(localHTML, []byte("<b>hi</b>"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := client.UploadLocalFile(canceledCtx, localHTML, "blobs/opaque"); !errors.Is(err, context.Canceled) {
		t.Fatalf("UploadLocalFile(canceled) error = %v, want context.Canceled", err)
	}
	if _, err := client.UploadLocalFile(t.Context(), localHTML, "blobs/opaque"); err != nil {
		t.Fatalf("UploadLocalFile() error = %v", err)
	}
	obj, ok := fake.Object("blobs/opaque")
	if !ok {
		t.Fatal("stored object blobs/opaque missing")
	}
	if strings.Contains(obj.MIME, "html") {
		t.Fatalf("stored MIME = %q, must not sniff local .html extension", obj.MIME)
	}

	var nilCtx context.Context
	files, next, err := client.ListFiles(nilCtx, "///blobs/", "", 10)
	if err != nil {
		t.Fatalf("ListFiles(nil ctx) error = %v", err)
	}
	if next != "" || !slices.Equal(fileKeys(files), []string{"blobs/opaque"}) {
		t.Fatalf("ListFiles(///blobs/) = %v, %q, want [blobs/opaque], empty", fileKeys(files), next)
	}
}

func fileKeys(files []storage.FileInfo) []string {
	keys := make([]string, len(files))
	for i, file := range files {
		keys[i] = file.Key
	}
	return keys
}
