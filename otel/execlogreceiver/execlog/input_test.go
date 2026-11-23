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

package execlog

import (
	"bufio"
	"context"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bleemeo/glouton/utils/gloutonexec"

	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/entry"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/operator"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/testutil"
	"go.opentelemetry.io/collector/component"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// pipeRunner starts no process: each StartWithPipes call returns fresh pipes,
// whose write ends are sent on stdout and stderr.
type pipeRunner struct {
	stdout chan *io.PipeWriter
	stderr chan *io.PipeWriter
}

func newPipeRunner() *pipeRunner {
	return &pipeRunner{
		stdout: make(chan *io.PipeWriter, 10),
		stderr: make(chan *io.PipeWriter, 10),
	}
}

func (r *pipeRunner) StartWithPipes(ctx context.Context, _ gloutonexec.Option, _ string, _ ...string) (
	stdoutPipe, stderrPipe io.ReadCloser,
	wait func() error,
	err error,
) {
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()

	r.stdout <- stdoutW

	r.stderr <- stderrW

	wait = func() error {
		<-ctx.Done()

		return nil
	}

	return stdoutR, stderrR, wait, nil
}

// startInput builds and starts an Input reading from a pipeRunner.
// configure, if not nil, is called on the Input before it starts.
func startInput(
	t *testing.T,
	maxLogSize int,
	configure func(*Input),
) (*pipeRunner, *testutil.FakeOutput, *observer.ObservedLogs) {
	t.Helper()

	runner := newPipeRunner()

	cfg := NewConfig()
	cfg.Argv = []string{"tail", "-F", "file.log"}
	cfg.CommandRunner = runner
	cfg.OutputIDs = []string{"fake"}

	if maxLogSize > 0 {
		cfg.MaxLogSize = maxLogSize
	}

	core, logs := observer.New(zap.WarnLevel)

	op, err := cfg.Build(component.TelemetrySettings{Logger: zap.New(core)})
	if err != nil {
		t.Fatal(err)
	}

	output := testutil.NewFakeOutput(t)

	if err := op.SetOutputs([]operator.Operator{output}); err != nil {
		t.Fatal(err)
	}

	if configure != nil {
		input, ok := op.(*Input)
		if !ok {
			t.Fatalf("Build returned a %T, want *Input", op)
		}

		configure(input)
	}

	if err := op.Start(testutil.NewUnscopedMockPersister()); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := op.Stop(); err != nil {
			t.Error(err)
		}
	})

	return runner, output, logs
}

// TestInputLongLines checks that lines longer than the scanner's initial buffer
// come out whole, on both stdout and stderr.
func TestInputLongLines(t *testing.T) {
	t.Parallel()

	runner, output, logs := startInput(t, 0, nil)

	stdout := <-runner.stdout
	stderr := <-runner.stderr

	stderrLine := strings.Repeat("e", 100*1024)

	lines := []string{
		"short line",
		strings.Repeat("a", 100*1024),
		"another short line",
		strings.Repeat("b", 1024*1024-1),
		"last line",
	}

	go func() {
		_, _ = io.WriteString(stderr, stderrLine+"\n")

		for _, line := range lines {
			_, _ = io.WriteString(stdout, line+"\n")
		}
	}()

	for _, line := range lines {
		output.ExpectBody(t, line)
	}

	deadline := time.Now().Add(time.Second)

	for {
		stderrLogs := logs.FilterMessage("process send stderr message").FilterField(zap.String("stderr", stderrLine))
		if stderrLogs.Len() == 1 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("stderr line not logged, warnings: %v", logs.All())
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// TestInputMaxLogSize checks that a line longer than MaxLogSize is split in parts
// of MaxLogSize, and that the following lines are still read.
func TestInputMaxLogSize(t *testing.T) {
	t.Parallel()

	const maxLogSize = 16 * 1024

	runner, output, logs := startInput(t, maxLogSize, nil)

	stdout := <-runner.stdout
	<-runner.stderr

	go func() {
		_, _ = io.WriteString(stdout, "short line\n")
		_, _ = io.WriteString(stdout, strings.Repeat("a", 2*maxLogSize)+strings.Repeat("b", 100)+"\n")
		_, _ = io.WriteString(stdout, "next line\n")
	}()

	output.ExpectBody(t, "short line")
	output.ExpectBody(t, strings.Repeat("a", maxLogSize))
	output.ExpectBody(t, strings.Repeat("a", maxLogSize))
	output.ExpectBody(t, strings.Repeat("b", 100))
	output.ExpectBody(t, "next line")

	if errors := logs.FilterLevelExact(zap.ErrorLevel).All(); len(errors) > 0 {
		t.Errorf("unexpected errors: %v", errors)
	}
}

// TestInputSplitFuncPerScanner checks that stdout and stderr each get their own split function.
func TestInputSplitFuncPerScanner(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	runner, output, _ := startInput(t, 0, func(input *Input) {
		newSplitFunc := input.newSplitFunc
		input.newSplitFunc = func() (bufio.SplitFunc, error) {
			calls.Add(1)

			return newSplitFunc()
		}
	})

	stdout := <-runner.stdout
	stderr := <-runner.stderr

	go func() {
		_, _ = io.WriteString(stderr, "error\n")
		_, _ = io.WriteString(stdout, "line\n")
	}()

	output.ExpectBody(t, "line")

	deadline := time.Now().Add(time.Second)

	for calls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("newSplitFunc called %d times, want 2", calls.Load())
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// TestScanLinesReleasesBuffer checks that the scanner is replaced after a line longer
// than shrinkThreshold, once it holds no unread data, and that no line is lost.
func TestScanLinesReleasesBuffer(t *testing.T) {
	t.Parallel()

	var calls int

	input := &Input{
		maxLogSize: 1024 * 1024,
		newSplitFunc: func() (bufio.SplitFunc, error) {
			calls++

			return bufio.ScanLines, nil
		},
	}

	pipeR, pipeW := io.Pipe()
	lines := []string{
		"short line",
		strings.Repeat("a", 2*shrinkThreshold),
		"line after the long one",
		strings.Repeat("b", 2*shrinkThreshold),
	}

	go func() {
		for _, line := range lines {
			_, _ = io.WriteString(pipeW, line+"\n")
		}

		_ = pipeW.Close()
	}()

	var got []string

	err := input.scanLines(pipeR, func(line []byte) {
		got = append(got, string(line))
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != len(lines) {
		t.Fatalf("got %d lines, want %d", len(got), len(lines))
	}

	for i := range lines {
		if got[i] != lines[i] {
			t.Errorf("line %d: got %d bytes, want %d", i, len(got[i]), len(lines[i]))
		}
	}

	// One scanner to start with, and one after each long line.
	if calls != 3 {
		t.Errorf("newSplitFunc called %d times, want 3", calls)
	}
}

// TestInputMemory checks that a started input doesn't hold buffers of MaxLogSize.
func TestInputMemory(t *testing.T) { //nolint: paralleltest
	const inputs = 20

	var before, after runtime.MemStats

	runtime.GC()
	runtime.ReadMemStats(&before)

	for range inputs {
		runner, output, _ := startInput(t, 0, nil)

		stdout := <-runner.stdout
		stderr := <-runner.stderr

		go func() {
			_, _ = io.WriteString(stderr, "error\n")
			_, _ = io.WriteString(stdout, "line\n")
		}()

		output.ExpectBody(t, "line")
	}

	runtime.GC()
	runtime.ReadMemStats(&after)

	// With two buffers of MaxLogSize per input, it would be about 40 MiB.
	if after.HeapAlloc > before.HeapAlloc+inputs*256*1024 {
		t.Errorf("each input uses %d KiB of heap, want less than 256 KiB", (after.HeapAlloc-before.HeapAlloc)/inputs/1024)
	}
}

// blockingOutput is a FakeOutput whose Process blocks until release is closed.
type blockingOutput struct {
	*testutil.FakeOutput

	release chan struct{}
}

func (o blockingOutput) Process(ctx context.Context, e *entry.Entry) error {
	<-o.release

	return o.FakeOutput.Process(ctx, e)
}

// TestInputStopWaitsForWrite checks that Stop returns only once the entry being written is done.
func TestInputStopWaitsForWrite(t *testing.T) {
	t.Parallel()

	runner := newPipeRunner()

	cfg := NewConfig()
	cfg.Argv = []string{"tail", "-F", "file.log"}
	cfg.CommandRunner = runner
	cfg.OutputIDs = []string{"fake"}

	op, err := cfg.Build(component.TelemetrySettings{Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}

	output := blockingOutput{FakeOutput: testutil.NewFakeOutput(t), release: make(chan struct{})}

	if err := op.SetOutputs([]operator.Operator{output}); err != nil {
		t.Fatal(err)
	}

	if err := op.Start(testutil.NewUnscopedMockPersister()); err != nil {
		t.Fatal(err)
	}

	stdout := <-runner.stdout
	<-runner.stderr

	// The write returns once the scanner has read the line, which is then blocked in Process.
	if _, err := io.WriteString(stdout, "line\n"); err != nil {
		t.Fatal(err)
	}

	stopped := make(chan error, 1)

	go func() {
		stopped <- op.Stop()
	}()

	select {
	case err := <-stopped:
		t.Fatalf("Stop returned (%v) while an entry was being written", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(output.release)

	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop didn't return after the entry was written")
	}

	output.ExpectBody(t, "line")
}
