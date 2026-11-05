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
	"fmt"
	"os/exec"
	"testing"
	"time"
)

// TestErrTimedoutFormat ensure our timeout error string is compatible with the
// one Telegraf does.
func TestErrTimedoutFormat(t *testing.T) {
	// Because our code rely on this format, kept it unchanged
	if ErrTimeout.Error() != "command timed out" {
		t.Error("ErrTimeout format isn't 'command timed out'")
	}
}

const (
	outputGood         = "good\n"
	outputTermReceived = "term_received\n"
)

func TestGraceDelay(t *testing.T) {
	t.Parallel()

	runner := New("/")

	cases := []struct {
		Name         string
		ContextDelay time.Duration
		GraceDelay   time.Duration
		Shell        string
		WantOut      string
		WantErr      bool
		ErrIsTimeout bool
	}{
		{
			Name:         "no-timeout-no-grace",
			ContextDelay: 500 * time.Millisecond,
			Shell:        "t() { echo term_received; exit 0; }; trap t TERM; sleep 0.2;echo good; exit 0",
			WantOut:      outputGood,
			WantErr:      false,
		},
		{
			Name:         "no-timeout-grace",
			ContextDelay: 500 * time.Millisecond,
			GraceDelay:   500 * time.Millisecond,
			Shell:        "t() { echo term_received; exit 0; }; trap t TERM; sleep 0.2;echo good; exit 0",
			WantOut:      outputGood,
			WantErr:      false,
		},
		{
			Name:         "error-no-timeout-no-grace",
			ContextDelay: 500 * time.Millisecond,
			Shell:        "t() { echo term_received; exit 0; }; trap t TERM; sleep 0.2;echo good; exit 1",
			WantOut:      outputGood,
			WantErr:      true,
		},
		{
			Name:         "timeout-grace",
			ContextDelay: 500 * time.Millisecond,
			GraceDelay:   500 * time.Millisecond,
			Shell:        "t() { echo term_received; exit 0; }; trap t TERM; sleep 0.6;echo good; exit 1",
			WantOut:      outputTermReceived,
			WantErr:      false,
		},
		{
			Name:         "timeout-grace-no-term",
			ContextDelay: 500 * time.Millisecond,
			GraceDelay:   500 * time.Millisecond,
			Shell:        "t() { echo term_received; sleep 1; exit 0; }; trap t TERM; sleep 0.6;echo good; exit 0",
			WantOut:      outputTermReceived,
			WantErr:      true,
			ErrIsTimeout: true,
		},
		{
			Name:         "err-timeout-grace",
			ContextDelay: 500 * time.Millisecond,
			GraceDelay:   500 * time.Millisecond,
			Shell:        "t() { echo term_received; exit 1; }; trap t TERM; sleep 0.6;echo good; exit 1",
			WantOut:      outputTermReceived,
			WantErr:      true,
			ErrIsTimeout: true,
		},
		{
			Name:         "timeout-no-grace",
			ContextDelay: 500 * time.Millisecond,
			Shell:        "t() { echo term_received; exit 0; }; trap t TERM; sleep 0.6;echo good; exit 1",
			WantOut:      "",
			WantErr:      true,
		},
		{
			Name:         "err-timeout-no-grace",
			ContextDelay: 500 * time.Millisecond,
			Shell:        "t() { echo term_received; exit 1; }; trap t TERM; sleep 0.6;echo good; exit 1",
			WantOut:      "",
			WantErr:      true,
		},
	}

	for _, tt := range cases {
		t.Run(tt.Name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), tt.ContextDelay)
			defer cancel()

			out, err := runner.Run(
				ctx,
				Option{GraceDelay: tt.GraceDelay, CombinedOutput: true},
				"sh",
				"-c",
				tt.Shell,
			)
			if !tt.WantErr != (err == nil) {
				t.Errorf("err = %v, wantErr = %v", err, tt.WantErr)
			}

			if tt.WantErr && tt.ErrIsTimeout && !errors.Is(err, ErrTimeout) {
				t.Errorf("err = %v, want ErrIsTimeout", err)
			}

			if string(out) != tt.WantOut {
				t.Errorf("out = %q, want = %q", out, tt.WantOut)
			}
		})
	}
}

// TestRunErrorHasStderr checks a failed command's error says why, from the first line of its
// stderr, and still wraps the exit error.
func TestRunErrorHasStderr(t *testing.T) {
	t.Parallel()

	runner := New("/")

	_, err := runner.Run(t.Context(), Option{}, "sh", "-c", "echo 'postqueue: fatal: mail system is down' >&2; echo more >&2; exit 69")

	if got, want := fmt.Sprint(err), "exit status 69: postqueue: fatal: mail system is down"; got != want {
		t.Errorf("Run() error = %q, want %q", got, want)
	}

	if exitErr := new(exec.ExitError); !errors.As(err, &exitErr) {
		t.Errorf("Run() error %v does not wrap the exit error", err)
	}

	// With CombinedOutput, stderr is in the output: the error is the exit status alone, which
	// callers such as the Nagios checks read the exit code of.
	out, err := runner.Run(t.Context(), Option{CombinedOutput: true}, "sh", "-c", "echo out; echo err >&2; exit 3")
	if fmt.Sprint(err) != "exit status 3" || string(out) != "out\nerr\n" {
		t.Errorf("Run() with CombinedOutput = %q, %q; want the output and the exit status alone", out, err)
	}

	// Without stderr, the error is the exit status alone.
	if _, err := runner.Run(t.Context(), Option{}, "sh", "-c", "exit 4"); fmt.Sprint(err) != "exit status 4" {
		t.Errorf("Run() without stderr error = %q, want the exit status alone", err)
	}
}

// TestRunErrorHasFullStderr checks FullStderr keeps every line a failed command wrote on stderr,
// for a command writing one per failed item.
func TestRunErrorHasFullStderr(t *testing.T) {
	t.Parallel()

	runner := New("/")
	script := "echo 'cannot open /proc/12/ns/net' >&2; echo 'cannot open /proc/34/ns/net' >&2; exit 1"

	_, err := runner.Run(t.Context(), Option{FullStderr: true}, "sh", "-c", script)

	if got, want := fmt.Sprint(err), "exit status 1: cannot open /proc/12/ns/net\ncannot open /proc/34/ns/net"; got != want {
		t.Errorf("Run() error = %q, want %q", got, want)
	}

	if exitErr := new(exec.ExitError); !errors.As(err, &exitErr) {
		t.Errorf("Run() error %v does not wrap the exit error", err)
	}
}

// TestRunDoesNotWaitForLeftoverProcess checks Run returns soon after its deadline even when a
// process started by the command outlives it and keeps its output open, like the command sudo
// runs when sudo is killed.
func TestRunDoesNotWaitForLeftoverProcess(t *testing.T) {
	t.Parallel()

	runner := &Runner{hostRootPath: "/", waitDelay: 200 * time.Millisecond}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()

	_, err := runner.Run(ctx, Option{}, "sh", "-c", "sleep 3; true")
	if err == nil {
		t.Error("Run() = nil, want an error as the command was killed")
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Run() returned after %s, want shortly after the 500ms deadline", elapsed)
	}
}

// TestRunSuccessWithLeftoverProcess checks a command that succeeded is still a success when a
// process it started in the background keeps its output open: Run stops waiting for it.
func TestRunSuccessWithLeftoverProcess(t *testing.T) {
	t.Parallel()

	runner := &Runner{hostRootPath: "/", waitDelay: 200 * time.Millisecond}
	start := time.Now()

	out, err := runner.Run(t.Context(), Option{}, "sh", "-c", "sleep 3 & echo done")
	if err != nil {
		t.Errorf("Run() error = %v, want nil", err)
	}

	if string(out) != "done\n" {
		t.Errorf("Run() output = %q, want %q", out, "done\n")
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Run() returned after %s, want shortly after the command exited", elapsed)
	}
}
