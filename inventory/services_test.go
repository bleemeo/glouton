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
	"testing"
	"time"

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
		// Left out: no executable, a pattern dpkg would expand, the same service twice.
		{Name: "nginx"},
		{Name: "weird", ExePath: "/usr/bin/x*"},
		{Name: "docker", ExePath: "/usr/bin/dockerd"},
	}
}

const cmdDpkgSearch = "dpkg-query --search /usr/lib/postgresql/16/bin/postgres /lib/postgresql/16/bin/postgres /usr/bin/dockerd /bin/dockerd /usr/bin/telnet /bin/telnet /opt/app/bin/app"

func collectDebServices(t *testing.T, runner fakeRunner) Document {
	t.Helper()

	doc, err := Collect(t.Context(), Options{
		HostRootPath:   debHost(t),
		Runner:         runner,
		GloutonVersion: "26.12.01.000000",
		Services:       debServices,
		Now:            func() time.Time { return time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC) },
		KernelRelease:  func() (string, error) { return "7.0.0-42-generic", nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	validate(t, doc)

	return doc
}

func TestCollectDebServices(t *testing.T) {
	t.Parallel()

	outputs := debOutputs()
	outputs[cmdDpkgSearch] = "dpkg-search.txt"

	// Exit status 1: some paths are owned by no package.
	doc := collectDebServices(t, fakeRunner{outputs: outputs, exitCodes: map[string]int{cmdDpkgSearch: 1}})

	want := []Service{
		{Name: "custom", Instance: "app", ExePath: "/opt/app/bin/app", Package: nil},
		// The architecture comes from the installed packages when dpkg does not tell it.
		{Name: "docker", ExePath: "/usr/bin/dockerd", Package: new("docker-ce"), PackageArch: new("amd64")},
		{Name: "postgresql", ExePath: "/usr/lib/postgresql/16/bin/postgres", Package: new("postgresql-16"), PackageArch: new("amd64")},
		{Name: "telnet", ExePath: "/usr/bin/telnet", Package: new("telnet"), PackageArch: new("amd64")},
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

	// A failure that is not "no path found": no service is sent, rather than all of them
	// without a package.
	doc := collectDebServices(t, fakeRunner{outputs: outputs, exitCodes: map[string]int{cmdDpkgSearch: 2}})

	if doc.Services != nil {
		t.Errorf("services = %+v", doc.Services)
	}

	if len(doc.Collector.Errors) != 1 || doc.Collector.Errors[0].Source != sourceOwnerPackages {
		t.Errorf("errors = %v", doc.Collector.Errors)
	}

	// Glouton in a container cannot run dpkg: the same, and the reason told.
	doc = collectDebServices(t, fakeRunner{outputs: debOutputs()})

	if doc.Services != nil || len(doc.Collector.Errors) != 1 || doc.Collector.Errors[0].Source != sourceOwnerPackages {
		t.Errorf("services = %+v, errors = %v", doc.Services, doc.Collector.Errors)
	}
}

func rpmQueryFile(path string) string {
	return "rpm --query --file --queryformat %{NAME}\\t%{ARCH}\\n " + path
}

func TestCollectRPMServices(t *testing.T) {
	t.Parallel()

	runner := rpmRunner()
	runner.outputs = maps.Clone(runner.outputs)
	runner.exitCodes = maps.Clone(runner.exitCodes)

	runner.outputs[rpmQueryFile("/usr/bin/openssl")] = "rpm-qf-openssl.txt"
	runner.outputs[rpmQueryFile("/opt/custom/bin/agent")] = "rpm-qf-not-owned.txt"
	runner.exitCodes[rpmQueryFile("/opt/custom/bin/agent")] = 1
	// Removed by an upgrade, the service not restarted yet: rpm tells nothing on its output.
	runner.outputs[rpmQueryFile("/usr/sbin/gone")] = "empty.txt"
	runner.exitCodes[rpmQueryFile("/usr/sbin/gone")] = 1

	doc, err := Collect(t.Context(), Options{
		HostRootPath: rpmHost(t),
		Runner:       runner,
		Services: func() []DiscoveredService {
			return []DiscoveredService{
				{Name: "openssl", ExePath: "/usr/bin/openssl"},
				{Name: "agent", ExePath: "/opt/custom/bin/agent"},
				{Name: "gone", ExePath: "/usr/sbin/gone"},
			}
		},
		Now:           func() time.Time { return time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC) },
		KernelRelease: func() (string, error) { return "5.14.0-570.el9.x86_64", nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	validate(t, doc)

	want := []Service{
		{Name: "agent", ExePath: "/opt/custom/bin/agent", Package: nil},
		{Name: "openssl", ExePath: "/usr/bin/openssl", Package: new("openssl"), PackageArch: new("x86_64")},
	}
	if diff := cmp.Diff(want, doc.Services); diff != "" {
		t.Errorf("services (-want +got):\n%s", diff)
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
		"libc6:amd64, libc6:i386: /usr/share/doc/libc6\n" +
		"openssh-server: /usr/sbin/sshd\n"

	want := map[string][]owner{
		"/usr/share/doc/libc6": {{name: "libc6", arch: "amd64"}, {name: "libc6", arch: "i386"}},
		"/usr/sbin/sshd":       {{name: "openssh-server"}},
	}
	if diff := cmp.Diff(want, parseDpkgSearch(output), cmp.AllowUnexported(owner{})); diff != "" {
		t.Errorf("parseDpkgSearch (-want +got):\n%s", diff)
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
