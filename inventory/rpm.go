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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bleemeo/glouton/utils/gloutonexec"
)

// rpmDatabases are the files of an rpm database: SQLite (EL9, Fedora), Berkeley DB (EL8) or
// ndb, in /var/lib/rpm or /usr/lib/sysimage/rpm.
var rpmDatabases = []string{ //nolint:gochecknoglobals
	"var/lib/rpm/rpmdb.sqlite",
	"var/lib/rpm/Packages",
	"var/lib/rpm/Packages.db",
	"usr/lib/sysimage/rpm/rpmdb.sqlite",
	"usr/lib/sysimage/rpm/Packages.db",
}

// rpmQueryFormat is one package per line, tab-separated; rpm writes (none) for a missing value.
const rpmQueryFormat = `%{NAME}\t%{EPOCH}\t%{VERSION}\t%{RELEASE}\t%{ARCH}\t%{SOURCERPM}\t%{INSTALLTIME}\n`

// dnfUpdatesAvailable is dnf check-update's exit code when there are updates: not a failure.
const dnfUpdatesAvailable = 100

// errRPMInContainer is why an rpm host has no inventory when Glouton runs in a container: the
// database is only read through rpm, which is the host's.
var errRPMInContainer = errors.New("rpm is not run from Glouton's container")

type rpmPackage struct {
	name, version, release, arch string
	epoch                        *int
	sourceName, sourceVersion    string
	installedAt                  *time.Time
}

func (p rpmPackage) key() string { return p.name + "." + p.arch }

func (p rpmPackage) epochValue() int {
	if p.epoch == nil {
		return 0
	}

	return *p.epoch
}

func (c *collector) isRPMHost() bool {
	return slices.ContainsFunc(rpmDatabases, c.exists)
}

// rpmPending is the candidate of a package to update; version is its version-release.
type rpmPending struct {
	epoch         int
	version, repo string
}

// rpmAdvisory is an advisory and the build of the package that fixes it.
type rpmAdvisory struct {
	advisory         Advisory
	epoch            int
	version, release string
}

// collectRPM reads the packages from rpm, their repository and the pending updates from dnf
// (from its cache only: Glouton never refreshes the host's metadata), the locks from the
// versionlock files and the reboot state from needs-restarting.
//
// It fails when the packages cannot be listed (rpm does not run from a container), or when dnf
// check-update or dnf updateinfo ran and failed: see Collect. A dnf without a cache of its
// repositories is not such a failure: the document is marked PendingUnknown.
func (c *collector) collectRPM(ctx context.Context, doc *Document) error {
	doc.PackageManager = PackageManager{Family: FamilyRPM, VersionFormat: "rpm"}

	packages, err := c.rpmPackages(ctx)
	if err == nil && len(packages) == 0 {
		err = errNoPackages
	}

	if err != nil {
		if errors.Is(err, gloutonexec.ErrExecutionSkipped) {
			err = errRPMInContainer
		}

		return fmt.Errorf("list the installed packages (rpm): %w", err)
	}

	origins, err := c.dnfOrigins(ctx)
	if err != nil {
		c.fail(doc, "dnf-repoquery", err)
	}

	extras, err := c.dnfExtras(ctx)
	if err != nil {
		c.fail(doc, "dnf-list-extras", err)
	}

	pending, err := c.dnfCheckUpdate(ctx)
	if err != nil {
		if !c.pendingNeverKnown(doc, err) {
			return fmt.Errorf("list the pending updates (dnf check-update): %w", err)
		}

		c.fail(doc, "dnf-check-update", err)
	}

	advisories, err := c.dnfSecurityAdvisories(ctx)
	if err != nil {
		// Without the advisories every security update would be told as an ordinary one.
		if !c.pendingNeverKnown(doc, err) {
			return fmt.Errorf("list the security advisories (dnf updateinfo): %w", err)
		}

		c.fail(doc, "dnf-updateinfo", err)
	}

	locked := c.versionLocks()

	if refreshedAt := c.dnfCacheRefreshedAt(); !refreshedAt.IsZero() {
		doc.PackageManager.MetadataRefreshedAt = &refreshedAt
	}

	newest := newestInstalled(packages)

	for i, pkg := range packages {
		if pkg.name == "rpm" {
			doc.OS.Arch = pkg.arch
		}

		entry := Package{
			Name:          pkg.name,
			Version:       pkg.version + "-" + pkg.release,
			Epoch:         pkg.epoch,
			Arch:          pkg.arch,
			SourceName:    pkg.sourceName,
			SourceVersion: pkg.sourceVersion,
			InstalledAt:   pkg.installedAt,
			Origin:        origins[pkg.key()+"-"+pkg.version+"-"+pkg.release],
			Obsolete:      extras[pkg.key()+"-"+pkg.version+"-"+pkg.release],
			Held:          locked(pkg.name),
		}

		// Several versions of a package may be installed (the kernels, kept by installonly):
		// dnf proposes an update of the newest one, the older ones are not what it replaces.
		if update, ok := pending[pkg.key()]; ok && newest[pkg.key()] == i {
			entry.PendingVersion = update.version
			entry.PendingOrigin = PendingUpdates
			entry.PendingAdvisories = pendingAdvisories(pkg, update, advisories[pkg.key()])

			if len(entry.PendingAdvisories) > 0 {
				entry.PendingOrigin = PendingSecurity
			}
		}

		doc.Packages = append(doc.Packages, entry)
	}

	c.rpmKernelAndReboot(ctx, doc, packages)

	return nil
}

// newestInstalled answers the index of the newest installed version of each package, by
// "name.arch".
func newestInstalled(packages []rpmPackage) map[string]int {
	newest := make(map[string]int, len(packages))

	for i, pkg := range packages {
		j, ok := newest[pkg.key()]
		if !ok {
			newest[pkg.key()] = i

			continue
		}

		other := packages[j]
		if compareRPMEVR(pkg.epochValue(), pkg.version, pkg.release, other.epochValue(), other.version, other.release) > 0 {
			newest[pkg.key()] = i
		}
	}

	return newest
}

// pendingAdvisories answers the advisories the update fixes: those of every build above the
// installed one, up to the candidate. An advisory names the build that fixes it, which the
// candidate may have superseded since.
func pendingAdvisories(pkg rpmPackage, update rpmPending, advisories []rpmAdvisory) []Advisory {
	var fixed []Advisory

	candidateVersion, candidateRelease, _ := strings.Cut(update.version, "-")

	for _, advisory := range advisories {
		if compareRPMEVR(advisory.epoch, advisory.version, advisory.release, pkg.epochValue(), pkg.version, pkg.release) <= 0 {
			continue
		}

		if compareRPMEVR(advisory.epoch, advisory.version, advisory.release, update.epoch, candidateVersion, candidateRelease) > 0 {
			continue
		}

		if !slices.Contains(fixed, advisory.advisory) {
			fixed = append(fixed, advisory.advisory)
		}
	}

	slices.SortFunc(fixed, func(a, b Advisory) int { return strings.Compare(a.ID, b.ID) })

	return fixed
}

// dnfNoCache is what dnf4 and dnf5 answer to --cacheonly when a repository has no metadata in
// the cache: the host never refreshed it (no dnf-makecache timer), or cleaned it.
const dnfNoCache = "Cache-only enabled but no cache"

// pendingNeverKnown tells a failure of dnf that leaves the pending updates unknown without
// making the document wrong: the host has no dnf, or dnf has no cache, which marks the document
// PendingUnknown. Any other failure (a timeout, a locked database) fails the collection.
func (c *collector) pendingNeverKnown(doc *Document, err error) bool {
	if unavailable(err) {
		return true
	}

	// The runner ends the error with the first line dnf wrote on stderr.
	if strings.Contains(err.Error(), dnfNoCache) {
		doc.PendingUnknown = true

		return true
	}

	return false
}

func (c *collector) rpmPackages(ctx context.Context) ([]rpmPackage, error) {
	output, err := c.run(ctx, "rpm", "-qa", "--queryformat", rpmQueryFormat)
	if err != nil {
		return nil, err
	}

	var packages []rpmPackage

	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), "\t")
		// gpg-pubkey entries are the repositories' keys, not packages.
		if len(fields) != 7 || fields[0] == "gpg-pubkey" || fields[4] == "(none)" {
			continue
		}

		pkg := rpmPackage{name: fields[0], version: fields[2], release: fields[3], arch: fields[4]}

		if epoch, err := strconv.Atoi(fields[1]); err == nil {
			pkg.epoch = &epoch
		}

		pkg.sourceName, pkg.sourceVersion = parseSourceRPM(fields[5])
		if pkg.sourceName == "" {
			pkg.sourceName, pkg.sourceVersion = pkg.name, pkg.version+"-"+pkg.release
		}

		if seconds, err := strconv.ParseInt(fields[6], 10, 64); err == nil && seconds > 0 {
			pkg.installedAt = new(time.Unix(seconds, 0).UTC())
		}

		packages = append(packages, pkg)
	}

	return packages, nil
}

// parseSourceRPM splits "openssl-3.2.2-6.el9_6.src.rpm" into "openssl" and "3.2.2-6.el9_6".
func parseSourceRPM(source string) (string, string) {
	source = strings.TrimSuffix(strings.TrimSuffix(source, ".src.rpm"), ".nosrc.rpm")

	release := strings.LastIndex(source, "-")
	if release <= 0 {
		return "", ""
	}

	version := strings.LastIndex(source[:release], "-")
	if version <= 0 {
		return "", ""
	}

	return source[:version], source[version+1:]
}

// dnfOrigins answers the repository each installed package came from, by
// "name.arch-version-release".
func (c *collector) dnfOrigins(ctx context.Context) (map[string]string, error) {
	// Space-separated: neither part holds one. dnf5 needs the \n, dnf4 adds its own newline and
	// may print the \n as is: it is trimmed.
	output, err := c.run(ctx, "dnf", "--cacheonly", "--quiet", "repoquery", "--installed", "--queryformat", `%{name}.%{arch}-%{version}-%{release} %{from_repo}\n`)
	if err != nil {
		return nil, err
	}

	origins := make(map[string]string)

	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		fields := strings.Fields(strings.TrimSuffix(strings.TrimSpace(scanner.Text()), `\n`))
		if len(fields) != 2 {
			continue
		}

		if repo := fields[1]; repo != "<unknown>" && repo != "@System" {
			origins[fields[0]] = repo
		}
	}

	return origins, nil
}

// dnfExtras answers the installed packages no enabled repository provides, by
// "name.arch-version-release": of several installed versions (the kernels), a repository may
// still provide the newest ones.
func (c *collector) dnfExtras(ctx context.Context) (map[string]bool, error) {
	output, err := c.run(ctx, "dnf", "--cacheonly", "--quiet", "list", "--extras")
	if err != nil {
		return nil, err
	}

	extras := make(map[string]bool)

	for _, entry := range dnfEntries(output) {
		_, version := splitEpoch(entry[1])
		extras[entry[0]+"-"+version] = true
	}

	return extras, nil
}

// dnfCheckUpdate answers the candidate of each package to update, by "name.arch". dnf exits
// with 100 when there are updates.
func (c *collector) dnfCheckUpdate(ctx context.Context) (map[string]rpmPending, error) {
	output, err := c.run(ctx, "dnf", "--cacheonly", "--quiet", "check-update")
	if err != nil && exitCode(err) != dnfUpdatesAvailable {
		return nil, err
	}

	pending := make(map[string]rpmPending)

	for _, entry := range dnfEntries(output) {
		epoch, version := splitEpoch(entry[1])
		pending[entry[0]] = rpmPending{epoch: epoch, version: version, repo: entry[2]}
	}

	return pending, nil
}

// dnfEntryVersion is the version column of dnf's lists: [epoch:]version-release.
var dnfEntryVersion = regexp.MustCompile(`^(\d+:)?[^-\s]+-\S+$`)

// dnfEntries reads the "name.arch  [epoch:]version-release  repository" triples of dnf's lists.
// They are read as a stream of words, because dnf wraps a long name on its own line; a section
// header ("Obsoleting Packages", "Extra Packages") is skipped as a word that does not fit.
func dnfEntries(output []byte) [][3]string {
	var (
		entries [][3]string
		words   []string
	)

	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "Obsoleting") {
			break
		}

		words = append(words, strings.Fields(line)...)
	}

	for i := 0; i+2 < len(words); {
		name, version, repo := words[i], words[i+1], words[i+2]
		if !strings.Contains(name, ".") || !dnfEntryVersion.MatchString(version) {
			i++

			continue
		}

		entries = append(entries, [3]string{name, version, repo})
		i += 3
	}

	return entries
}

// splitEpoch splits "[epoch:]version-release"; dnf leaves out an epoch of 0.
func splitEpoch(version string) (int, string) {
	before, after, found := strings.Cut(version, ":")
	if !found {
		return 0, version
	}

	epoch, _ := strconv.Atoi(before)

	return epoch, after
}

// nevra is name-[epoch:]version-release.arch, as advisories name the packages they fix.
var nevra = regexp.MustCompile(`^(.+)-(?:(\d+):)?([^-:]+)-([^-]+)\.([^.]+)$`)

// dnfSecurityAdvisories answers the security advisories of the builds newer than the installed
// packages, by "name.arch". dnf4 writes "ID Severity/Sec. NEVRA", dnf5
// "ID security Severity NEVRA Issued".
func (c *collector) dnfSecurityAdvisories(ctx context.Context) (map[string][]rpmAdvisory, error) {
	output, err := c.run(ctx, "dnf", "--cacheonly", "--quiet", "updateinfo", "list", "--security")
	if err != nil {
		return nil, err
	}

	advisories := make(map[string][]rpmAdvisory)

	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 || !strings.Contains(fields[0], "-") || fields[0] == "Name" {
			continue
		}

		advisory := Advisory{ID: fields[0]}

		switch {
		case strings.Contains(fields[1], "/"):
			advisory.Severity, _, _ = strings.Cut(fields[1], "/")
		case fields[1] == "security" && len(fields) > 3:
			advisory.Severity = fields[2]
		}

		if advisory.Severity == "None" {
			advisory.Severity = ""
		}

		for _, field := range fields[1:] {
			match := nevra.FindStringSubmatch(field)
			if match == nil {
				continue
			}

			// No epoch is an epoch of 0.
			epoch, _ := strconv.Atoi(match[2])

			key := match[1] + "." + match[5]
			advisories[key] = append(advisories[key], rpmAdvisory{advisory: advisory, epoch: epoch, version: match[3], release: match[4]})

			break
		}
	}

	return advisories, nil
}

// versionLocks reads dnf's versionlock files (dnf4's versionlock.list, dnf5's
// versionlock.toml), so that no plugin command has to run; it answers whether a package name
// is locked.
func (c *collector) versionLocks() func(name string) bool {
	var lines []string

	if content, err := os.ReadFile(c.hostPath("etc/dnf/plugins/versionlock.list")); err == nil {
		for line := range strings.SplitSeq(string(content), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "!") {
				lines = append(lines, line)
			}
		}
	}

	names := make(map[string]bool)

	if content, err := os.ReadFile(c.hostPath("etc/dnf/versionlock.toml")); err == nil {
		for line := range strings.SplitSeq(string(content), "\n") {
			key, value, found := strings.Cut(line, "=")
			if found && strings.TrimSpace(key) == "name" {
				names[strings.Trim(strings.TrimSpace(value), `"'`)] = true
			}
		}
	}

	return func(name string) bool {
		if names[name] {
			return true
		}

		// "openssl-libs-1:3.2.2-6.el9_6.*" locks openssl-libs, not openssl: what follows the
		// name is a version, which starts with a digit.
		for _, line := range lines {
			rest, found := strings.CutPrefix(line, name+"-")
			if found && rest != "" && isDigit(rest[0]) {
				return true
			}
		}

		return false
	}
}

// dnfCacheMetadata are the files of dnf's system cache (dnf4 and dnf5) dated by the host when it
// refreshes a repository: repomd.xml when it is downloaded, and the primary metadata, which dnf
// dates again each time it checks that the repository did not change.
var dnfCacheMetadata = []string{ //nolint:gochecknoglobals
	"var/cache/dnf/*/repodata/repomd.xml",
	"var/cache/dnf/*/repodata/*primary.xml*",
	"var/cache/libdnf5/*/repodata/repomd.xml",
	"var/cache/libdnf5/*/repodata/*primary.xml*",
}

// dnfCacheRefreshedAt is when the host last refreshed a repository of dnf's system cache.
func (c *collector) dnfCacheRefreshedAt() time.Time {
	var newest time.Time

	for _, pattern := range dnfCacheMetadata {
		matches, _ := filepath.Glob(c.hostPath(pattern))
		for _, match := range matches {
			if info, err := os.Stat(match); err == nil && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
		}
	}

	return newest.UTC()
}

// rpmKernelPackages are the packages holding a kernel: the RHEL kernel, Oracle's UEK and the
// other variants, with their -core package from EL8 (the package without -core is then a
// metapackage of the same version).
var rpmKernelPackages = map[string]bool{ //nolint:gochecknoglobals
	"kernel": true, "kernel-core": true,
	"kernel-uek": true, "kernel-uek-core": true,
	"kernel-rt": true, "kernel-rt-core": true,
	"kernel-64k": true, "kernel-64k-core": true,
	"kernel-debug": true, "kernel-debug-core": true,
}

// rpmKernelAndReboot fills the installed kernels and the reboot state, from needs-restarting
// (dnf4's tool, or dnf5's subcommand), else from the kernels. The running kernel is only
// compared with the kernels of its own variant: Oracle Linux keeps the RHEL kernel installed
// next to UEK, and boots either.
func (c *collector) rpmKernelAndReboot(ctx context.Context, doc *Document, packages []rpmPackage) {
	kernelRelease := func(pkg rpmPackage) string { return pkg.version + "-" + pkg.release + "." + pkg.arch }

	// The variant of the running kernel, "kernel" when no package holds it.
	family := "kernel"

	for _, pkg := range packages {
		if !rpmKernelPackages[pkg.name] {
			continue
		}

		doc.Kernel.Installed = append(doc.Kernel.Installed, kernelRelease(pkg))

		if kernelRelease(pkg) == doc.Kernel.Running {
			family = strings.TrimSuffix(pkg.name, "-core")
		}
	}

	doc.Kernel.Installed = slices.Compact(slices.Sorted(slices.Values(doc.Kernel.Installed)))

	kernelPackage := family
	if slices.ContainsFunc(packages, func(p rpmPackage) bool { return p.name == family+"-core" }) {
		kernelPackage = family + "-core"
	}

	var latest *rpmPackage

	for i, pkg := range packages {
		if pkg.name != kernelPackage {
			continue
		}

		if latest == nil || compareRPMEVR(pkg.epochValue(), pkg.version, pkg.release, latest.epochValue(), latest.version, latest.release) > 0 {
			latest = &packages[i]
		}
	}

	if latest != nil && doc.Kernel.Running != "" {
		doc.Kernel.RunningIsLatest = new(kernelRelease(*latest) == doc.Kernel.Running)
	}

	required, requiredBy, err := c.needsRestarting(ctx)
	if err == nil {
		doc.Reboot = Reboot{Required: new(required), RequiredBy: requiredBy, Source: "needs-restarting"}

		return
	}

	c.fail(doc, "needs-restarting", err)

	if doc.Kernel.RunningIsLatest != nil {
		doc.Reboot = Reboot{Required: new(!*doc.Kernel.RunningIsLatest), Source: "kernel-comparison"}
		if !*doc.Kernel.RunningIsLatest {
			doc.Reboot.RequiredBy = []string{kernelPackage}
		}
	}
}

// needsRestartingCommands are tried in turn: dnf's subcommand (dnf-plugins-core on dnf4, dnf5's
// plugins), from the cache only (dnf5 would otherwise refresh the repositories, over the
// network), then dnf4's own tool (dnf-utils).
var needsRestartingCommands = [][]string{ //nolint:gochecknoglobals
	{"dnf", "--cacheonly", "needs-restarting", "-r"},
	{"needs-restarting", "-r"},
}

// errUnknownNeedsRestarting is an answer of needs-restarting that tells nothing.
var errUnknownNeedsRestarting = errors.New("needs-restarting told neither way")

// needsRestarting runs needs-restarting -r, listing the packages asking for a reboot as
// "  * kernel". Its answer is read from its text: its exit code, 1 when a reboot is needed, is
// also dnf4's for "No such command" when the plugin is not installed.
func (c *collector) needsRestarting(ctx context.Context) (bool, []string, error) {
	var errs []error

	for _, command := range needsRestartingCommands {
		output, err := c.run(ctx, command[0], command[1:]...)

		required, requiredBy, known := parseNeedsRestarting(output)
		if known {
			return required, requiredBy, nil
		}

		if err == nil {
			err = errUnknownNeedsRestarting
		}

		errs = append(errs, fmt.Errorf("%s: %w", strings.Join(command, " "), err))
	}

	return false, nil, errors.Join(errs...)
}

// parseNeedsRestarting reads needs-restarting -r (dnf4 and dnf5 word it the same): known is
// false when the output says neither "Reboot is required" nor "Reboot should not be necessary".
func parseNeedsRestarting(output []byte) (required bool, requiredBy []string, known bool) {
	text := string(output)

	switch {
	case strings.Contains(text, "Reboot should not be necessary"):
		return false, nil, true
	case !strings.Contains(text, "Reboot is required"):
		return false, nil, false
	}

	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		if name, found := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "* "); found {
			requiredBy = append(requiredBy, strings.TrimSpace(name))
		}
	}

	return true, requiredBy, true
}

// exitCode is the exit code of a command that ran and failed, -1 otherwise.
func exitCode(err error) int {
	var coded interface{ ExitCode() int }

	if errors.As(err, &coded) {
		return coded.ExitCode()
	}

	return -1
}
