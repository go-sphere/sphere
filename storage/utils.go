package storage

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/go-sphere/sphere/storage/storageerr"
	"github.com/google/uuid"
)

// ResolveUploadTTL picks the validity window for a generated upload
// authorization. configTTL (or defaultTTL when configTTL is unset) acts as a
// ceiling rather than a mere fallback: a request may ask for a shorter-lived
// credential but can never extend one. UploadAuthRequest.TTL is therefore safe
// to populate from client-supplied input, which cannot widen the window a
// deployment configured.
func ResolveUploadTTL(reqTTL, configTTL, defaultTTL time.Duration) time.Duration {
	ceiling := configTTL
	if ceiling <= 0 {
		ceiling = defaultTTL
	}
	if reqTTL > 0 && reqTTL < ceiling {
		return reqTTL
	}
	return ceiling
}

func containsDotDotSegment(raw string) bool {
	for segment := range strings.SplitSeq(raw, "/") {
		if segment == ".." {
			return true
		}
	}
	return false
}

// BuildUploadFileName builds the stored file name for a client-supplied
// fileName according to strategy; an empty strategy means
// UploadNamingStrategyRandomExt. The result is a single name, not a key: pass
// it to JoinUploadKey.
//
// It returns an error when fileName is blank or invalid (for example ".", "..",
// trailing "/", ".." segments, or NUL bytes), when strategy is unknown, or
// when UploadNamingStrategyOriginal is used with a name whose base is not a
// usable file name. UploadNamingStrategyRandomExt output differs on every
// call; the other strategies are deterministic.
func BuildUploadFileName(fileName string, strategy UploadNamingStrategy) (string, error) {
	fileName = strings.TrimSpace(fileName)
	if fileName == "" {
		return "", invalidUploadName("file_name is required")
	}
	if strings.ContainsRune(fileName, '\x00') || strings.HasSuffix(fileName, "/") || containsDotDotSegment(fileName) {
		return "", invalidUploadName("invalid file_name")
	}
	base := path.Base(fileName)
	if base == "." || base == ".." || base == "/" || strings.TrimSpace(base) == "" {
		return "", invalidUploadName("invalid file_name")
	}
	if strategy == "" {
		strategy = UploadNamingStrategyRandomExt
	}

	fileExt := path.Ext(base)
	switch strategy {
	case UploadNamingStrategyRandomExt:
		return uuid.NewString() + fileExt, nil
	case UploadNamingStrategyHashExt:
		sum := md5.Sum([]byte(base))
		return hex.EncodeToString(sum[:]) + fileExt, nil
	case UploadNamingStrategyOriginal:
		return base, nil
	default:
		return "", errors.New("unsupported upload naming strategy")
	}
}

// JoinUploadKey joins configured prefix dir, business dir and file name into a safe key.
//
// prefixDir is the deployment-configured directory (leading slashes are
// dropped); bizDir is a caller-chosen subdirectory and must be relative. Both
// may be empty. fileName must be a non-empty relative path. Any component that
// would climb out with ".." is rejected, so the result always stays under
// prefixDir. Separators are cleaned, for example
// JoinUploadKey("/uploads/", "avatars", "a.png") returns "uploads/avatars/a.png".
func JoinUploadKey(prefixDir string, bizDir string, fileName string) (string, error) {
	fileName = strings.TrimSpace(fileName)
	if fileName == "" {
		return "", invalidUploadName("file_name is required")
	}
	if strings.ContainsRune(fileName, '\x00') || strings.HasSuffix(fileName, "/") {
		return "", invalidUploadName("invalid file_name")
	}
	if path.IsAbs(fileName) {
		return "", invalidUploadName("file_name must be relative")
	}
	if containsDotDotSegment(fileName) {
		return "", invalidUploadName("invalid file_name")
	}
	base := path.Base(fileName)
	if base == "." || base == ".." || base == "/" || strings.TrimSpace(base) == "" {
		return "", invalidUploadName("invalid file_name")
	}
	fileName = path.Clean(fileName)
	if fileName == "." || fileName == ".." || strings.HasPrefix(fileName, "../") {
		return "", invalidUploadName("invalid file_name")
	}

	prefix, err := normalizeUploadDir(prefixDir, false, "prefix_dir")
	if err != nil {
		return "", err
	}
	biz, err := normalizeUploadDir(bizDir, true, "biz_dir")
	if err != nil {
		return "", err
	}

	key := path.Join(prefix, biz, fileName)
	if prefix != "" && key != prefix && !strings.HasPrefix(key, prefix+"/") {
		return "", fmt.Errorf("upload key escaped prefix_dir: %q", key)
	}
	return key, nil
}

func normalizeUploadDir(raw string, rejectAbs bool, field string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	if rejectAbs && path.IsAbs(value) {
		return "", uploadDirError(field, field+" must be relative")
	}
	// TrimLeft, not TrimPrefix: one leading slash is not the only way to write a
	// root-anchored path. "//uploads" keeps its leading slash through a single
	// TrimPrefix and through Clean, so JoinUploadKey would return the absolute
	// key "/uploads/..." — which the local driver folds to "uploads/..." and the
	// verbatim drivers keep, i.e. the same logical key on two different objects.
	value = strings.TrimLeft(value, "/")
	if strings.ContainsRune(value, '\x00') {
		return "", uploadDirError(field, field+" is invalid")
	}
	if containsDotDotSegment(value) {
		return "", uploadDirError(field, field+" must not contain parent path")
	}
	value = path.Clean(value)
	if value == "." {
		return "", nil
	}
	if value == ".." || strings.HasPrefix(value, "../") {
		return "", uploadDirError(field, field+" must not contain parent path")
	}
	return value, nil
}

// invalidUploadNameError is an invalid client-supplied upload name or
// directory. It keeps the message of the check that failed and matches
// storageerr.ErrFileNameInvalid, so a handler that returns it from an upload
// authorization renders a 400, like every other invalid name, instead of a 500.
type invalidUploadNameError struct{ msg string }

func (e invalidUploadNameError) Error() string { return e.msg }

func (e invalidUploadNameError) Is(target error) bool { return target == storageerr.ErrFileNameInvalid }

func invalidUploadName(msg string) error { return invalidUploadNameError{msg} }

// uploadDirError is the error for a bad upload directory. biz_dir comes from
// the client and is an invalid name; prefix_dir is deployment configuration,
// where a bad value is the server's fault and stays a plain error.
func uploadDirError(field, msg string) error {
	if field == "biz_dir" {
		return invalidUploadName(msg)
	}
	return errors.New(msg)
}

// NormalizeKey returns the canonical form of an object key, or an error when the
// key cannot address an object.
//
// Every driver applies this at its entry points, and UploadFile returns the
// normalized key, so a key persisted by one backend addresses the same object on
// another. Invalid keys fail with storageerr.ErrFileNameInvalid.
//
// The rules are:
//   - a leading "/" is dropped, so "/a" and "a" are the same object
//   - repeated separators collapse and "." segments are removed
//   - a trailing "/" is removed
//   - a ".." segment is rejected rather than resolved, so a key can never
//     traverse out of its prefix
//   - a key that normalizes to nothing is rejected
//
// "\" is an ordinary character here, not a separator, because it is an ordinary
// character in an object key: "..\..\x" is a single valid segment. Only the
// local driver maps keys onto a filesystem where "\" separates (on Windows),
// and the containment check in local's resolveKeyPath is what keeps such a key from
// resolving outside the root. Callers that need a key to mean the same thing on
// every driver should avoid backslashes.
func NormalizeKey(key string) (string, error) {
	if strings.ContainsRune(key, '\x00') {
		return "", storageerr.ErrFileNameInvalid
	}
	trimmed := strings.TrimPrefix(key, "/")
	if trimmed == "" {
		return "", storageerr.ErrFileNameInvalid
	}
	// Checked before cleaning: path.Clean resolves ".." against the preceding
	// segment, which would silently turn a traversal attempt into a valid key
	// somewhere else rather than refusing it.
	if containsDotDotSegment(trimmed) {
		return "", storageerr.ErrFileNameInvalid
	}
	cleaned := strings.TrimPrefix(path.Clean(trimmed), "/")
	if cleaned == "" || cleaned == "." {
		return "", storageerr.ErrFileNameInvalid
	}
	return cleaned, nil
}
