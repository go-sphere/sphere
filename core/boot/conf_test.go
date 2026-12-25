package boot

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestDefaultConfigParser runs each case in a child process, because
// DefaultConfigParser registers global flags and exits the process.
func TestDefaultConfigParser(t *testing.T) {
	if args, ok := os.LookupEnv("BOOT_CONF_CHILD"); ok {
		os.Args = append(os.Args[:1], strings.Fields(args)...)
		conf := DefaultConfigParser("v1.2.3", func(path string) (*string, error) {
			if path == "missing.json" {
				return nil, errors.New("no such config")
			}
			return &path, nil
		})
		fmt.Println("loaded", *conf)
		os.Exit(0)
	}

	tests := []struct {
		name       string
		args       string
		wantCode   int
		wantStdout string // exact
		wantStderr string // substring
	}{
		{name: "default path", args: "", wantStdout: "loaded config.json\n"},
		{name: "config flag", args: "-config app.json", wantStdout: "loaded app.json\n"},
		{name: "config error", args: "-config missing.json", wantCode: 1, wantStderr: "load config error: no such config"},
		{name: "version skips the config", args: "-version -config missing.json", wantStdout: "v1.2.3\n"},
		{name: "help skips the config", args: "-help -config missing.json", wantStderr: "config file path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestDefaultConfigParser$")
			cmd.Env = append(os.Environ(), "BOOT_CONF_CHILD="+tt.args)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				if _, ok := errors.AsType[*exec.ExitError](err); !ok {
					t.Fatalf("run child: %v", err)
				}
			}
			if got := cmd.ProcessState.ExitCode(); got != tt.wantCode {
				t.Errorf("exit code = %d, want %d\nstdout: %s\nstderr: %s", got, tt.wantCode, &stdout, &stderr)
			}
			if got := stdout.String(); got != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", got, tt.wantStdout)
			}
			if got := stderr.String(); !strings.Contains(got, tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", got, tt.wantStderr)
			}
		})
	}
}
