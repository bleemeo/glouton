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
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bleemeo/glouton/utils/gloutonexec"
	"github.com/google/go-cmp/cmp"
)

func debServices() []DiscoveredService {
	return []DiscoveredService{
		{Name: "postgresql", ExePath: "/usr/lib/postgresql/16/bin/postgres"},
		{Name: "docker", ExePath: "/usr/bin/dockerd"},
		// dpkg recorded it at /bin: found through its usrmerge alias.
		{Name: "telnet", ExePath: "/usr/bin/telnet"},
		// No package owns it.
		{Name: "custom", Instance: "app", ExePath: "/opt/app/bin/app"},
		// A link (update-alternatives) to the file dpkg recorded.
		{Name: "foo", ExePath: "/usr/bin/foo"},
		// Locally diverted: the diversion lines are not owners.
		{Name: "bar", ExePath: "/usr/sbin/bar"},
		// Running an executable an upgrade replaced: the owner of the file now at its path.
		{Name: "upgraded", ExePath: "/usr/bin/dockerd (deleted)"},
		// Not found by dpkg, and not on the host to tell that no package owns it: unknown.
		{Name: "ghost", ExePath: "/opt/ghost/bin/ghost"},
		// Left out: no executable, a pattern dpkg would expand, a path dpkg's answer cannot be
		// read back from, the same service twice.
		{Name: "nginx"},
		{Name: "weird", ExePath: "/usr/bin/x*"},
		{Name: "colon", ExePath: "/opt/a: b/bin/x"},
		{Name: "docker", ExePath: "/usr/bin/dockerd"},
	}
}

const cmdDpkgSearch = "dpkg-query --search /usr/lib/postgresql/16/bin/postgres /lib/postgresql/16/bin/postgres " +
	"/usr/bin/dockerd /bin/dockerd /usr/bin/telnet /bin/telnet /opt/app/bin/app " +
	"/usr/bin/foo /bin/foo /usr/lib/foo/bin/foo /lib/foo/bin/foo /usr/sbin/bar /sbin/bar /opt/ghost/bin/ghost"

// servicesHost is a deb host with the services' executables.
func servicesHost(t *testing.T) string {
	t.Helper()

	root := debHost(t)

	for _, path := range []string{"usr/lib/postgresql/16/bin/postgres", "usr/bin/dockerd", "usr/bin/telnet", "opt/app/bin/app", "usr/lib/foo/bin/foo", "usr/sbin/bar"} {
		writeFile(t, filepath.Join(root, path))
	}

	if err := os.Symlink("/usr/lib/foo/bin/foo", filepath.Join(root, "usr/bin/foo")); err != nil {
		t.Fatal(err)
	}

	return root
}

func writeFile(t *testing.T, path string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, nil, 0o755); err != nil { //nolint:gosec // An executable.
		t.Fatal(err)
	}
}

func collectDebServices(t *testing.T, runner fakeRunner) (Document, error) {
	t.Helper()

	return Collect(t.Context(), Options{
		HostRootPath:   servicesHost(t),
		Runner:         runner,
		GloutonVersion: "26.12.01.000000",
		Services:       debServices,
		Now:            func() time.Time { return time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC) },
		KernelRelease:  func() (string, error) { return "7.0.0-42-generic", nil },
	})
}

func TestCollectDebServices(t *testing.T) {
	t.Parallel()

	outputs := debOutputs()
	outputs[cmdDpkgSearch] = "dpkg-search.txt"

	// Exit status 1: some paths are owned by no package.
	doc, err := collectDebServices(t, fakeRunner{outputs: outputs, exitCodes: map[string]int{cmdDpkgSearch: 1}})
	if err != nil {
		t.Fatal(err)
	}

	validate(t, doc)

	want := []Service{
		{Name: "bar", ExePath: "/usr/sbin/bar", Package: new("bar")},
		{Name: "custom", Instance: "app", ExePath: "/opt/app/bin/app", Package: nil},
		// The architecture comes from the installed packages when dpkg does not tell it.
		{Name: "docker", ExePath: "/usr/bin/dockerd", Package: new("docker-ce"), PackageArch: new("amd64")},
		{Name: "foo", ExePath: "/usr/bin/foo", Package: new("foo")},
		{Name: "postgresql", ExePath: "/usr/lib/postgresql/16/bin/postgres", Package: new("postgresql-16"), PackageArch: new("amd64")},
		{Name: "telnet", ExePath: "/usr/bin/telnet", Package: new("telnet"), PackageArch: new("amd64")},
		{Name: "upgraded", ExePath: "/usr/bin/dockerd", Package: new("docker-ce"), PackageArch: new("amd64")},
	}
	if diff := cmp.Diff(want, doc.Services); diff != "" {
		t.Errorf("services (-want +got):\n%s", diff)
	}

	if len(doc.Collector.Errors) != 0 {
		t.Errorf("errors = %v", doc.Collector.Errors)
	}
}

func TestCollectDebServicesFailure(t *testing.T) {
	t.Parallel()

	outputs := debOutputs()
	outputs[cmdDpkgSearch] = "empty.txt"

	// A failure that is not "no path found" (a timeout, a locked database): the collection
	// fails, rather than sending no service, which the API would read as all of them gone.
	_, err := collectDebServices(t, fakeRunner{outputs: outputs, exitCodes: map[string]int{cmdDpkgSearch: 2}})
	if err == nil {
		t.Fatal("no error")
	}

	// dpkg that cannot run at all on this host: no service is sent, and the reason told.
	doc, err := collectDebServices(t, fakeRunner{outputs: debOutputs()})
	if err != nil {
		t.Fatal(err)
	}

	if doc.Services != nil || len(doc.Collector.Errors) != 1 || doc.Collector.Errors[0].Source != sourceOwnerPackages {
		t.Errorf("services = %+v, errors = %v", doc.Services, doc.Collector.Errors)
	}
}

func rpmQueryFile(path string) string {
	return "rpm --query --file --queryformat %{NAME}\\t%{ARCH}\\n " + path
}

func rpmServicesRunner() fakeRunner {
	runner := rpmRunner()
	runner.outputs = maps.Clone(runner.outputs)
	runner.exitCodes = maps.Clone(runner.exitCodes)

	runner.outputs[rpmQueryFile("/usr/bin/openssl")] = "rpm-qf-openssl.txt"
	runner.outputs[rpmQueryFile("/opt/custom/bin/agent")] = "rpm-qf-not-owned.txt"
	runner.exitCodes[rpmQueryFile("/opt/custom/bin/agent")] = 1
	// Removed, the service still running: rpm tells it on stderr, which the runner adds to the
	// error.
	runner.errs = map[string]error{
		rpmQueryFile("/usr/sbin/gone"): fmt.Errorf("%w: error: file /usr/sbin/gone: No such file or directory", fakeExitError(1)),
	}
	// Owned by both architectures of a multilib package.
	runner.outputs[rpmQueryFile("/usr/libexec/libfoo/helper")] = "rpm-qf-multilib.txt"

	return runner
}

func collectRPMServices(t *testing.T, runner fakeRunner) (Document, error) {
	t.Helper()

	root := rpmHost(t)

	for _, path := range []string{"usr/bin/openssl", "opt/custom/bin/agent", "usr/libexec/libfoo/helper"} {
		writeFile(t, filepath.Join(root, path))
	}

	return Collect(t.Context(), Options{
		HostRootPath: root,
		Runner:       runner,
		Services: func() []DiscoveredService {
			return []DiscoveredService{
				{Name: "openssl", ExePath: "/usr/bin/openssl"},
				{Name: "agent", ExePath: "/opt/custom/bin/agent"},
				{Name: "gone", ExePath: "/usr/sbin/gone"},
				{Name: "helper", ExePath: "/usr/libexec/libfoo/helper"},
			}
		},
		Now:           func() time.Time { return time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC) },
		KernelRelease: func() (string, error) { return "5.14.0-570.el9.x86_64", nil },
	})
}

func TestCollectRPMServices(t *testing.T) {
	t.Parallel()

	doc, err := collectRPMServices(t, rpmServicesRunner())
	if err != nil {
		t.Fatal(err)
	}

	validate(t, doc)

	want := []Service{
		{Name: "agent", ExePath: "/opt/custom/bin/agent", Package: nil},
		{Name: "helper", ExePath: "/usr/libexec/libfoo/helper", Package: new("libfoo")},
		{Name: "openssl", ExePath: "/usr/bin/openssl", Package: new("openssl"), PackageArch: new("x86_64")},
	}
	if diff := cmp.Diff(want, doc.Services); diff != "" {
		t.Errorf("services (-want +got):\n%s", diff)
	}
}

func TestCollectRPMServicesTimeout(t *testing.T) {
	t.Parallel()

	runner := rpmServicesRunner()
	runner.errs[rpmQueryFile("/opt/custom/bin/agent")] = gloutonexec.ErrTimeout

	if _, err := collectRPMServices(t, runner); !errors.Is(err, gloutonexec.ErrTimeout) {
		t.Errorf("err = %v, want a timeout", err)
	}
}

func TestCollectRPMServicesDatabaseFailure(t *testing.T) {
	t.Parallel()

	// rpm cannot read its database (locked, corrupt): the collection fails, rather than
	// sending every service as unknown, that is none.
	runner := rpmServicesRunner()
	runner.errs[rpmQueryFile("/usr/bin/openssl")] = fmt.Errorf("%w: error: rpmdb open failed", fakeExitError(1))

	if _, err := collectRPMServices(t, runner); err == nil {
		t.Error("no error")
	}
}

func TestCollectServicesWithoutPackageManager(t *testing.T) {
	t.Parallel()

	c := &collector{options: Options{Services: debServices}}
	doc := Document{PackageManager: PackageManager{Family: FamilyNone}}

	if err := c.collectServices(t.Context(), &doc); err != nil {
		t.Fatal(err)
	}

	if doc.Services != nil || len(doc.Collector.Errors) != 0 {
		t.Errorf("services = %+v, errors = %v", doc.Services, doc.Collector.Errors)
	}
}

func TestCollectServicesInContainer(t *testing.T) {
	t.Parallel()

	// dpkg is not run from Glouton's container: nothing is asked, and nothing listed in
	// collector.errors at each collection.
	c := &collector{options: Options{HostRootPath: debHost(t), InContainer: true, Runner: fakeRunner{}, Services: debServices}}
	doc := Document{PackageManager: PackageManager{Family: FamilyDeb}}

	if err := c.collectServices(t.Context(), &doc); err != nil {
		t.Fatal(err)
	}

	if doc.Services != nil || len(doc.Collector.Errors) != 0 {
		t.Errorf("services = %+v, errors = %v", doc.Services, doc.Collector.Errors)
	}
}

func TestUsrMergeAlias(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"/usr/bin/bash":       "/bin/bash",
		"/bin/bash":           "/usr/bin/bash",
		"/usr/sbin/sshd":      "/sbin/sshd",
		"/lib64/ld.so":        "/usr/lib64/ld.so",
		"/usr/lib/x/y":        "/lib/x/y",
		"/usr/local/bin/tool": "",
		"/opt/app/bin/app":    "",
		"/usr/libexec/x":      "",
	}

	for path, want := range cases {
		if got := usrMergeAlias(path); got != want {
			t.Errorf("usrMergeAlias(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestParseDpkgSearch(t *testing.T) {
	t.Parallel()

	output := "diversion by dash from: /bin/sh\n" +
		"diversion by dash to: /bin/sh.distrib\n" +
		"local diversion from: /usr/sbin/foo\n" +
		"local diversion to: /usr/sbin/foo.distrib\n" +
		"libc6:amd64, libc6:i386: /usr/share/doc/libc6\n" +
		"openssh-server: /usr/sbin/sshd\n" +
		"some text: /not/a/package\n"

	want := map[string][]owner{
		"/usr/share/doc/libc6": {{name: "libc6", arch: "amd64"}, {name: "libc6", arch: "i386"}},
		"/usr/sbin/sshd":       {{name: "openssh-server"}},
	}
	if diff := cmp.Diff(want, parseDpkgSearch(output), cmp.AllowUnexported(owner{})); diff != "" {
		t.Errorf("parseDpkgSearch (-want +got):\n%s", diff)
	}
}

func TestSameOwner(t *testing.T) {
	t.Parallel()

	cases := []struct {
		candidates []owner
		want       *owner
	}{
		{[]owner{{name: "a", arch: "amd64"}}, &owner{name: "a", arch: "amd64"}},
		// Multi-arch: the same package, its architecture untold.
		{[]owner{{name: "a", arch: "amd64"}, {name: "a", arch: "i386"}}, &owner{name: "a"}},
		// Several packages: none.
		{[]owner{{name: "a"}, {name: "b"}}, nil},
	}

	for _, tc := range cases {
		if diff := cmp.Diff(tc.want, sameOwner(tc.candidates), cmp.AllowUnexported(owner{})); diff != "" {
			t.Errorf("sameOwner(%v) (-want +got):\n%s", tc.candidates, diff)
		}
	}
}

func TestLiteralPath(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{
		"/usr/bin/foo":    true,
		"/opt/my app/x":   true,
		"bin/foo":         false,
		"/usr/bin/x*":     false,
		"/opt/a: b/bin/x": false,
		"/opt/a, b/bin/x": false,
		"/opt/a\nb/bin/x": false,
		"/opt/a[1]/bin/x": false,
		"/opt/a\\b/bin/x": false,
	}

	for path, want := range cases {
		if got := literalPath(path); got != want {
			t.Errorf("literalPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestServicesSignature(t *testing.T) {
	t.Parallel()

	a := []DiscoveredService{{Name: "a", ExePath: "/usr/bin/a"}, {Name: "b", ExePath: "/usr/bin/b"}}
	b := []DiscoveredService{{Name: "b", ExePath: "/usr/bin/b"}, {Name: "a", ExePath: "/usr/bin/a"}}
	moved := []DiscoveredService{{Name: "a", ExePath: "/opt/a"}, {Name: "b", ExePath: "/usr/bin/b"}}

	if servicesSignature(a) != servicesSignature(b) {
		t.Error("the order of the services changes the signature")
	}

	if servicesSignature(a) == servicesSignature(moved) {
		t.Error("a moved executable does not change the signature")
	}

	if servicesSignature(nil) != "" {
		t.Error("no service has a signature")
	}
}

func TestSignatureServices(t *testing.T) {
	t.Parallel()

	services := func() []DiscoveredService { return []DiscoveredService{{Name: "a", ExePath: "/usr/bin/a"}} }
	part := servicesSignature(services())

	cases := []struct {
		name    string
		options Options
		want    bool
	}{
		{"deb host", Options{HostRootPath: debHost(t), Services: services}, true},
		{"rpm host", Options{HostRootPath: rpmHost(t), Services: services}, true},
		// dpkg and rpm are not run from Glouton's container.
		{"in a container", Options{HostRootPath: debHost(t), InContainer: true, Services: services}, false},
		// No package manager: no owner to tell.
		{"no package manager", Options{HostRootPath: t.TempDir(), Services: services}, false},
	}

	for _, tc := range cases {
		m := NewManager(tc.options, nil)

		if got := strings.Contains(m.signature(), part); got != tc.want {
			t.Errorf("%s: services in the signature = %v, want %v", tc.name, got, tc.want)
		}
	}
}
