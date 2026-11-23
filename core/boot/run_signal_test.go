//go:build unix

package boot

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/go-sphere/sphere/core/task"
)

// signalHelperEnv selects the scenario the re-executed child runs: "1" for a
// shutdown started by a signal, "ctx" for one started by cancelling the context.
const signalHelperEnv = "SPHERE_BOOT_SIGNAL_HELPER"

// signalHelper drives a re-executed copy of the test binary running one of the
// helper scenarios below: Run installs process-wide signal handling, so it
// cannot be exercised in the test process.
type signalHelper struct {
	t          *testing.T
	cmd        *exec.Cmd
	lines      chan string
	exited     chan error
	helperDone bool
}

func startSignalHelper(t *testing.T, testName, mode string) *signalHelper {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() { _ = pr.Close() })

	cmd := exec.Command(os.Args[0], "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), signalHelperEnv+"="+mode)
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		t.Fatalf("start helper: %v", err)
	}
	_ = pw.Close()

	h := &signalHelper{t: t, cmd: cmd, lines: make(chan string, 16), exited: make(chan error, 1)}
	go func() { h.exited <- cmd.Wait() }()
	t.Cleanup(func() {
		if h.helperDone {
			return
		}
		_ = cmd.Process.Kill()
		if err := <-h.exited; err != nil {
			t.Logf("killed helper: %v", err)
		}
	})
	go func() {
		defer close(h.lines)
		scanner := bufio.NewScanner(pr)
		for scanner.Scan() {
			h.lines <- scanner.Text()
		}
	}()
	return h
}

func (h *signalHelper) waitForLine(want string) {
	h.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line, ok := <-h.lines:
			if !ok {
				h.t.Fatalf("helper output ended before %q", want)
			}
			if line == want {
				return
			}
		case <-deadline:
			h.t.Fatalf("helper did not print %q", want)
		}
	}
}

func (h *signalHelper) sigint() {
	h.t.Helper()
	if err := h.cmd.Process.Signal(syscall.SIGINT); err != nil {
		h.t.Fatalf("SIGINT: %v", err)
	}
}

// requireKilledBySIGINT waits for the helper to end and checks that it was
// terminated by the signal, not by exiting.
func (h *signalHelper) requireKilledBySIGINT() {
	h.t.Helper()
	select {
	case err := <-h.exited:
		h.helperDone = true
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			h.t.Fatalf("helper exited with %v, want termination by SIGINT", err)
		}
		status, ok := exitErr.Sys().(syscall.WaitStatus)
		if !ok || !status.Signaled() || status.Signal() != syscall.SIGINT {
			h.t.Fatalf("helper exit status = %v, want termination by SIGINT", exitErr)
		}
	case <-time.After(10 * time.Second):
		h.t.Fatal("the second SIGINT did not terminate a hung shutdown")
	}
}

// TestRunSecondSignalTerminatesHungShutdown pins that once a shutdown signal
// has been received, a second one is no longer swallowed by Run: it gets the
// default action and kills a process whose Stop never returns.
func TestRunSecondSignalTerminatesHungShutdown(t *testing.T) {
	if os.Getenv(signalHelperEnv) == "1" {
		runHungShutdownHelper(false)
		return
	}
	h := startSignalHelper(t, "TestRunSecondSignalTerminatesHungShutdown", "1")
	h.waitForLine("HELPER_STARTED")
	h.sigint()
	h.waitForLine("HELPER_STOPPING")
	h.sigint()
	h.requireKilledBySIGINT()
}

// TestRunSignalDuringContextShutdownTerminatesHungShutdown pins the same
// guarantee for a shutdown that a signal did not start. Cancelling the context
// given to RunContext leaves the signal subscription in place, which used to
// swallow every later signal: a hung shutdown could not be ended. The first
// signal is absorbed as a repeated request, and the next gets the default
// action.
func TestRunSignalDuringContextShutdownTerminatesHungShutdown(t *testing.T) {
	if os.Getenv(signalHelperEnv) == "ctx" {
		runHungShutdownHelper(true)
		return
	}
	h := startSignalHelper(t, "TestRunSignalDuringContextShutdownTerminatesHungShutdown", "ctx")
	h.waitForLine("HELPER_STARTED")
	h.waitForLine("HELPER_STOPPING")

	h.sigint()
	select {
	case err := <-h.exited:
		h.helperDone = true
		t.Fatalf("the first signal ended the process (%v); it should be absorbed", err)
	case <-time.After(300 * time.Millisecond):
	}
	h.sigint()
	h.requireKilledBySIGINT()
}

// runHungShutdownHelper runs an application whose Stop never returns under an
// unbounded shutdown timeout, so only a signal can end the process. With
// cancelContext the shutdown is started by cancelling the RunContext context
// from inside the task instead of by a signal.
func runHungShutdownHelper(cancelContext bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hung := task.NewFunc("hung", func(taskCtx context.Context) error {
		fmt.Println("HELPER_STARTED")
		if cancelContext {
			cancel()
		}
		<-taskCtx.Done()
		return nil
	}, func(context.Context) error {
		fmt.Println("HELPER_STOPPING")
		time.Sleep(time.Hour)
		return nil
	})
	_ = RunContext(ctx, new(struct{}), func(*struct{}) (*Application, error) {
		return NewApplication(hung), nil
	}, WithShutdownTimeout(0), WithShutdownSignals(syscall.SIGINT))
	os.Exit(0)
}
