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
	"slices"
	"strings"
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
// deb and rpm -qf on rpm. A service whose owner cannot be told is left out rather than sent
// without a package, which would mean that no package owns it.
func (c *collector) collectServices(ctx context.Context, doc *Document) {
	if c.options.Services == nil || doc.PackageManager.Family == FamilyNone {
		return
	}

	services := usableServices(c.options.Services())
	if len(services) == 0 {
		return
	}

	paths := make([]string, 0, len(services))
	for _, service := range services {
		paths = append(paths, service.ExePath)
	}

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
		c.fail(doc, sourceOwnerPackages, err)

		return
	}

	archs := uniqueArchs(doc.Packages)

	for _, service := range services {
		found, ok := owners[service.ExePath]
		if !ok {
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

// usableServices keeps the services with an executable path a package database can be asked
// about, once per name and instance.
func usableServices(services []DiscoveredService) []DiscoveredService {
	seen := make(map[[2]string]bool, len(services))
	result := make([]DiscoveredService, 0, len(services))

	for _, service := range services {
		key := [2]string{service.Name, service.Instance}

		// dpkg -S reads its arguments as patterns: a path must be literal.
		if service.Name == "" || !strings.HasPrefix(service.ExePath, "/") || strings.ContainsAny(service.ExePath, "*?[\\\n") || seen[key] {
			continue
		}

		seen[key] = true

		result = append(result, service)
	}

	return result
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

	found := parseDpkgSearch(string(output))
	owners := make(map[string]*owner, len(paths))

	for _, path := range paths {
		candidates := found[path]
		if len(candidates) == 0 {
			candidates = found[usrMergeAlias(path)]
		}

		switch len(candidates) {
		case 0:
			owners[path] = nil
		case 1:
			owners[path] = &candidates[0]
		default:
			// Several packages own the same file: none of them can be told the one.
		}
	}

	return owners, nil
}

// parseDpkgSearch reads dpkg -S: "package[:arch][, package…]: path" per line, and diversion
// lines, which are skipped.
func parseDpkgSearch(output string) map[string][]owner {
	result := make(map[string][]owner)

	for line := range strings.Lines(output) {
		line = strings.TrimRight(line, "\n")

		if strings.HasPrefix(line, "diversion by ") {
			continue
		}

		packages, path, ok := strings.Cut(line, ": ")
		if !ok || !strings.HasPrefix(path, "/") {
			continue
		}

		for pkg := range strings.SplitSeq(packages, ", ") {
			name, arch, _ := strings.Cut(strings.TrimSpace(pkg), ":")
			if name != "" {
				result[path] = append(result[path], owner{name: name, arch: arch})
			}
		}
	}

	return result
}

// rpmOwners asks rpm which package owns each path, one call each: rpm answers without the
// path, and a lookup in its index is quick.
func (c *collector) rpmOwners(ctx context.Context, paths []string) (map[string]*owner, error) {
	owners := make(map[string]*owner, len(paths))

	for _, path := range paths {
		output, err := c.run(ctx, "rpm", "--query", "--file", "--queryformat", `%{NAME}\t%{ARCH}\n`, path)

		switch {
		case err == nil:
			lines := strings.Split(strings.TrimSpace(string(output)), "\n")
			if len(lines) != 1 {
				// Several packages own the same file: none of them can be told the one.
				continue
			}

			name, arch, ok := strings.Cut(lines[0], "\t")
			if !ok || name == "" {
				continue
			}

			owners[path] = &owner{name: name, arch: arch}
		case strings.Contains(string(output), "is not owned by any package"):
			owners[path] = nil
		case unavailable(err):
			return nil, err
		default:
			// The file is gone (a service upgraded and not restarted yet), or rpm failed on
			// it: unknown.
		}
	}

	return owners, nil
}

// servicesSignature sums up the discovered services: a new service, or one whose executable
// moved, is worth a collection.
func servicesSignature(services []DiscoveredService) string {
	usable := usableServices(services)
	if len(usable) == 0 {
		return ""
	}

	hash := fnv.New64a()

	keys := make([]string, 0, len(usable))
	for _, service := range usable {
		keys = append(keys, service.Name+"\x00"+service.Instance+"\x00"+service.ExePath)
	}

	slices.Sort(keys)

	for _, key := range keys {
		_, _ = hash.Write([]byte(key + "\n"))
	}

	return fmt.Sprintf("services:%x", hash.Sum64())
}
