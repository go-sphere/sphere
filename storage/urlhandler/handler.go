package urlhandler

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/go-sphere/sphere/storage"
)

// ErrHostVerificationFailed is returned in strict mode when a URL's host
// (with default ports for http/https considered equal) or path prefix does not
// match the public base.
var ErrHostVerificationFailed = errors.New("not verify host")

// ErrInvalidKeyPath is returned when an extracted key is one no storage driver
// accepts (a ".." path segment, a NUL byte). Persisting such a key would
// diverge from the object it can never address.
var ErrInvalidKeyPath = errors.New("invalid key path")

// Handler provides URL generation and key extraction for storage backends.
// It manages the relationship between storage keys and their public URLs.
// Create it with NewHandler. A Handler is immutable after construction and
// safe for concurrent use; s3, qiniu, and fileserver embed or wrap it to
// implement storage.URLHandler.
type Handler struct {
	publicURLBase string
	basePath      string
	publicURL     *url.URL
}

// NewHandler creates a new URL handler with the specified public base: an
// absolute http or https URL such as "https://cdn.example.com/assets", or a
// path such as "/files" for files served from the same origin as the page that
// links to them. A trailing slash is ignored. Any other form, or a base with a
// query or fragment, is an error.
func NewHandler(public string) (*Handler, error) {
	base, err := url.Parse(public)
	if err != nil {
		return nil, err
	}
	absolute := (base.Scheme == "http" || base.Scheme == "https") && base.Host != ""
	pathOnly := strings.HasPrefix(public, "/") && !strings.HasPrefix(public, "//")
	if !absolute && !pathOnly {
		return nil, fmt.Errorf("urlhandler: public base %q must be an absolute http or https URL, or a path starting with a single slash", public)
	}
	if base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, fmt.Errorf("urlhandler: public base %q must not contain query or fragment", public)
	}
	if base.Path != "" {
		cleanPath := path.Clean("/" + strings.TrimPrefix(base.Path, "/"))
		if cleanPath == "/" {
			base.Path = ""
			base.RawPath = ""
		} else if cleanPath != strings.TrimRight(base.Path, "/") {
			base.Path = cleanPath
			base.RawPath = ""
		}
	}
	baseStr := base.String()
	baseStr = strings.TrimRight(baseStr, "/")
	sanitizedPath := strings.Trim(base.EscapedPath(), "/")

	return &Handler{
		publicURLBase: baseStr,
		basePath:      sanitizedPath,
		publicURL:     base,
	}, nil
}

// GenerateURL creates a public URL for the given storage key by joining it
// onto the public base, path-escaping each "/"-separated segment so the
// result round-trips through ExtractKeyFromURL. Keys that already look like
// http:// or https:// are
// returned unchanged. It returns "" for an empty key, for a key containing a
// ".." segment or a NUL byte (a key storage.NormalizeKey rejects). Other keys
// are put in normalized form first, so "a/./b" and "a//b" give the URL of
// "a/b". The handler ignores params.
func (n *Handler) GenerateURL(key string, params ...url.Values) string {
	return n.generateURL(key)
}

// GenerateURLs creates public URLs for multiple storage keys in batch, with
// the same rules as GenerateURL; the result has one entry per key in order.
// The handler ignores params.
func (n *Handler) GenerateURLs(keys []string, params ...url.Values) []string {
	urls := make([]string, len(keys))
	for i, key := range keys {
		urls[i] = n.generateURL(key)
	}
	return urls
}

func (n *Handler) generateURL(key string) string {
	if hasHttpScheme(key) {
		return key
	}
	if n == nil {
		return ""
	}
	// The URL addresses the key the drivers store the object under, so the same
	// rule applies here: a key no driver accepts ("..", NUL, nothing) gets no
	// URL, and one that normalizes ("a/./b", "a//b") gets the URL of its
	// normalized form instead of one that maps back to a different key.
	key, err := storage.NormalizeKey(key)
	if err != nil {
		return ""
	}
	// Escape each segment directly so a literal "%" or "?"/"#" in a key
	// round-trips through ExtractKeyFromURL instead of being decoded or
	// interpreted as query/fragment delimiters.
	var sb strings.Builder
	sb.Grow(len(n.publicURLBase) + 1 + len(key))
	sb.WriteString(n.publicURLBase)
	for segment := range strings.SplitSeq(key, "/") {
		sb.WriteByte('/')
		sb.WriteString(url.PathEscape(segment))
	}
	return sb.String()
}

// ExtractKeyFromURLWithMode extracts the storage key from a URL.
// An empty uri yields "". With a path base such as "/files", a value under that
// path is a URL: the base is stripped and the remainder is path-unescaped.
// Any other value without a URL scheme and without a
// protocol-relative "//host" prefix is treated as a key: its leading "/" is
// dropped and it is returned as is. Protocol-relative URLs ("//host/...") and
// non-HTTP(S) schemes (such as "ftp://..." or "file:///...") are rejected.
// For an HTTP(S) URL, a non-empty host is required; the public base path is
// stripped and the remainder is path-unescaped. When strict is true, the URL
// host must match the public base and the path must be under that base;
// otherwise ErrHostVerificationFailed is returned. When strict is false, any
// non-empty host is accepted, the base path is stripped when the path starts
// with it, and otherwise the whole path becomes the key. The key is returned in
// the normalized form storage.NormalizeKey gives it ("a//b/" becomes "a/b"), so
// it equals the key UploadFile returned for the object. A key with a ".." segment
// or a NUL byte fails with ErrInvalidKeyPath.
func (n *Handler) ExtractKeyFromURLWithMode(uri string, strict bool) (string, error) {
	if uri == "" {
		return "", nil
	}
	if strings.HasPrefix(uri, "//") && strings.TrimLeft(uri, "/") != "" {
		return "", fmt.Errorf("urlhandler: protocol-relative URL %q is not supported", uri)
	}
	underPathBase := n.underPathBase(uri)
	if !underPathBase && !hasHttpScheme(uri) {
		if hasSchemePrefix(uri) {
			return "", fmt.Errorf("urlhandler: unsupported URL scheme in %q", uri)
		}
		return normalizeExtracted(strings.TrimLeft(uri, "/"))
	}

	u, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	switch {
	case underPathBase: // neither side has a host to compare
	case strict:
		if !sameHost(u, n.publicURL) {
			return "", ErrHostVerificationFailed
		}
	case u.Host == "":
		return "", fmt.Errorf("urlhandler: URL %q has empty host", uri)
	}
	escapedPath := strings.TrimLeft(u.EscapedPath(), "/")

	if basePath := n.basePath; basePath != "" {
		switch {
		case escapedPath == basePath: // request path matches base exactly, so the key is empty
			escapedPath = ""
		case strings.HasPrefix(escapedPath, basePath+"/"): // request path is under base path, remove the prefix
			escapedPath = strings.TrimLeft(escapedPath[len(basePath)+1:], "/")
		case strict: // base path mismatch in strict mode, reject
			return "", ErrHostVerificationFailed
		}
	}

	key, err := url.PathUnescape(escapedPath)
	if err != nil {
		return "", err
	}
	return normalizeExtracted(strings.TrimLeft(key, "/"))
}

// underPathBase reports whether uri is the path base itself or a URL GenerateURL
// makes from it, such as "/files/a.png" for "/files".
func (n *Handler) underPathBase(uri string) bool {
	return n.publicURL.Host == "" &&
		(uri == n.publicURLBase || strings.HasPrefix(uri, n.publicURLBase+"/"))
}

// normalizeExtracted returns the key storage.NormalizeKey makes of a key read
// from a URL, so it equals the key UploadFile returned for the object; an empty
// key (the URL addressed the base itself) stays empty. A key the drivers refuse,
// which could never address an object, fails with ErrInvalidKeyPath.
func normalizeExtracted(key string) (string, error) {
	if key == "" {
		return "", nil
	}
	normalized, err := storage.NormalizeKey(key)
	if err != nil {
		return "", ErrInvalidKeyPath
	}
	return normalized, nil
}

// ExtractKeyFromURL extracts the storage key from a URL with strict host verification enabled.
// Returns an empty string if host verification fails or if there's a parsing error.
// Use ExtractKeyFromURLWithMode to distinguish those failures.
func (n *Handler) ExtractKeyFromURL(uri string) string {
	key, err := n.ExtractKeyFromURLWithMode(uri, true)
	if err != nil {
		return ""
	}
	return key
}

func sameHost(target, base *url.URL) bool {
	if target == nil || base == nil {
		return false
	}
	if !strings.EqualFold(target.Hostname(), base.Hostname()) {
		return false
	}

	userPort := target.Port()
	if userPort == defaultPortForScheme(target.Scheme) {
		userPort = ""
	}
	basePort := base.Port()
	if basePort == defaultPortForScheme(base.Scheme) {
		basePort = ""
	}
	return userPort == basePort
}

func hasHttpScheme(uri string) bool {
	return hasPrefixFold(uri, "http://") || hasPrefixFold(uri, "https://")
}

func hasSchemePrefix(uri string) bool {
	scheme, _, ok := strings.Cut(uri, "://")
	if !ok || scheme == "" {
		return false
	}
	for i := range len(scheme) {
		c := scheme[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if i == 0 {
			if !isAlpha {
				return false
			}
			continue
		}
		isRest := isAlpha || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
		if !isRest {
			return false
		}
	}
	return true
}

func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	return strings.EqualFold(s[:len(prefix)], prefix)
}

func defaultPortForScheme(s string) string {
	switch strings.ToLower(s) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}
