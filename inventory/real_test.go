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
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bleemeo/glouton/utils/gloutonexec"
	"github.com/google/go-cmp/cmp"
)

var update = flag.Bool("update", false, "write testdata/real/*/expected.json") //nolint:gochecknoglobals

// realCommands maps each command the collector runs to its output in commands/, as collected
// on the host (see testdata/real/README.md).
func realCommands() map[string]string {
	return map[string]string{
		cmdAptGet:              "apt-get-simulate",
		"apt list --installed": "apt-list-installed",
		cmdRPM:                 "rpm-qa",
		cmdRepoquery:           "dnf-repoquery",
		cmdExtras:              "dnf-list-extras",
		cmdCheckUpdate:         "dnf-check-update",
		cmdUpdateinfo:          "dnf-updateinfo",
		cmdDNFNeedsRestarting:  "dnf-needs-restarting",
		cmdNeedsRestarting:     "needs-restarting",
	}
}

// realRunner answers with a host's real outputs and exit codes; 127 is a command not found.
type realRunner struct {
	dir string
}

func (r realRunner) Run(_ context.Context, _ gloutonexec.Option, name string, args ...string) ([]byte, error) {
	command := name + " " + strings.Join(args, " ")

	file, ok := realCommands()[command]
	if !ok {
		return nil, fmt.Errorf("unexpected command %q: %w", command, exec.ErrNotFound)
	}

	output, err := os.ReadFile(filepath.Join(r.dir, "commands", file+".out"))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", command, exec.ErrNotFound)
	}

	code, err := os.ReadFile(filepath.Join(r.dir, "commands", file+".exit"))
	if err != nil {
		return nil, err
	}

	switch exit, _ := strconv.Atoi(strings.TrimSpace(string(code))); exit {
	case 0:
		return output, nil
	case 127:
		return nil, fmt.Errorf("%s: %w", command, exec.ErrNotFound)
	default:
		return output, fakeExitError(exit)
	}
}

func filesDate() time.Time { return time.Date(2026, 11, 28, 6, 0, 0, 0, time.UTC) }

// realHost copies a fixture's host root, every file dated filesDate: git does not keep dates,
// nor the empty directory apt downloads its lists to.
func realHost(t *testing.T, name string) string {
	t.Helper()

	root := t.TempDir()

	if err := os.CopyFS(root, os.DirFS(filepath.Join("testdata/real", name, "root"))); err != nil {
		t.Fatal(err)
	}

	files, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()

	err = fs.WalkDir(files.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		return files.Chtimes(path, filesDate(), filesDate())
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := files.Stat(aptListsDir); err == nil {
		if err := files.Mkdir(aptListsPartialDir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := files.Chtimes(aptListsPartialDir, filesDate(), filesDate()); err != nil {
			t.Fatal(err)
		}
	}

	return root
}

// TestRealHosts collects the inventory of real hosts, from their files and the outputs of the
// commands as they ran there, and compares it with expected.json (go test -update writes it).
func TestRealHosts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		kernel string
		check  func(t *testing.T, doc Document)
	}{
		{
			name:   "ubuntu2604",
			kernel: "7.0.0-28-generic",
			check: func(t *testing.T, doc Document) {
				t.Helper()

				packages := packagesByName(doc)
				// Docker's archive is labelled "Docker CE"; Bleemeo's has no suite, which apt
				// list shows as "unknown".
				expectOrigin(t, packages, "docker-ce", "third-party:Docker")
				expectOrigin(t, packages, "glouton", "third-party:Bleemeo")
				expectOrigin(t, packages, "libc6", originDistribution)

				if got := packages["docker-ce"]; got.PendingOrigin != PendingOther || got.PendingVersion == "" {
					t.Errorf("docker-ce = %+v", got)
				}

				if _, ok := packages["linux-image-7.0.0-43-generic"]; ok {
					t.Error("a kernel removed with its configuration left is not installed")
				}
			},
		},
		{
			name:   "debian13",
			kernel: "6.12.118+deb13-cloud-amd64",
			check: func(t *testing.T, doc Document) {
				t.Helper()

				packages := packagesByName(doc)
				expectOrigin(t, packages, "local-tool", originLocal)

				if !packages["tzdata"].Held || !packages["local-tool"].Obsolete {
					t.Error("tzdata is held and local-tool is in no repository")
				}

				// Offered by the point release and by the security archive: security.
				if got := packages["zlib1g"].PendingOrigin; got != PendingSecurity {
					t.Errorf("zlib1g pending origin = %q", got)
				}

				// No update-notifier: the running kernel is the newest installed one.
				if doc.Reboot.Source != "kernel-comparison" || doc.Reboot.Required == nil || *doc.Reboot.Required {
					t.Errorf("reboot = %+v", doc.Reboot)
				}
			},
		},
		{
			name:   "rocky8",
			kernel: "4.18.0-553.190.1.el8_10.aarch64",
			check: func(t *testing.T, doc Document) {
				t.Helper()

				checkDNFHost(t, doc)

				// Advisories of builds the candidate superseded: openldap's only one is for
				// -19 (candidate -21), binutils has one for -125 and one for its candidate -128.
				packages := packagesByName(doc)

				want := []Advisory{{ID: "RLSA-2024:4264", Severity: "Low"}}
				if diff := cmp.Diff(want, packages["openldap"].PendingAdvisories); diff != "" {
					t.Errorf("openldap advisories (-want +got):\n%s", diff)
				}

				want = []Advisory{{ID: "RLSA-2024:9689", Severity: "Low"}, {ID: "RLSA-2025:23382", Severity: "Moderate"}}
				if diff := cmp.Diff(want, packages["binutils"].PendingAdvisories); diff != "" {
					t.Errorf("binutils advisories (-want +got):\n%s", diff)
				}

				if got := packages["openldap"].PendingOrigin; got != PendingSecurity {
					t.Errorf("openldap pending origin = %q", got)
				}
			},
		},
		{name: "rocky9", kernel: "5.14.0-741.28.1.el9_9.aarch64", check: checkDNFHost},
		{name: "fedora43", kernel: "7.3.6-100.fc43.aarch64", check: checkDNFHost},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			doc, err := Collect(t.Context(), Options{
				HostRootPath:   realHost(t, tc.name),
				Runner:         realRunner{dir: filepath.Join("testdata/real", tc.name)},
				GloutonVersion: "test",
				Now:            filesDate,
				KernelRelease:  func() (string, error) { return tc.kernel, nil },
			})
			if err != nil {
				t.Fatal(err)
			}

			validate(t, doc)

			if len(doc.Collector.Errors) > 0 {
				t.Errorf("collector errors: %v", doc.Collector.Errors)
			}

			tc.check(t, doc)
			compareExpected(t, tc.name, doc)
		})
	}
}

// checkDNFHost checks what every dnf host of the fixtures has: a package from a local rpm file,
// openssl-libs locked, security updates with their advisories, a reboot asked by
// needs-restarting.
func checkDNFHost(t *testing.T, doc Document) {
	t.Helper()

	packages := packagesByName(doc)
	expectOrigin(t, packages, "local-tool", "@commandline")

	if !packages["local-tool"].Obsolete || !packages["openssl-libs"].Held {
		t.Error("local-tool is in no repository and openssl-libs is locked")
	}

	advised := 0

	for _, pkg := range doc.Packages {
		if pkg.PendingOrigin == PendingSecurity && len(pkg.PendingAdvisories) > 0 && pkg.PendingAdvisories[0].Severity != "" {
			advised++
		}
	}

	if advised == 0 {
		t.Error("no security update with its advisory")
	}

	if doc.Reboot.Source != "needs-restarting" || doc.Reboot.Required == nil || !*doc.Reboot.Required || len(doc.Reboot.RequiredBy) == 0 {
		t.Errorf("reboot = %+v", doc.Reboot)
	}
}

func expectOrigin(t *testing.T, packages map[string]Package, name string, want string) {
	t.Helper()

	if got := packages[name].Origin; got != want {
		t.Errorf("%s origin = %q, want %q", name, got, want)
	}
}

func compareExpected(t *testing.T, name string, doc Document) {
	t.Helper()

	path := filepath.Join("testdata/real", name, "expected.json")

	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	if *update {
		if err := os.WriteFile(path, append(got, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}

		return
	}

	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (go test -update writes it)", err)
	}

	if diff := cmp.Diff(strings.TrimSpace(string(want)), string(got)); diff != "" {
		t.Errorf("document (-expected.json +got):\n%s", diff)
	}
}
