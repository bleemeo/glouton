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
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/bleemeo/glouton/crashreport"
	"github.com/bleemeo/glouton/utils/gloutonexec"

	"github.com/cenkalti/backoff/v5"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/operator"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/operator/helper"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/trim"
	"go.uber.org/zap"
)

const (
	// initialBufferSize is the size of the buffer a scanner starts with.
	// It grows as needed, up to maxLogSize.
	initialBufferSize = 4 * 1024
	// shrinkThreshold is the buffered data size above which a scanner is replaced
	// once it holds no unread data, to release its grown buffer.
	shrinkThreshold = 64 * 1024
)

type Input struct {
	helper.InputOperator

	commandRunner Runner
	runAsRoot     bool
	sudoWrapper   string
	maxLogSize    int
	argv          []string
	newSplitFunc  func() (bufio.SplitFunc, error)
	trimFunc      trim.Func
	backoff       backoff.BackOff
	cancel        context.CancelFunc
	wg            sync.WaitGroup

	l       sync.Mutex
	stdout  io.ReadCloser
	stderr  io.ReadCloser
	cmdWait func() error
}

func (i *Input) Start(_ operator.Persister) error {
	ctx, cancel := context.WithCancel(context.Background())
	i.cancel = cancel

	if err := i.startProcess(ctx); err != nil {
		return err
	}

	i.wg.Add(1)

	go func() {
		defer crashreport.ProcessPanic()
		defer i.wg.Done()

		i.processWatcher(ctx)
	}()

	return nil
}

func (i *Input) Stop() error {
	if i.cancel != nil {
		i.cancel()
	}

	i.wg.Wait()

	return nil
}

func (i *Input) startProcess(ctx context.Context) error {
	var err error

	i.l.Lock()
	defer i.l.Unlock()

	runOpts := gloutonexec.Option{
		RunAsRoot:   i.runAsRoot,
		SudoWrapper: i.sudoWrapper,
		GraceDelay:  1 * time.Second,
	}

	i.Logger().Debug("starting command", zap.Strings("argv", i.argv))

	i.stdout, i.stderr, i.cmdWait, err = i.commandRunner.StartWithPipes(ctx, runOpts, i.argv[0], i.argv[1:]...)
	if err != nil {
		return err
	}

	return nil
}

func (i *Input) processWatcher(ctx context.Context) {
	// Allowing a small buffer to avoid getting the goroutines stuck on writing to the channel if ctx.Done occurs before.
	stdoutDone := make(chan struct{}, 1)
	stderrDone := make(chan struct{}, 1)

	var scanners sync.WaitGroup

	for ctx.Err() == nil {
		startTime := time.Now()

		scanners.Add(2)

		// We need to start both i.processStdout and i.processStderr in new goroutines,
		// because they can be stuck indefinitely scanning the pipe.
		// The only way to make them quit is to close the pipe,
		// which obviously can't be done from the same goroutine.
		go func() {
			defer crashreport.ProcessPanic()
			defer scanners.Done()

			i.processStdout(ctx)

			stdoutDone <- struct{}{}
		}()

		go func() {
			defer crashreport.ProcessPanic()
			defer scanners.Done()

			i.processStderr()

			stderrDone <- struct{}{}
		}()

		waitForBoth(ctx, stdoutDone, stderrDone)

		processDuration := time.Since(startTime)
		if processDuration > time.Minute {
			i.backoff.Reset()
		}

		_ = i.stderr.Close()
		_ = i.stdout.Close()

		// When ctx is done, the goroutines may still be running: they return
		// once they have read what is left in the closed pipes.
		scanners.Wait()

		next := i.backoff.NextBackOff()

		select {
		case <-ctx.Done():
			return
		case <-time.After(next):
		}

		if err := i.startProcess(ctx); err != nil {
			i.Logger().Warn("startProcess failed", zap.Error(err))
		}
	}
}

func (i *Input) processStderr() {
	i.l.Lock()
	stderr := i.stderr
	i.l.Unlock()

	err := i.scanLines(stderr, func(line []byte) {
		i.Logger().Warn("process send stderr message", zap.String("stderr", string(line)))
	})
	if err != nil {
		i.Logger().Debug("reading stderr failed", zap.Error(err))
	}

	err = i.cmdWait()
	i.Logger().Debug("process terminated", zap.Error(err))
}

func (i *Input) processStdout(ctx context.Context) {
	err := i.scanLines(i.stdout, func(line []byte) {
		if err := i.sendEntry(ctx, line); err != nil {
			i.Logger().Error("failed to send exec entry", zap.Error(err))
		}
	})
	if err != nil {
		i.Logger().Error("failed to process exec input", zap.Error(err))
	}
}

// scanLines calls handle with each non-empty token read from r, until r returns an error.
// The line is only valid until handle returns.
// Lines longer than maxLogSize are split in parts of maxLogSize.
// The scanner starts with a buffer of initialBufferSize, which grows as long lines come in.
// Once it has held more than shrinkThreshold bytes and holds no unread data,
// the scanner is replaced to release its buffer.
func (i *Input) scanLines(r io.Reader, handle func(line []byte)) error {
	for {
		splitFunc, err := i.newSplitFunc()
		if err != nil {
			return err
		}

		var grown, drained bool

		scan := bufio.NewScanner(r)
		scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
			if len(data) > shrinkThreshold {
				grown = true
			}

			advance, token, err := splitFunc(data, atEOF)
			drained = token != nil && advance == len(data)

			return advance, token, err
		})
		scan.Buffer(make([]byte, initialBufferSize), i.maxLogSize)

		replace := false

		for scan.Scan() {
			if line := scan.Bytes(); len(line) > 0 {
				handle(line)
			}

			if grown && drained {
				replace = true

				break
			}
		}

		if !replace {
			return scan.Err()
		}
	}
}

// sendEntry sends an entry to the next operator in the pipeline.
func (i *Input) sendEntry(ctx context.Context, bytes []byte) error {
	bytes = i.trimFunc(bytes)
	if len(bytes) == 0 {
		return nil
	}

	entry, err := i.NewEntry(string(bytes))
	if err != nil {
		return fmt.Errorf("failed to create entry: %w", err)
	}

	return i.Write(ctx, entry)
}

// waitForBoth blocks until both c1 and c2 send values, or ctx expires.
func waitForBoth(ctx context.Context, c1, c2 <-chan struct{}) {
	var total int8

	for {
		select {
		case <-ctx.Done():
			return
		case <-c1:
			total++
		case <-c2:
			total++
		}

		if total >= 2 {
			return
		}
	}
}
