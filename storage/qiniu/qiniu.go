package qiniu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-sphere/sphere/storage"
	"github.com/go-sphere/sphere/storage/internal/qiniuplain"
	"github.com/go-sphere/sphere/storage/storageerr"
	"github.com/go-sphere/sphere/storage/urlhandler"
	"github.com/qiniu/go-sdk/v7/auth/qbox"
	qiniuStorage "github.com/qiniu/go-sdk/v7/storage"
)

// Config holds the configuration parameters for Qiniu Cloud Object Storage integration.
type Config struct {
	AccessKey string `json:"access_key" yaml:"access_key"` // Qiniu access key for authentication
	SecretKey string `json:"secret_key" yaml:"secret_key"` // Qiniu secret key for authentication

	Bucket       string                       `json:"bucket" yaml:"bucket"`               // Storage bucket name
	Dir          string                       `json:"dir" yaml:"dir"`                     // Prefix directory for keys created by GenerateUploadAuth
	UploadNaming storage.UploadNamingStrategy `json:"upload_naming" yaml:"upload_naming"` // Upload file naming strategy for GenerateUploadAuth; empty means random_ext

	// UploadTTL is the default validity window for generated upload tokens, and
	// also the ceiling for UploadAuthRequest.TTL. A zero value falls back to
	// defaultUploadTTL.
	UploadTTL time.Duration `json:"upload_ttl" yaml:"upload_ttl"`
	// MimeLimit restricts the accepted content types for token uploads using
	// Qiniu's mimeLimit syntax (e.g. "image/*;video/*"). An empty value applies
	// DefaultMimeLimit; set it to AnyMimeLimit to accept every content type.
	MimeLimit string `json:"mime_limit" yaml:"mime_limit"`

	PublicBase string `json:"public_base" yaml:"public_base"` // Required absolute http(s) base URL (bucket domain) for GenerateURL
}

const (
	// DefaultMimeLimit is applied when Config.MimeLimit is empty. Uploads land in
	// a CDN-fronted public bucket under a client-influenced key, so restricting
	// the declared content type is the safer default; opt out with AnyMimeLimit.
	DefaultMimeLimit = "image/*;video/*"
	// AnyMimeLimit disables MIME restrictions for token uploads. Note that Qiniu
	// only validates the Content-Type the client declares, never the bytes it
	// sends, so neither value is a substitute for validating uploads server side.
	AnyMimeLimit = "*/*"
)

// defaultUploadTTL is the upload token validity used when Config.UploadTTL is
// unset. It matches the default the Qiniu SDK would otherwise apply, but is
// stated here so the ceiling for UploadAuthRequest.TTL does not depend on it.
const defaultUploadTTL = time.Hour

// Client is a Kodo storage.CDNStorage: token upload auth, public URLs, and
// server-side upload/download/delete/move/copy. It also implements
// storage.FileStater and storage.FileLister. Create it with NewClient; it has
// no Close.
type Client struct {
	urlhandler.Handler           // Embedded URL handler for public file access
	config             Config    // Qiniu configuration
	mac                *qbox.Mac // Authentication credentials

	// insecureHTTP makes SDK calls use http instead of https. It is set only
	// while the plain-http Kodo fake is running (see qiniuplain).
	insecureHTTP bool
}

// sdkConfig returns a new SDK config for one SDK object. It selects https
// because the SDK defaults to http, which would expose the access key, upload
// tokens and object data. It is fresh on every call because NewBucketManager
// mutates the config it is given.
func (n *Client) sdkConfig() *qiniuStorage.Config {
	return &qiniuStorage.Config{UseHTTPS: !n.insecureHTTP}
}

// NewClient creates a new Qiniu storage client with the provided configuration.
// It initializes the URL handler for public file access and sets up authentication.
// It does not contact Qiniu, so bad credentials surface on the first operation.
// An empty MimeLimit becomes DefaultMimeLimit.
// It returns an error unless PublicBase is an absolute http or https URL.
func NewClient(conf Config) (*Client, error) {
	// urlhandler accepts a path for same-origin serving, but Qiniu objects are
	// only reachable through the bucket domain.
	if strings.HasPrefix(conf.PublicBase, "/") {
		return nil, fmt.Errorf("qiniu: public base %q must be an absolute http or https URL", conf.PublicBase)
	}
	handler, err := urlhandler.NewHandler(conf.PublicBase)
	if err != nil {
		return nil, err
	}
	// Normalize the MIME policy once so GenerateUploadAuth can use it verbatim:
	// empty means "unset" and takes the restrictive default, while AnyMimeLimit
	// is the explicit opt out and maps to the empty PutPolicy field Qiniu reads
	// as "no restriction".
	switch conf.MimeLimit {
	case "":
		conf.MimeLimit = DefaultMimeLimit
	case AnyMimeLimit:
		conf.MimeLimit = ""
	}
	mac := qbox.NewMac(conf.AccessKey, conf.SecretKey)
	return &Client{
		Handler: *handler,
		config:  conf,
		mac:     mac,

		insecureHTTP: qiniuplain.Enabled(conf.AccessKey),
	}, nil
}

// GenerateImageURL creates a URL for accessing an image with the specified width using Qiniu's image processing.
// It replaces the URL's query with "imageView2/2/w/<width>/q/75" (fit within
// width pixels, quality 75). It returns "" when GenerateURL does.
func (n *Client) GenerateImageURL(key string, width int) string {
	uri := n.GenerateURL(key)
	if uri == "" {
		return ""
	}
	res, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	res.RawQuery = fmt.Sprintf("imageView2/2/w/%d/q/75", width)
	return res.String()
}

// GenerateUploadAuth creates a secure upload token for direct client uploads to Qiniu.
// It generates the storage key using configured naming strategy and returns token, key, and public URL.
// Token validity defaults to Config.UploadTTL (else defaultUploadTTL); req.TTL
// may shorten it but never extend it. Accepted content types follow
// Config.MimeLimit, which NewClient normalizes to DefaultMimeLimit when empty.
func (n *Client) GenerateUploadAuth(_ context.Context, req storage.UploadAuthRequest) (storage.UploadAuthResult, error) {
	fileName, err := storage.BuildUploadFileName(req.FileName, n.config.UploadNaming)
	if err != nil {
		return storage.UploadAuthResult{}, err
	}
	key, err := storage.JoinUploadKey(n.config.Dir, req.Dir, fileName)
	if err != nil {
		return storage.UploadAuthResult{}, err
	}
	key, err = storage.NormalizeKey(key)
	if err != nil {
		return storage.UploadAuthResult{}, err
	}
	put := &qiniuStorage.PutPolicy{
		Scope:      n.config.Bucket + ":" + key,
		InsertOnly: 1,
		MimeLimit:  n.config.MimeLimit,
	}
	// Despite the "deadline" JSON name, PutPolicy.Expires is a *relative* number
	// of seconds: the SDK adds time.Now() to it while signing. Leaving it zero
	// would let the SDK apply its own default, so the TTL is truncated to whole
	// seconds and sub-second values are raised to one second rather than
	// becoming zero and silently widening the token to an hour.
	seconds := uint64(storage.ResolveUploadTTL(req.TTL, n.config.UploadTTL, defaultUploadTTL).Seconds())
	if seconds == 0 {
		seconds = 1
	}
	put.Expires = seconds
	return storage.UploadAuthResult{
		Authorization: storage.UploadAuthorization{
			Type:   storage.UploadAuthorizationTypeToken,
			Value:  put.UploadToken(n.mac),
			Method: http.MethodPost,
		},
		File: storage.UploadFileInfo{
			Key: key,
			URL: n.GenerateURL(key),
		},
	}, nil
}

// serverUploadToken signs a token for a server-side upload of key. The scope
// names the key: a bucket-only scope is insert-only on Kodo, so re-uploading an
// existing key with different content would fail with 614 instead of
// replacing it as every other driver does.
func (n *Client) serverUploadToken(key string) string {
	put := &qiniuStorage.PutPolicy{
		Scope: n.config.Bucket + ":" + key,
	}
	return put.UploadToken(n.mac)
}

// UploadFile uploads data from a reader to Qiniu Cloud Object Storage with the specified key.
// It uses a key-scoped token, so it overwrites an existing object, and
// Config.MimeLimit does not apply. It returns the stored key.
//
// A seekable file is sent with one form upload, streamed from file. Any other
// reader is buffered up to 4 MiB: a body that ends within that is
// form-uploaded, and a longer one is sent as a multipart upload of 4 MiB parts,
// so memory stays bounded by the SDK's part queue whatever the body's length.
func (n *Client) UploadFile(ctx context.Context, file io.Reader, key string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return "", err
	}
	if file == nil {
		return "", errors.New("qiniu: nil file reader")
	}
	upToken := n.serverUploadToken(key)
	ret := qiniuStorage.PutRet{}
	if seeker, ok := file.(io.ReadSeeker); ok && seekableFromStart(seeker) {
		err = qiniuStorage.NewFormUploader(n.sdkConfig()).Put(ctx, &ret, upToken, key, seeker, -1, nil)
	} else {
		err = n.uploadStream(ctx, &ret, upToken, key, file)
	}
	if err != nil {
		return "", err
	}
	return ret.Key, nil
}

// resumablePartSize is the part size of UploadFile's multipart uploads, and
// the most of a non-seekable body it buffers before choosing between a form
// upload and a multipart upload.
const resumablePartSize = 4 << 20

// uploadStream uploads a body that cannot seek. The SDK's form uploader would
// read such a body into memory whole, so only a body that fits one part is
// form-uploaded; a longer one goes through the resumable (multipart) uploader,
// which reads it part by part.
func (n *Client) uploadStream(ctx context.Context, ret *qiniuStorage.PutRet, upToken, key string, file io.Reader) error {
	// Read the head into a buffer that grows with the body rather than one
	// sized for the largest case: most uploads are far smaller than a part.
	head, err := io.ReadAll(io.LimitReader(file, resumablePartSize+1))
	if err != nil {
		return err
	}
	if len(head) <= resumablePartSize {
		return qiniuStorage.NewFormUploader(n.sdkConfig()).Put(ctx, ret, upToken, key, bytes.NewReader(head), int64(len(head)), nil)
	}
	body := io.MultiReader(bytes.NewReader(head), file)
	return qiniuStorage.NewResumeUploaderV2(n.sdkConfig()).PutWithoutSize(ctx, ret, upToken, key, body,
		&qiniuStorage.RputV2Extra{PartSize: resumablePartSize})
}

// seekableFromStart reports whether seeker really seeks and is positioned at
// its start; a pipe wrapped in *os.File satisfies io.Seeker but fails to. The
// SDK's form uploader rewinds the body to offset 0 before sending it, so a
// reader that has been partly consumed would upload the bytes already read as
// well, under a checksum computed for the remainder. It is uploaded as a
// stream instead, which reads from the current position like every other
// driver.
func seekableFromStart(seeker io.Seeker) bool {
	offset, err := seeker.Seek(0, io.SeekCurrent)
	return err == nil && offset == 0
}

// UploadLocalFile uploads an existing local file to Qiniu Cloud Object Storage with the specified key.
// Overwrite and MIME behavior match UploadFile.
func (n *Client) UploadLocalFile(ctx context.Context, file string, key string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return "", err
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return n.UploadFile(ctx, f, key)
}

// StatFile returns lightweight metadata for a file without downloading its body.
// It implements storage.FileStater by reusing the Qiniu stat call.
// A missing key fails with storageerr.ErrNotFound. ctx is not honored: the SDK
// call has no context variant.
func (n *Client) StatFile(ctx context.Context, key string) (storage.FileInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return storage.FileInfo{}, err
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return storage.FileInfo{}, err
	}
	manager := qiniuStorage.NewBucketManager(n.mac, n.sdkConfig())
	info, err := manager.Stat(n.config.Bucket, key)
	if err != nil {
		if isNotFoundError(err) {
			return storage.FileInfo{}, storageerr.ErrNotFound
		}
		return storage.FileInfo{}, err
	}
	return storage.FileInfo{
		Key:     key,
		MIME:    info.MimeType,
		Size:    info.Fsize,
		ModTime: putTime(info.PutTime),
	}, nil
}

// putTime converts a Qiniu upload time, which counts 100 ns units since the
// Unix epoch.
func putTime(t int64) time.Time {
	return time.Unix(0, t*100)
}

// ListFiles enumerates objects under prefix with cursor-based pagination.
// It implements storage.FileLister on top of the Qiniu list API, using the
// marker as the cursor. The returned next cursor is non-empty only when more
// objects remain. limit is clamped to 1000; a non-positive limit means 1000.
// Keys not in storage.NormalizeKey form are skipped, so a page can hold fewer
// files than the backend returned, or none, while more remain.
func (n *Client) ListFiles(ctx context.Context, prefix, cursor string, limit int) ([]storage.FileInfo, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	manager := qiniuStorage.NewBucketManager(n.mac, n.sdkConfig())
	ret, hasNext, err := manager.ListFilesWithContext(ctx, n.config.Bucket,
		// A prefix is not a key: an empty prefix means "list everything", so it
		// is only stripped of leading separators rather than normalized.
		qiniuStorage.ListInputOptionsPrefix(strings.TrimLeft(prefix, "/")),
		qiniuStorage.ListInputOptionsMarker(cursor),
		qiniuStorage.ListInputOptionsLimit(limit),
	)
	if err != nil {
		return nil, "", err
	}
	if ret == nil {
		return nil, "", nil
	}
	files := make([]storage.FileInfo, 0, len(ret.Items))
	for _, item := range ret.Items {
		if isAddressableKey(item.Key) {
			files = append(files, storage.FileInfo{
				Key:     item.Key,
				MIME:    item.MimeType,
				Size:    item.Fsize,
				ModTime: putTime(item.PutTime),
			})
		}
	}
	next := ""
	if hasNext {
		next = ret.Marker
	}
	return files, next, nil
}

// IsFileExists checks whether a file exists in the Qiniu Cloud Object Storage bucket.
// A missing key reports (false, nil). ctx is not honored.
func (n *Client) IsFileExists(ctx context.Context, key string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return false, err
	}
	manager := qiniuStorage.NewBucketManager(n.mac, n.sdkConfig())
	_, err = manager.Stat(n.config.Bucket, key)
	if err != nil {
		if isNotFoundError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DownloadFile retrieves a file from Qiniu Cloud Object Storage.
// Returns the file reader (the caller must close it), content type, and
// content length. A missing key fails with storageerr.ErrNotFound. A body that
// ends before Size bytes reads as an error wrapping io.ErrUnexpectedEOF.
func (n *Client) DownloadFile(ctx context.Context, key string) (storage.DownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return storage.DownloadResult{}, err
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return storage.DownloadResult{}, err
	}
	manager := qiniuStorage.NewBucketManager(n.mac, n.sdkConfig())
	object, err := manager.Get(n.config.Bucket, key, &qiniuStorage.GetObjectInput{Context: ctx})
	if err != nil {
		if isDownloadNotFoundError(err) {
			return storage.DownloadResult{}, storageerr.ErrNotFound
		}
		return storage.DownloadResult{}, err
	}
	if object == nil || object.Body == nil {
		return storage.DownloadResult{}, errors.New("qiniu: download returned empty body")
	}
	// The SDK sets ContentLength from response headers before Get returns and
	// does not update it while streaming. Reuse it instead of issuing another
	// Stat, which adds a round trip and may observe a replacement object.
	size := object.ContentLength
	mime := object.ContentType
	if size < 0 || mime == "" {
		// -1 means the SDK could not determine a length (chunked transfer), and
		// it applies when the downloader switches to streaming the whole body.
		// An empty content type is the other field only the stat can supply.
		info, err := manager.Stat(n.config.Bucket, key)
		if err != nil {
			_ = object.Body.Close()
			if isDownloadNotFoundError(err) {
				return storage.DownloadResult{}, storageerr.ErrNotFound
			}
			return storage.DownloadResult{}, err
		}
		if size < 0 {
			size = info.Fsize
		}
		if mime == "" {
			mime = info.MimeType
		}
	}
	return storage.DownloadResult{
		Reader: &sizeCheckedReader{ReadCloser: object.Body, key: key, remaining: size},
		MIME:   mime,
		Size:   size,
	}, nil
}

// sizeCheckedReader turns a body that ends before the reported size into
// io.ErrUnexpectedEOF. The SDK streams downloads through a pipe that it closes
// with a nil error before reporting a failure (ETag mismatch, a failed ranged
// GET), so without this check a broken download reads as a short body
// followed by a clean EOF.
type sizeCheckedReader struct {
	io.ReadCloser
	key       string
	remaining int64
}

func (r *sizeCheckedReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.remaining -= int64(n)
	if errors.Is(err, io.EOF) && r.remaining > 0 {
		return n, fmt.Errorf("qiniu: download of %q ended %d bytes short: %w", r.key, r.remaining, io.ErrUnexpectedEOF)
	}
	return n, err
}

// DeleteFile removes a file from the Qiniu Cloud Object Storage bucket.
// Deletion is idempotent: a key that does not exist reports success.
// ctx is not honored.
func (n *Client) DeleteFile(ctx context.Context, key string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return err
	}
	manager := qiniuStorage.NewBucketManager(n.mac, n.sdkConfig())
	err = manager.Delete(n.config.Bucket, key)
	if err != nil {
		// Qiniu reports a missing key as 612; the delete contract is idempotent,
		// so treat "already gone" as success.
		if isNotFoundError(err) {
			return nil
		}
		return err
	}
	return nil
}

// MoveFile relocates a file from source to destination key within the Qiniu bucket
// using Kodo's server-side move. A missing source fails with
// storageerr.ErrNotFound; an existing destination with overwrite false fails
// with storageerr.ErrDestExists. A move onto itself is a no-op when the source
// exists. ctx is not honored.
func (n *Client) MoveFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceKey, err := storage.NormalizeKey(sourceKey)
	if err != nil {
		return err
	}
	destinationKey, err = storage.NormalizeKey(destinationKey)
	if err != nil {
		return err
	}
	// A move onto itself is a no-op whatever overwrite says. Without this,
	// overwrite=false reached Kodo, which answers 614 because the
	// "destination" (the source itself) exists.
	if sourceKey == destinationKey {
		exists, err := n.IsFileExists(ctx, sourceKey)
		if err != nil {
			return err
		}
		if !exists {
			return storageerr.ErrNotFound
		}
		return nil
	}
	manager := qiniuStorage.NewBucketManager(n.mac, n.sdkConfig())
	err = manager.Move(n.config.Bucket, sourceKey, n.config.Bucket, destinationKey, overwrite)
	if err != nil {
		if isNotFoundError(err) {
			return storageerr.ErrNotFound
		}
		if !overwrite && isDestinationExistsError(err) {
			return storageerr.ErrDestExists
		}
		return err
	}
	return nil
}

// CopyFile duplicates a file from source to destination key within the Qiniu bucket.
// A missing source fails with storageerr.ErrNotFound; an existing destination
// with overwrite false fails with storageerr.ErrDestExists. Copying a key onto
// itself leaves the object unchanged (or fails with storageerr.ErrDestExists
// when overwrite is false) without issuing a copy request. ctx is not honored.
func (n *Client) CopyFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceKey, err := storage.NormalizeKey(sourceKey)
	if err != nil {
		return err
	}
	destinationKey, err = storage.NormalizeKey(destinationKey)
	if err != nil {
		return err
	}
	// Qiniu RS copy returns 400 when source and destination entries are equal;
	// resolve same-key copies via stat to match the shared storage contract.
	if sourceKey == destinationKey {
		exists, err := n.IsFileExists(ctx, sourceKey)
		if err != nil {
			return err
		}
		if !exists {
			return storageerr.ErrNotFound
		}
		if !overwrite {
			return storageerr.ErrDestExists
		}
		return nil
	}
	manager := qiniuStorage.NewBucketManager(n.mac, n.sdkConfig())
	err = manager.Copy(n.config.Bucket, sourceKey, n.config.Bucket, destinationKey, overwrite)
	if err != nil {
		if isNotFoundError(err) {
			return storageerr.ErrNotFound
		}
		if !overwrite && isDestinationExistsError(err) {
			return storageerr.ErrDestExists
		}
		return err
	}
	return nil
}

// isAddressableKey reports whether the rest of the API can reach key: it must
// already be in storage.NormalizeKey form, which every method applies.
func isAddressableKey(key string) bool {
	normalized, err := storage.NormalizeKey(key)
	return err == nil && normalized == key
}

// isNotFoundError reports a missing key on the bucket-management (rs) API, which
// answers with Qiniu's own 612 status rather than an HTTP 404.
func isNotFoundError(err error) bool {
	if errors.Is(err, qiniuStorage.ErrNoSuchFile) {
		return true
	}
	var respErr *qiniuStorage.ErrorInfo
	if !errors.As(err, &respErr) {
		return false
	}
	return respErr != nil && respErr.Code == 612
}

// isDownloadNotFoundError reports a missing key on the download path. Downloads
// go through the object source rather than the rs API, so a missing key comes
// back as a plain HTTP 404 that the 612 check above does not recognise; without
// this the caller cannot tell "no such object" from a transport failure, and an
// HTTP handler answers 500 where it should answer 404. The 612 case is still
// accepted because the same helper guards the stat performed alongside the
// download.
func isDownloadNotFoundError(err error) bool {
	if isNotFoundError(err) {
		return true
	}
	var respErr *qiniuStorage.ErrorInfo
	if !errors.As(err, &respErr) {
		return false
	}
	return respErr != nil && respErr.Code == http.StatusNotFound
}

func isDestinationExistsError(err error) bool {
	var respErr *qiniuStorage.ErrorInfo
	if !errors.As(err, &respErr) {
		return false
	}
	return respErr != nil && respErr.Code == 614
}
