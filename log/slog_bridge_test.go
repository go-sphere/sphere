package log_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/go-sphere/sphere/log"
)

// slogCapable is a backend that opts in to receiving slog records.
type slogCapable struct{ log.Backend }

func (s slogCapable) SlogLogger(options ...log.Option) *slog.Logger {
	return slog.New(log.NewSlogHandler(s.With(options...)))
}

func newSlogCapable() log.Backend {
	return slogCapable{log.NewNopBackend()}
}

// TestWrappersBridgeSlogWhenAChildDoes pins that MultiBackend and the
// context-merge wrapper bridge slog when something they wrap does, at any depth
// and behind siblings without a bridge, so boot.WithLoggerBackend installs it,
// and fall back to slog.Default otherwise.
func TestWrappersBridgeSlogWhenAChildDoes(t *testing.T) {
	extract := func(context.Context) []log.Attr { return nil }
	plain := func() log.Backend { return log.NewMultiBackend(log.NewStdioBackend(), log.NewNopBackend()) }
	for _, tc := range []struct {
		name    string
		backend log.Backend
		bridged bool
	}{
		{"multi first", log.NewMultiBackend(newSlogCapable(), log.NewNopBackend()), true},
		{"multi later", log.NewMultiBackend(log.NewStdioBackend(), newSlogCapable()), true},
		{"after a multi without one", log.NewMultiBackend(plain(), newSlogCapable()), true},
		{"after a merge without one", log.NewMultiBackend(log.WrapBackendWithContextMerge(log.NewStdioBackend(), extract), newSlogCapable()), true},
		{"merge", log.WrapBackendWithContextMerge(newSlogCapable(), extract), true},
		{"merge inside multi", log.NewMultiBackend(log.NewStdioBackend(), log.WrapBackendWithContextMerge(newSlogCapable(), extract)), true},
		{"merge over multi", log.WrapBackendWithContextMerge(log.NewMultiBackend(log.NewStdioBackend(), newSlogCapable()), extract), true},
		{"multi without bridge", plain(), false},
		{"merge without bridge", log.WrapBackendWithContextMerge(log.NewStdioBackend(), extract), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb, ok := tc.backend.(log.SlogBackend)
			if !ok {
				t.Fatal("wrapper does not implement log.SlogBackend")
			}
			if got := sb.SlogLogger() != slog.Default(); got != tc.bridged {
				t.Fatalf("bridged = %v, want %v", got, tc.bridged)
			}
		})
	}
}
