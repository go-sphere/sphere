package zapx

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sphere/sphere/log"
)

// capture replaces *stream while fn runs and returns what was written to it.
func capture(t *testing.T, stream **os.File, fn func()) string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	orig := *stream
	*stream = f
	defer func() { *stream = orig }()
	fn()
	raw, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestConsoleEscapesControlCharactersInMessage pins that logged input cannot
// start a new console line or send a terminal sequence, on a derived backend
// and through slog as well.
func TestConsoleEscapesControlCharactersInMessage(t *testing.T) {
	out := capture(t, &os.Stdout, func() {
		b := NewBackend(NewDefaultConfig())
		for _, l := range []log.Backend{b, b.With(log.WithAttrs(map[string]any{"k": "v"}))} {
			log.NewLogger(l).Infof("load %s", "a\nb\x1b[31m")
		}
		b.SlogLogger().Info("load a\nb\x1b[31m")
		log.NewLogger(b).Info(`报 "x" \y`)
	})
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4:\n%s", len(lines), out)
	}
	for _, line := range lines[:3] {
		if !strings.Contains(line, `load a\nb\x1b[31m`) {
			t.Errorf("line = %q, want the message escaped", line)
		}
	}
	if !strings.HasSuffix(lines[3], `报 "x" \y`) {
		t.Errorf("line = %q, want a message without control characters unchanged", lines[3])
	}
}

func TestConsoleStacktraceKeepsLineBreaks(t *testing.T) {
	out := capture(t, &os.Stdout, func() {
		log.NewLogger(NewBackend(NewDefaultConfig(), log.WithStackAt(log.LevelError))).Error("boom")
	})
	if strings.Count(out, "\n") < 3 {
		t.Fatalf("stack is not on lines of its own: %q", out)
	}
}

func TestInvalidLevelFallsBackToInfoWithWarning(t *testing.T) {
	for _, tc := range []struct {
		level   string
		options []log.Option
		min     log.Level
		warned  bool
	}{
		{level: "trace", min: log.LevelInfo, warned: true},
		{level: "", min: log.LevelInfo},
		{level: "WARN", min: log.LevelWarn},
		{level: "trace", options: []log.Option{log.WithMinLevel(log.LevelWarn)}, min: log.LevelWarn},
	} {
		var b *Backend
		out := capture(t, &os.Stderr, func() { b = NewBackend(Config{Level: tc.level}, tc.options...) })
		if !b.Enabled(tc.min) || b.Enabled(tc.min-1) {
			t.Errorf("level %q: minimum level is not %v", tc.level, tc.min)
		}
		if got := strings.Contains(out, tc.level) && out != ""; got != tc.warned {
			t.Errorf("level %q: stderr = %q, want a warning: %v", tc.level, out, tc.warned)
		}
	}
}

// TestFileRotationFollowsConfig pins that every rotation setting reaches the
// file writer.
func TestFileRotationFollowsConfig(t *testing.T) {
	dir := t.TempDir()
	backup := func(age time.Duration) string {
		return "app-" + time.Now().UTC().Add(-age).Format("2006-01-02T15-04-05.000") + ".log"
	}
	expired, older, newer := backup(72*time.Hour), backup(3*time.Hour), backup(2*time.Hour)
	for _, name := range []string{expired, older, newer} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := func() map[string]bool {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, e := range entries {
			out[e.Name()] = true
		}
		return out
	}
	waitFor := func(what string, ok func(map[string]bool) bool) {
		t.Helper()
		for range 200 {
			if ok(files()) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s: files = %v", what, files())
	}
	open := func(conf FileConfig) *Backend {
		conf.FileName = filepath.Join(dir, "app.log")
		b := NewBackend(Config{Console: ConsoleConfig{Disable: true}, File: conf})
		t.Cleanup(func() { _ = b.Close() })
		return b
	}

	log.NewLogger(open(FileConfig{MaxAge: 1})).Info("first")
	waitFor("MaxAge", func(f map[string]bool) bool { return !f[expired] && f[older] && f[newer] })
	log.NewLogger(open(FileConfig{MaxBackups: 1})).Info("second")
	waitFor("MaxBackups", func(f map[string]bool) bool { return !f[older] && f[newer] })
	big := log.NewLogger(open(FileConfig{MaxSize: 1}))
	for range 2 {
		big.Info(strings.Repeat("x", 600<<10))
	}
	waitFor("MaxSize", func(f map[string]bool) bool { return len(f) == 3 })
}

// TestSlogSurvivesPanickingAttr pins that a record sent through the bridge
// cannot abort the goroutine that logged it, like an entry of the backend.
func TestSlogSurvivesPanickingAttr(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	b := NewBackend(Config{Console: ConsoleConfig{Disable: true}, File: FileConfig{FileName: path}}, log.WithStackAt(log.LevelError))
	t.Cleanup(func() { _ = b.Close() })
	b.SlogLogger().Error("request failed", slog.Any("payload", panicMarshaler{}), slog.Any("err", errors.New("x")))
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	for _, want := range []string{"request failed", "marshal boom", "stacktrace"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("entry = %s, want it to contain %q", raw, want)
		}
	}
}
