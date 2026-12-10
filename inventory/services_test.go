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
	"maps"
	"os"
	"path/filepath"
	"slices"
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

	// bar's executable is diverted (dpkg-divert --local --rename): dpkg still answers it with
	// bar although bar's file is now bar.distrib, so its owner is unknown and, without a
	// previous entry, it is not sent.
	want := []Service{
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

	runners := map[string]fakeRunner{
		"timeout": {outputs: outputs, errs: map[string]error{cmdDpkgSearch: gloutonexec.ErrTimeout}},
		// A failure that may last (a damaged file list).
		"dpkg failed": {outputs: outputs, exitCodes: map[string]int{cmdDpkgSearch: 2}},
		// dpkg that cannot run at all on this host.
		"dpkg missing": {outputs: debOutputs()},
	}

	// The reason is told, and the packages are still sent: without a previous document, no
	// service is.
	for name, runner := range runners {
		doc, err := collectDebServices(t, runner)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if doc.Services != nil || len(doc.Packages) == 0 || len(doc.Collector.Errors) != 1 || doc.Collector.Errors[0].Source != sourceOwnerPackages {
			t.Errorf("%s: services = %+v, %d packages, errors = %v", name, doc.Services, len(doc.Packages), doc.Collector.Errors)
		}

		// dpkg that cannot run on this host is not retried; the other failures may pass.
		if wantRetry := name != "dpkg missing"; doc.RetryWanted != wantRetry {
			t.Errorf("%s: RetryWanted = %v, want %v", name, doc.RetryWanted, wantRetry)
		}
	}
}

func TestCollectServicesKeepsPrevious(t *testing.T) {
	t.Parallel()

	previous := []Service{
		{Name: "docker", ExePath: "/usr/bin/dockerd", Package: new("docker-ce"), PackageArch: new("amd64")},
		{Name: "ghost", ExePath: "/opt/ghost/bin/ghost", Package: new("ghost")},
		// Its executable moved since: the entry no longer tells its owner.
		{Name: "postgresql", ExePath: "/usr/lib/postgresql/15/bin/postgres", Package: new("postgresql-15")},
		// No longer discovered.
		{Name: "removed", ExePath: "/usr/sbin/removed", Package: new("removed")},
	}

	collect := func(t *testing.T, runner fakeRunner) []Service {
		t.Helper()

		doc, err := Collect(t.Context(), Options{
			HostRootPath:     servicesHost(t),
			Runner:           runner,
			Services:         debServices,
			KernelRelease:    func() (string, error) { return "7.0.0-42-generic", nil },
			previousServices: previous,
		})
		if err != nil {
			t.Fatal(err)
		}

		return doc.Services
	}

	// dpkg failed: every owner is unknown.
	outputs := debOutputs()
	outputs[cmdDpkgSearch] = "empty.txt"

	want := []Service{previous[0], previous[1]}
	if diff := cmp.Diff(want, collect(t, fakeRunner{outputs: outputs, errs: map[string]error{cmdDpkgSearch: gloutonexec.ErrTimeout}})); diff != "" {
		t.Errorf("after a failure (-want +got):\n%s", diff)
	}

	// dpkg answered: only the owner it could not tell (ghost's) comes from the previous
	// document.
	outputs[cmdDpkgSearch] = "dpkg-search.txt"

	got := collect(t, fakeRunner{outputs: outputs, exitCodes: map[string]int{cmdDpkgSearch: 1}})

	if i := slices.IndexFunc(got, func(s Service) bool { return s.Name == "ghost" }); i < 0 || *got[i].Package != "ghost" {
		t.Errorf("ghost is not its previous entry: %+v", got)
	}

	if i := slices.IndexFunc(got, func(s Service) bool { return s.Name == "postgresql" }); i < 0 || *got[i].Package != "postgresql-16" {
		t.Errorf("postgresql is not the answer of dpkg: %+v", got)
	}
}

const cmdRPMServices = `rpm --query --queryformat [%{FILENAMES}\t%{NAME}\t%{ARCH}\n] --file ` +
	"/usr/bin/openssl /opt/custom/bin/agent /usr/sbin/gone /usr/libexec/libfoo/helper"

func rpmServicesRunner() fakeRunner {
	runner := rpmRunner()
	runner.outputs = maps.Clone(runner.outputs)
	runner.exitCodes = maps.Clone(runner.exitCodes)

	// agent owned by no package, gone removed and its service still running (rpm tells it on
	// stderr only), helper owned by both architectures of a multilib package: rpm exits with
	// the number of paths without an owner.
	runner.outputs[cmdRPMServices] = "rpm-qf-services.txt"
	runner.exitCodes[cmdRPMServices] = 2
	runner.stderrs = map[string]string{cmdRPMServices: "error: file /usr/sbin/gone: No such file or directory"}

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

	if len(doc.Collector.Errors) != 0 {
		t.Errorf("errors = %v", doc.Collector.Errors)
	}
}

func TestCollectRPMServicesFailure(t *testing.T) {
	t.Parallel()

	failures := map[string]func(*fakeRunner){
		"timeout": func(r *fakeRunner) { r.errs = map[string]error{cmdRPMServices: gloutonexec.ErrTimeout} },
		// rpm cannot read its database (locked, damaged): not a missing file.
		"database": func(r *fakeRunner) {
			r.stderrs[cmdRPMServices] += "\nerror: rpmdb open failed"
		},
	}

	for name, fail := range failures {
		runner := rpmServicesRunner()
		fail(&runner)

		doc, err := collectRPMServices(t, runner)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if doc.Services != nil || len(doc.Packages) == 0 || len(doc.Collector.Errors) != 1 || doc.Collector.Errors[0].Source != sourceOwnerPackages {
			t.Errorf("%s: services = %+v, %d packages, errors = %v", name, doc.Services, len(doc.Packages), doc.Collector.Errors)
		}
	}
}

func TestCollectServicesWithoutPackageManager(t *testing.T) {
	t.Parallel()

	c := &collector{options: Options{Services: debServices}}
	doc := Document{PackageManager: PackageManager{Family: FamilyNone}}

	c.collectServices(t.Context(), &doc)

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

	c.collectServices(t.Context(), &doc)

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

	owners, rejected := parseDpkgSearch(output)
	if diff := cmp.Diff(want, owners, cmp.AllowUnexported(owner{})); diff != "" {
		t.Errorf("parseDpkgSearch (-want +got):\n%s", diff)
	}

	// Both paths of each diversion: dpkg's answer for them cannot be trusted.
	wantRejected := map[string]bool{
		"/not/a/package":        true,
		"/bin/sh":               true,
		"/bin/sh.distrib":       true,
		"/usr/sbin/foo":         true,
		"/usr/sbin/foo.distrib": true,
	}
	if diff := cmp.Diff(wantRejected, rejected); diff != "" {
		t.Errorf("rejected (-want +got):\n%s", diff)
	}
}

func TestDebOwnersRejectedLine(t *testing.T) {
	t.Parallel()

	// dpkg answered a line whose package names cannot be read: unknown, not owned by none.
	command := "dpkg-query --search /usr/sbin/odd /sbin/odd /opt/none"
	c := &collector{options: Options{Runner: fakeRunner{
		outputs:   map[string]string{command: "dpkg-search-rejected.txt"},
		exitCodes: map[string]int{command: 1},
	}}}

	owners, err := c.debOwners(t.Context(), []string{"/usr/sbin/odd", "/opt/none"})
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff(map[string]*owner{"/opt/none": nil}, owners, cmp.AllowUnexported(owner{})); diff != "" {
		t.Errorf("debOwners (-want +got):\n%s", diff)
	}
}

func TestExecutableOwner(t *testing.T) {
	t.Parallel()

	link := executable{path: "/usr/bin/x", resolved: "/usr/lib/b/x", exists: true}

	cases := []struct {
		name   string
		owners map[string]*owner
		want   *owner
		ok     bool
	}{
		{"target owned", map[string]*owner{"/usr/bin/x": nil, "/usr/lib/b/x": {name: "b"}}, &owner{name: "b"}, true},
		{"link owned", map[string]*owner{"/usr/bin/x": {name: "a"}, "/usr/lib/b/x": nil}, &owner{name: "a"}, true},
		{"both by one package", map[string]*owner{"/usr/bin/x": {name: "b"}, "/usr/lib/b/x": {name: "b"}}, &owner{name: "b"}, true},
		// A link owned by one package to a file of another: the link's owner provides the
		// command the service runs (redis-server's link to redis-tools' redis-check-rdb).
		{"two packages", map[string]*owner{"/usr/bin/x": {name: "a"}, "/usr/lib/b/x": {name: "b"}}, &owner{name: "a"}, true},
		{"none", map[string]*owner{"/usr/bin/x": nil, "/usr/lib/b/x": nil}, nil, true},
		{"target unknown", map[string]*owner{"/usr/bin/x": nil}, nil, false},
		{"link unknown", map[string]*owner{"/usr/lib/b/x": {name: "b"}}, nil, false},
	}

	for _, tc := range cases {
		got, ok := link.owner(tc.owners)
		if ok != tc.ok || cmp.Diff(tc.want, got, cmp.AllowUnexported(owner{})) != "" {
			t.Errorf("%s: owner = %+v, %v, want %+v, %v", tc.name, got, ok, tc.want, tc.ok)
		}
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

func TestUsableServicesInterpreters(t *testing.T) {
	t.Parallel()

	services := []DiscoveredService{
		{Name: "app", ExePath: "/usr/lib/jvm/java-17-openjdk-amd64/bin/java"},
		{Name: "web", ExePath: "/usr/bin/python3.12"},
		{Name: "rabbitmq", ExePath: "/usr/lib/erlang/erts-15.2/bin/beam.smp"},
		{Name: "front", ExePath: "/usr/bin/node"},
		{Name: "bot", ExePath: "/usr/local/bin/bun"},
		// Not interpreters: services of their own.
		{Name: "phpfpm", ExePath: "/usr/sbin/php-fpm8.3"},
		{Name: "nginx", ExePath: "/usr/sbin/nginx"},
		// A runtime the service's package ships: it tells the package.
		{Name: "elasticsearch", ExePath: "/usr/share/elasticsearch/jdk/bin/java"},
		{Name: "gitlab", ExePath: "/opt/gitlab/embedded/bin/ruby"},
	}

	want := []DiscoveredService{
		{Name: "phpfpm", ExePath: "/usr/sbin/php-fpm8.3"},
		{Name: "nginx", ExePath: "/usr/sbin/nginx"},
		{Name: "elasticsearch", ExePath: "/usr/share/elasticsearch/jdk/bin/java"},
		{Name: "gitlab", ExePath: "/opt/gitlab/embedded/bin/ruby"},
	}
	if diff := cmp.Diff(want, usableServices(services)); diff != "" {
		t.Errorf("usableServices (-want +got):\n%s", diff)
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

	itself := func(path string) string { return path }

	if servicesSignature(a, itself) != servicesSignature(b, itself) {
		t.Error("the order of the services changes the signature")
	}

	if servicesSignature(a, itself) == servicesSignature(moved, itself) {
		t.Error("a moved executable does not change the signature")
	}

	// update-alternatives switched the link: the owner may have changed.
	switched := func(path string) string { return "/etc/alternatives" + path }

	if servicesSignature(a, itself) == servicesSignature(a, switched) {
		t.Error("an executable leading to another file does not change the signature")
	}

	if servicesSignature(nil, itself) != "" {
		t.Error("no service has a signature")
	}
}

func TestSignatureServices(t *testing.T) {
	t.Parallel()

	services := func() []DiscoveredService { return []DiscoveredService{{Name: "a", ExePath: "/usr/bin/a"}} }
	// /usr/bin/a is not on the test hosts: nothing to resolve.
	part := servicesSignature(services(), func(string) string { return "" })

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
