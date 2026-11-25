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

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bleemeo/glouton/types"
	"github.com/bleemeo/glouton/utils/heartbeat"

	"github.com/prometheus/procfs"
)

const (
	procPath       = "/proc"
	cgroupRootPath = "/sys/fs/cgroup"
)

var errNoCgroupV2 = errors.New("no cgroup v2 entry")

func (a *agent) diagnosticJitter(_ context.Context, archive types.ArchiveWriter) error {
	file, err := archive.Create("jitter.txt")
	if err != nil {
		return err
	}

	writeHeartbeatDelays(file, a.heartbeat.History())

	a.l.Lock()
	watchdogRunAt := slices.Clone(a.watchdogRunAt)
	a.l.Unlock()

	writeWatchdogRuns(file, watchdogRunAt)

	if runtime.GOOS == "linux" {
		writePressure(file, procPath, cgroupRootPath, os.Getpid())
	} else {
		fmt.Fprintln(file)
		fmt.Fprintln(file, "# Pressure stall information: Linux only")
	}

	return nil
}

func writeHeartbeatDelays(w io.Writer, history []heartbeat.Bucket) {
	fmt.Fprintln(w, "# Heartbeat: a goroutine that ticks every 5 seconds, without lock shared with other components.")
	fmt.Fprintln(w, "# One line per minute: when its first tick ran, and the largest delay of its ticks.")
	fmt.Fprintln(w, "# A minute without any tick is missing.")

	var maxDelay, sumDelay time.Duration

	for _, bucket := range history {
		fmt.Fprintf(w, "first_tick=%s max_delay=%v\n", bucket.FirstTick.Format(time.RFC3339), bucket.MaxDelay)

		maxDelay = max(maxDelay, bucket.MaxDelay)
		sumDelay += bucket.MaxDelay
	}

	var avgDelay time.Duration

	if len(history) > 0 {
		avgDelay = sumDelay / time.Duration(len(history))
	}

	fmt.Fprintf(w, "max delay=%v, average of the per-minute max delays=%v\n", maxDelay, avgDelay)
}

func writeWatchdogRuns(w io.Writer, runAt []time.Time) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "# Watchdog runs, every minute. Its jitter also counts the waits on the agent lock.")

	var (
		previousTime time.Time
		maxJitter    time.Duration
		sumJitter    time.Duration
	)

	for i, t := range runAt {
		if i == 0 {
			fmt.Fprintf(w, "run_at=%v jitter=n/a\n", t)
		} else {
			jitter := t.Sub(previousTime) - time.Minute

			fmt.Fprintf(w, "run_at=%v jitter=%v\n", t, jitter)

			if jitter < 0 {
				jitter = -jitter
			}

			maxJitter = max(maxJitter, jitter)
			sumJitter += jitter
		}

		previousTime = t
	}

	var avgJitter time.Duration

	if len(runAt) > 1 {
		avgJitter = sumJitter / time.Duration(len(runAt)-1)
	}

	fmt.Fprintf(w, "max jitter=%v, avg jitter=%v\n", maxJitter, avgJitter)
}

// writePressure writes the pressure stall information of the host and of the
// cgroup of the process pid, and the CPU stats of that cgroup.
func writePressure(w io.Writer, procDir string, cgroupRoot string, pid int) {
	pressureDir := filepath.Join(procDir, "pressure")

	fmt.Fprintln(w)
	fmt.Fprintf(w, "# Pressure stall information of the host (%s)\n", pressureDir)

	for _, resource := range []string{"cpu", "memory", "io"} {
		writeFileLines(w, resource, filepath.Join(pressureDir, resource))
	}

	fmt.Fprintln(w)

	cgroupPath, err := cgroupV2Path(procDir, pid)
	if err != nil {
		fmt.Fprintf(w, "# Glouton's cgroup: n/a (%v)\n", err)

		return
	}

	cgroupDir := cgroupV2Dir(cgroupRoot, cgroupPath)

	fmt.Fprintf(w, "# Pressure stall information and CPU stats of Glouton's cgroup (%s)\n", cgroupDir)

	for _, name := range []string{"cpu.pressure", "memory.pressure", "io.pressure", "cpu.stat"} {
		writeFileLines(w, name, filepath.Join(cgroupDir, name))
	}
}

// writeFileLines writes each line of the file prefixed by name.
func writeFileLines(w io.Writer, name string, path string) {
	content, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(w, "%s: n/a (%v)\n", name, err)

		return
	}

	for line := range strings.Lines(string(content)) {
		fmt.Fprintf(w, "%s: %s\n", name, strings.TrimSuffix(line, "\n"))
	}
}

// cgroupV2Path returns the cgroup v2 path of the process pid.
func cgroupV2Path(procDir string, pid int) (string, error) {
	fs, err := procfs.NewFS(procDir)
	if err != nil {
		return "", err
	}

	proc, err := fs.Proc(pid)
	if err != nil {
		return "", err
	}

	cgroups, err := proc.Cgroups()
	if err != nil {
		return "", err
	}

	for _, cgroup := range cgroups {
		if cgroup.HierarchyID == 0 {
			return cgroup.Path, nil
		}
	}

	return "", fmt.Errorf("%w for process %d", errNoCgroupV2, pid)
}

// cgroupV2Dir returns the directory of the cgroup v2 path: under cgroupRoot,
// or under cgroupRoot/unified on hosts mixing cgroup v1 and v2. Only cgroup v2
// directories have a cgroup.controllers file.
func cgroupV2Dir(cgroupRoot string, cgroupPath string) string {
	dir := filepath.Join(cgroupRoot, cgroupPath)

	for _, candidate := range []string{dir, filepath.Join(cgroupRoot, "unified", cgroupPath)} {
		if _, err := os.Stat(filepath.Join(candidate, "cgroup.controllers")); err == nil {
			return candidate
		}
	}

	return dir
}
