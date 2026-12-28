package local

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-sphere/sphere/storage/storageerr"
)

// TestClient_OverlongNameIsMissing pins that a key with a path component
// longer than the filesystem allows reads as missing, like any other key that
// names nothing, instead of failing with a raw I/O error that the download
// route would answer with a 500.
func TestClient_OverlongNameIsMissing(t *testing.T) {
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	key := strings.Repeat("a", 300)

	if _, err := client.DownloadFile(t.Context(), key); !errors.Is(err, storageerr.ErrNotFound) {
		t.Errorf("DownloadFile error = %v, want ErrNotFound", err)
	}
	if ok, err := client.IsFileExists(t.Context(), key); err != nil || ok {
		t.Errorf("IsFileExists = %v, %v; want false, nil", ok, err)
	}
}

// TestClient_OverlongNameCannotBeWritten pins the write side of the above: such
// a key is invalid as a destination, whether its directory or its base name is
// the part that is too long.
func TestClient_OverlongNameCannotBeWritten(t *testing.T) {
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.UploadFile(t.Context(), strings.NewReader("x"), "src.txt"); err != nil {
		t.Fatalf("UploadFile(src.txt): %v", err)
	}
	long := strings.Repeat("a", 300)
	for _, key := range []string{long, "dir/" + long, long + "/file"} {
		if _, err := client.UploadFile(t.Context(), strings.NewReader("x"), key); !errors.Is(err, storageerr.ErrFileNameInvalid) {
			t.Errorf("UploadFile error = %v, want ErrFileNameInvalid", err)
		}
		if err := client.CopyFile(t.Context(), "src.txt", key, false); !errors.Is(err, storageerr.ErrFileNameInvalid) {
			t.Errorf("CopyFile error = %v, want ErrFileNameInvalid", err)
		}
		if err := client.MoveFile(t.Context(), "src.txt", key, false); !errors.Is(err, storageerr.ErrFileNameInvalid) {
			t.Errorf("MoveFile error = %v, want ErrFileNameInvalid", err)
		}
	}
}

// fixFilePath is the path half of resolveKeyPath, which the tests below pin.
func (c *Client) fixFilePath(key string) (string, error) {
	filePath, _, err := c.resolveKeyPath(key)
	return filePath, err
}

func TestClient_fixFilePath(t *testing.T) {
	tmpDir := t.TempDir()
	rootDir := filepath.Join(tmpDir, "data")

	client, err := NewClient(Config{
		RootDir: rootDir,
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	t.Run("allow path within root", func(t *testing.T) {
		got, fixErr := client.fixFilePath(filepath.Join("images", "a.png"))
		if fixErr != nil {
			t.Fatalf("fixFilePath() error = %v", fixErr)
		}
		want := filepath.Join(rootDir, "images", "a.png")
		if filepath.Clean(got) != filepath.Clean(want) {
			t.Fatalf("fixFilePath() = %q, want %q", got, want)
		}
	})

	t.Run("reject sibling directory traversal", func(t *testing.T) {
		_, fixErr := client.fixFilePath(filepath.Join("..", "data2", "a.png"))
		if !errors.Is(fixErr, storageerr.ErrFileNameInvalid) {
			t.Fatalf("fixFilePath() error = %v, want %v", fixErr, storageerr.ErrFileNameInvalid)
		}
	})

	t.Run("reject empty and root keys", func(t *testing.T) {
		for _, key := range []string{"", ".", "/"} {
			_, fixErr := client.fixFilePath(key)
			if !errors.Is(fixErr, storageerr.ErrFileNameInvalid) {
				t.Fatalf("fixFilePath(%q) error = %v, want %v", key, fixErr, storageerr.ErrFileNameInvalid)
			}
		}
	})
}

// failingReader returns some bytes and then an error, to simulate a stream that
// fails partway through an upload.
type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func TestClient_UploadFileFailureLeavesNoResidual(t *testing.T) {
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	const key = "images/broken.bin"
	wantErr := errors.New("boom")
	_, err = client.UploadFile(context.Background(), &failingReader{data: []byte("partial"), err: wantErr}, key)
	if !errors.Is(err, wantErr) {
		t.Fatalf("UploadFile() error = %v, want %v", err, wantErr)
	}

	filePath, fixErr := client.fixFilePath(key)
	if fixErr != nil {
		t.Fatalf("fixFilePath() error = %v", fixErr)
	}
	if _, statErr := os.Stat(filePath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no residual file, stat err = %v", statErr)
	}
}

// TestClient_UploadFileFailurePreservesExisting covers the atomic-write
// guarantee: a failed overwrite must leave the previous contents readable
// rather than truncating or removing the key.
func TestClient_UploadFileFailurePreservesExisting(t *testing.T) {
	ctx := context.Background()
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	const key = "images/keep.bin"
	if _, e := client.UploadFile(ctx, strings.NewReader("original"), key); e != nil {
		t.Fatalf("seed upload: %v", e)
	}

	wantErr := errors.New("boom")
	if _, e := client.UploadFile(ctx, &failingReader{data: []byte("partial"), err: wantErr}, key); !errors.Is(e, wantErr) {
		t.Fatalf("UploadFile() error = %v, want %v", e, wantErr)
	}

	result, err := client.DownloadFile(ctx, key)
	if err != nil {
		t.Fatalf("DownloadFile() error = %v", err)
	}
	defer func() { _ = result.Reader.Close() }()
	data, err := io.ReadAll(result.Reader)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if string(data) != "original" {
		t.Fatalf("content = %q, want %q (failed overwrite destroyed the key)", data, "original")
	}
}

func TestClient_AtomicWriteLeavesNoTempFiles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	client, err := NewClient(Config{RootDir: root})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// One successful write and one failed write, both into the same directory.
	if _, e := client.UploadFile(ctx, strings.NewReader("ok"), "d/good.bin"); e != nil {
		t.Fatalf("upload: %v", e)
	}
	if _, e := client.UploadFile(ctx, &failingReader{err: errors.New("boom")}, "d/bad.bin"); e == nil {
		t.Fatal("UploadFile() error = nil, want failure")
	}

	entries, err := os.ReadDir(filepath.Join(root, "d"))
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "good.bin" {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("directory contents = %v, want only [good.bin]", names)
	}
}

// TestClient_ListFilesHidesTempFiles ensures an orphaned temporary file, such as
// one left by a process killed mid-write, is never reported as a stored key.
func TestClient_ListFilesHidesTempFiles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	client, err := NewClient(Config{RootDir: root})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	if _, e := client.UploadFile(ctx, strings.NewReader("ok"), "real.bin"); e != nil {
		t.Fatalf("upload: %v", e)
	}
	orphan := filepath.Join(root, tmpFilePrefix+"123456")
	if e := os.WriteFile(orphan, []byte("junk"), 0o600); e != nil {
		t.Fatalf("write orphan: %v", e)
	}

	files, _, err := client.ListFiles(ctx, "", "", 10)
	if err != nil {
		t.Fatalf("ListFiles() error = %v", err)
	}
	if len(files) != 1 || files[0].Key != "real.bin" {
		t.Fatalf("keys = %v, want [real.bin]", files)
	}
}

// TestClient_UploadFilePermissions pins the resulting file mode, since writing
// through os.CreateTemp would otherwise silently produce 0o600 files.
func TestClient_UploadFilePermissions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	client, err := NewClient(Config{RootDir: root})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	if _, e := client.UploadFile(ctx, strings.NewReader("a"), "new.bin"); e != nil {
		t.Fatalf("upload: %v", e)
	}
	stat, err := os.Stat(filepath.Join(root, "new.bin"))
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if stat.Mode().Perm() != defaultFileMode {
		t.Fatalf("new file mode = %v, want %v", stat.Mode().Perm(), defaultFileMode)
	}

	// An overwrite must not reset permissions the operator chose.
	if e := os.Chmod(filepath.Join(root, "new.bin"), 0o600); e != nil {
		t.Fatalf("Chmod() error = %v", e)
	}
	if _, e := client.UploadFile(ctx, strings.NewReader("b"), "new.bin"); e != nil {
		t.Fatalf("overwrite: %v", e)
	}
	stat, err = os.Stat(filepath.Join(root, "new.bin"))
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if stat.Mode().Perm() != 0o600 {
		t.Fatalf("overwritten file mode = %v, want %v", stat.Mode().Perm(), os.FileMode(0o600))
	}
}

func TestClient_EmptyKeyRejected(t *testing.T) {
	ctx := context.Background()
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	if _, e := client.UploadFile(ctx, io.NopCloser(nil), ""); !errors.Is(e, storageerr.ErrFileNameInvalid) {
		t.Fatalf("UploadFile(\"\") error = %v, want %v", e, storageerr.ErrFileNameInvalid)
	}
	if _, e := client.IsFileExists(ctx, ""); !errors.Is(e, storageerr.ErrFileNameInvalid) {
		t.Fatalf("IsFileExists(\"\") error = %v, want %v", e, storageerr.ErrFileNameInvalid)
	}
	if _, e := client.DownloadFile(ctx, ""); !errors.Is(e, storageerr.ErrFileNameInvalid) {
		t.Fatalf("DownloadFile(\"\") error = %v, want %v", e, storageerr.ErrFileNameInvalid)
	}
	if e := client.DeleteFile(ctx, ""); !errors.Is(e, storageerr.ErrFileNameInvalid) {
		t.Fatalf("DeleteFile(\"\") error = %v, want %v", e, storageerr.ErrFileNameInvalid)
	}
	if e := client.MoveFile(ctx, "", "dst.txt", true); !errors.Is(e, storageerr.ErrFileNameInvalid) {
		t.Fatalf("MoveFile(\"\") error = %v, want %v", e, storageerr.ErrFileNameInvalid)
	}
	if e := client.CopyFile(ctx, "", "dst.txt", true); !errors.Is(e, storageerr.ErrFileNameInvalid) {
		t.Fatalf("CopyFile(\"\") error = %v, want %v", e, storageerr.ErrFileNameInvalid)
	}
}

func TestClient_DirectoryKeyTreatedAsNotFound(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	client, err := NewClient(Config{RootDir: root})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	// Create a subdirectory that collides with a would-be key.
	if e := os.MkdirAll(filepath.Join(root, "images"), 0o750); e != nil {
		t.Fatalf("mkdir: %v", e)
	}

	exists, e := client.IsFileExists(ctx, "images")
	if e != nil {
		t.Fatalf("IsFileExists() error = %v", e)
	}
	if exists {
		t.Fatal("IsFileExists(dir) = true, want false")
	}

	if _, e = client.DownloadFile(ctx, "images"); !errors.Is(e, storageerr.ErrNotFound) {
		t.Fatalf("DownloadFile(dir) error = %v, want %v", e, storageerr.ErrNotFound)
	}
	if _, e = client.StatFile(ctx, "images"); !errors.Is(e, storageerr.ErrNotFound) {
		t.Fatalf("StatFile(dir) error = %v, want %v", e, storageerr.ErrNotFound)
	}
	// Deletion is idempotent, so a key holding a directory reports success; the
	// directory itself must still be left alone (asserted at the end).
	if e = client.DeleteFile(ctx, "images"); e != nil {
		t.Fatalf("DeleteFile(dir) error = %v, want nil", e)
	}
	if e = client.MoveFile(ctx, "images", "moved", true); !errors.Is(e, storageerr.ErrNotFound) {
		t.Fatalf("MoveFile(dir) error = %v, want %v", e, storageerr.ErrNotFound)
	}
	if e = client.CopyFile(ctx, "images", "copied", true); !errors.Is(e, storageerr.ErrNotFound) {
		t.Fatalf("CopyFile(dir) error = %v, want %v", e, storageerr.ErrNotFound)
	}

	// The directory must survive the refused operations.
	if info, statErr := os.Stat(filepath.Join(root, "images")); statErr != nil || !info.IsDir() {
		t.Fatalf("directory was modified: err=%v", statErr)
	}
}

func TestClient_InvalidSourceDoesNotCreateDestinationParent(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	client, err := NewClient(Config{RootDir: root})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if err := os.Mkdir(filepath.Join(root, "source-dir"), 0o750); err != nil {
		t.Fatalf("Mkdir(source-dir): %v", err)
	}

	operations := []struct {
		name string
		run  func(source, destination string) error
	}{
		{name: "move", run: func(source, destination string) error {
			return client.MoveFile(ctx, source, destination, true)
		}},
		{name: "copy", run: func(source, destination string) error {
			return client.CopyFile(ctx, source, destination, true)
		}},
	}
	for _, operation := range operations {
		for _, source := range []string{"missing.txt", "source-dir"} {
			name := operation.name + "/" + source
			t.Run(name, func(t *testing.T) {
				destinationParent := filepath.Join("dest", operation.name, strings.ReplaceAll(source, ".", "-"))
				err := operation.run(source, filepath.Join(destinationParent, "file.txt"))
				if !errors.Is(err, storageerr.ErrNotFound) {
					t.Fatalf("operation error = %v, want %v", err, storageerr.ErrNotFound)
				}
				if _, statErr := os.Stat(filepath.Join(root, destinationParent)); !os.IsNotExist(statErr) {
					t.Fatalf("destination parent was created, Stat error = %v", statErr)
				}
			})
		}
	}
}

func TestClient_CopyMissingSourcePreservesDestination(t *testing.T) {
	ctx := context.Background()
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	const destination = "release/live.txt"
	if _, err := client.UploadFile(ctx, strings.NewReader("current"), destination); err != nil {
		t.Fatalf("UploadFile(destination): %v", err)
	}

	err = client.CopyFile(ctx, "release/missing.txt", destination, true)
	if !errors.Is(err, storageerr.ErrNotFound) {
		t.Fatalf("CopyFile() error = %v, want %v", err, storageerr.ErrNotFound)
	}

	result, err := client.DownloadFile(ctx, destination)
	if err != nil {
		t.Fatalf("DownloadFile(destination): %v", err)
	}
	defer func() { _ = result.Reader.Close() }()
	got, err := io.ReadAll(result.Reader)
	if err != nil {
		t.Fatalf("ReadAll(destination): %v", err)
	}
	if string(got) != "current" {
		t.Fatalf("destination content = %q, want %q", got, "current")
	}
}

func TestClient_FileUsedAsDirectoryDestination(t *testing.T) {
	ctx := t.Context()
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	for _, key := range []string{"a", "src"} {
		if _, e := client.UploadFile(ctx, strings.NewReader("body"), key); e != nil {
			t.Fatalf("UploadFile(%q) error = %v", key, e)
		}
	}

	// A destination below a file is a real failure, not a missing source.
	tests := []struct {
		name string
		do   func() error
	}{
		{"upload", func() error {
			_, e := client.UploadFile(ctx, strings.NewReader("x"), "a/b")
			return e
		}},
		{"move", func() error { return client.MoveFile(ctx, "src", "a/b", true) }},
		{"copy", func() error { return client.CopyFile(ctx, "src", "a/b", true) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := tt.do()
			if e == nil {
				t.Fatal("error = nil, want failure")
			}
			if errors.Is(e, storageerr.ErrNotFound) {
				t.Fatalf("error = %v, must not report a missing source", e)
			}
		})
	}
}

func TestClient_ListFilesSymlinkRoot(t *testing.T) {
	ctx := t.Context()
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	client, err := NewClient(Config{RootDir: link})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if _, e := client.UploadFile(ctx, strings.NewReader("body"), "a/b.txt"); e != nil {
		t.Fatalf("UploadFile() error = %v", e)
	}

	files, next, err := client.ListFiles(ctx, "", "", 0)
	if err != nil {
		t.Fatalf("ListFiles() error = %v", err)
	}
	if len(files) != 1 || files[0].Key != "a/b.txt" || next != "" {
		t.Fatalf("ListFiles() = %v, %q, want [a/b.txt], \"\"", files, next)
	}

	for _, key := range []string{"../escape.txt", "a/../../escape.txt", "/../escape.txt"} {
		if _, e := client.UploadFile(ctx, strings.NewReader("x"), key); e == nil {
			t.Errorf("UploadFile(%q) error = nil, want rejection", key)
		}
	}
	if _, e := os.Stat(filepath.Join(filepath.Dir(target), "escape.txt")); e == nil {
		t.Error("traversal key wrote outside the root")
	}
}

func TestClient_CopySameKeyAndNonRegularDestination(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	client, err := NewClient(Config{RootDir: root})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	if err := client.CopyFile(ctx, "missing.txt", "missing.txt", true); !errors.Is(err, storageerr.ErrNotFound) {
		t.Fatalf("CopyFile(missing->missing) = %v, want ErrNotFound", err)
	}

	if _, err := client.UploadFile(ctx, strings.NewReader("payload"), "a/b.txt"); err != nil {
		t.Fatalf("UploadFile(a/b.txt): %v", err)
	}
	if err := client.CopyFile(ctx, "a/b.txt", "a/b.txt", false); !errors.Is(err, storageerr.ErrDestExists) {
		t.Fatalf("CopyFile(same, overwrite=false) = %v, want ErrDestExists", err)
	}
	if err := client.CopyFile(ctx, "a/b.txt", "a/b.txt", true); err != nil {
		t.Fatalf("CopyFile(same, overwrite=true) = %v, want nil", err)
	}

	// Destination is an existing directory ("a"): refuse both overwrite=false and overwrite=true
	// cleanly before writing a temp file.
	for _, overwrite := range []bool{false, true} {
		if err := client.CopyFile(ctx, "a/b.txt", "a", overwrite); err == nil {
			t.Fatalf("CopyFile(to dir, overwrite=%v) succeeded, want error", overwrite)
		}
		if err := client.MoveFile(ctx, "a/b.txt", "a", overwrite); err == nil {
			t.Fatalf("MoveFile(to dir, overwrite=%v) succeeded, want error", overwrite)
		}
	}
	if _, err := client.UploadFile(ctx, strings.NewReader("payload"), "a"); err == nil {
		t.Fatal("UploadFile(to dir) succeeded, want error")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir(root): %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), tmpFilePrefix) {
			t.Fatalf("unexpected temp file %q left in root", entry.Name())
		}
	}
}

// TestClient_ReservedTempPrefixIsRejected pins that a key whose base name uses
// the prefix of the driver's temporary files is refused on every write path.
// ListFiles hides such names, so an object stored under one would exist, be
// downloadable, and never appear in a listing.
func TestClient_ReservedTempPrefixIsRejected(t *testing.T) {
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := t.Context()
	const reserved = "d/" + tmpFilePrefix + "report.txt"
	if _, err := client.UploadFile(ctx, strings.NewReader("x"), reserved); !errors.Is(err, storageerr.ErrFileNameInvalid) {
		t.Errorf("UploadFile(%q) error = %v, want ErrFileNameInvalid", reserved, err)
	}
	if _, err := client.UploadFile(ctx, strings.NewReader("x"), "d/ok.txt"); err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if err := client.CopyFile(ctx, "d/ok.txt", reserved, true); !errors.Is(err, storageerr.ErrFileNameInvalid) {
		t.Errorf("CopyFile to %q error = %v, want ErrFileNameInvalid", reserved, err)
	}
	if err := client.MoveFile(ctx, "d/ok.txt", reserved, true); !errors.Is(err, storageerr.ErrFileNameInvalid) {
		t.Errorf("MoveFile to %q error = %v, want ErrFileNameInvalid", reserved, err)
	}
	// The prefix is only reserved for the file name, not for a directory.
	if _, err := client.UploadFile(ctx, strings.NewReader("x"), tmpFilePrefix+"dir/a.txt"); err != nil {
		t.Errorf("UploadFile under a directory with the prefix error = %v, want it allowed", err)
	}
}

// TestClient_KeyReplacesEmptyLeftoverDirectory pins that deleting the objects
// under a key does not block that key from being used afterwards. Their
// directories stay behind, so uploading "p/q" after deleting "p/q/r.txt" used to
// fail with "destination exists and is not a regular file", which no object store
// does. A directory that still holds an object is not replaced.
func TestClient_KeyReplacesEmptyLeftoverDirectory(t *testing.T) {
	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := t.Context()
	put := func(key string) {
		t.Helper()
		if _, err := client.UploadFile(ctx, strings.NewReader(key), key); err != nil {
			t.Fatalf("UploadFile(%q) error = %v", key, err)
		}
	}

	put("p/q/r.txt")
	if err := client.DeleteFile(ctx, "p/q/r.txt"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	put("p/q") // p/q is an empty directory now

	put("d/x.txt")
	if _, err := client.UploadFile(ctx, strings.NewReader("no"), "d"); err == nil {
		t.Fatal("UploadFile onto a directory that holds an object succeeded, want an error")
	}

	// Copy and move onto a key that is an empty leftover directory.
	put("m/n/o.txt")
	if err := client.DeleteFile(ctx, "m/n/o.txt"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	put("src.txt")
	if err := client.CopyFile(ctx, "src.txt", "m/n", false); err != nil {
		t.Fatalf("CopyFile onto an empty directory: %v", err)
	}
	put("o/p/s.txt")
	if err := client.DeleteFile(ctx, "o/p/s.txt"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if err := client.MoveFile(ctx, "src.txt", "o/p", false); err != nil {
		t.Fatalf("MoveFile onto an empty directory: %v", err)
	}
}

func TestClient_RelativeRootDirSurvivesChdir(t *testing.T) {
	base := t.TempDir()
	other := t.TempDir()
	t.Chdir(base)

	client, err := NewClient(Config{RootDir: "./store"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.UploadFile(t.Context(), strings.NewReader("v1"), "x.txt"); err != nil {
		t.Fatalf("UploadFile: %v", err)
	}

	t.Chdir(other)
	res, err := client.DownloadFile(t.Context(), "x.txt")
	if err != nil {
		t.Fatalf("DownloadFile after Chdir: %v", err)
	}
	defer func() { _ = res.Reader.Close() }()
	got, err := io.ReadAll(res.Reader)
	if err != nil || string(got) != "v1" {
		t.Fatalf("DownloadFile = %q, %v; want v1", got, err)
	}
	if _, err := os.Stat(filepath.Join(other, "store")); !os.IsNotExist(err) {
		t.Fatalf("unexpected relative store directory created in new cwd: %v", err)
	}
}

func TestClient_UninitializedCanceledAndTrailingSlashMIME(t *testing.T) {
	var zero Client
	var nilClient *Client
	for _, c := range []*Client{&zero, nilClient} {
		if _, err := c.UploadFile(t.Context(), strings.NewReader("x"), "a.txt"); err == nil {
			t.Fatal("UploadFile on uninitialized Client succeeded, want error")
		}
		if _, _, err := c.ListFiles(t.Context(), "", "", 10); err == nil {
			t.Fatal("ListFiles on uninitialized Client succeeded, want error")
		}
	}

	client, err := NewClient(Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.UploadFile(t.Context(), nil, "a.txt"); err == nil {
		t.Fatal("UploadFile(nil reader) succeeded, want error")
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.IsFileExists(canceled, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("IsFileExists(canceled) = %v, want context.Canceled", err)
	}
	if _, err := client.StatFile(canceled, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StatFile(canceled) = %v, want context.Canceled", err)
	}
	if _, _, err := client.ListFiles(canceled, "", "", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListFiles(canceled) = %v, want context.Canceled", err)
	}

	if _, err := client.UploadFile(t.Context(), strings.NewReader("png"), "dir/pic.png"); err != nil {
		t.Fatal(err)
	}
	info, err := client.StatFile(t.Context(), "dir/pic.png/")
	if err != nil || info.MIME != "image/png" {
		t.Fatalf("StatFile(trailing slash) = %+v, %v; want image/png", info, err)
	}
	dl, err := client.DownloadFile(t.Context(), "dir/pic.png/")
	if err != nil {
		t.Fatalf("DownloadFile(trailing slash) = %v", err)
	}
	_ = dl.Reader.Close()
	if dl.MIME != "image/png" {
		t.Fatalf("DownloadFile(trailing slash) MIME = %q, want image/png", dl.MIME)
	}
}
