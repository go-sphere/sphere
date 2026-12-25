package httpz

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/go-sphere/httpx"
)

// WithFormOptions contains configuration for file upload handling via multipart forms.
// Its fields are unexported; configure it only through WithFormOption values
// passed to WithFormFileReader or WithFormFileBytes.
type WithFormOptions struct {
	maxSize         int64
	fileFormKey     string
	allowExtensions map[string]struct{}
}

// WithFormOption is a functional option for configuring file upload behavior.
// A nil WithFormOption is ignored.
type WithFormOption func(*WithFormOptions)

func newWithFormOptions(opts ...WithFormOption) *WithFormOptions {
	defaults := &WithFormOptions{
		maxSize:     10 * 1024 * 1024, // 10MB
		fileFormKey: "file",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(defaults)
		}
	}
	return defaults
}

// WithFormMaxSize sets the maximum file size allowed for uploads.
// The size is specified in bytes. It also limits the request body to maxSize
// plus 1 MiB of multipart overhead (boundaries, part headers and other form
// fields), as httpx.LimitBody does. A non-positive value disables both checks;
// combined with WithFormFileBytes that means an unbounded in-memory read, so
// only use it when the body is otherwise bounded.
func WithFormMaxSize(maxSize int64) WithFormOption {
	return func(options *WithFormOptions) {
		options.maxSize = maxSize
	}
}

// WithFormFileKey sets the form field name for file uploads.
// The default field name is "file".
func WithFormFileKey(key string) WithFormOption {
	return func(options *WithFormOptions) {
		options.fileFormKey = key
	}
}

// WithFormAllowExtensions restricts file uploads to specific file extensions.
// Extensions are matched case-insensitively. A later call replaces any
// previous allowlist; passing no valid extensions clears the restriction so
// all file types are allowed.
func WithFormAllowExtensions(extensions ...string) WithFormOption {
	return func(options *WithFormOptions) {
		allowed := make(map[string]struct{}, len(extensions))
		for _, ext := range extensions {
			ext = strings.ToLower(strings.TrimSpace(ext))
			if ext == "" || ext == "." {
				continue
			}
			if !strings.HasPrefix(ext, ".") {
				ext = "." + ext
			}
			allowed[ext] = struct{}{}
		}
		if len(allowed) == 0 {
			options.allowExtensions = nil
			return
		}
		options.allowExtensions = allowed
	}
}

// WithFormFileReader wraps a multipart-upload handler as an httpx JSON handler.
// The inner handler receives an io.ReadSeekCloser (closed after return) and
// the original filename. Default max size is 10MiB; default form key is "file".
// Options are resolved once, when the handler is built.
//
// A body over the maximum size plus multipart overhead (see WithFormMaxSize) is
// rejected with 413: before it is read when Content-Length declares it, and
// otherwise (chunked) at the read that passes the limit. A file larger than the
// maximum size is rejected with 413 after parsing. A Context without
// httpx.BodyLimiter gets only the check after parsing. A missing form field or malformed multipart body and a disallowed extension are
// rejected with 400. All rejections happen before the inner handler runs. The
// inner handler's result is rendered as described on WithJson.
func WithFormFileReader[T any](handler func(ctx httpx.Context, file io.ReadSeekCloser, filename string) (T, error), options ...WithFormOption) httpx.Handler {
	// The options are fixed once the handler is built, so resolve them here
	// rather than allocating a fresh set on every request.
	opts := newWithFormOptions(options...)
	return WithJson(func(ctx httpx.Context) (T, error) {
		var zero T
		if opts.maxSize > 0 {
			if limiter, ok := httpx.AsBodyLimiter(ctx); ok {
				// A sum past MaxInt64 turns negative, which means no limit.
				if err := limiter.LimitBody(opts.maxSize + multipartOverhead); err != nil {
					return zero, uploadError(err)
				}
			}
		}
		file, err := ctx.FormFile(opts.fileFormKey)
		if err != nil {
			return zero, uploadError(err)
		}
		if opts.maxSize > 0 && file.Size > opts.maxSize {
			return zero, fileTooLargeError(file.Filename)
		}
		if opts.allowExtensions != nil {
			ext := filepath.Ext(file.Filename)
			if _, ok := opts.allowExtensions[strings.ToLower(ext)]; !ok {
				return zero, httpx.BadRequestError(
					errors.New("FileError:FILE_EXTENSION_NOT_ALLOWED"),
					"File extension not allowed: "+ext,
				)
			}
		}
		read, err := file.Open()
		if err != nil {
			return zero, err
		}
		defer func() {
			_ = read.Close()
		}()
		return handler(ctx, read, file.Filename)
	})
}

// multipartOverhead is how far a multipart body may exceed the file size limit.
const multipartOverhead = 1 << 20

// uploadError classifies a failure to read the upload: 413 over the body limit,
// otherwise 400, because a missing field or malformed multipart body is the
// client's fault and an unclassified error would render as 500.
func uploadError(err error) error {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return fileTooLargeError("")
	}
	return httpx.BadRequestError(err, "invalid multipart file upload")
}

func fileTooLargeError(filename string) error {
	message := "File size exceeds maximum allowed size"
	if filename != "" {
		message += ": " + filename
	}
	return httpx.WithStatus(http.StatusRequestEntityTooLarge, errors.New("FileError:FILE_TOO_LARGE"), message)
}

// WithFormFileBytes is WithFormFileReader that reads the whole file into memory
// before calling the inner handler. Prefer WithFormFileReader for large files.
// The same options, defaults, and 400/413 rejections apply.
func WithFormFileBytes[T any](handler func(ctx httpx.Context, file []byte, filename string) (T, error), options ...WithFormOption) httpx.Handler {
	return WithFormFileReader(func(ctx httpx.Context, file io.ReadSeekCloser, filename string) (T, error) {
		var zero T
		all, err := readAllPreSized(file)
		if err != nil {
			return zero, err
		}
		return handler(ctx, all, filename)
	}, options...)
}

func readAllPreSized(r io.ReadSeeker) ([]byte, error) {
	cur, curErr := r.Seek(0, io.SeekCurrent)
	end, endErr := r.Seek(0, io.SeekEnd)
	if curErr == nil {
		if _, err := r.Seek(cur, io.SeekStart); err != nil {
			return nil, err
		}
	}
	if curErr != nil || endErr != nil || end <= cur {
		return io.ReadAll(r)
	}
	const maxPrealloc = 10 << 20
	buf := bytes.NewBuffer(make([]byte, 0, min(end-cur, maxPrealloc)))
	if _, err := buf.ReadFrom(r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
