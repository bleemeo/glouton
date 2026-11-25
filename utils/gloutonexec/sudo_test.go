// Copyright 2015-2026 Bleemeo
//
// bleemeo.com an infrastructure monitoring solution in the Cloud
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gloutonexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// TestMakeCmdSudo pins the command lines the sudoers file has to allow: a sudoers rule
// matches the exact argv, so any change here must be reflected in glouton.sudoers.
// It also checks a command run through sudo is never sent SIGKILL (no WaitDelay): on timeout it
// only gets SIGTERM, which sudo passes on to the command, while SIGKILL would only stop sudo.
func TestMakeCmdSudo(t *testing.T) {
	const wrapper = "/usr/lib/glouton/glouton-sudo-logs"

	cases := []struct {
		testName      string
		runner        *Runner
		option        Option
		want          []string
		wantWaitDelay time.Duration
	}{
		{
			testName:      "no root needed",
			runner:        &Runner{hostRootPath: "/", gloutonRunAsRoot: false},
			option:        Option{SudoWrapper: wrapper}, //nolint:exhaustruct
			want:          []string{"stat", "--printf=%s", "/var/log/syslog"},
			wantWaitDelay: 0,
		},
		{
			testName:      "sudo without wrapper",
			runner:        &Runner{hostRootPath: "/", gloutonRunAsRoot: false},
			option:        Option{RunAsRoot: true}, //nolint:exhaustruct
			want:          []string{"sudo", "-n", "stat", "--printf=%s", "/var/log/syslog"},
			wantWaitDelay: 0,
		},
		{
			testName:      "sudo, grace delay set by the caller",
			runner:        &Runner{hostRootPath: "/", gloutonRunAsRoot: false},
			option:        Option{RunAsRoot: true, GraceDelay: 7 * time.Second}, //nolint:exhaustruct
			want:          []string{"sudo", "-n", "stat", "--printf=%s", "/var/log/syslog"},
			wantWaitDelay: 0,
		},
		{
			testName:      "no sudo, grace delay set by the caller",
			runner:        &Runner{hostRootPath: "/", gloutonRunAsRoot: true},
			option:        Option{RunAsRoot: true, GraceDelay: 7 * time.Second}, //nolint:exhaustruct
			want:          []string{"stat", "--printf=%s", "/var/log/syslog"},
			wantWaitDelay: 7 * time.Second,
		},
		{
			testName:      "sudo with wrapper",
			runner:        &Runner{hostRootPath: "/", gloutonRunAsRoot: false},
			option:        Option{RunAsRoot: true, SudoWrapper: wrapper}, //nolint:exhaustruct
			want:          []string{"sudo", "-n", wrapper, "stat", "--printf=%s", "/var/log/syslog"},
			wantWaitDelay: 0,
		},
		{
			// The wrapper is part of the package, it isn't there when Glouton runs as root.
			testName:      "already root, wrapper unused",
			runner:        &Runner{hostRootPath: "/hostroot", gloutonRunAsRoot: true},
			option:        Option{RunAsRoot: true, SudoWrapper: wrapper}, //nolint:exhaustruct
			want:          []string{"stat", "--printf=%s", "/var/log/syslog"},
			wantWaitDelay: 0,
		},
		{
			// The wrapper only knows the plain command, not one wrapped in chroot.
			testName:      "chroot, wrapper unused",
			runner:        &Runner{hostRootPath: "/hostroot", gloutonRunAsRoot: false},
			option:        Option{RunAsRoot: true, RunOnHost: true, SudoWrapper: wrapper}, //nolint:exhaustruct
			want:          []string{"sudo", "-n", "chroot", "/hostroot", "stat", "--printf=%s", "/var/log/syslog"},
			wantWaitDelay: 0,
		},
	}

	for _, c := range cases {
		t.Run(c.testName, func(t *testing.T) {
			cmd, _, err := c.runner.makeCmd(context.Background(), c.option, "stat", "--printf=%s", "/var/log/syslog")
			if err != nil {
				t.Fatalf("makeCmd() = %v", err)
			}

			if diff := cmp.Diff(c.want, cmd.Args); diff != "" {
				t.Errorf("command mismatch (-want +got):\n%s", diff)
			}

			if cmd.WaitDelay != c.wantWaitDelay {
				t.Errorf("WaitDelay = %s, want %s", cmd.WaitDelay, c.wantWaitDelay)
			}

			if useSudo := cmd.Args[0] == "sudo"; useSudo && cmd.Cancel == nil {
				t.Error("Cancel = nil, want SIGTERM for a command run through sudo")
			}
		})
	}
}

// fakeSudo puts on PATH a sudo running script, as the real one needs a password.
func fakeSudo(t *testing.T, script string) {
	t.Helper()

	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(script), 0o700); err != nil { //nolint:gosec
		t.Fatal(err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestRunSudoTimeoutAfterSIGTERM checks a command run through sudo that exits successfully on
// the SIGTERM sent at its deadline is still a timeout: the caller didn't ask for a grace delay,
// so its output may be incomplete.
func TestRunSudoTimeoutAfterSIGTERM(t *testing.T) {
	// It exits successfully on SIGTERM, like a command sudo passes the signal on to.
	fakeSudo(t, "#!/bin/sh\ntrap 'exit 0' TERM\nsleep 5 >/dev/null 2>&1 &\nwait\n")

	runner := &Runner{hostRootPath: "/", gloutonRunAsRoot: false}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	if _, err := runner.Run(ctx, Option{RunAsRoot: true}, "true"); !errors.Is(err, ErrTimeout) { //nolint:exhaustruct
		t.Errorf("Run() error = %v, want %v", err, ErrTimeout)
	}
}

// TestRunSudoWaitsForCommandIgnoringSIGTERM checks Run doesn't leave behind a command run
// through sudo that ignores SIGTERM: it returns once the command exited, not at the deadline.
// Leaving it behind would add a process at each run of a command that hangs.
func TestRunSudoWaitsForCommandIgnoringSIGTERM(t *testing.T) {
	fakeSudo(t, "#!/bin/sh\ntrap '' TERM\nsleep 1\n")

	runner := &Runner{hostRootPath: "/", gloutonRunAsRoot: false}

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()

	if _, err := runner.Run(ctx, Option{RunAsRoot: true}, "true"); !errors.Is(err, ErrTimeout) { //nolint:exhaustruct
		t.Errorf("Run() error = %v, want %v", err, ErrTimeout)
	}

	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("Run() returned after %s, before the command exited (1s)", elapsed)
	}
}
