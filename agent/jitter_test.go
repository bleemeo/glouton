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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bleemeo/glouton/utils/heartbeat"
	"github.com/google/go-cmp/cmp"
)

func TestWriteHeartbeatDelays(t *testing.T) {
	t0 := time.Date(2026, 11, 18, 10, 0, 30, 0, time.UTC)

	history := []heartbeat.Bucket{
		{FirstTick: t0, MaxDelay: 100 * time.Microsecond},
		{FirstTick: t0.Add(time.Minute), MaxDelay: 40*time.Minute - time.Second},
		{FirstTick: t0.Add(2 * time.Minute), MaxDelay: 200 * time.Microsecond},
	}

	var builder strings.Builder

	writeHeartbeatDelays(&builder, history)

	want := `# Heartbeat: a goroutine that ticks every 5 seconds, without lock shared with other components.
# One line per minute: when its first tick ran, and the largest delay of its ticks.
# A minute without any tick is missing.
first_tick=2026-11-18T10:00:30Z max_delay=100µs
first_tick=2026-11-18T10:01:30Z max_delay=39m59s
first_tick=2026-11-18T10:02:30Z max_delay=200µs
max delay=39m59s, average of the per-minute max delays=13m19.666766666s
`

	if diff := cmp.Diff(want, builder.String()); diff != "" {
		t.Errorf("writeHeartbeatDelays() mismatch (-want +got):\n%s", diff)
	}
}

func TestWriteHeartbeatDelaysEmpty(t *testing.T) {
	var builder strings.Builder

	writeHeartbeatDelays(&builder, nil)

	if !strings.HasSuffix(builder.String(), "max delay=0s, average of the per-minute max delays=0s\n") {
		t.Errorf("writeHeartbeatDelays(nil) = %q, want no delay", builder.String())
	}
}

func TestWriteWatchdogRuns(t *testing.T) {
	t0 := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)

	var builder strings.Builder

	writeWatchdogRuns(&builder, []time.Time{
		t0,
		t0.Add(time.Minute + time.Second),
		t0.Add(2*time.Minute + 30*time.Second),
	})

	// Jitters are 1s and 29s: the average is 15s.
	want := `
# Watchdog runs, every minute. Its jitter also counts the waits on the agent lock.
run_at=2026-11-18 10:00:00 +0000 UTC jitter=n/a
run_at=2026-11-18 10:01:01 +0000 UTC jitter=1s
run_at=2026-11-18 10:02:30 +0000 UTC jitter=29s
max jitter=29s, avg jitter=15s
`

	if diff := cmp.Diff(want, builder.String()); diff != "" {
		t.Errorf("writeWatchdogRuns() mismatch (-want +got):\n%s", diff)
	}
}

// readFileError returns the error os.ReadFile returns for path.
func readFileError(t *testing.T, path string) string {
	t.Helper()

	_, err := os.ReadFile(path)
	if err == nil {
		t.Fatalf("os.ReadFile(%s) succeeded, want an error", path)
	}

	return err.Error()
}

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

const testPSI = `some avg10=1.00 avg60=2.00 avg300=3.00 total=4
full avg10=0.00 avg60=0.00 avg300=0.00 total=0
`

const testPID = 1234

// writeTestCgroup writes the cgroup file of the process testPID.
func writeTestCgroup(t *testing.T, procDir string, content string) {
	t.Helper()

	writeTestFile(t, filepath.Join(procDir, strconv.Itoa(testPID), "cgroup"), content)
}

func TestWritePressure(t *testing.T) {
	dir := t.TempDir()
	procDir := filepath.Join(dir, "proc")
	cgroupRoot := filepath.Join(dir, "cgroup")
	cgroupDir := filepath.Join(cgroupRoot, "system.slice", "glouton.service")

	writeTestFile(t, filepath.Join(procDir, "pressure", "cpu"), testPSI)
	writeTestFile(t, filepath.Join(procDir, "pressure", "memory"), testPSI)
	writeTestFile(t, filepath.Join(procDir, "pressure", "io"), testPSI)
	writeTestCgroup(t, procDir, "0::/system.slice/glouton.service\n")
	writeTestFile(t, filepath.Join(cgroupDir, "cgroup.controllers"), "cpu io memory\n")
	writeTestFile(t, filepath.Join(cgroupDir, "cpu.pressure"), testPSI)
	writeTestFile(t, filepath.Join(cgroupDir, "io.pressure"), testPSI)
	writeTestFile(t, filepath.Join(cgroupDir, "cpu.stat"), "usage_usec 100\nnr_throttled 5\nthrottled_usec 2000\n")

	var builder strings.Builder

	writePressure(&builder, procDir, cgroupRoot, testPID)

	want := `
# Pressure stall information of the host (` + filepath.Join(procDir, "pressure") + `)
cpu: some avg10=1.00 avg60=2.00 avg300=3.00 total=4
cpu: full avg10=0.00 avg60=0.00 avg300=0.00 total=0
memory: some avg10=1.00 avg60=2.00 avg300=3.00 total=4
memory: full avg10=0.00 avg60=0.00 avg300=0.00 total=0
io: some avg10=1.00 avg60=2.00 avg300=3.00 total=4
io: full avg10=0.00 avg60=0.00 avg300=0.00 total=0

# Pressure stall information and CPU stats of Glouton's cgroup (` + cgroupDir + `)
cpu.pressure: some avg10=1.00 avg60=2.00 avg300=3.00 total=4
cpu.pressure: full avg10=0.00 avg60=0.00 avg300=0.00 total=0
memory.pressure: n/a (` + readFileError(t, filepath.Join(cgroupDir, "memory.pressure")) + `)
io.pressure: some avg10=1.00 avg60=2.00 avg300=3.00 total=4
io.pressure: full avg10=0.00 avg60=0.00 avg300=0.00 total=0
cpu.stat: usage_usec 100
cpu.stat: nr_throttled 5
cpu.stat: throttled_usec 2000
`

	if diff := cmp.Diff(want, builder.String()); diff != "" {
		t.Errorf("writePressure() mismatch (-want +got):\n%s", diff)
	}
}

func TestWritePressureNoCgroupV2(t *testing.T) {
	dir := t.TempDir()
	procDir := filepath.Join(dir, "proc")

	writeTestCgroup(t, procDir, "12:cpu,cpuacct:/system.slice/glouton.service\n1:name=systemd:/\n")

	var builder strings.Builder

	writePressure(&builder, procDir, filepath.Join(dir, "cgroup"), testPID)

	got := builder.String()

	wantLines := []string{
		"cpu: n/a (" + readFileError(t, filepath.Join(procDir, "pressure", "cpu")) + ")",
		"# Glouton's cgroup: n/a (no cgroup v2 entry for process 1234)",
	}

	for _, line := range wantLines {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("writePressure() = %q, want the line %q", got, line)
		}
	}
}

func TestCgroupV2Path(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
		wantErr bool
	}{
		{name: "systemd service", content: "0::/system.slice/glouton.service\n", want: "/system.slice/glouton.service"},
		{name: "container", content: "0::/\n", want: "/"},
		{name: "hybrid", content: "12:cpu,cpuacct:/x\n0::/system.slice/glouton.service\n", want: "/system.slice/glouton.service"},
		{name: "cgroup v1 only", content: "12:cpu,cpuacct:/x\n", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			procDir := t.TempDir()

			writeTestCgroup(t, procDir, tt.content)

			got, err := cgroupV2Path(procDir, testPID)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("cgroupV2Path() = %q, %v, want %q (error: %v)", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestCgroupV2Dir(t *testing.T) {
	const cgroupPath = "/system.slice/glouton.service"

	tests := []struct {
		name string
		// v2Dir is where cgroup.controllers is written, relative to the cgroup root.
		v2Dir   string
		wantDir string
	}{
		{name: "cgroup v2", v2Dir: cgroupPath, wantDir: cgroupPath},
		{name: "hybrid", v2Dir: "unified" + cgroupPath, wantDir: "unified" + cgroupPath},
		{name: "not found", v2Dir: "", wantDir: cgroupPath},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cgroupRoot := t.TempDir()

			if tt.v2Dir != "" {
				writeTestFile(t, filepath.Join(cgroupRoot, tt.v2Dir, "cgroup.controllers"), "cpu\n")
			}

			want := filepath.Join(cgroupRoot, tt.wantDir)
			if got := cgroupV2Dir(cgroupRoot, cgroupPath); got != want {
				t.Errorf("cgroupV2Dir() = %q, want %q", got, want)
			}
		})
	}
}
