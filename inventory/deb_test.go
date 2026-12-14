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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bleemeo/glouton/utils/gloutonexec"
	"github.com/google/go-cmp/cmp"
)

// fakeRunner answers each command with a testdata file, or an error: err for every command,
// errs for one. A command of exitCodes fails with that code, its output still returned, as a
// real command's would be.
type fakeRunner struct {
	outputs   map[string]string
	exitCodes map[string]int
	// stderrs is what a command exiting with exitCodes wrote on stderr: the runner ends its
	// error with it.
	stderrs map[string]string
	errs    map[string]error
	err     error
}

type fakeExitError int

func (e fakeExitError) Error() string { return "exit status " + strconv.Itoa(int(e)) }

func (e fakeExitError) ExitCode() int { return int(e) }

func (r fakeRunner) Run(_ context.Context, option gloutonexec.Option, name string, args ...string) ([]byte, error) {
	if !option.SkipInContainer {
		return nil, errors.New("host commands must never run in Glouton's container") //nolint:err113
	}

	if r.err != nil {
		return nil, r.err
	}

	command := name + " " + strings.Join(args, " ")

	if err := r.errs[command]; err != nil {
		return nil, err
	}

	file, ok := r.outputs[command]
	if !ok {
		return nil, fmt.Errorf("unexpected command %q: %w", command, exec.ErrNotFound)
	}

	output, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		return nil, err
	}

	if code, ok := r.exitCodes[command]; ok {
		if stderr := r.stderrs[command]; stderr != "" {
			return output, fmt.Errorf("%w: %s", fakeExitError(code), stderr)
		}

		return output, fakeExitError(code)
	}

	return output, nil
}

const cmdAptGet = "apt-get --simulate -o Debug::NoLocking=true --quiet --quiet dist-upgrade"

func debOutputs() map[string]string {
	return map[string]string{
		cmdAptGet:              "apt-get-simulate.txt",
		"apt list --installed": "apt-list-installed.txt",
	}
}

func listsRefreshedAt() time.Time { return time.Date(2026, 11, 26, 6, 25, 0, 0, time.UTC) }

func rebootSince() time.Time { return time.Date(2026, 11, 12, 3, 14, 0, 0, time.UTC) }

// debHost copies testdata/deb-host, with the file dates a host would have: the Release files
// keep the date their repository published them, the directory apt downloads the lists to has
// the date of the last apt-get update.
func debHost(t *testing.T) string {
	t.Helper()

	root := t.TempDir()

	if err := os.CopyFS(root, os.DirFS("testdata/deb-host")); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(root, aptListsPartialDir), 0o700); err != nil {
		t.Fatal(err)
	}

	dates := map[string]time.Time{
		"run/reboot-required": rebootSince(),
		aptListsPartialDir:    listsRefreshedAt(),
		"var/lib/apt/lists/archive.ubuntu.com_ubuntu_dists_resolute_InRelease":           listsRefreshedAt().Add(-4 * time.Hour),
		"var/lib/apt/lists/download.docker.com_linux_ubuntu_dists_resolute_InRelease":    listsRefreshedAt().Add(-48 * time.Hour),
		"var/lib/apt/lists/apt.postgresql.org_pub_repos_apt_dists_resolute-pgdg_Release": listsRefreshedAt().Add(time.Hour),
	}

	for path, date := range dates {
		if err := os.Chtimes(filepath.Join(root, path), date, date); err != nil {
			t.Fatal(err)
		}
	}

	return root
}

func collectFrom(t *testing.T, root string, runner Runner) Document {
	t.Helper()

	doc, err := Collect(t.Context(), Options{
		HostRootPath:   root,
		Runner:         runner,
		GloutonVersion: "26.12.01.000000",
		Now:            func() time.Time { return time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC) },
		KernelRelease:  func() (string, error) { return "7.0.0-42-generic", nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	validate(t, doc)

	return doc
}

func packagesByName(doc Document) map[string]Package {
	result := make(map[string]Package)
	for _, pkg := range doc.Packages {
		result[pkg.Name] = pkg
	}

	return result
}

func TestCollectDeb(t *testing.T) {
	t.Parallel()

	doc := collectFrom(t, debHost(t), fakeRunner{outputs: debOutputs()})

	if len(doc.Collector.Errors) > 0 {
		t.Errorf("collector errors: %v", doc.Collector.Errors)
	}

	wantOS := OS{
		ID: "ubuntu", IDLike: "debian", VersionID: "26.04", VersionCodename: "resolute",
		PrettyName: "Ubuntu 26.04.1 LTS", Arch: "amd64",
	}
	if diff := cmp.Diff(wantOS, doc.OS); diff != "" {
		t.Errorf("os (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff(PackageManager{Family: FamilyDeb, VersionFormat: "dpkg", MetadataRefreshedAt: new(listsRefreshedAt())}, doc.PackageManager); diff != "" {
		t.Errorf("package manager (-want +got):\n%s", diff)
	}

	packages := packagesByName(doc)

	if _, ok := packages["telnet"]; ok {
		t.Error("a package removed with its configuration left is not installed")
	}

	want := map[string]Package{
		"libssl3t64": {
			Name: "libssl3t64", Version: "3.5.5-1ubuntu3.7", Arch: "amd64",
			SourceName: "openssl", SourceVersion: "3.5.5-1ubuntu3.7", Origin: originDistribution,
		},
		"libexpat1": {
			Name: "libexpat1", Version: "2.7.4-1ubuntu0.2", Arch: "amd64",
			SourceName: "expat", SourceVersion: "2.7.4-1ubuntu0.2", Origin: originDistribution,
			PendingVersion: "2.7.4-1ubuntu0.3", PendingOrigin: PendingSecurity, AutoInstalled: new(false),
		},
		"libssl3": {
			Name: "libssl3", Version: "3.0.2-0ubuntu1.18", Arch: "amd64",
			SourceName: "openssl", SourceVersion: "3.0.2-0ubuntu1.18", Origin: originLocal,
			Obsolete: true, AutoInstalled: new(true),
		},
		"postgresql-16": {
			Name: "postgresql-16", Version: "16.11-1.pgdg26.04+1", Arch: "amd64",
			SourceName: "postgresql-16", SourceVersion: "16.11-1.pgdg26.04+1",
			Origin: "third-party:apt.postgresql.org", Held: true,
		},
		// Docker's repository uses the distribution's codename as its suite: told apart by
		// its Origin, from its (gzip) Packages index.
		"docker-ce": {
			Name: "docker-ce", Version: "5:29.1.2-1~ubuntu.26.04~resolute", Arch: "amd64",
			SourceName: "docker-ce", SourceVersion: "5:29.1.2-1~ubuntu.26.04~resolute",
			Origin: "third-party:Docker", PendingVersion: "5:29.1.3-1~ubuntu.26.04~resolute", PendingOrigin: PendingOther,
		},
	}

	for name, wantPackage := range want {
		// AutoInstalled is false for every package extended_states does not mark.
		if wantPackage.AutoInstalled == nil {
			wantPackage.AutoInstalled = new(false)
		}

		if diff := cmp.Diff(wantPackage, packages[name]); diff != "" {
			t.Errorf("%s (-want +got):\n%s", name, diff)
		}
	}

	wantKernel := Kernel{
		Running:         "7.0.0-42-generic",
		Installed:       []string{"7.0.0-42-generic", "7.0.0-43-generic"},
		RunningIsLatest: new(false),
	}
	if diff := cmp.Diff(wantKernel, doc.Kernel); diff != "" {
		t.Errorf("kernel (-want +got):\n%s", diff)
	}

	wantReboot := Reboot{
		Required:   new(true),
		Since:      new(rebootSince()),
		RequiredBy: []string{"linux-base", "linux-image-7.0.0-43-generic"},
		Source:     "reboot-required-file",
	}
	if diff := cmp.Diff(wantReboot, doc.Reboot); diff != "" {
		t.Errorf("reboot (-want +got):\n%s", diff)
	}
}

func TestAptRefreshedAt(t *testing.T) {
	t.Parallel()

	root := debHost(t)
	c := &collector{options: Options{HostRootPath: root}}

	// The success stamp, where the host writes one, is not changed by an update that failed.
	stamp := filepath.Join(root, aptUpdateStamp)
	succeededAt := listsRefreshedAt().Add(-24 * time.Hour)

	if err := os.MkdirAll(filepath.Dir(stamp), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(stamp, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chtimes(stamp, succeededAt, succeededAt); err != nil {
		t.Fatal(err)
	}

	if got := c.aptRefreshedAt(); !got.Equal(succeededAt) {
		t.Errorf("with the stamp: %v, want %v", got, succeededAt)
	}

	// Neither: unknown, never the date of the Release files.
	if err := os.Remove(stamp); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(root, aptListsPartialDir)); err != nil {
		t.Fatal(err)
	}

	if got := c.aptRefreshedAt(); !got.IsZero() {
		t.Errorf("without stamp nor partial directory: %v, want unknown", got)
	}
}

func TestCollectDebRebootState(t *testing.T) {
	t.Parallel()

	// update-notifier is installed: no file, no reboot.
	root := debHost(t)
	if err := os.Remove(filepath.Join(root, "run/reboot-required")); err != nil {
		t.Fatal(err)
	}

	doc := collectFrom(t, root, fakeRunner{outputs: debOutputs()})
	if diff := cmp.Diff(Reboot{Required: new(false), Source: "reboot-required-file"}, doc.Reboot); diff != "" {
		t.Errorf("with update-notifier (-want +got):\n%s", diff)
	}

	// Without update-notifier (Debian), the running kernel tells.
	status := filepath.Join(root, dpkgStatusPath)

	content, err := os.ReadFile(status)
	if err != nil {
		t.Fatal(err)
	}

	content = []byte(strings.Replace(string(content), "Package: update-notifier-common", "Package: something-else", 1))
	if err := os.WriteFile(status, content, 0o600); err != nil { //nolint:gosec // A copy under t.TempDir().
		t.Fatal(err)
	}

	doc = collectFrom(t, root, fakeRunner{outputs: debOutputs()})

	want := Reboot{Required: new(true), RequiredBy: []string{"linux-image-7.0.0-43-generic"}, Source: "kernel-comparison"}
	if diff := cmp.Diff(want, doc.Reboot); diff != "" {
		t.Errorf("by kernel comparison (-want +got):\n%s", diff)
	}
}

func TestCollectDebWithoutCommands(t *testing.T) {
	t.Parallel()

	// In a container, apt-get and apt cannot run: the files are still read, and what the
	// commands tell is left unknown rather than guessed.
	doc := collectFrom(t, debHost(t), fakeRunner{err: gloutonexec.ErrExecutionSkipped})

	sources := make([]string, 0, len(doc.Collector.Errors))
	for _, e := range doc.Collector.Errors {
		sources = append(sources, e.Source)
	}

	if !slices.Equal(sources, []string{"apt-get", "apt-list"}) {
		t.Errorf("collector errors: %v", doc.Collector.Errors)
	}

	packages := packagesByName(doc)

	if got := packages["libssl3t64"].Origin; got != "" {
		t.Errorf("origin without apt list = %q, want unknown", got)
	}

	if got := packages["postgresql-16"].Origin; got != "third-party:apt.postgresql.org" {
		t.Errorf("third-party origin = %q: the lists are files, they are still read", got)
	}

	if packages["libexpat1"].PendingVersion != "" {
		t.Error("no pending update without apt-get")
	}
}

func TestCollectDebFailsRatherThanLie(t *testing.T) {
	t.Parallel()

	collect := func(root string, runner Runner) error {
		_, err := Collect(t.Context(), Options{
			HostRootPath:  root,
			Runner:        runner,
			KernelRelease: func() (string, error) { return "7.0.0-42-generic", nil },
		})

		return err
	}

	// apt-get ran and failed (a timeout, a broken dependency): a document without pending
	// update would tell the API they were all applied.
	runner := fakeRunner{outputs: debOutputs(), errs: map[string]error{cmdAptGet: context.DeadlineExceeded}}
	if err := collect(debHost(t), runner); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("apt-get failed: err = %v, want its failure", err)
	}

	// A host without apt-get is another matter: its updates were never known.
	runner = fakeRunner{outputs: debOutputs(), errs: map[string]error{cmdAptGet: &exec.Error{Name: "apt-get", Err: exec.ErrNotFound}}}
	if err := collect(debHost(t), runner); err != nil {
		t.Errorf("no apt-get: err = %v, want a document", err)
	}

	// A status file without any installed package: a document without package would tell the
	// API they were all removed.
	root := debHost(t)
	if err := os.WriteFile(filepath.Join(root, dpkgStatusPath), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := collect(root, fakeRunner{outputs: debOutputs()}); !errors.Is(err, errNoPackages) {
		t.Errorf("empty dpkg status: err = %v, want errNoPackages", err)
	}
}

func TestDebOriginHasToBeProven(t *testing.T) {
	t.Parallel()

	const lists = "var/lib/apt/lists/"

	write := func(t *testing.T, root, name, content string) {
		t.Helper()

		if err := os.WriteFile(filepath.Join(root, lists+name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	origins := func(t *testing.T, root string) map[string]Package {
		t.Helper()

		return packagesByName(collectFrom(t, root, fakeRunner{outputs: debOutputs()}))
	}

	const private = "Package: libssl3t64\nVersion: 3.5.5-1ubuntu3.7\n"

	t.Run("release-without-origin", func(t *testing.T) {
		t.Parallel()

		// Origin is optional: a private repository without it is not the distribution.
		root := debHost(t)
		write(t, root, "apt.example.com_dists_resolute_Release", "Suite: resolute\nCodename: resolute\n")
		write(t, root, "apt.example.com_dists_resolute_main_binary-amd64_Packages", private)

		packages := origins(t, root)
		expectOrigin(t, packages, "libssl3t64", "")
		expectOrigin(t, packages, "libexpat1", originDistribution)
		expectOrigin(t, packages, "docker-ce", "third-party:Docker")
	})

	t.Run("no-release", func(t *testing.T) {
		t.Parallel()

		// A flat repository, trusted without a Release file.
		root := debHost(t)
		write(t, root, "apt.example.com_flat_._Packages", private)

		packages := origins(t, root)
		expectOrigin(t, packages, "libssl3t64", "")
		expectOrigin(t, packages, "libexpat1", originDistribution)
	})

	t.Run("unread-index", func(t *testing.T) {
		t.Parallel()

		// An index that is not read may provide any package: none is proven to be the
		// distribution's, those of the repositories that were read are still told.
		root := debHost(t)
		write(t, root, "apt.example.com_dists_resolute_Release", "Origin: Example\n")
		write(t, root, "apt.example.com_dists_resolute_main_binary-amd64_Packages.xz", "")

		packages := origins(t, root)
		expectOrigin(t, packages, "libssl3t64", "")
		expectOrigin(t, packages, "libexpat1", "")
		expectOrigin(t, packages, "docker-ce", "third-party:Docker")
		expectOrigin(t, packages, "libssl3", originLocal)
	})

	t.Run("distribution-index", func(t *testing.T) {
		t.Parallel()

		// The distribution's own indexes are not read, whatever their format, nor are the files
		// that are not package indexes.
		root := debHost(t)
		write(t, root, "archive.ubuntu.com_ubuntu_dists_resolute_main_binary-amd64_Packages.xz", "")
		write(t, root, "apt.postgresql.org_pub_repos_apt_dists_resolute-pgdg_main_binary-amd64_Packages.diff_Index", "")

		packages := origins(t, root)
		expectOrigin(t, packages, "libssl3t64", originDistribution)
		expectOrigin(t, packages, "postgresql-16", "third-party:apt.postgresql.org")
	})
}

func TestRepositoryOrigin(t *testing.T) {
	t.Parallel()

	origins := map[string]string{
		"/lists/host_dists_resolute":           "Ubuntu",
		"/lists/host_dists_resolute_backports": "Example",
	}

	cases := map[string]string{
		"/lists/host_dists_resolute_main_binary-amd64_Packages":           "Ubuntu",
		"/lists/host_dists_resolute_backports_main_binary-amd64_Packages": "Example",
		"/lists/host_dists_resolute-updates_main_binary-amd64_Packages":   "",
		"/lists/other_dists_resolute_main_binary-amd64_Packages":          "",
	}

	for index, want := range cases {
		if got := repositoryOrigin(index, origins); got != want {
			t.Errorf("repositoryOrigin(%q) = %q, want %q", index, got, want)
		}
	}
}

func TestCollectWithoutPackageManager(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, "etc/os-release"), []byte("ID=talos\nVERSION_ID=v1.9.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	doc := collectFrom(t, root, fakeRunner{})

	if doc.PackageManager.Family != FamilyNone || len(doc.Packages) != 0 || doc.Reboot.Required != nil {
		t.Errorf("unexpected document for a host without package manager: %+v", doc)
	}
}

func TestCollectInContainerNeedsTheHostRoot(t *testing.T) {
	t.Parallel()

	_, err := Collect(t.Context(), Options{InContainer: true, Runner: fakeRunner{}})
	if !errors.Is(err, ErrNoHostRoot) {
		t.Errorf("err = %v, want ErrNoHostRoot", err)
	}
}

func TestAptPocket(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"Ubuntu:26.04/resolute-security, Ubuntu:26.04/resolute-updates": PendingSecurity,
		"Ubuntu:26.04/resolute-updates":                                 PendingUpdates,
		"UbuntuESMApps:26.04/resolute-apps-security":                    PendingESMSecurity,
		"Debian-Security:13/stable-security":                            PendingSecurity,
		"Debian:13.2/stable":                                            PendingUpdates,
		"Docker:resolute":                                               PendingOther,
		// A third party's "-security" suite is not the distribution's security pocket.
		"apt.example.com:resolute-security": PendingOther,
	}

	for archives, want := range cases {
		if got := aptPocket(archives); got != want {
			t.Errorf("aptPocket(%q) = %q, want %q", archives, got, want)
		}
	}
}

func TestCompareDebVersions(t *testing.T) {
	t.Parallel()

	ordered := []string{
		"1.0~rc1",
		"1.0",
		"1.0-1",
		"1.0-1ubuntu0.1",
		"1.0-1ubuntu1",
		"1.0.1",
		"1.2",
		"1.10",
		"7.0.0-43.43",
		"7.0.0-44.44",
		"1:0.1",
	}

	for i, a := range ordered {
		for j, b := range ordered {
			got := compareDebVersions(a, b)

			switch {
			case i < j && got >= 0, i > j && got <= 0, i == j && got != 0:
				t.Errorf("compareDebVersions(%q, %q) = %d", a, b, got)
			}
		}
	}
}

func TestParseAptSimulateForeignArchitecture(t *testing.T) {
	t.Parallel()

	output := "Inst libc6:i386 [2.41-12] (2.41-12+deb13u1 Debian-Security:13/stable-security [i386])\n" +
		"Inst libc6 [2.41-12] (2.41-12+deb13u1 Debian-Security:13/stable-security [amd64])\n"

	got := parseAptSimulate([]byte(output))

	for _, key := range []string{"libc6:i386", "libc6:amd64"} {
		if got[key].version != "2.41-12+deb13u1" {
			t.Errorf("%s = %+v, want the pending version", key, got[key])
		}
	}

	if len(got) != 2 {
		t.Errorf("got %d updates, want 2: %v", len(got), got)
	}
}

func TestKernelFlavour(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"6.8.0-45-generic":          "generic",
		"6.8.0-1012-aws":            "aws",
		"6.8.0-45-generic-64k":      "generic-64k",
		"6.12.38+deb13-amd64":       "amd64",
		"6.12.38+deb13-cloud-amd64": "cloud-amd64",
		"5.10.0-30-rt-amd64":        "rt-amd64",
		"6.12.0":                    "",
	}

	for release, want := range cases {
		if got := kernelFlavour(release); got != want {
			t.Errorf("kernelFlavour(%q) = %q, want %q", release, got, want)
		}
	}
}

func TestDebKernelComparesTheRunningFlavourOnly(t *testing.T) {
	t.Parallel()

	// A cloud kernel newer than the running generic one: not a newer kernel for this host.
	c := &collector{options: Options{HostRootPath: t.TempDir()}}
	doc := Document{Kernel: Kernel{Running: "6.12.38+deb13-amd64"}}
	packages := []debPackage{
		{name: "linux-image-6.12.38+deb13-amd64", version: "6.12.38-1"},
		{name: "linux-image-6.12.41+deb13-cloud-amd64", version: "6.12.41-1"},
	}

	c.debKernelAndReboot(&doc, packages)

	want := Kernel{
		Running:         "6.12.38+deb13-amd64",
		Installed:       []string{"6.12.38+deb13-amd64", "6.12.41+deb13-cloud-amd64"},
		RunningIsLatest: new(true),
	}
	if diff := cmp.Diff(want, doc.Kernel); diff != "" {
		t.Errorf("kernel (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff(Reboot{Required: new(false), Source: "kernel-comparison"}, doc.Reboot); diff != "" {
		t.Errorf("reboot (-want +got):\n%s", diff)
	}
}
