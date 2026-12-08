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

package inventory

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// privilegedDocument merges the output fixture into a document without anything privileged,
// at now, and checks it against the schema.
func privilegedDocument(t *testing.T, fixture string, now time.Time) Document {
	t.Helper()

	privilegedDirectory := t.TempDir()

	if fixture != "" {
		content, err := os.ReadFile(filepath.Join("testdata/privileged", fixture))
		if err != nil {
			t.Fatal(err)
		}

		//nolint:gosec // A fixture of this package, into the test's own directory.
		if err := os.WriteFile(filepath.Join(privilegedDirectory, PrivilegedOutputFile), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return mergePrivileged(t, Options{PrivilegedDirectory: privilegedDirectory, Now: func() time.Time { return now }})
}

func mergePrivileged(t *testing.T, options Options) Document {
	t.Helper()

	doc := exampleDocument()
	doc.OS.UbuntuPro = nil
	doc.Kernel.Livepatch = nil
	doc.ServicesToRestart = nil

	c := &collector{options: options}
	c.applyPrivileged(&doc)

	doc.Normalize()

	doc.ContentHash = hashOf(t, doc)
	validate(t, doc)

	return doc
}

func fixtureDate() time.Time { return time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC) }

func TestPrivilegedUbuntuAttached(t *testing.T) {
	t.Parallel()

	doc := privilegedDocument(t, "ubuntu-attached.out", fixtureDate())

	want := Document{
		ServicesToRestart: &ServicesToRestart{Source: "needrestart", Units: []string{"ssh.service", "systemd-journald.service"}},
	}
	if diff := cmp.Diff(want.ServicesToRestart, doc.ServicesToRestart); diff != "" {
		t.Errorf("services to restart (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff(&UbuntuPro{Attached: true, Services: []string{"esm-apps", "esm-infra", "livepatch"}}, doc.OS.UbuntuPro); diff != "" {
		t.Errorf("ubuntu pro (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff(&Livepatch{Enabled: true, State: "applied", Source: "canonical-livepatch"}, doc.Kernel.Livepatch); diff != "" {
		t.Errorf("livepatch (-want +got):\n%s", diff)
	}

	if len(doc.Collector.Errors) != 0 {
		t.Errorf("errors = %v", doc.Collector.Errors)
	}
}

func TestPrivilegedUbuntuUnattached(t *testing.T) {
	t.Parallel()

	doc := privilegedDocument(t, "ubuntu2604-unattached.out", fixtureDate())

	// Not attached, pro lists the services without a status: none is enabled, and livepatch
	// is neither known enabled nor disabled.
	if diff := cmp.Diff(&UbuntuPro{Attached: false, Services: []string{}}, doc.OS.UbuntuPro); diff != "" {
		t.Errorf("ubuntu pro (-want +got):\n%s", diff)
	}

	if doc.Kernel.Livepatch != nil {
		t.Errorf("livepatch = %+v, want unknown", doc.Kernel.Livepatch)
	}

	if diff := cmp.Diff(&ServicesToRestart{Source: "needrestart", Units: []string{}}, doc.ServicesToRestart); diff != "" {
		t.Errorf("services to restart (-want +got):\n%s", diff)
	}

	if len(doc.Collector.Errors) != 0 {
		t.Errorf("errors = %v", doc.Collector.Errors)
	}
}

func TestPrivilegedRPM(t *testing.T) {
	t.Parallel()

	doc := privilegedDocument(t, "rocky-kpatch.out", fixtureDate())

	if diff := cmp.Diff(&ServicesToRestart{Source: "needs-restarting", Units: []string{"NetworkManager.service", "sshd.service"}}, doc.ServicesToRestart); diff != "" {
		t.Errorf("services to restart (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff(&Livepatch{Enabled: true, State: "applied", Source: "kpatch"}, doc.Kernel.Livepatch); diff != "" {
		t.Errorf("livepatch (-want +got):\n%s", diff)
	}

	if doc.OS.UbuntuPro != nil {
		t.Errorf("ubuntu pro = %+v on Rocky", doc.OS.UbuntuPro)
	}

	// The real container: kpatch installed without any module.
	doc = privilegedDocument(t, "rocky9.out", fixtureDate())

	if diff := cmp.Diff(&Livepatch{Enabled: false, Source: "kpatch"}, doc.Kernel.Livepatch); diff != "" {
		t.Errorf("livepatch (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff(&ServicesToRestart{Source: "needs-restarting", Units: []string{}}, doc.ServicesToRestart); diff != "" {
		t.Errorf("services to restart (-want +got):\n%s", diff)
	}
}

// TestPrivilegedUnusable checks that an output that cannot be trusted gives nothing but an
// error: partial is fine, wrong is not.
func TestPrivilegedUnusable(t *testing.T) {
	t.Parallel()

	attached, err := os.ReadFile("testdata/privileged/ubuntu-attached.out")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		content string
		now     time.Time
		want    error
	}{
		{name: "missing", want: errPrivilegedMissing, now: fixtureDate()},
		{name: "stale", content: string(attached), now: fixtureDate().Add(3 * time.Hour), want: errPrivilegedStale},
		{name: "clock went back", content: string(attached), now: fixtureDate().Add(-2 * time.Hour), want: errPrivilegedAhead},
		{name: "cut short", content: strings.TrimSuffix(string(attached), "==== end\n"), now: fixtureDate(), want: errPrivilegedIncomplete},
		{name: "another format", content: "glouton-inventory-privileged 2\n" + string(attached), now: fixtureDate(), want: errPrivilegedMalformed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			privilegedDirectory := t.TempDir()

			if tc.content != "" {
				if err := os.WriteFile(filepath.Join(privilegedDirectory, PrivilegedOutputFile), []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			c := &collector{options: Options{PrivilegedDirectory: privilegedDirectory, Now: func() time.Time { return tc.now }}}
			if _, err := c.readPrivileged(); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}

			doc := mergePrivileged(t, c.options)
			if doc.ServicesToRestart != nil || doc.OS.UbuntuPro != nil || doc.Kernel.Livepatch != nil {
				t.Errorf("an unusable output was used: %+v %+v %+v", doc.ServicesToRestart, doc.OS.UbuntuPro, doc.Kernel.Livepatch)
			}

			if len(doc.Collector.Errors) != 1 || doc.Collector.Errors[0].Source != sourcePrivileged {
				t.Errorf("errors = %v", doc.Collector.Errors)
			}
		})
	}
}

func TestPrivilegedInContainer(t *testing.T) {
	t.Parallel()

	doc := mergePrivileged(t, Options{PrivilegedDirectory: t.TempDir(), InContainer: true, Now: fixtureDate})

	want := []CollectorError{{Source: sourcePrivileged, Message: "not run: Glouton runs in a container"}}
	if diff := cmp.Diff(want, doc.Collector.Errors); diff != "" {
		t.Errorf("errors (-want +got):\n%s", diff)
	}
}

func TestPrivilegedFailedSources(t *testing.T) {
	t.Parallel()

	content := strings.Join([]string{
		privilegedHeader,
		"generated_at 2026-12-08T09:00:00Z",
		"==== source needrestart exit 124",
		"==== source pro-status exit 0",
		`{"attached": true, "result": "success", "services": [{"name": "livepatch", "status": "disabled"}]}`,
		// The client fails on a machine Livepatch is not enabled on: pro tells it disabled.
		"==== source livepatch exit 1",
		"==== source kpatch exit 127",
		privilegedEnd,
		"",
	}, "\n")

	privilegedDirectory := t.TempDir()
	if err := os.WriteFile(filepath.Join(privilegedDirectory, PrivilegedOutputFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	doc := mergePrivileged(t, Options{PrivilegedDirectory: privilegedDirectory, Now: fixtureDate})

	want := []CollectorError{{Source: "needrestart", Message: "stopped after 60 seconds"}}
	if diff := cmp.Diff(want, doc.Collector.Errors); diff != "" {
		t.Errorf("errors (-want +got):\n%s", diff)
	}

	if doc.ServicesToRestart != nil {
		t.Errorf("services to restart = %+v, want unknown", doc.ServicesToRestart)
	}

	if diff := cmp.Diff(&Livepatch{Enabled: false, Source: "canonical-livepatch"}, doc.Kernel.Livepatch); diff != "" {
		t.Errorf("livepatch (-want +got):\n%s", diff)
	}
}

// writePrivileged writes an output made of the given sections, generated at the fixture's
// date, and merges it.
func writePrivileged(t *testing.T, sections ...string) Document {
	t.Helper()

	lines := slices.Concat([]string{privilegedHeader, "generated_at 2026-12-08T09:00:00Z"}, sections, []string{privilegedEnd, ""})

	privilegedDirectory := t.TempDir()
	if err := os.WriteFile(filepath.Join(privilegedDirectory, PrivilegedOutputFile), []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}

	return mergePrivileged(t, Options{PrivilegedDirectory: privilegedDirectory, Now: fixtureDate})
}

// TestPrivilegedLivepatchUnattached checks that the client's error on a machine not attached
// to Ubuntu Pro, where pro gives livepatch no status, tells Livepatch disabled.
func TestPrivilegedLivepatchUnattached(t *testing.T) {
	t.Parallel()

	doc := writePrivileged(t,
		"==== source pro-status exit 0",
		`{"attached": false, "result": "success", "services": [{"name": "livepatch", "available": "yes"}]}`,
		"==== source livepatch exit 1",
	)

	if len(doc.Collector.Errors) != 0 {
		t.Errorf("errors = %v", doc.Collector.Errors)
	}

	if diff := cmp.Diff(&Livepatch{Enabled: false, Source: "canonical-livepatch"}, doc.Kernel.Livepatch); diff != "" {
		t.Errorf("livepatch (-want +got):\n%s", diff)
	}
}

// TestPrivilegedLivepatchNotAvailable checks that the client's error on an attached machine
// Livepatch is not available on (pro tells it n/a) tells Livepatch disabled.
func TestPrivilegedLivepatchNotAvailable(t *testing.T) {
	t.Parallel()

	doc := writePrivileged(t,
		"==== source pro-status exit 0",
		`{"attached": true, "result": "success", "services": [{"name": "livepatch", "status": "n/a"}]}`,
		"==== source livepatch exit 1",
	)

	if len(doc.Collector.Errors) != 0 {
		t.Errorf("errors = %v", doc.Collector.Errors)
	}

	if diff := cmp.Diff(&Livepatch{Enabled: false, Source: "canonical-livepatch"}, doc.Kernel.Livepatch); diff != "" {
		t.Errorf("livepatch (-want +got):\n%s", diff)
	}
}

func TestPrivilegedLivepatchStates(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		livepatch string
		want      string
	}{
		{name: "patchState", livepatch: `{"checkState": "checked", "patchState": "nothing-to-apply"}`, want: "none"},
		{name: "older client's state", livepatch: `{"checkState": "checked", "state": "applied"}`, want: "applied"},
		{name: "failed check", livepatch: `{"checkState": "check-failed", "patchState": "applied"}`, want: "error"},
		{name: "failed apply", livepatch: `{"checkState": "checked", "patchState": "apply-failed"}`, want: "error"},
		{name: "applying", livepatch: `{"checkState": "checked", "patchState": "applying"}`, want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			doc := writePrivileged(t,
				"==== source livepatch exit 0",
				`{"status": [{"kernel": "7.0.0-42.42-generic", "running": true, "livepatch": `+tc.livepatch+`}]}`,
			)

			if diff := cmp.Diff(&Livepatch{Enabled: true, State: tc.want, Source: "canonical-livepatch"}, doc.Kernel.Livepatch); diff != "" {
				t.Errorf("livepatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRequestPrivileged(t *testing.T) {
	t.Parallel()

	privilegedDirectory := t.TempDir()
	request := filepath.Join(privilegedDirectory, PrivilegedRequestFile)
	output := filepath.Join(privilegedDirectory, PrivilegedOutputFile)

	RequestPrivileged(privilegedDirectory, true)

	if _, err := os.Stat(request); err != nil {
		t.Fatalf("the request is not there: %v", err)
	}

	if err := os.WriteFile(output, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Asked again: nothing changes.
	RequestPrivileged(privilegedDirectory, true)

	if _, err := os.Stat(output); err != nil {
		t.Fatalf("the output went: %v", err)
	}

	// The temporary file of a run stopped while writing.
	temporary := output + ".Ab12Cd"
	if err := os.WriteFile(temporary, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	RequestPrivileged(privilegedDirectory, false)

	for _, name := range []string{request, output, temporary} {
		if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", name, err)
		}
	}

	// Nothing to remove is no error.
	RequestPrivileged(privilegedDirectory, false)
}

func TestPrivilegedSignatureIgnoresTheDate(t *testing.T) {
	t.Parallel()

	privilegedDirectory := t.TempDir()
	output := filepath.Join(privilegedDirectory, PrivilegedOutputFile)

	write := func(content string) string {
		t.Helper()

		if err := os.WriteFile(output, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		return privilegedSignature(privilegedDirectory, fixtureDate())
	}

	first := write(privilegedHeader + "\ngenerated_at 2026-12-08T09:00:00Z\n==== source needrestart exit 0\n" + privilegedEnd + "\n")
	later := write(privilegedHeader + "\ngenerated_at 2026-12-08T10:00:00Z\n==== source needrestart exit 0\n" + privilegedEnd + "\n")
	changed := write(privilegedHeader + "\ngenerated_at 2026-12-08T10:00:00Z\n==== source needrestart exit 0\nNEEDRESTART-SVC: ssh.service\n" + privilegedEnd + "\n")

	if first != later {
		t.Error("the hourly rewrite changes the signature")
	}

	if changed == later {
		t.Error("a new service to restart does not change the signature")
	}

	// The client's answer changes with its last check, not what the document says.
	livepatch := func(lastCheck string) string {
		return write(privilegedHeader + "\ngenerated_at 2026-12-08T10:00:00Z\n==== source livepatch exit 0\n" +
			`{"last-check": "` + lastCheck + `", "status": [{"running": true, "livepatch": {"checkState": "checked", "patchState": "applied"}}]}` +
			"\n" + privilegedEnd + "\n")
	}

	if livepatch("2026-12-08T09:00:00Z") != livepatch("2026-12-08T10:00:00Z") {
		t.Error("Livepatch's last check changes the signature")
	}

	changed = write(privilegedHeader + "\ngenerated_at 2026-12-08T10:00:00Z\n==== source needrestart exit 0\nNEEDRESTART-SVC: ssh.service\n" + privilegedEnd + "\n")

	// The same content, once too old to be used, is a change: the collection drops it.
	if stale := privilegedSignature(privilegedDirectory, fixtureDate().Add(3*time.Hour+time.Minute)); stale == changed {
		t.Error("the output getting stale does not change the signature")
	}
}

func TestParseNeedsRestartingServices(t *testing.T) {
	t.Parallel()

	output := "Updating Subscription Management repositories.\nError:\nDone.\nsshd.service\ngetty@tty1.service\n\nsystemd-journald.socket\n"

	want := []string{"sshd.service", "getty@tty1.service", "systemd-journald.socket"}
	if diff := cmp.Diff(want, parseNeedsRestartingServices(output)); diff != "" {
		t.Errorf("units (-want +got):\n%s", diff)
	}
}

func TestRequestPrivilegedRenewsItsDate(t *testing.T) {
	t.Parallel()

	privilegedDirectory := t.TempDir()
	request := filepath.Join(privilegedDirectory, PrivilegedRequestFile)
	start := fixtureDate()

	dateOf := func() time.Time {
		t.Helper()

		info, err := os.Stat(request)
		if err != nil {
			t.Fatal(err)
		}

		return info.ModTime()
	}

	requestPrivileged(privilegedDirectory, true, start)

	if !dateOf().Equal(start) {
		t.Errorf("created at %v, want %v", dateOf(), start)
	}

	requestPrivileged(privilegedDirectory, true, start.Add(privilegedRequestRefresh/2))

	if !dateOf().Equal(start) {
		t.Errorf("renewed before %v: %v", privilegedRequestRefresh, dateOf())
	}

	later := start.Add(privilegedRequestRefresh + time.Minute)
	requestPrivileged(privilegedDirectory, true, later)

	if !dateOf().Equal(later) {
		t.Errorf("not renewed: %v, want %v", dateOf(), later)
	}

	// The clock went back: the date is renewed rather than trusted.
	earlier := start.Add(-time.Hour)
	requestPrivileged(privilegedDirectory, true, earlier)

	if !dateOf().Equal(earlier) {
		t.Errorf("a date in the future is kept: %v, want %v", dateOf(), earlier)
	}
}

func TestParseKpatchListForTheRunningKernel(t *testing.T) {
	t.Parallel()

	output := "Loaded patch modules:\n\nInstalled patch modules:\nkpatch_5_14_0_570_12_1 (5.14.0-570.12.1.el9_6.x86_64)\n"

	cases := []struct {
		name    string
		running string
		want    *Livepatch
	}{
		{name: "for the running kernel", running: "5.14.0-570.12.1.el9_6.x86_64", want: &Livepatch{Enabled: true, State: "none", Source: "kpatch"}},
		{name: "for another kernel only", running: "5.14.0-611.5.1.el9_7.x86_64", want: &Livepatch{Enabled: false, Source: "kpatch"}},
		{name: "running kernel unknown", running: "", want: &Livepatch{Enabled: true, State: "none", Source: "kpatch"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if diff := cmp.Diff(tc.want, parseKpatchList(output, tc.running)); diff != "" {
				t.Errorf("livepatch (-want +got):\n%s", diff)
			}
		})
	}
}
