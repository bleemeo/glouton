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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bleemeo/glouton/utils/gloutonexec"
	"github.com/google/go-cmp/cmp"
)

const (
	cmdRPM                = "rpm -qa --queryformat " + rpmQueryFormat
	cmdRepoquery          = `dnf --cacheonly --quiet repoquery --installed --queryformat %{name}.%{arch}-%{version}-%{release} %{from_repo}\n`
	cmdExtras             = "dnf --cacheonly --quiet list --extras"
	cmdCheckUpdate        = "dnf --cacheonly --quiet check-update"
	cmdUpdateinfo         = "dnf --cacheonly --quiet updateinfo list --security"
	cmdNeedsRestarting    = "needs-restarting -r"
	cmdDNFNeedsRestarting = "dnf --cacheonly needs-restarting -r"
)

func rpmRunner() fakeRunner {
	return fakeRunner{
		outputs: map[string]string{
			cmdRPM:                "rpm-qa.txt",
			cmdRepoquery:          "dnf-repoquery.txt",
			cmdExtras:             "dnf-list-extras.txt",
			cmdCheckUpdate:        "dnf-check-update.txt",
			cmdUpdateinfo:         "dnf-updateinfo-dnf4.txt",
			cmdDNFNeedsRestarting: "needs-restarting.txt",
		},
		exitCodes: map[string]int{cmdCheckUpdate: dnfUpdatesAvailable, cmdDNFNeedsRestarting: 1},
	}
}

func cacheRefreshedAt() time.Time { return time.Date(2026, 11, 26, 5, 0, 0, 0, time.UTC) }

func rpmHost(t *testing.T) string {
	t.Helper()

	root := t.TempDir()

	if err := os.CopyFS(root, os.DirFS("testdata/rpm-host")); err != nil {
		t.Fatal(err)
	}

	repomd := filepath.Join(root, "var/cache/dnf/baseos-a1b2c3/repodata/repomd.xml")
	if err := os.Chtimes(repomd, cacheRefreshedAt(), cacheRefreshedAt()); err != nil {
		t.Fatal(err)
	}

	return root
}

func collectRocky(t *testing.T, runner fakeRunner) Document {
	t.Helper()

	doc, err := Collect(t.Context(), Options{
		HostRootPath:  rpmHost(t),
		Runner:        runner,
		Now:           func() time.Time { return time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC) },
		KernelRelease: func() (string, error) { return "5.14.0-570.el9.x86_64", nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	validate(t, doc)

	return doc
}

func TestCollectRPM(t *testing.T) {
	t.Parallel()

	doc := collectRocky(t, rpmRunner())

	if len(doc.Collector.Errors) > 0 {
		t.Errorf("collector errors: %v", doc.Collector.Errors)
	}

	if doc.OS.ID != "rocky" || doc.OS.VersionID != "9.6" || doc.OS.Arch != "x86_64" {
		t.Errorf("os = %+v", doc.OS)
	}

	wantManager := PackageManager{Family: FamilyRPM, VersionFormat: "rpm", MetadataRefreshedAt: new(cacheRefreshedAt())}
	if diff := cmp.Diff(wantManager, doc.PackageManager); diff != "" {
		t.Errorf("package manager (-want +got):\n%s", diff)
	}

	packages := packagesByName(doc)

	if _, ok := packages["gpg-pubkey"]; ok {
		t.Error("gpg-pubkey is a repository key, not a package")
	}

	installedAt := time.Unix(1761900000, 0).UTC()
	advisory := []Advisory{{ID: "RLSA-2026:1234", Severity: "Important"}}

	want := map[string]Package{
		"openssl-libs": {
			Name: "openssl-libs", Epoch: new(1), Version: "3.2.2-6.el9_6", Arch: "x86_64",
			SourceName: "openssl", SourceVersion: "3.2.2-6.el9_6", InstalledAt: &installedAt, Origin: "baseos",
			PendingVersion: "3.2.2-6.el9_6.1", PendingOrigin: PendingSecurity, PendingAdvisories: advisory,
			Held: true,
		},
		"custom-tool": {
			Name: "custom-tool", Version: "1.0-1", Arch: "noarch",
			SourceName: "custom-tool", SourceVersion: "1.0-1", InstalledAt: new(time.Unix(1762000000, 0).UTC()),
			Origin: "@commandline", Obsolete: true,
		},
	}

	for name, wantPackage := range want {
		if diff := cmp.Diff(wantPackage, packages[name]); diff != "" {
			t.Errorf("%s (-want +got):\n%s", name, diff)
		}
	}

	if packages["openssl"].Held {
		t.Error("the lock on openssl-libs does not lock openssl")
	}

	wantKernel := Kernel{
		Running:         "5.14.0-570.el9.x86_64",
		Installed:       []string{"5.14.0-570.22.1.el9_6.x86_64", "5.14.0-570.el9.x86_64"},
		RunningIsLatest: new(false),
	}
	if diff := cmp.Diff(wantKernel, doc.Kernel); diff != "" {
		t.Errorf("kernel (-want +got):\n%s", diff)
	}

	wantReboot := Reboot{Required: new(true), RequiredBy: []string{"glibc", "kernel"}, Source: "needs-restarting"}
	if diff := cmp.Diff(wantReboot, doc.Reboot); diff != "" {
		t.Errorf("reboot (-want +got):\n%s", diff)
	}
}

func TestCollectRPMWithDNF5(t *testing.T) {
	t.Parallel()

	// dnf5 lists advisories with a type column.
	runner := rpmRunner()
	runner.outputs = maps.Clone(runner.outputs)
	runner.outputs[cmdUpdateinfo] = "dnf-updateinfo-dnf5.txt"

	doc := collectRocky(t, runner)

	if len(doc.Collector.Errors) > 0 {
		t.Errorf("collector errors: %v", doc.Collector.Errors)
	}

	got := packagesByName(doc)["openssl"]
	if got.PendingOrigin != PendingSecurity || len(got.PendingAdvisories) != 1 || got.PendingAdvisories[0].Severity != "Important" {
		t.Errorf("openssl = %+v", got)
	}

	if doc.Reboot.Required == nil || !*doc.Reboot.Required {
		t.Errorf("reboot = %+v", doc.Reboot)
	}
}

func TestCollectRPMRebootByKernel(t *testing.T) {
	t.Parallel()

	// Neither needs-restarting: the kernels tell.
	runner := rpmRunner()
	runner.outputs = maps.Clone(runner.outputs)
	delete(runner.outputs, cmdDNFNeedsRestarting)

	doc := collectRocky(t, runner)

	want := Reboot{Required: new(true), RequiredBy: []string{"kernel-core"}, Source: "kernel-comparison"}
	if diff := cmp.Diff(want, doc.Reboot); diff != "" {
		t.Errorf("reboot (-want +got):\n%s", diff)
	}

	if len(doc.Collector.Errors) != 1 || doc.Collector.Errors[0].Source != "needs-restarting" {
		t.Errorf("collector errors: %v", doc.Collector.Errors)
	}
}

func TestNeedsRestartingWithoutTheDNFPlugin(t *testing.T) {
	t.Parallel()

	// dnf4 without dnf-plugins-core answers "No such command" with 1, needs-restarting's code
	// for a reboot: the text tells, and dnf-utils' own tool is asked.
	runner := rpmRunner()
	runner.outputs = maps.Clone(runner.outputs)
	runner.outputs[cmdDNFNeedsRestarting] = "dnf-no-such-command.txt"
	runner.outputs[cmdNeedsRestarting] = "needs-restarting-no-reboot.txt"
	runner.exitCodes = map[string]int{cmdCheckUpdate: dnfUpdatesAvailable, cmdDNFNeedsRestarting: 1}

	doc := collectRocky(t, runner)

	want := Reboot{Required: new(false), Source: "needs-restarting"}
	if diff := cmp.Diff(want, doc.Reboot); diff != "" {
		t.Errorf("reboot (-want +got):\n%s", diff)
	}
}

func TestCollectRPMFailsRatherThanLie(t *testing.T) {
	t.Parallel()

	collect := func(runner fakeRunner) error {
		_, err := Collect(t.Context(), Options{
			HostRootPath:  rpmHost(t),
			Runner:        runner,
			KernelRelease: func() (string, error) { return "5.14.0-570.el9.x86_64", nil },
		})

		return err
	}

	with := func(command string, err error) fakeRunner {
		runner := rpmRunner()
		runner.errs = map[string]error{command: err}

		return runner
	}

	// A document without package would tell the API they were all removed, and their pending
	// updates applied.
	if err := collect(with(cmdRPM, context.DeadlineExceeded)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("rpm failed: err = %v, want its failure", err)
	}

	// From a container, rpm never runs: no inventory, rather than an empty one.
	if err := collect(with(cmdRPM, gloutonexec.ErrExecutionSkipped)); !errors.Is(err, errRPMInContainer) {
		t.Errorf("rpm skipped: err = %v, want errRPMInContainer", err)
	}

	empty := rpmRunner()
	empty.outputs = maps.Clone(empty.outputs)
	empty.outputs[cmdRPM] = "dnf-list-extras.txt" // Not a line of rpm's.

	if err := collect(empty); !errors.Is(err, errNoPackages) {
		t.Errorf("rpm listed nothing: err = %v, want errNoPackages", err)
	}

	// dnf check-update ran and failed: a document without pending update would tell the API
	// they were all applied.
	if err := collect(with(cmdCheckUpdate, fakeExitError(1))); err == nil {
		t.Error("dnf check-update failed: want an error")
	}

	// dnf updateinfo ran and failed: a document without advisory would tell the API that no
	// pending update is a security one.
	if err := collect(with(cmdUpdateinfo, fakeExitError(1))); err == nil {
		t.Error("dnf updateinfo failed: want an error")
	}

	// A host without dnf (zypper, yum) is another matter: its updates were never known.
	if err := collect(with(cmdCheckUpdate, &exec.Error{Name: "dnf", Err: exec.ErrNotFound})); err != nil {
		t.Errorf("no dnf: err = %v, want a document", err)
	}
}

func TestCollectRPMWithSeveralInstalledKernels(t *testing.T) {
	t.Parallel()

	// The usual state of an EL host after a kernel update: kernel-core 570 and 570.22.1 are
	// both installed (installonly), 611.5.1 is proposed, and the repository no longer provides
	// 570. One advisory was fixed by 570.22.1, which is installed, another is fixed by 611.5.1.
	runner := rpmRunner()
	runner.outputs = maps.Clone(runner.outputs)
	runner.outputs[cmdCheckUpdate] = "dnf-check-update-kernel.txt"
	runner.outputs[cmdUpdateinfo] = "dnf-updateinfo-kernel.txt"
	runner.outputs[cmdExtras] = "dnf-list-extras-kernel.txt"

	doc := collectRocky(t, runner)

	kernels := make(map[string]Package)

	for _, pkg := range doc.Packages {
		if pkg.Name == "kernel-core" {
			kernels[pkg.Version] = pkg
		}
	}

	if len(kernels) != 2 {
		t.Fatalf("%d kernel-core, want 2: %+v", len(kernels), kernels)
	}

	// The update replaces the newest installed kernel only, with the advisory it fixes: not
	// the one an installed kernel already fixed.
	newest := kernels["5.14.0-570.22.1.el9_6"]
	wantAdvisories := []Advisory{{ID: "RLSA-2026:2002", Severity: "Important"}}

	if newest.PendingVersion != "5.14.0-611.5.1.el9_7" || newest.PendingOrigin != PendingSecurity {
		t.Errorf("newest kernel-core = %+v, want the pending security update", newest)
	}

	if diff := cmp.Diff(wantAdvisories, newest.PendingAdvisories); diff != "" {
		t.Errorf("newest kernel-core advisories (-want +got):\n%s", diff)
	}

	if newest.Obsolete {
		t.Error("the newest kernel-core is still provided by its repository")
	}

	older := kernels["5.14.0-570.el9"]
	if older.PendingVersion != "" || older.PendingOrigin != "" || len(older.PendingAdvisories) != 0 {
		t.Errorf("older kernel-core = %+v, want no pending update", older)
	}

	if !older.Obsolete {
		t.Error("no repository provides the older kernel-core any more")
	}

	pending := 0

	for _, pkg := range doc.Packages {
		if pkg.PendingVersion != "" {
			pending++
		}
	}

	if pending != 1 {
		t.Errorf("%d pending updates, want 1", pending)
	}
}

func TestCollectRPMWithoutDNFCache(t *testing.T) {
	t.Parallel()

	// dnf has no cache of its repositories (no dnf-makecache timer, or dnf clean all): its
	// commands fail, as dnf4 words it. The packages are still told, the document says it does
	// not know their updates.
	noCache := fmt.Errorf("%w: Error: Cache-only enabled but no cache for 'baseos'", fakeExitError(1))

	runner := rpmRunner()
	runner.errs = map[string]error{cmdCheckUpdate: noCache, cmdUpdateinfo: noCache, cmdExtras: noCache}

	doc := collectRocky(t, runner)

	if !doc.PendingUnknown {
		t.Error("the document does not say its pending updates are unknown")
	}

	sources := make([]string, 0, len(doc.Collector.Errors))
	for _, e := range doc.Collector.Errors {
		sources = append(sources, e.Source)
	}

	if !slices.Equal(sources, []string{"dnf-check-update", "dnf-list-extras", "dnf-updateinfo"}) {
		t.Errorf("collector errors: %v", doc.Collector.Errors)
	}

	if got := packagesByName(doc)["openssl-libs"]; got.Version == "" || got.PendingVersion != "" {
		t.Errorf("openssl-libs = %+v, want the package without pending update", got)
	}

	// Not sent, and not part of the hash: the same host with its updates known and none
	// pending has the same content.
	if complete := collectRocky(t, rpmRunner()); complete.PendingUnknown {
		t.Error("a host with its cache does not know its pending updates")
	}

	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(body), "PendingUnknown") || strings.Contains(string(body), "pending_unknown") {
		t.Error("PendingUnknown is sent")
	}
}

func TestDNFCacheRefreshedAt(t *testing.T) {
	t.Parallel()

	root := rpmHost(t)
	c := &collector{options: Options{HostRootPath: root}}

	if got := c.dnfCacheRefreshedAt(); !got.Equal(cacheRefreshedAt()) {
		t.Errorf("from repomd.xml: %v, want %v", got, cacheRefreshedAt())
	}

	// dnf checked that the repository did not change: it dates the primary metadata again, and
	// leaves repomd.xml as it is.
	checkedAt := cacheRefreshedAt().Add(6 * time.Hour)
	primary := filepath.Join(root, "var/cache/dnf/baseos-a1b2c3/repodata/74e0b2-primary.xml.gz")

	if err := os.WriteFile(primary, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chtimes(primary, checkedAt, checkedAt); err != nil {
		t.Fatal(err)
	}

	if got := c.dnfCacheRefreshedAt(); !got.Equal(checkedAt) {
		t.Errorf("from the primary metadata: %v, want %v", got, checkedAt)
	}
}

func TestPendingAdvisories(t *testing.T) {
	t.Parallel()

	advisory := func(id string, epoch int, version, release string) rpmAdvisory {
		return rpmAdvisory{advisory: Advisory{ID: id, Severity: "Low"}, epoch: epoch, version: version, release: release}
	}

	advisories := []rpmAdvisory{
		advisory("RLSA-4", 0, "2.30", "130.el8_10"), // Above the candidate: a locked or excluded build.
		advisory("RLSA-3", 0, "2.30", "128.el8_10"), // The candidate.
		advisory("RLSA-2", 0, "2.30", "125.el8_10"), // A build the candidate superseded.
		advisory("RLSA-2", 0, "2.30", "125.el8_10"),
		advisory("RLSA-1", 0, "2.30", "123.el8"), // The installed build: already fixed.
	}

	installed := rpmPackage{name: "binutils", version: "2.30", release: "123.el8", arch: "aarch64"}

	got := pendingAdvisories(installed, rpmPending{version: "2.30-128.el8_10"}, advisories)

	want := []Advisory{{ID: "RLSA-2", Severity: "Low"}, {ID: "RLSA-3", Severity: "Low"}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("advisories (-want +got):\n%s", diff)
	}

	// The epoch orders first: 1:1.0 fixes an advisory, 0:9.0 is older than the installed 1:0.9.
	advisories = []rpmAdvisory{advisory("RLSA-5", 1, "1.0", "1.el9"), advisory("RLSA-6", 0, "9.0", "1.el9")}
	installed = rpmPackage{name: "vim-minimal", epoch: new(1), version: "0.9", release: "1.el9", arch: "x86_64"}

	got = pendingAdvisories(installed, rpmPending{epoch: 1, version: "1.0-1.el9"}, advisories)
	if diff := cmp.Diff([]Advisory{{ID: "RLSA-5", Severity: "Low"}}, got); diff != "" {
		t.Errorf("advisories with an epoch (-want +got):\n%s", diff)
	}
}

func TestParseSourceRPM(t *testing.T) {
	t.Parallel()

	cases := map[string][2]string{
		"openssl-3.2.2-6.el9_6.src.rpm":        {"openssl", "3.2.2-6.el9_6"},
		"python3.11-pip-22.3.1-5.el9.src.rpm":  {"python3.11-pip", "22.3.1-5.el9"},
		"kernel-5.14.0-570.22.1.el9_6.src.rpm": {"kernel", "5.14.0-570.22.1.el9_6"},
		"(none)":                               {"", ""},
	}

	for source, want := range cases {
		name, version := parseSourceRPM(source)
		if name != want[0] || version != want[1] {
			t.Errorf("parseSourceRPM(%q) = %q, %q, want %q", source, name, version, want)
		}
	}
}

func TestRPMVerCmp(t *testing.T) {
	t.Parallel()

	// As rpm orders them: a digit segment is newer than a letter one, so 1.0a < 1.0.1.
	ordered := []string{"1.0~rc1", "1.0", "1.0^git1", "1.0a", "1.0.1", "1.2", "1.10", "2"}

	for i, a := range ordered {
		for j, b := range ordered {
			got := rpmvercmp(a, b)

			switch {
			case i < j && got >= 0, i > j && got <= 0, i == j && got != 0:
				t.Errorf("rpmvercmp(%q, %q) = %d", a, b, got)
			}
		}
	}

	if compareRPMEVR(0, "5.14.0", "570.22.1.el9_6", 0, "5.14.0", "570.el9") <= 0 {
		t.Error("570.22.1.el9_6 is newer than 570.el9")
	}
}

func TestRPMKernelComparesTheRunningVariantOnly(t *testing.T) {
	t.Parallel()

	// Oracle Linux running UEK, with a newer RHEL kernel installed, without needs-restarting.
	c := &collector{options: Options{HostRootPath: t.TempDir(), Runner: fakeRunner{}}}
	doc := Document{Kernel: Kernel{Running: "6.12.0-100.28.2.el9uek.x86_64"}}
	packages := []rpmPackage{
		{name: "kernel-core", version: "5.14.0", release: "570.22.1.el9_6", arch: "x86_64"},
		{name: "kernel", version: "5.14.0", release: "570.22.1.el9_6", arch: "x86_64"},
		{name: "kernel-uek-core", version: "6.12.0", release: "100.28.2.el9uek", arch: "x86_64"},
		{name: "kernel-uek", version: "6.12.0", release: "100.28.2.el9uek", arch: "x86_64"},
	}

	c.rpmKernelAndReboot(t.Context(), &doc, packages)

	want := Kernel{
		Running:         "6.12.0-100.28.2.el9uek.x86_64",
		Installed:       []string{"5.14.0-570.22.1.el9_6.x86_64", "6.12.0-100.28.2.el9uek.x86_64"},
		RunningIsLatest: new(true),
	}
	if diff := cmp.Diff(want, doc.Kernel); diff != "" {
		t.Errorf("kernel (-want +got):\n%s", diff)
	}

	if doc.Reboot.Required == nil || *doc.Reboot.Required || doc.Reboot.Source != "kernel-comparison" {
		t.Errorf("reboot = %+v, want not required, from the kernels", doc.Reboot)
	}

	// A newer UEK is installed: that one is newer than the running kernel.
	packages = append(slices.Clone(packages), rpmPackage{name: "kernel-uek-core", version: "6.12.0", release: "101.33.4.el9uek", arch: "x86_64"})

	doc = Document{Kernel: Kernel{Running: "6.12.0-100.28.2.el9uek.x86_64"}}

	c.rpmKernelAndReboot(t.Context(), &doc, packages)

	if doc.Kernel.RunningIsLatest == nil || *doc.Kernel.RunningIsLatest {
		t.Errorf("running is latest = %v, want false", doc.Kernel.RunningIsLatest)
	}

	if diff := cmp.Diff([]string{"kernel-uek-core"}, doc.Reboot.RequiredBy); diff != "" {
		t.Errorf("required by (-want +got):\n%s", diff)
	}
}
