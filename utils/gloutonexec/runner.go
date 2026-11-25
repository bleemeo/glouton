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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bleemeo/glouton/logger"
)

// Runner allows to run command and do LookupPath.
// It's mostly a wrapper around Golang os/exec that known:
// * sudo: it could add sudo for command that needs root privilege
// * hostroot path: when running in a container and you want to run a command on the host.
type Runner struct {
	hostRootPath     string
	gloutonRunAsRoot bool
}

var ErrTimeout = errors.New("command timed out")

func New(hostRootPath string) *Runner {
	return &Runner{
		hostRootPath:     hostRootPath,
		gloutonRunAsRoot: os.Getuid() == 0,
	}
}

type Option struct {
	RunAsRoot       bool
	RunOnHost       bool
	SkipInContainer bool
	CombinedOutput  bool
	// If GraceDelay is > 0, send TERM signal when Run() context expire and wait for GraceDelay before send KILL signal.
	// When GraceDelay is == 0, KILL signal is sent as soon as context expire.
	// A command run through sudo only ever gets TERM, whatever GraceDelay: sudo passes it on to the command, while
	// KILL would only stop sudo and leave the command running as root, which a non-root Glouton can't signal.
	// Run then returns once the command exited, however long that takes after the deadline: it never leaves a
	// command behind, which would pile up a new process at each run of a command that hangs.
	GraceDelay time.Duration
	Environ    []string
	// FullStderr makes a failed command's error end with all it wrote on stderr rather than the
	// first line, for a command writing one line per failed item. See withStderr.
	FullStderr bool
	// SudoWrapper is the path of a helper run through sudo in place of the command. It gets the
	// command and its arguments, checks them and runs the command. It's used for commands whose
	// allowed arguments can't be described in sudoers in a syntax that both sudo.ws and sudo-rs
	// accept (sudo-rs refuses wildcards and regular expressions in arguments).
	// It's only used when sudo is actually needed: the command is run directly when Glouton is
	// already root, and the wrapper is skipped when the command must be chrooted into the host root.
	SudoWrapper string
}

var (
	ErrUnknownHostroot  = errors.New("glouton is running in a container but hostroot is unset")
	ErrExecutionSkipped = errors.New("execution skipped when glouton run in a container")
)

// LookPath does the same as Golang exec.LookPath, but apply RunOnHost and
// SkipInContainer option:
//   - When SkipInContainer is set, always said that command isn't found if Glouton run in a container
//   - When RunOnHost is set, the command isn't looked up in the container mount namespace but in the host
//     mount namespace (using /hostroot mount point).
//     BUT the result will NOT include the /hostroot mount point part. It will be something like "/sbin/zpool"
//     for a executable found at /hostroot/sbin/zpool.
//     This allow to work with Runner.Run() which take care to prefix by mount point
//
// When Glouton is running outside a container, this function is actually just a call to Golang version.
func (r *Runner) LookPath(file string, option Option) (string, error) {
	if r.hostRootPath != "/" && option.SkipInContainer {
		return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
	}

	if r.hostRootPath == "" && option.RunOnHost {
		return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
	}

	if r.hostRootPath == "/" || !option.RunOnHost {
		return exec.LookPath(file)
	}

	if strings.Contains(file, "/") {
		hostRootFile := filepath.Join(r.hostRootPath, file)

		return exec.LookPath(hostRootFile)
	}

	hostRootPathWithLastSlash := strings.TrimSuffix(r.hostRootPath, string(os.PathSeparator))

	path := os.Getenv("PATH")
	for _, dir := range filepath.SplitList(path) {
		dir = filepath.Join(r.hostRootPath, dir)
		path := filepath.Join(dir, file)

		// Use exec.LookPath even if we don't lookup $PATH, as this allow
		// to re-use Golang findExecutable implementation.
		fullPath, err := exec.LookPath(path)
		if err == nil {
			return strings.TrimPrefix(fullPath, hostRootPathWithLastSlash), nil
		}
	}

	return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
}

func (r *Runner) ResolvePath(file string, option Option) (string, error) {
	if r.hostRootPath != "/" && option.SkipInContainer {
		return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
	}

	if r.hostRootPath == "" && option.RunOnHost {
		return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
	}

	if r.hostRootPath == "/" || !option.RunOnHost {
		return file, nil
	}

	return filepath.Join(r.hostRootPath, file), nil
}

// UseSudoRS tells whether command that need root privilege will be
// executed using sudo-rs.
// This function also return false when no sudo is needed at all, because
// Glouton is already root for example.
func (r *Runner) UseSudoRS(ctx context.Context) bool {
	if r.gloutonRunAsRoot {
		return false
	}

	cmd := exec.CommandContext(ctx, "sudo", "--version")

	out, err := cmd.CombinedOutput()
	if err != nil {
		// Unsure... maybe sudo isn't installed ? Fallback on saying sudo-rs isn't used.
		return false
	}

	return bytes.Contains(out, []byte("sudo-rs"))
}

// chrootPath returns the directory the command has to be chrooted into, or "" to run it
// in Glouton's own mount namespace.
func (r *Runner) chrootPath(option Option) string {
	if r.hostRootPath != "/" && option.RunOnHost {
		return r.hostRootPath
	}

	return ""
}

func (r *Runner) makeCmd(ctx context.Context, option Option, name string, arg ...string) (*exec.Cmd, func(error) error, error) {
	if r.hostRootPath != "/" && option.SkipInContainer {
		return nil, nil, ErrExecutionSkipped
	}

	if r.hostRootPath == "" && option.RunOnHost {
		return nil, nil, ErrUnknownHostroot
	}

	chrootPath := r.chrootPath(option)
	if chrootPath != "" {
		// chroot is needed to run the command in another mount namespace than Glouton's
		arg = append([]string{chrootPath, name}, arg...)
		name = "chroot"
	}

	useSudo := option.RunAsRoot && !r.gloutonRunAsRoot

	if useSudo {
		if option.SudoWrapper != "" && chrootPath == "" {
			arg = append([]string{name}, arg...)
			name = option.SudoWrapper
		}

		arg = append([]string{"-n", name}, arg...)
		name = "sudo"
	}

	fullCommand := name + " " + strings.Join(arg, " ")

	logger.V(2).Printf("running command %s", fullCommand)

	cmd := exec.CommandContext(ctx, name, arg...)

	if option.Environ != nil {
		cmd.Env = option.Environ
	}

	var (
		l        sync.Mutex
		termSent bool
	)

	if useSudo || option.GraceDelay > 0 {
		cmd.Cancel = func() error {
			logger.V(2).Printf("command %s timeout, killing with SIGTERM", fullCommand)

			l.Lock()

			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				logger.V(2).Printf("command %s: unable to send term signal: %v", fullCommand, err)
			}

			termSent = true

			l.Unlock()

			return os.ErrProcessDone
		}
	}

	// WaitDelay sends KILL once GraceDelay passed after TERM, then stops waiting for the output.
	// Not for sudo: see Option.GraceDelay.
	if !useSudo && option.GraceDelay > 0 {
		cmd.WaitDelay = option.GraceDelay
	}

	handleErrorFn := func(err error) error {
		l.Lock()
		defer l.Unlock()

		// If the program was killed and didn't finish successfully, use ErrTimeout.
		// Keep err == nil if the program successfully completed after receiving a SIGTERM
		// the caller asked for with GraceDelay. After a SIGTERM the caller didn't ask for
		// (sudo without GraceDelay), it still timed out: its output may be incomplete.
		if termSent && (err != nil || option.GraceDelay == 0) {
			return ErrTimeout
		}

		return err
	}

	return cmd, handleErrorFn, nil
}

func (r *Runner) Run(ctx context.Context, option Option, name string, arg ...string) ([]byte, error) {
	cmd, handleError, err := r.makeCmd(ctx, option, name, arg...)
	if err != nil {
		return nil, err
	}

	var out []byte

	if option.CombinedOutput {
		out, err = cmd.CombinedOutput()
	} else {
		out, err = cmd.Output()
	}

	err = handleError(err)

	return out, withStderr(err, option.FullStderr)
}

// withStderr adds to a failed command's error the first line of what it wrote on stderr, or all
// of it with full: the exit status alone, such as "exit status 69", does not say why. With
// CombinedOutput, stderr is in the output and the error is left alone.
func withStderr(err error, full bool) error {
	exitErr := new(exec.ExitError)
	if !errors.As(err, &exitErr) {
		return err
	}

	stderr := strings.TrimSpace(string(exitErr.Stderr))
	if !full {
		stderr, _, _ = strings.Cut(stderr, "\n")
	}

	if stderr == "" {
		return err
	}

	return fmt.Errorf("%w: %s", err, stderr)
}

func (r *Runner) StartWithPipes(ctx context.Context, option Option, name string, arg ...string) (
	stdoutPipe, stderrPipe io.ReadCloser,
	wait func() error,
	err error,
) {
	cmd, _, err := r.makeCmd(ctx, option, name, arg...)
	if err != nil {
		return nil, nil, nil, err
	}

	stdoutPipe, err = cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("can't get stdout pipe: %w", err)
	}

	stderrPipe, err = cmd.StderrPipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("can't get stderr pipe: %w", err)
	}

	return stdoutPipe, stderrPipe, cmd.Wait, cmd.Start()
}
