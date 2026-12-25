package fileserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/cache/nscache"
	"github.com/go-sphere/sphere/storage"
	"github.com/go-sphere/sphere/storage/storageerr"
	"github.com/go-sphere/sphere/storage/urlhandler"
)

// Config holds HTTP adapter settings. PutBase and GetBase are required.
// KeyTTL of 0 becomes 5 minutes and is also the ceiling for
// UploadAuthRequest.TTL.
type Config struct {
	// PutBase is where RegisterFileUploader's router is mounted: an absolute
	// http(s) URL, or a path such as "/files" when clients load it from the same
	// origin. Upload URLs are PutBase joined with a one-time token.
	PutBase string `json:"put_base" yaml:"put_base"`
	// GetBase is where RegisterFileDownloader's router is mounted, in the same
	// forms as PutBase; GenerateURL joins keys onto it.
	GetBase string `json:"get_base" yaml:"get_base"`
	// KeyTTL is how long a one-time upload token stays valid, and also the
	// ceiling for UploadAuthRequest.TTL. A non-positive value falls back to defaultKeyTTL.
	KeyTTL time.Duration `json:"key_ttl" yaml:"key_ttl"`
	// Dir is the prefix directory for keys created by GenerateUploadAuth.
	Dir string `json:"dir" yaml:"dir"`
	// UploadNaming selects how GenerateUploadAuth names files; empty means
	// storage.UploadNamingStrategyRandomExt.
	UploadNaming storage.UploadNamingStrategy `json:"upload_naming" yaml:"upload_naming"`
}

// defaultKeyTTL is the one-time upload token validity used when Config.KeyTTL
// is unset.
const defaultKeyTTL = 5 * time.Minute

// FileServer is an HTTP adapter over any storage.Storage plus a
// cache.ByteCache of one-time PUT tokens. It is not an S3 driver.
//
// It implements storage.CDNStorage: the Storage methods delegate to the
// wrapped store unchanged, the URLHandler methods use Config.GetBase, and
// GenerateUploadAuth issues one-time upload URLs under Config.PutBase. It
// does not implement storage.FileStater or storage.FileLister even when the
// wrapped store does. Create it with NewCDNAdapter.
type FileServer struct {
	opts   *options
	config Config
	// cache holds the upload tokens. It is the injected cache wrapped in the
	// uploadTokenNamespace, so the public PUT route, which redeems whatever
	// key the URL carries, cannot read or delete other entries of a shared
	// cache.
	cache cache.ByteCache
	// rawCache is the injected cache itself; only Close uses it.
	rawCache cache.ByteCache
	store    storage.Storage
	handler  storage.URLHandler

	closeOnce sync.Once
	closeErr  error
}

// uploadTokenNamespace prefixes every upload token key in the cache.
const uploadTokenNamespace = "sphere-upload-token"

// NewCDNAdapter constructs a FileServer that wraps store with one-time PUT
// tokens stored in cache under the "sphere-upload-token:" key prefix. PutBase, GetBase, cache, and store are required;
// a missing one, or a base that is neither an absolute http(s) URL nor a path
// starting with "/", or has a query or fragment, is an error. A non-positive KeyTTL becomes
// 5 minutes. The cache stays owned by the caller unless WithOwnedCache is
// given (including closing an owned cache if construction fails). It is not a CDN or S3 driver; the name is historical.
func NewCDNAdapter(conf Config, cache cache.ByteCache, store storage.Storage, options ...Option) (*FileServer, error) {
	opts := newOptions(options...)
	if isNilInterface(cache) {
		return nil, errors.New("cache is required")
	}
	closeOwned := func(err error) (*FileServer, error) {
		if opts.ownsCache {
			if closeErr := cache.Close(); closeErr != nil {
				return nil, errors.Join(err, closeErr)
			}
		}
		return nil, err
	}
	if isNilInterface(store) {
		return closeOwned(errors.New("store is required"))
	}
	if conf.PutBase == "" {
		return closeOwned(errors.New("put_base is required"))
	}
	if conf.GetBase == "" {
		return closeOwned(errors.New("get_base is required"))
	}
	// PutBase follows the rules of GetBase; only the check is needed here.
	if _, err := urlhandler.NewHandler(conf.PutBase); err != nil {
		return closeOwned(fmt.Errorf("put_base: %w", err))
	}
	if conf.KeyTTL <= 0 {
		conf.KeyTTL = defaultKeyTTL
	}
	handler, err := urlhandler.NewHandler(conf.GetBase)
	if err != nil {
		return closeOwned(fmt.Errorf("get_base: %w", err))
	}
	return &FileServer{
		opts:     opts,
		config:   conf,
		cache:    nscache.NewNSCache(uploadTokenNamespace, cache),
		rawCache: cache,
		store:    store,
		handler:  handler,
	}, nil
}

// Close releases the resources this FileServer owns: with WithOwnedCache it
// closes the injected cache, and without it Close does nothing, because the
// cache and the store belong to the caller. The store is never closed.
//
// Close is idempotent and safe to call concurrently; it reports the cache's
// own close error, and callers that keep using the adapter afterwards see the
// cache's closed error (cache.ErrClosed for the in-memory driver) on the
// upload-token path.
func (a *FileServer) Close() error {
	a.closeOnce.Do(func() {
		if a.opts.ownsCache {
			a.closeErr = a.rawCache.Close()
		}
	})
	return a.closeErr
}

// GenerateURL returns the public download URL for key under Config.GetBase;
// see urlhandler.Handler.GenerateURL. params are ignored.
func (a *FileServer) GenerateURL(key string, params ...url.Values) string {
	return a.handler.GenerateURL(key, params...)
}

// GenerateURLs returns GenerateURL for each key, in order.
func (a *FileServer) GenerateURLs(keys []string, params ...url.Values) []string {
	return a.handler.GenerateURLs(keys, params...)
}

// ExtractKeyFromURL extracts the key from a URL under Config.GetBase, or ""
// when the URL does not match; see urlhandler.Handler.ExtractKeyFromURL.
func (a *FileServer) ExtractKeyFromURL(uri string) string {
	return a.handler.ExtractKeyFromURL(uri)
}

// ExtractKeyFromURLWithMode is urlhandler.Handler.ExtractKeyFromURLWithMode
// against Config.GetBase.
func (a *FileServer) ExtractKeyFromURLWithMode(uri string, strict bool) (string, error) {
	return a.handler.ExtractKeyFromURLWithMode(uri, strict)
}

// UploadFile delegates to the wrapped store's UploadFile.
func (a *FileServer) UploadFile(ctx context.Context, file io.Reader, key string) (string, error) {
	return a.store.UploadFile(ctx, file, key)
}

// UploadLocalFile delegates to the wrapped store's UploadLocalFile.
func (a *FileServer) UploadLocalFile(ctx context.Context, file string, key string) (string, error) {
	return a.store.UploadLocalFile(ctx, file, key)
}

// IsFileExists delegates to the wrapped store's IsFileExists.
func (a *FileServer) IsFileExists(ctx context.Context, key string) (bool, error) {
	return a.store.IsFileExists(ctx, key)
}

// DownloadFile delegates to the wrapped store's DownloadFile; the caller
// closes the returned reader.
func (a *FileServer) DownloadFile(ctx context.Context, key string) (storage.DownloadResult, error) {
	return a.store.DownloadFile(ctx, key)
}

// DeleteFile delegates to the wrapped store's DeleteFile.
func (a *FileServer) DeleteFile(ctx context.Context, key string) error {
	return a.store.DeleteFile(ctx, key)
}

// MoveFile delegates to the wrapped store's MoveFile.
func (a *FileServer) MoveFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	return a.store.MoveFile(ctx, sourceKey, destinationKey, overwrite)
}

// CopyFile delegates to the wrapped store's CopyFile.
func (a *FileServer) CopyFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	return a.store.CopyFile(ctx, sourceKey, destinationKey, overwrite)
}

// GenerateUploadAuth creates temporary upload authorization for client-side uploads.
// It derives the key from req (Config.Dir, req.Dir, and the naming strategy),
// stores a one-time token for it in the cache, and returns
// Authorization{Type: URL, Method: PUT, Value: PutBase/<token>} plus the key
// and its GetBase URL. The token expires after Config.KeyTTL, or req.TTL if
// shorter. The client must then send the raw body to that URL, which only
// works once RegisterFileUploader is mounted at PutBase.
func (a *FileServer) GenerateUploadAuth(ctx context.Context, req storage.UploadAuthRequest) (storage.UploadAuthResult, error) {
	fileName, err := storage.BuildUploadFileName(req.FileName, a.config.UploadNaming)
	if err != nil {
		return storage.UploadAuthResult{}, err
	}
	key, err := storage.JoinUploadKey(a.config.Dir, req.Dir, fileName)
	if err != nil {
		return storage.UploadAuthResult{}, err
	}
	key, err = storage.NormalizeKey(key)
	if err != nil {
		return storage.UploadAuthResult{}, err
	}
	// The configured token TTL is the ceiling; req.TTL may only shorten it.
	ttl := storage.ResolveUploadTTL(req.TTL, a.config.KeyTTL, defaultKeyTTL)
	newToken, err := a.opts.createFileKey(ctx)
	if err != nil {
		return storage.UploadAuthResult{}, err
	}
	if err := validateUploadToken(newToken); err != nil {
		return storage.UploadAuthResult{}, err
	}
	uri, err := url.JoinPath(a.config.PutBase, newToken)
	if err != nil {
		return storage.UploadAuthResult{}, err
	}
	if err := a.cache.SetWithTTL(ctx, newToken, []byte(key), ttl); err != nil {
		return storage.UploadAuthResult{}, err
	}
	return storage.UploadAuthResult{
		Authorization: storage.UploadAuthorization{
			Type:   storage.UploadAuthorizationTypeURL,
			Value:  uri,
			Method: http.MethodPut,
		},
		File: storage.UploadFileInfo{
			Key: key,
			URL: a.GenerateURL(key),
		},
	}, nil
}

// RegisterFileDownloader registers GET and HEAD /*filename on route, serving
// DownloadFile(filename) with its MIME type and size. HEAD answers the same
// status and headers, Content-Length included, without a body and without
// reading the object; httpx does not answer HEAD for a GET route. When the
// store's reader is an io.ReadSeeker of known size, a single byte range is
// honored as httpx.ServeContent documents (206, or 416 beyond the end); other
// readers are always served whole. Mount route at the path of Config.GetBase.
// Responses carry X-Content-Type-Options: nosniff and, unless WithInlineDownload is set, Content-Disposition:
// attachment; with WithCacheControl they also carry Cache-Control. A missing
// object answers 404 and an invalid key 400.
//
// Downloads are public: whoever knows a key can read the object. To restrict
// them, put authentication middleware on route or serve the bytes from a
// handler of your own through DownloadFile.
func (a *FileServer) RegisterFileDownloader(route httpx.Router) {
	cacheControl := a.opts.downloadCacheControl
	inlineDownload := a.opts.inlineDownload
	// The named wildcard registers as-is on every adapter; do not pass it
	// through FixWildcardPathIfNeed, whose anonymous form httpx rejects.
	handler := func(ctx httpx.Context) error {
		filename := normalizeWildcardParam(ctx.Param("filename"))
		if filename == "" {
			return httpx.NewNotFoundError("filename is required")
		}
		result, err := a.store.DownloadFile(ctx.Context(), filename)
		if err != nil {
			if errors.Is(err, storageerr.ErrNotFound) {
				return httpx.NotFoundError(err)
			}
			// A traversal-shaped or otherwise invalid key is the client's
			// fault. The storage sentinels carry no HTTP status, so both
			// cases are mapped here explicitly rather than left to the
			// application's error parser.
			if errors.Is(err, storageerr.ErrFileNameInvalid) {
				return httpx.BadRequestError(err)
			}
			return httpx.InternalServerError(err)
		}
		if cacheControl != "" {
			ctx.SetHeader("Cache-Control", cacheControl)
		}
		// This endpoint serves user-uploaded bytes under a content type derived from
		// the key's extension, so .html and .svg come back as text/html and
		// image/svg+xml and execute on the origin serving GetBase. A key with no
		// type of its own is served as application/octet-stream: left empty,
		// net/http would sniff the body and label uploaded HTML text/html on the
		// server side, where nosniff cannot help. nosniff stops the browser from
		// upgrading the type further, and attachment disposition stops the
		// declared type from rendering at all. See WithInlineDownload for opting
		// out.
		ctx.SetHeader("X-Content-Type-Options", "nosniff")
		if !inlineDownload {
			ctx.SetHeader("Content-Disposition", contentDisposition(filename))
		}
		mimeType := cmp.Or(result.MIME, "application/octet-stream")
		// ServeContent needs the exact size, which a driver may not know.
		if content, ok := result.Reader.(io.ReadSeeker); ok && result.Size >= 0 {
			return httpx.ServeContent(ctx, mimeType, result.Size, content)
		}
		if ctx.Method() == http.MethodHead {
			// DataFromReader sets Content-Length from size, so an empty body
			// gives HEAD the length without reading the object.
			_ = result.Reader.Close()
			return ctx.DataFromReader(200, mimeType, http.NoBody, result.Size)
		}
		// result.Reader is expected to be closed by httpx.DataFromReader, so we don't close it here.
		return ctx.DataFromReader(200, mimeType, result.Reader, result.Size)
	}
	route.Handle(http.MethodGet, "/*filename", handler)
	route.Handle(http.MethodHead, "/*filename", handler)
}

// contentDisposition builds an attachment disposition for key. The filename
// parameter is produced by mime.FormatMediaType, which quotes and encodes it;
// when that fails (an un-encodable name) the bare "attachment" is returned,
// since forcing the download matters and the name does not. Formatting it by
// hand would risk injecting a header value from a client-controlled key.
func contentDisposition(key string) string {
	name := path.Base(key)
	if name == "." || name == "/" {
		return "attachment"
	}
	if formatted := mime.FormatMediaType("attachment", map[string]string{"filename": name}); formatted != "" {
		return formatted
	}
	return "attachment"
}

// RegisterFileUploader registers PUT /:key on route, where key is a token
// issued by GenerateUploadAuth. Mount route at the path of Config.PutBase.
// The token is consumed on first use, even if the upload then fails; an
// unknown or expired token answers 400, and so do a body that breaks off
// before its end and a key the store refuses (storageerr.ErrFileNameInvalid).
// A body over WithMaxUploadSize answers 413 (see that option for when the
// token survives). Any other failure to store it is a 500. On success the raw
// request body is stored under the authorized key and the response is a
// httpz.DataResponse[UploadResult] JSON envelope.
func (a *FileServer) RegisterFileUploader(route httpx.Router) {
	route.Handle(http.MethodPut, "/:key", func(ctx httpx.Context) error {
		key := ctx.Param("key")
		if key == "" {
			return httpx.NewBadRequestError("key is required")
		}
		// Validated before the token is spent: GetDel consumes it, and a request
		// that cannot be served anyway should not be the reason a client's upload
		// URL goes dead.
		body := ctx.BodyReader()
		if body == nil {
			return httpx.NewBadRequestError("empty request body")
		}
		limit := a.opts.maxUploadSize
		if limit > 0 {
			declared, err := strconv.ParseInt(ctx.Header("Content-Length"), 10, 64)
			if err == nil && declared > limit {
				return uploadTooLargeError()
			}
		}
		// GetDel consumes the token atomically. Reading and then deleting left a
		// window in which two concurrent requests both saw the token as valid,
		// so a single-use upload URL could be redeemed more than once.
		//
		// The token is spent even when the upload below fails: a retry needs a new
		// authorization. That keeps a failed attempt from restoring a URL that a
		// caller could still be racing on, at the cost of one extra round trip.
		filename, found, err := a.cache.GetDel(ctx.Context(), key)
		if err != nil {
			return httpx.InternalServerError(err)
		}
		if !found {
			return httpx.NewBadRequestError("key expires or not found")
		}
		source := &uploadBody{r: body}
		var reader io.Reader = source
		var limited *limitedBody
		if limit > 0 {
			limited = &limitedBody{r: source, remaining: limit}
			reader = limited
		}
		uploadKey, err := a.UploadFile(ctx.Context(), reader, string(filename))
		if limited != nil && limited.exceeded {
			// A store that ignored the read error must not keep a truncated object.
			if err == nil {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.Context()), 10*time.Second)
				_ = a.store.DeleteFile(cleanupCtx, uploadKey)
				cancel()
			}
			return uploadTooLargeError()
		}
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				return uploadTooLargeError()
			}
			// A client that disconnects mid-upload is not a server failure.
			if source.err != nil || errors.Is(err, storageerr.ErrFileNameInvalid) {
				return httpx.BadRequestError(err)
			}
			return httpx.InternalServerError(err)
		}
		return defaultUploadSuccessWithData(ctx, uploadKey, a.GenerateURL(uploadKey))
	})
}

var errUploadTooLarge = errors.New("fileserver: upload exceeds maximum size")

func uploadTooLargeError() error {
	return httpx.WithStatus(http.StatusRequestEntityTooLarge, errUploadTooLarge, "upload exceeds maximum size")
}

// uploadBody records why reading the request body failed. A store reports that
// failure as its own upload error, where it looks like a failure to write.
type uploadBody struct {
	r   io.Reader
	err error
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	return n, err
}

// limitedBody passes through at most remaining bytes and fails with
// errUploadTooLarge once the underlying reader yields more.
type limitedBody struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (l *limitedBody) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, errUploadTooLarge
	}
	// Ask for one byte past the limit so an oversize body is detected without
	// waiting for EOF, without overflowing when remaining == math.MaxInt64.
	if len(p) > 0 && int64(len(p))-1 > l.remaining {
		p = p[:int(l.remaining)+1]
	}
	n, err := l.r.Read(p)
	if int64(n) > l.remaining {
		l.exceeded = true
		n = int(l.remaining)
		l.remaining = 0
		return n, errUploadTooLarge
	}
	l.remaining -= int64(n)
	return n, err
}

// normalizeWildcardParam strips leading "/" characters a wildcard parameter can
// carry for repeated separators ("//a.png" matches with "/a.png"). httpx now
// strips one for an ordinary path on every adapter, and storage.NormalizeKey
// trims leading slashes again, so this keeps the empty-filename guard above
// meaningful: keys like "//" reach empty and answer 404 instead of an
// invalid-name 400.
func normalizeWildcardParam(raw string) string {
	return strings.TrimLeft(raw, "/")
}

func validateUploadToken(token string) error {
	if token == "" || token == "." || token == ".." {
		return errors.New("fileserver: invalid upload token")
	}
	for _, r := range token {
		if r <= 0x20 || r >= 0x7f || r == '/' || r == '\\' || r == '?' || r == '#' || r == '%' {
			return errors.New("fileserver: invalid upload token")
		}
	}
	return nil
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return rv.IsNil()
	default:
		return false
	}
}
