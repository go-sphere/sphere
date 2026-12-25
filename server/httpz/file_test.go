package httpz

import (
	"bytes"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/httpxmock"
)

// uploadContext builds a context over a real multipart request carrying one
// file under the "file" field, so FormFile parses exactly what the framework
// would hand the wrapper.
func uploadContext(tb testing.TB, filename string, content []byte) *httpxmock.Context {
	tb.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		tb.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		tb.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return httpxmock.New(req)
}

// TestWithFormFileReader pins the upload validation chain: missing form field,
// oversize file, and disallowed extension must all reject before the handler
// runs; a valid upload must reach it with the original filename.
func TestWithFormFileReader(t *testing.T) {
	t.Run("missing form field surfaces the error", func(t *testing.T) {
		// A request with no multipart body is what a missing field looks like.
		ctx := httpxmock.New(nil)
		handler := WithFormFileReader(func(httpx.Context, io.ReadSeekCloser, string) (string, error) {
			t.Fatal("handler must not run")
			return "", nil
		})

		// The wrapper renders the error through the standard error response
		// path instead of returning it, classified as a client error.
		if err := handler(ctx); err != nil {
			t.Fatalf("handler: %v", err)
		}
		if ctx.StatusCode() != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", ctx.StatusCode(), http.StatusBadRequest)
		}
	})

	t.Run("oversize file is rejected", func(t *testing.T) {
		ctx := uploadContext(t, "big.bin", bytes.Repeat([]byte("x"), 100))
		handler := WithFormFileReader(func(httpx.Context, io.ReadSeekCloser, string) (string, error) {
			t.Fatal("handler must not run")
			return "", nil
		}, WithFormMaxSize(10))

		if err := handler(ctx); err != nil {
			t.Fatalf("handler: %v", err)
		}
		if ctx.StatusCode() != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want %d", ctx.StatusCode(), http.StatusRequestEntityTooLarge)
		}
		resp := jsonBody[ErrorResponse](t, ctx)
		if want := "File size exceeds maximum allowed size: big.bin"; resp.Message != want {
			t.Fatalf("Message = %q, want %q", resp.Message, want)
		}
	})

	t.Run("disallowed extension is rejected", func(t *testing.T) {
		ctx := uploadContext(t, "script.sh", []byte("rm -rf /"))
		handler := WithFormFileReader(func(httpx.Context, io.ReadSeekCloser, string) (string, error) {
			t.Fatal("handler must not run")
			return "", nil
		}, WithFormAllowExtensions(".jpg", ".png"))

		if err := handler(ctx); err != nil {
			t.Fatalf("handler: %v", err)
		}
		if ctx.StatusCode() != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", ctx.StatusCode(), http.StatusBadRequest)
		}
	})

	t.Run("valid upload reaches the handler", func(t *testing.T) {
		content := []byte("photo bytes")
		ctx := uploadContext(t, "photo.JPG", content)
		called := false
		handler := WithFormFileReader(func(_ httpx.Context, f io.ReadSeekCloser, name string) (string, error) {
			called = true
			all, err := io.ReadAll(f)
			if err != nil {
				t.Fatalf("reading the upload: %v", err)
			}
			if string(all) != string(content) {
				t.Errorf("content = %q, want %q", all, content)
			}
			if name != "photo.JPG" {
				t.Errorf("filename = %q, want photo.JPG", name)
			}
			return name, nil
		}, WithFormAllowExtensions(".jpg"))

		requireUploadAccepted(t, handler, ctx, &called)
	})
}

// requireUploadAccepted runs an upload handler and checks that the upload
// reached the inner handler and was answered with 200. The wrapper returns nil
// for a rejected upload too, so its return value alone proves nothing.
func requireUploadAccepted(t *testing.T, handler httpx.Handler, ctx *httpxmock.Context, called *bool) {
	t.Helper()
	if err := handler(ctx); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if !*called {
		t.Fatalf("the upload never reached the handler (status %d)", ctx.StatusCode())
	}
	if ctx.StatusCode() != http.StatusOK {
		t.Fatalf("status = %d, want %d", ctx.StatusCode(), http.StatusOK)
	}
}

// TestWithFormFileBytesPinsBytePath pins that the byte variant reads the whole
// upload into memory, and that its extension check is case-insensitive as
// documented.
func TestWithFormFileBytesPinsBytePath(t *testing.T) {
	t.Run("reads the upload", func(t *testing.T) {
		ctx := uploadContext(t, "photo.png", []byte("photo bytes"))
		called := false
		handler := WithFormFileBytes(func(_ httpx.Context, data []byte, name string) (int, error) {
			called = true
			if string(data) != "photo bytes" {
				t.Errorf("data = %q, want the upload contents", data)
			}
			if name != "photo.png" {
				t.Errorf("filename = %q, want photo.png", name)
			}
			return len(data), nil
		})

		requireUploadAccepted(t, handler, ctx, &called)
	})

	t.Run("extension check is case-insensitive", func(t *testing.T) {
		ctx := uploadContext(t, "photo.JPG", []byte("x"))
		called := false
		handler := WithFormFileBytes(func(httpx.Context, []byte, string) (int, error) {
			called = true
			return 1, nil
		}, WithFormAllowExtensions(".jpg"))

		requireUploadAccepted(t, handler, ctx, &called)
	})

	t.Run("extension check works without leading dot", func(t *testing.T) {
		ctx := uploadContext(t, "photo.png", []byte("x"))
		called := false
		handler := WithFormFileBytes(func(httpx.Context, []byte, string) (int, error) {
			called = true
			return 1, nil
		}, WithFormAllowExtensions("png", "jpg"))

		requireUploadAccepted(t, handler, ctx, &called)
	})

	t.Run("empty extension list allows everything", func(t *testing.T) {
		ctx := uploadContext(t, "weird.bin", []byte("x"))
		called := false
		handler := WithFormFileBytes(func(httpx.Context, []byte, string) (int, error) {
			called = true
			return 1, nil
		}, WithFormAllowExtensions())

		requireUploadAccepted(t, handler, ctx, &called)
	})
}

// TestWithFormOptionsDefaults pins the documented defaults so a config change
// here is deliberate.
func TestWithFormOptionsDefaults(t *testing.T) {
	opts := newWithFormOptions()
	if opts.maxSize != 10*1024*1024 {
		t.Errorf("default maxSize = %d, want 10MB", opts.maxSize)
	}
	if opts.fileFormKey != "file" {
		t.Errorf("default form key = %q, want file", opts.fileFormKey)
	}
	if opts.allowExtensions != nil {
		t.Errorf("default extension allowlist = %v, want nil (allow all)", opts.allowExtensions)
	}

	custom := newWithFormOptions(WithFormMaxSize(1), WithFormFileKey("avatar"), WithFormAllowExtensions(".PNG"))
	if custom.maxSize != 1 || custom.fileFormKey != "avatar" {
		t.Fatalf("custom options not applied: %+v", custom)
	}
	if _, ok := custom.allowExtensions[".png"]; !ok {
		t.Errorf("extensions must be lowercased: %v", custom.allowExtensions)
	}

	overridden := newWithFormOptions(WithFormAllowExtensions(".jpg", ".png"), WithFormAllowExtensions(".gif"))
	if len(overridden.allowExtensions) != 1 {
		t.Fatalf("later WithFormAllowExtensions must replace earlier list, got %v", overridden.allowExtensions)
	}
	if _, ok := overridden.allowExtensions[".gif"]; !ok {
		t.Fatalf("expected .gif only, got %v", overridden.allowExtensions)
	}

	cleared := newWithFormOptions(WithFormAllowExtensions(".jpg"), WithFormAllowExtensions())
	if cleared.allowExtensions != nil {
		t.Fatalf("empty WithFormAllowExtensions must clear previous list, got %v", cleared.allowExtensions)
	}
}

// TestWithFormFileReaderDeclaredLengthTooLarge pins that a body declaring a
// Content-Length beyond the file limit plus multipart overhead is rejected
// with 413 without parsing the multipart body.
func TestWithFormFileReaderDeclaredLengthTooLarge(t *testing.T) {
	const limit = 10
	body := &countingReader{r: bytes.NewReader(bytes.Repeat([]byte("x"), limit+multipartOverhead+1))}
	req := httptest.NewRequest(http.MethodPost, "/upload", body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
	req.ContentLength = limit + multipartOverhead + 1
	ctx := httpxmock.New(req)
	handler := WithFormFileReader(func(httpx.Context, io.ReadSeekCloser, string) (string, error) {
		t.Fatal("handler must not run")
		return "", nil
	}, WithFormMaxSize(limit))

	if err := handler(ctx); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if ctx.StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", ctx.StatusCode(), http.StatusRequestEntityTooLarge)
	}
	if body.n != 0 {
		t.Fatalf("read %d body bytes before rejecting, want 0", body.n)
	}

	t.Run("within overhead is parsed", func(t *testing.T) {
		ctx := uploadContext(t, "a.txt", []byte("small"))
		ctx.Request().ContentLength = limit + multipartOverhead
		called := false
		handler := WithFormFileReader(func(httpx.Context, io.ReadSeekCloser, string) (string, error) {
			called = true
			return "", nil
		}, WithFormMaxSize(limit))
		if err := handler(ctx); err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !called {
			t.Fatalf("handler did not run; status %d", ctx.StatusCode())
		}
	})
}

// TestWithFormFileReaderStopsReadingChunkedBody pins that the limit also holds
// for a body that does not declare its length: it is refused at the read that
// passes the limit instead of after all of it was stored.
func TestWithFormFileReaderStopsReadingChunkedBody(t *testing.T) {
	const limit = 10
	head := "--xyz\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\n\r\n"
	body := &countingReader{r: io.MultiReader(strings.NewReader(head), bytes.NewReader(make([]byte, 8*multipartOverhead)))}
	req := httptest.NewRequest(http.MethodPost, "/upload", body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
	ctx := httpxmock.New(req)
	handler := WithFormFileReader(func(httpx.Context, io.ReadSeekCloser, string) (string, error) {
		t.Error("handler must not run")
		return "", nil
	}, WithFormMaxSize(limit))

	if err := handler(ctx); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if ctx.StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", ctx.StatusCode(), http.StatusRequestEntityTooLarge)
	}
	if body.n > 2*multipartOverhead {
		t.Fatalf("read %d body bytes, want to stop just past the %d byte limit", body.n, limit+multipartOverhead)
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestWithFormFileReaderOverflowMaxBytesAndNilOption(t *testing.T) {
	t.Run("nil option is skipped", func(t *testing.T) {
		opts := newWithFormOptions(nil, WithFormMaxSize(42), nil)
		if opts.maxSize != 42 {
			t.Fatalf("maxSize = %d, want 42", opts.maxSize)
		}
	})

	t.Run("large maxSize does not overflow Content-Length check", func(t *testing.T) {
		ctx := uploadContext(t, "ok.txt", []byte("hello"))
		called := false
		handler := WithFormFileReader(func(httpx.Context, io.ReadSeekCloser, string) (string, error) {
			called = true
			return "ok", nil
		}, WithFormMaxSize(math.MaxInt64))
		if err := handler(ctx); err != nil {
			t.Fatalf("handler: %v", err)
		}
		if !called {
			t.Fatalf("handler did not run; status = %d", ctx.StatusCode())
		}
	})

	t.Run("MaxBytesError from FormFile maps to 413", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", "big.bin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(bytes.Repeat([]byte("a"), 256)); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader(buf.Bytes()))
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Body = http.MaxBytesReader(httptest.NewRecorder(), req.Body, 32)
		ctx := httpxmock.New(req)

		handler := WithFormFileReader(func(httpx.Context, io.ReadSeekCloser, string) (string, error) {
			t.Fatal("handler must not run")
			return "", nil
		}, WithFormMaxSize(0))
		if err := handler(ctx); err != nil {
			t.Fatalf("handler: %v", err)
		}
		if ctx.StatusCode() != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want %d", ctx.StatusCode(), http.StatusRequestEntityTooLarge)
		}
	})

	t.Run("dot extension is ignored and WithFormFileBytes reads full payload", func(t *testing.T) {
		opts := newWithFormOptions(WithFormAllowExtensions(" . "))
		if opts.allowExtensions != nil {
			t.Fatalf("allowExtensions = %v, want nil when only bare dot given", opts.allowExtensions)
		}

		ctx := uploadContext(t, "note.txt", []byte("hello bytes"))
		var gotBytes []byte
		var gotName string
		handler := WithFormFileBytes(func(_ httpx.Context, data []byte, filename string) (string, error) {
			gotBytes = data
			gotName = filename
			return filename, nil
		}, WithFormAllowExtensions(".", ".txt"))
		if err := handler(ctx); err != nil {
			t.Fatalf("WithFormFileBytes: %v", err)
		}
		if ctx.StatusCode() != http.StatusOK || string(gotBytes) != "hello bytes" || gotName != "note.txt" {
			t.Fatalf("status=%d bytes=%q name=%q", ctx.StatusCode(), gotBytes, gotName)
		}
	})
}
