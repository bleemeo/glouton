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
	"hash/fnv"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	securejoin "github.com/cyphar/filepath-securejoin"
)

// sourceOwnerPackages is the collector.errors source of the services' owner packages.
const sourceOwnerPackages = "owner-packages"

// DiscoveredService is a service Glouton discovered on the host, outside containers, with the
// executable it runs: the inventory tells which package owns that executable.
type DiscoveredService struct {
	Name     string
	Instance string
	ExePath  string
}

// owner is the package owning a file; nil in the document when no package does.
type owner struct {
	name string
	arch string
}

// collectServices fills the services and the package owning their executable, with dpkg -S on
// deb and rpm -qf on rpm.
//
// A service whose owner cannot be told keeps its entry of the previous document, as long as it
// runs the same executable; it is left out otherwise, rather than sent without a package, which
// would mean that no package owns it. That holds when the package database cannot be asked at
// all (a timeout, a locked or damaged database), which is listed in collector.errors: the API
// reads a service missing from the document as gone, and such a failure must not hold back
// the packages and pending updates either.
//
// Glouton in a container never asks: dpkg and rpm are not run from it.
func (c *collector) collectServices(ctx context.Context, doc *Document) {
	if c.options.Services == nil || c.options.InContainer || doc.PackageManager.Family == FamilyNone {
		return
	}

	services := usableServices(c.options.Services())
	if len(services) == 0 {
		return
	}

	exes := make([]executable, 0, len(services))
	paths := make([]string, 0, 2*len(services))

	for _, service := range services {
		exe := c.resolveExecutable(service.ExePath)
		exes = append(exes, exe)
		paths = append(paths, exe.paths()...)
	}

	paths = uniquePaths(paths)

	var (
		owners map[string]*owner
		err    error
	)

	switch doc.PackageManager.Family {
	case FamilyDeb:
		owners, err = c.debOwners(ctx, paths)
	case FamilyRPM:
		owners, err = c.rpmOwners(ctx, paths)
	}

	if err != nil {
		// Every owner is unknown: the previous entries are kept.
		c.fail(doc, sourceOwnerPackages, err)
	}

	archs := uniqueArchs(doc.Packages)
	previous := c.previousServices()

	for i, service := range services {
		found, ok := exes[i].owner(owners)
		if !ok {
			if entry, ok := previous[[2]string{service.Name, service.Instance}]; ok && entry.ExePath == service.ExePath {
				doc.Services = append(doc.Services, entry)
			}

			continue
		}

		entry := Service{Name: service.Name, Instance: service.Instance, ExePath: service.ExePath}

		if found != nil {
			entry.Package = new(found.name)

			arch := found.arch
			if arch == "" {
				arch = archs[found.name]
			}

			if arch != "" {
				entry.PackageArch = new(arch)
			}
		}

		doc.Services = append(doc.Services, entry)
	}
}

// previousServices maps the services of the previous document by name and instance.
func (c *collector) previousServices() map[[2]string]Service {
	result := make(map[[2]string]Service, len(c.options.previousServices))

	for _, service := range c.options.previousServices {
		result[[2]string{service.Name, service.Instance}] = service
	}

	return result
}

// executable is the path of a service's executable and the file it leads to once its links are
// followed: discovery takes the path from the command line when it cannot read the process's
// exe link, and a package database records the file under one name only.
type executable struct {
	path     string
	resolved string
	// exists is a resolved path that names an existing file: a path no package owns is told
	// only then, otherwise it is unknown.
	exists bool
}

func (e executable) paths() []string {
	if e.resolved == "" || e.resolved == e.path {
		return []string{e.path}
	}

	return []string{e.path, e.resolved}
}

// owner is the package owning the executable, nil when no package does; ok is false when that
// cannot be told.
//
// The path the service runs comes first: when it is a link owned by one package to a file
// owned by another, the link's owner is the package providing the command the service runs
// (Debian's redis-server ships /usr/bin/redis-server as a link to redis-tools'
// redis-check-rdb). A link owned by no package, as update-alternatives makes them, leads to
// its target's owner.
func (e executable) owner(owners map[string]*owner) (found *owner, ok bool) {
	for _, path := range e.paths() {
		candidate, known := owners[path]
		if !known {
			return nil, false
		}

		if candidate != nil {
			return candidate, true
		}
	}

	// No package owns the path nor its target: told only when the file exists.
	if !e.exists {
		return nil, false
	}

	return nil, true
}

// resolveExecutable follows the links of path, inside the host's root.
func (c *collector) resolveExecutable(path string) executable {
	exe := executable{path: path}

	root := filepath.Clean(c.hostPath("/"))

	joined, err := securejoin.SecureJoin(root, path)
	if err != nil {
		return exe
	}

	info, err := os.Stat(joined)
	if err != nil || info.IsDir() {
		return exe
	}

	resolved := "/" + strings.TrimPrefix(strings.TrimPrefix(joined, root), "/")
	if !literalPath(resolved) {
		return exe
	}

	exe.resolved = resolved
	exe.exists = true

	return exe
}

func uniquePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	result := paths[:0]

	for _, path := range paths {
		if !seen[path] {
			seen[path] = true

			result = append(result, path)
		}
	}

	return result
}

// deletedSuffix is what the kernel appends to the exe link of a process whose executable was
// removed or replaced, as an upgrade does until the service restarts.
const deletedSuffix = " (deleted)"

// interpreterRE matches the executables that run an application rather than being it: the
// package owning them says nothing of the service (a Java application is not openjdk's).
var interpreterRE = regexp.MustCompile(
	`^(java|node|nodejs|deno|bun|erl|beam(\.smp)?|dotnet|mono|pwsh|` +
		`(python|pypy|ruby|perl|php|lua|tclsh)[0-9.]*|sh|bash|dash|zsh|ksh)$`,
)

// sharedInterpreter tells an executable that is an interpreter shared by the host's
// applications. Under /opt and /usr/share, a package ships the runtime of its own application,
// which it owns (Elasticsearch's /usr/share/elasticsearch/jdk, GitLab's /opt/gitlab/embedded):
// such an interpreter tells the service's package.
func sharedInterpreter(path string) bool {
	if !interpreterRE.MatchString(filepath.Base(path)) {
		return false
	}

	return !strings.HasPrefix(path, "/opt/") && !strings.HasPrefix(path, "/usr/share/")
}

// usableServices keeps the services with an executable path a package database can be asked
// about, once per name and instance, and not run by a shared interpreter. The executable of a
// service an upgrade replaced is the file now at its path.
func usableServices(services []DiscoveredService) []DiscoveredService {
	seen := make(map[[2]string]bool, len(services))
	result := make([]DiscoveredService, 0, len(services))

	for _, service := range services {
		key := [2]string{service.Name, service.Instance}
		service.ExePath = strings.TrimSuffix(service.ExePath, deletedSuffix)

		if service.Name == "" || !literalPath(service.ExePath) || sharedInterpreter(service.ExePath) || seen[key] {
			continue
		}

		seen[key] = true

		result = append(result, service)
	}

	return result
}

// literalPath tells an absolute path a package database can be asked about and whose answer
// can be read back: dpkg -S reads its arguments as patterns, and writes "package: path" lines,
// "package, package: path" when several packages own it.
func literalPath(path string) bool {
	return strings.HasPrefix(path, "/") &&
		!strings.ContainsAny(path, "*?[\\\n") &&
		!strings.Contains(path, ": ") &&
		!strings.Contains(path, ", ")
}

// uniqueArchs maps the name of each installed package to its architecture, when only one
// architecture of it is installed.
func uniqueArchs(packages []Package) map[string]string {
	archs := make(map[string]string, len(packages))
	ambiguous := make(map[string]bool)

	for _, pkg := range packages {
		if arch, ok := archs[pkg.Name]; ok && arch != pkg.Arch {
			ambiguous[pkg.Name] = true
		}

		archs[pkg.Name] = pkg.Arch
	}

	for name := range ambiguous {
		delete(archs, name)
	}

	return archs
}

// usrMergeAlias is the other name of a path on a host whose /bin, /sbin and /lib* are links to
// /usr: the kernel reports the executable under /usr, while dpkg may have recorded it at the
// root (Debian 12, Ubuntu 22.04 and 24.04) or the other way around. Empty when there is none.
func usrMergeAlias(path string) string {
	for _, dir := range []string{"/bin/", "/sbin/", "/lib/", "/lib32/", "/lib64/", "/libx32/"} {
		if rest, ok := strings.CutPrefix(path, "/usr"+dir); ok {
			return dir + rest
		}

		if rest, ok := strings.CutPrefix(path, dir); ok {
			return "/usr" + dir + rest
		}
	}

	return ""
}

// debOwners asks dpkg which package owns each path, in one call: dpkg reads its file lists
// once for all of them. A path no package owns maps to nil; a path missing from the result is
// unknown.
func (c *collector) debOwners(ctx context.Context, paths []string) (map[string]*owner, error) {
	args := []string{"--search"}

	for _, path := range paths {
		args = append(args, path)

		if alias := usrMergeAlias(path); alias != "" {
			args = append(args, alias)
		}
	}

	output, err := c.run(ctx, "dpkg-query", args...)

	// Exit status 1 is a path no package owns; the others are listed on the output.
	var exitErr interface{ ExitCode() int }
	if err != nil && (!errors.As(err, &exitErr) || exitErr.ExitCode() != 1) {
		if unavailable(err) {
			return nil, err
		}

		return nil, fmt.Errorf("dpkg-query --search: %w", err)
	}

	found, rejected := parseDpkgSearch(string(output))
	owners := make(map[string]*owner, len(paths))

	for _, path := range paths {
		alias := usrMergeAlias(path)

		// dpkg answered a line this parser could not read: the owner is unknown, not none.
		if rejected[path] || (alias != "" && rejected[alias]) {
			continue
		}

		candidates := found[path]
		if len(candidates) == 0 && alias != "" {
			candidates = found[alias]
		}

		if len(candidates) == 0 {
			owners[path] = nil

			continue
		}

		if found := sameOwner(candidates); found != nil {
			owners[path] = found
		}
	}

	return owners, nil
}

// sameOwner is the package owning a file, nil when several packages do: none of them can be
// told the one. The architectures of a multi-arch package (libfoo:amd64 and libfoo:i386
// sharing a file) are the same package, its architecture left untold.
func sameOwner(candidates []owner) *owner {
	found := candidates[0]

	for _, candidate := range candidates[1:] {
		if candidate.name != found.name {
			return nil
		}

		if candidate.arch != found.arch {
			found.arch = ""
		}
	}

	return &found
}

// parseDpkgSearch reads dpkg -S: "package[:arch][, package…]: path" per line. A line naming a
// path whose package names cannot be read marks the path rejected.
//
// Diversion lines ("diversion by dash from: /bin/sh", "local diversion to:
// /usr/sbin/x.distrib") mark both of their paths rejected: dpkg keeps answering the diverted
// path with its package although the package's file now lives at the "to" path, and the file
// at the diverted path may be anyone's, so neither owner can be told.
func parseDpkgSearch(output string) (owners map[string][]owner, rejected map[string]bool) {
	owners = make(map[string][]owner)
	rejected = make(map[string]bool)

	for line := range strings.Lines(output) {
		line = strings.TrimRight(line, "\n")

		if strings.HasPrefix(line, "diversion by ") || strings.HasPrefix(line, "local diversion ") {
			if _, path, ok := strings.Cut(line, ": "); ok && strings.HasPrefix(path, "/") {
				rejected[path] = true
			}

			continue
		}

		packages, path, ok := strings.Cut(line, ": ")
		if !ok || !strings.HasPrefix(path, "/") {
			continue
		}

		var found []owner

		for pkg := range strings.SplitSeq(packages, ", ") {
			name, arch, _ := strings.Cut(pkg, ":")
			if !validPackageName(name) || strings.ContainsAny(arch, " :") {
				found = nil

				break
			}

			found = append(found, owner{name: name, arch: arch})
		}

		if found == nil {
			rejected[path] = true

			continue
		}

		owners[path] = append(owners[path], found...)
	}

	return owners, rejected
}

// validPackageName tells a Debian package name: lowercase letters, digits and "+-.", starting
// with a letter or a digit.
func validPackageName(name string) bool {
	if name == "" {
		return false
	}

	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case i > 0 && (r == '+' || r == '-' || r == '.'):
		default:
			return false
		}
	}

	return true
}

// rpmNoSuchFile is what rpm -qf writes on stderr for a path that does not exist: "error: file
// /x: No such file or directory" (commands run in the C locale).
const rpmNoSuchFile = "No such file or directory"

// rpmNotOwned is how rpm -qf answers a path no package owns, on its output: "file /x is not
// owned by any package".
const rpmNotOwned = " is not owned by any package"

// rpmOwners asks rpm which package owns each path, in one call: rpm opens its database once
// for all of them. rpm answers a path with the packages owning it, not with the path, so the
// query lists every file of those packages, and a path is matched to the packages listing it.
// A path rpm cannot find is told on its stderr only, and stays unknown.
func (c *collector) rpmOwners(ctx context.Context, paths []string) (map[string]*owner, error) {
	args := append([]string{"--query", "--queryformat", `[%{FILENAMES}\t%{NAME}\t%{ARCH}\n]`, "--file"}, paths...)

	output, err := c.runFullStderr(ctx, "rpm", args...)
	if err != nil {
		if unavailable(err) {
			return nil, err
		}

		// rpm exits with the number of paths it found no owner of: only a path that does not
		// exist may be on its stderr. Anything else is rpm failing (a timeout, a locked or
		// damaged database).
		if !rpmOnlyMissingFiles(err) {
			return nil, fmt.Errorf("rpm --query --file: %w", err)
		}
	}

	return parseRPMFiles(string(output), paths), nil
}

// rpmOnlyMissingFiles tells an rpm that exited with an error for paths that do not exist or
// that no package owns, and for nothing else.
func rpmOnlyMissingFiles(err error) bool {
	var exitErr interface{ ExitCode() int }
	if !errors.As(err, &exitErr) {
		return false
	}

	// The runner ends the error with what rpm wrote on stderr: "exit status 1: error: …".
	_, stderr, _ := strings.Cut(err.Error(), ": ")

	for line := range strings.Lines(stderr) {
		if line = strings.TrimSpace(line); line != "" && !strings.Contains(line, rpmNoSuchFile) {
			return false
		}
	}

	return true
}

// parseRPMFiles reads the "FILENAME\tNAME\tARCH" lines and the not-owned lines of rpm -qf, and
// maps each path to its owner (see sameOwner), nil when rpm told that no package owns it.
func parseRPMFiles(output string, paths []string) map[string]*owner {
	candidates := make(map[string][]owner, len(paths))
	notOwned := make(map[string]bool)

	for _, path := range paths {
		candidates[path] = nil
	}

	for line := range strings.Lines(output) {
		line = strings.TrimRight(line, "\n")

		if rest, ok := strings.CutPrefix(line, "file "); ok {
			if path, ok := strings.CutSuffix(rest, rpmNotOwned); ok {
				notOwned[path] = true
			}

			continue
		}

		// A file name may hold a tab: the name and the architecture are the last two fields.
		rest, arch, ok := strings.CutLast(line, "\t")
		if !ok {
			continue
		}

		file, name, ok := strings.CutLast(rest, "\t")
		if _, wanted := candidates[file]; ok && wanted && name != "" {
			candidates[file] = append(candidates[file], owner{name: name, arch: arch})
		}
	}

	owners := make(map[string]*owner, len(paths))

	for path, found := range candidates {
		switch {
		case len(found) > 0:
			if found := sameOwner(found); found != nil {
				owners[path] = found
			}
		case notOwned[path]:
			owners[path] = nil
		}
	}

	return owners
}

// servicesSignature sums up the discovered services: a new service, or one whose executable
// moved or now leads to another file (update-alternatives switched it), is worth a collection.
// resolve follows the links of an executable's path.
func servicesSignature(services []DiscoveredService, resolve func(path string) string) string {
	usable := usableServices(services)
	if len(usable) == 0 {
		return ""
	}

	hash := fnv.New64a()

	keys := make([]string, 0, len(usable))
	for _, service := range usable {
		keys = append(keys, service.Name+"\x00"+service.Instance+"\x00"+service.ExePath+"\x00"+resolve(service.ExePath))
	}

	slices.Sort(keys)

	for _, key := range keys {
		_, _ = hash.Write([]byte(key + "\n"))
	}

	return fmt.Sprintf("services:%x", hash.Sum64())
}
