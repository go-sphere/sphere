package local

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"github.com/go-sphere/sphere/storage"
	"github.com/go-sphere/sphere/storage/storageerr"
)

// Config holds the configuration for local file storage operations.
type Config struct {
	// RootDir is the directory every key resolves under. Keys are confined to it
	// lexically, which stops traversal through "..", but symlinks already present
	// inside the directory are followed and are not checked for escaping it: the
	// contents of RootDir are assumed to be trusted and managed by this process.
	RootDir string `json:"root_dir" yaml:"root_dir"`
}

const (
	// defaultFileMode is applied to newly created files. Writes go through
	// os.CreateTemp, which opens at 0o600, so the mode is set explicitly.
	// Overwrites keep the existing file's permissions instead.
	defaultFileMode os.FileMode = 0o644
	// tmpFilePrefix marks the in-progress temporary files written by
	// writeFileAtomic. ListFiles hides them so a crash mid-write cannot leave
	// behind something that looks like a stored key, and keys whose base name
	// starts with it are rejected with storageerr.ErrFileNameInvalid.
	tmpFilePrefix = ".sphere-tmp-"
)

// writeFileAtomic streams src into destPath through a temporary file in the
// same directory followed by a rename, so a failure partway through can never
// leave the destination missing or half written; an existing destination is
// replaced only once the new contents are durable. Any overwrite policy is the
// caller's responsibility, as the rename replaces whatever is already there.
func writeFileAtomic(destPath string, src io.Reader) error {
	mode := defaultFileMode
	if stat, err := os.Stat(destPath); err == nil {
		if stat.Mode().IsRegular() {
			// Preserve the permissions of the file being replaced.
			mode = stat.Mode().Perm()
		} else if !removeEmptyDir(destPath) {
			return errors.New("destination exists and is not a regular file")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// Creating the temporary file in destPath's directory keeps the rename below
	// on one filesystem, where it is atomic and cannot fail with EXDEV.
	tmp, err := os.CreateTemp(filepath.Dir(destPath), tmpFilePrefix+"*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, err = io.Copy(tmp, src)
	// Chmod before Sync: the fsync persists data and mode together, so power
	// loss after the rename cannot leave the published file at CreateTemp's
	// private 0o600.
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpPath, destPath)
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	// Syncing the file only guarantees its contents; the directory entry created
	// by the rename lives in the parent directory and may still be in the page
	// cache. Without this the durability promised above holds against a process
	// crash but not against power loss, where the key could come back missing —
	// or, on an overwrite, still holding the previous contents.
	return syncDir(filepath.Dir(destPath))
}

// removeEmptyDir removes the directory at path if it is an empty directory
// (not a symlink to one) and reports whether it did. Deleting the objects under
// a key leaves their directories behind, so "a/b/c" can outlive a deleted
// "a/b/c/d"; the directory holds no object, so a key may take its place, as it
// can on object stores. A directory with content is left alone.
func removeEmptyDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	return os.Remove(path) == nil
}

// syncDir flushes a directory's own entries to disk.
//
// Every caller has already renamed the new content into place, so an error
// here means the write may not survive a power loss — not that it failed: the
// new content is published and any previous content at the key is gone. A
// caller retrying on this error overwrites rather than restores.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if closeErr := d.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	return err
}

// isMissing reports whether err means the path addresses nothing. Besides a
// missing entry that includes a parent component that is a regular file, which
// the OS reports as ENOTDIR (Windows reports it as a missing path), and a path
// component longer than the filesystem allows (ENAMETOOLONG), which no object
// can have.
func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENAMETOOLONG)
}

// writeError reports a path the filesystem cannot hold (ENAMETOOLONG) as an
// invalid key, which is what it is to the caller; other errors pass through.
func writeError(err error) error {
	if errors.Is(err, syscall.ENAMETOOLONG) {
		return storageerr.ErrFileNameInvalid
	}
	return err
}

// Client is a filesystem storage.Storage under Config.RootDir. It also
// implements storage.FileStater and storage.FileLister. Create it with
// NewClient; the zero value is not usable. Client holds no mutable state and
// may be used concurrently; it owns no resources that need closing.
type Client struct {
	rootDir string
}

// NewClient creates a new local storage client with the provided configuration.
// It creates Config.RootDir (and parents, mode 0o750) if it does not exist.
// It returns an error if RootDir is empty or cannot be created.
func NewClient(conf Config) (*Client, error) {
	if conf.RootDir == "" {
		return nil, errors.New("root_dir is required")
	}
	rootDir, err := filepath.Abs(conf.RootDir)
	if err != nil {
		return nil, err
	}
	err = os.MkdirAll(rootDir, 0o750)
	if err != nil {
		return nil, err
	}
	return &Client{
		rootDir: rootDir,
	}, nil
}

func (c *Client) resolvedRootDir() (string, error) {
	if c == nil || c.rootDir == "" {
		return "", errors.New("local storage client is not initialized")
	}
	return c.rootDir, nil
}

func (c *Client) resolveKeyPath(key string) (string, string, error) {
	normalizedKey, err := storage.NormalizeKey(key)
	if err != nil {
		return "", "", err
	}
	if runtime.GOOS == "windows" && (filepath.VolumeName(normalizedKey) != "" || strings.ContainsRune(normalizedKey, ':')) {
		return "", "", storageerr.ErrFileNameInvalid
	}
	// The prefix names the temporary files of in-progress writes, which
	// ListFiles hides: an object named that way would exist but never be listed.
	if strings.HasPrefix(path.Base(normalizedKey), tmpFilePrefix) {
		return "", "", storageerr.ErrFileNameInvalid
	}
	rootDir, err := c.resolvedRootDir()
	if err != nil {
		return "", "", err
	}
	filePath := filepath.Join(rootDir, filepath.Clean(normalizedKey))
	rel, err := filepath.Rel(rootDir, filePath)
	if err != nil {
		return "", "", err
	}
	// rel == "." means the key resolves to the root directory itself (e.g. an
	// empty key, ".", or "/"); such keys are not valid file targets.
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", "", storageerr.ErrFileNameInvalid
	}
	return filePath, normalizedKey, nil
}

// UploadFile uploads data from a reader to the local filesystem with the specified key.
// It creates the necessary directory structure and writes the file content.
//
// The rename that publishes the content is atomic: a failure before it leaves
// any previous content at the key intact and never publishes a partially
// written file. A failure after it — the final directory sync — reports an
// error although the new content is already in place (and an overwrite has
// already replaced what was there): the write happened, but it may not survive
// a power loss.
//
// A key with a path component longer than the filesystem allows fails with
// storageerr.ErrFileNameInvalid, here and as a move or copy destination.
func (c *Client) UploadFile(ctx context.Context, file io.Reader, key string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// The normalized key is the one returned: it addresses this object on
	// every driver, while the caller's spelling may not.
	filePath, key, err := c.resolveKeyPath(key)
	if err != nil {
		return "", err
	}
	if file == nil {
		return "", errors.New("local: nil file reader")
	}
	// Bail out early if the caller has already cancelled. The streaming copy
	// below is not itself interruptible via ctx, so cancellation issued mid
	// copy is not enforced; the write is atomic either way.
	if err = ctx.Err(); err != nil {
		return "", err
	}
	err = os.MkdirAll(filepath.Dir(filePath), 0o750)
	if err != nil {
		return "", writeError(err)
	}
	if err = writeFileAtomic(filePath, file); err != nil {
		return "", writeError(err)
	}
	return key, nil
}

// UploadLocalFile copies an existing local file into storage under key.
// The source path is read, not renamed or removed.
func (c *Client) UploadLocalFile(ctx context.Context, file string, key string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	raw, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = raw.Close()
	}()
	return c.UploadFile(ctx, raw, key)
}

// IsFileExists checks whether a file exists in the local filesystem storage.
// A missing key or a non-regular entry (such as a directory) reports
// (false, nil); an invalid key fails with storageerr.ErrFileNameInvalid.
func (c *Client) IsFileExists(ctx context.Context, key string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	filePath, _, err := c.resolveKeyPath(key)
	if err != nil {
		return false, err
	}
	stat, err := os.Stat(filePath)
	if err != nil {
		if isMissing(err) {
			return false, nil
		}
		return false, err
	}
	if !stat.Mode().IsRegular() {
		return false, nil
	}
	return true, nil
}

// StatFile returns lightweight metadata for a file without opening its contents.
// It implements storage.FileStater. MIME comes from the key's extension and is
// empty when unknown. A missing key or non-regular entry fails with
// storageerr.ErrNotFound.
func (c *Client) StatFile(ctx context.Context, key string) (storage.FileInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return storage.FileInfo{}, err
	}
	filePath, normalizedKey, err := c.resolveKeyPath(key)
	if err != nil {
		return storage.FileInfo{}, err
	}
	stat, err := os.Stat(filePath)
	if err != nil {
		if isMissing(err) {
			return storage.FileInfo{}, storageerr.ErrNotFound
		}
		return storage.FileInfo{}, err
	}
	if !stat.Mode().IsRegular() {
		return storage.FileInfo{}, storageerr.ErrNotFound
	}
	return fileInfo(normalizedKey, stat), nil
}

func fileInfo(key string, stat os.FileInfo) storage.FileInfo {
	return storage.FileInfo{
		Key:     key,
		MIME:    mime.TypeByExtension(path.Ext(key)),
		Size:    stat.Size(),
		ModTime: stat.ModTime(),
	}
}

// ListFiles enumerates stored files under prefix with cursor-based pagination.
// A non-positive limit means 1000. prefix is a plain string prefix of the key
// (a leading "/" is ignored), not a directory boundary.
// It implements storage.FileLister by walking the root directory; keys use
// forward slashes and files are returned in lexical order of their keys. The cursor is exclusive:
// pass the previous next value to resume after the last returned key.
//
// Every call walks the directories that can hold keys under prefix (others are
// skipped) and sorts all matching keys before applying the cursor, so a page
// costs O(matching files) rather than O(limit); only the files of the page are
// statted. That is acceptable for the
// local driver's development and small-deployment use, but it does not scale
// the way the object-store drivers' native listings do.
// Symlinks are skipped: the walk only reports regular files, even though a
// symlink to one inside the root remains readable through DownloadFile.
func (c *Client) ListFiles(ctx context.Context, prefix, cursor string, limit int) ([]storage.FileInfo, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if limit <= 0 {
		limit = 1000
	}
	prefix = strings.TrimLeft(prefix, "/")
	cursor = strings.TrimPrefix(cursor, "/")
	rootDir, err := c.resolvedRootDir()
	if err != nil {
		return nil, "", err
	}
	// WalkDir does not follow a symlink root: it would see a non-directory and
	// report nothing. Keys are relative to the root, so the resolved path yields
	// the same keys.
	rootDir, err = filepath.EvalSymlinks(filepath.Clean(rootDir))
	if err != nil {
		return nil, "", err
	}

	var all []string
	walkErr := filepath.WalkDir(rootDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if path != rootDir && isMissing(err) {
				return nil
			}
			return err
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		if d.IsDir() {
			if path != rootDir && prefix != "" {
				rel, relErr := filepath.Rel(rootDir, path)
				if relErr == nil {
					dirKey := filepath.ToSlash(rel)
					if !strings.HasPrefix(prefix, dirKey+"/") && !strings.HasPrefix(dirKey, prefix) {
						return filepath.SkipDir
					}
				}
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		// An in-progress (or orphaned) atomic write is not a stored key.
		if strings.HasPrefix(d.Name(), tmpFilePrefix) {
			return nil
		}
		rel, relErr := filepath.Rel(rootDir, path)
		if relErr != nil {
			return relErr
		}
		key := filepath.ToSlash(rel)
		if prefix != "" && !strings.HasPrefix(key, prefix) {
			return nil
		}
		all = append(all, key)
		return nil
	})
	if walkErr != nil {
		return nil, "", walkErr
	}
	sort.Strings(all)

	files := make([]storage.FileInfo, 0, min(limit, len(all)))
	next := ""
	for _, key := range all {
		if cursor != "" && key <= cursor {
			continue
		}
		if len(files) >= limit {
			// At least one key remains beyond the page; expose a resume cursor.
			next = files[len(files)-1].Key
			break
		}
		stat, err := os.Lstat(filepath.Join(rootDir, filepath.FromSlash(key)))
		if err != nil {
			// Deleted since the walk.
			if isMissing(err) {
				continue
			}
			return nil, "", err
		}
		files = append(files, fileInfo(key, stat))
	}
	return files, next, nil
}

// DownloadFile retrieves a file from local filesystem storage.
// Returns the open file as the reader (the caller must close it), the MIME
// type based on the file extension (empty when unknown), and the file size.
// A missing key or a directory fails with storageerr.ErrNotFound.
func (c *Client) DownloadFile(ctx context.Context, key string) (storage.DownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return storage.DownloadResult{}, err
	}
	filePath, normalizedKey, err := c.resolveKeyPath(key)
	if err != nil {
		return storage.DownloadResult{}, err
	}
	preStat, err := os.Stat(filePath)
	if err != nil {
		if isMissing(err) {
			return storage.DownloadResult{}, storageerr.ErrNotFound
		}
		return storage.DownloadResult{}, err
	}
	if !preStat.Mode().IsRegular() {
		return storage.DownloadResult{}, storageerr.ErrNotFound
	}
	file, err := os.Open(filePath)
	if err != nil {
		if isMissing(err) {
			return storage.DownloadResult{}, storageerr.ErrNotFound
		}
		return storage.DownloadResult{}, err
	}
	stat, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return storage.DownloadResult{}, err
	}
	if !stat.Mode().IsRegular() {
		_ = file.Close()
		return storage.DownloadResult{}, storageerr.ErrNotFound
	}
	return storage.DownloadResult{
		Reader: file,
		MIME:   mime.TypeByExtension(path.Ext(normalizedKey)),
		Size:   stat.Size(),
	}, nil
}

// DeleteFile removes a file from the local filesystem storage.
// Deletion is idempotent: a key that holds no regular file reports success.
func (c *Client) DeleteFile(ctx context.Context, key string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	filePath, _, err := c.resolveKeyPath(key)
	if err != nil {
		return err
	}
	stat, err := os.Stat(filePath)
	if err != nil {
		if isMissing(err) {
			return nil
		}
		return err
	}
	// Only regular files are valid storage keys. A directory or special file is
	// not addressable as a key (IsFileExists reports it absent), so deleting it
	// is a no-op rather than a recursive removal of a possibly shared subtree.
	if !stat.Mode().IsRegular() {
		return nil
	}
	err = os.Remove(filePath)
	if err != nil {
		// Lost a race with a concurrent deleter; the postcondition still holds.
		if isMissing(err) {
			return nil
		}
		return err
	}
	return nil
}

// checkOverwrite enforces the overwrite policy for move and copy operations,
// reporting storageerr.ErrDestExists when the destination exists and overwrite is off.
// It deliberately does not remove the destination: both callers finish with a
// rename, which replaces it atomically, so nothing is destroyed before the
// replacement is ready.
//
// The check is not atomic with that rename: a concurrent writer can create the
// destination in the window between the two, and its content is then replaced
// despite overwrite being off. The no-overwrite guarantee is therefore exact
// against a single writer and best-effort against concurrent ones, as it is
// on the s3 and kvcache drivers.
func (c *Client) checkOverwrite(path string, overwrite bool) error {
	stat, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !stat.Mode().IsRegular() {
		// An empty directory left behind by deleted objects holds none: clear it.
		if removeEmptyDir(path) {
			return nil
		}
		return errors.New("destination exists and is not a regular file")
	}
	if !overwrite {
		return storageerr.ErrDestExists
	}
	return nil
}

// MoveFile relocates a file from source to destination key within local filesystem storage
// using a rename, creating destination directories as needed. A missing source
// fails with storageerr.ErrNotFound; an existing destination with overwrite
// false fails with storageerr.ErrDestExists. Moving a key onto itself is a no-op.
func (c *Client) MoveFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sourcePath, _, err := c.resolveKeyPath(sourceKey)
	if err != nil {
		return err
	}
	destinationPath, _, err := c.resolveKeyPath(destinationKey)
	if err != nil {
		return err
	}
	if stat, e := os.Stat(sourcePath); e != nil {
		if isMissing(e) {
			return storageerr.ErrNotFound
		}
		return e
	} else if !stat.Mode().IsRegular() {
		// Never relocate a whole directory (or special file) under a key.
		return storageerr.ErrNotFound
	}
	// A move onto itself is a no-op. Without this guard checkOverwrite would
	// see the source file at the destination path and report ErrDestExists
	// when overwrite is off, even though nothing would be overwritten.
	// Mirrors the s3/kvcache drivers.
	if sourcePath == destinationPath {
		return nil
	}
	if e := os.MkdirAll(filepath.Dir(destinationPath), 0o750); e != nil {
		return writeError(e)
	}
	if e := c.checkOverwrite(destinationPath, overwrite); e != nil {
		return writeError(e)
	}
	if e := os.Rename(sourcePath, destinationPath); e != nil {
		return e
	}
	// Match the durability contract of writeFileAtomic: without flushing the
	// affected directory entries, a reported-successful move can roll back
	// (or half-apply across two directories) on power loss.
	if e := syncDir(filepath.Dir(destinationPath)); e != nil {
		return e
	}
	if srcDir, dstDir := filepath.Dir(sourcePath), filepath.Dir(destinationPath); srcDir != dstDir {
		return syncDir(srcDir)
	}
	return nil
}

// CopyFile duplicates a file from source to destination key within local filesystem storage,
// creating destination directories as needed. A missing source fails with
// storageerr.ErrNotFound; an existing destination with overwrite false fails
// with storageerr.ErrDestExists.
// The copy is atomic up to the rename that publishes it: a failure before that
// point leaves the destination untouched, while a failure from the final
// directory sync reports an error for content that is already there and may not
// survive a power loss. See syncDir.
func (c *Client) CopyFile(ctx context.Context, sourceKey string, destinationKey string, overwrite bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sourcePath, _, err := c.resolveKeyPath(sourceKey)
	if err != nil {
		return err
	}
	destinationPath, _, err := c.resolveKeyPath(destinationKey)
	if err != nil {
		return err
	}
	preStat, err := os.Stat(sourcePath)
	if err != nil {
		if isMissing(err) {
			return storageerr.ErrNotFound
		}
		return err
	}
	if !preStat.Mode().IsRegular() {
		return storageerr.ErrNotFound
	}
	srcFile, err := os.Open(sourcePath)
	if err != nil {
		if isMissing(err) {
			return storageerr.ErrNotFound
		}
		return err
	}
	defer func() {
		_ = srcFile.Close()
	}()
	srcStat, err := srcFile.Stat()
	if err != nil {
		return err
	}
	// Never duplicate a directory (or special file) as if it were a file key.
	if !srcStat.Mode().IsRegular() {
		return storageerr.ErrNotFound
	}
	// Copying a key onto itself preserves the existing content when overwrite is enabled.
	if sourcePath == destinationPath {
		if !overwrite {
			return storageerr.ErrDestExists
		}
		return nil
	}
	if e := os.MkdirAll(filepath.Dir(destinationPath), 0o750); e != nil {
		return writeError(e)
	}
	if e := c.checkOverwrite(destinationPath, overwrite); e != nil {
		return writeError(e)
	}
	return writeFileAtomic(destinationPath, srcFile)
}
