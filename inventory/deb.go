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
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bleemeo/glouton/utils/gloutonexec"
	"github.com/pierrec/lz4/v4"
)

const (
	dpkgStatusPath    = "var/lib/dpkg/status"
	aptExtendedStates = "var/lib/apt/extended_states"
	aptListsDir       = "var/lib/apt/lists"
	// aptUpdateStamp is written by the hook of update-notifier-common after each successful
	// apt-get update; aptListsPartialDir is where apt downloads the lists, on every update.
	aptUpdateStamp     = "var/lib/apt/periodic/update-success-stamp"
	aptListsPartialDir = aptListsDir + "/partial"
	originDistribution = "distribution"
	originLocal        = "local"
	originThirdParty   = "third-party:"
)

// debPackage is a package of the dpkg status file.
type debPackage struct {
	name, arch, version, sourceName, sourceVersion string
	held                                           bool
}

// collectDeb reads what dpkg and apt know: the packages from the dpkg status file and apt's
// own files, the pending updates and the origins from apt-get and apt list.
//
// It fails when the packages cannot be listed, or when apt-get ran and failed: see Collect.
func (c *collector) collectDeb(ctx context.Context, doc *Document) error {
	doc.PackageManager = PackageManager{Family: FamilyDeb, VersionFormat: "dpkg"}

	packages, err := c.readDpkgStatus()
	if err == nil && len(packages) == 0 {
		err = errNoPackages
	}

	if err != nil {
		return fmt.Errorf("list the installed packages (dpkg status): %w", err)
	}

	// The host's native architecture is dpkg's own.
	for _, pkg := range packages {
		if pkg.name == "dpkg" {
			doc.OS.Arch = pkg.arch
		}
	}

	auto, err := c.readExtendedStates()
	if err != nil && !os.IsNotExist(err) {
		c.fail(doc, "apt-extended-states", err)
	}

	pending, err := c.aptPending(ctx)
	if err != nil {
		if !unavailable(err) {
			return fmt.Errorf("list the pending updates (apt-get): %w", err)
		}

		c.fail(doc, "apt-get", err)
	}

	local, err := c.aptLocal(ctx)
	if err != nil {
		c.fail(doc, "apt-list", err)
	}

	lists, err := c.readAptLists()
	if err != nil {
		c.fail(doc, "apt-lists", err)
	}

	if refreshedAt := c.aptRefreshedAt(); !refreshedAt.IsZero() {
		doc.PackageManager.MetadataRefreshedAt = &refreshedAt
	}

	for _, pkg := range packages {
		key := pkg.name + ":" + pkg.arch

		entry := Package{
			Name:          pkg.name,
			Version:       pkg.version,
			Arch:          pkg.arch,
			SourceName:    pkg.sourceName,
			SourceVersion: pkg.sourceVersion,
			Held:          pkg.held,
			Origin:        debOrigin(pkg, local, lists),
		}

		entry.Obsolete = local != nil && local[key]

		if auto != nil {
			entry.AutoInstalled = new(auto[key])
		}

		if update, ok := pending[key]; ok {
			entry.PendingVersion = update.version
			entry.PendingOrigin = update.origin
		}

		doc.Packages = append(doc.Packages, entry)
	}

	c.debKernelAndReboot(doc, packages)

	return nil
}

// aptLists is what apt's lists tell of the repositories that are not proven to be the
// distribution's.
type aptLists struct {
	// thirdParty maps the versions these repositories provide, by "name\x00version", to their
	// Origin, empty when the repository tells none.
	thirdParty map[string]string
	// incomplete is set when the index of such a repository could not be read: any package
	// may then come from it.
	incomplete bool
}

// debOrigin is where the installed version comes from. An origin that cannot be told is left
// empty: the API then keeps the package to the account, as it does for a third party.
//
// The distribution has to be proven, since the API shares its packages between accounts: a
// package is the distribution's only when every repository that is not was read, and none of
// them provides it.
func debOrigin(pkg debPackage, local map[string]bool, lists *aptLists) string {
	if local != nil && local[pkg.name+":"+pkg.arch] {
		return originLocal
	}

	if lists == nil {
		return ""
	}

	if label, ok := lists.thirdParty[pkg.name+"\x00"+pkg.version]; ok {
		if label == "" {
			return ""
		}

		return originThirdParty + label
	}

	if local == nil || lists.incomplete {
		return ""
	}

	return originDistribution
}

func (c *collector) readDpkgStatus() ([]debPackage, error) {
	file, err := os.Open(c.hostPath(dpkgStatusPath))
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var packages []debPackage

	keep := map[string]bool{"Package": true, "Status": true, "Architecture": true, "Version": true, "Source": true}

	err = readParagraphs(file, keep, func(p map[string]string) {
		status := strings.Fields(p["Status"])
		if len(status) != 3 || status[2] != "installed" || p["Package"] == "" || p["Version"] == "" {
			return
		}

		pkg := debPackage{
			name:          p["Package"],
			arch:          p["Architecture"],
			version:       p["Version"],
			sourceName:    p["Package"],
			sourceVersion: p["Version"],
			held:          status[0] == "hold",
		}

		// "Source: openssl" or "Source: openssl (3.0.2-0ubuntu1.15)" when versions differ.
		if source := p["Source"]; source != "" {
			name, version, found := strings.Cut(source, " (")
			pkg.sourceName = name

			if found {
				pkg.sourceVersion = strings.TrimSuffix(version, ")")
			}
		}

		packages = append(packages, pkg)
	})

	return packages, err
}

// readExtendedStates answers the automatically installed packages, by "name:arch".
func (c *collector) readExtendedStates() (map[string]bool, error) {
	file, err := os.Open(c.hostPath(aptExtendedStates))
	if err != nil {
		return nil, err
	}
	defer file.Close()

	auto := make(map[string]bool)

	keep := map[string]bool{"Package": true, "Architecture": true, "Auto-Installed": true}

	err = readParagraphs(file, keep, func(p map[string]string) {
		if p["Auto-Installed"] == "1" {
			auto[p["Package"]+":"+p["Architecture"]] = true
		}
	})

	return auto, err
}

type debPending struct {
	version, origin string
}

// aptInstLine is a line of apt-get --simulate, e.g.
// "Inst libexpat1 [2.7.4-1ubuntu0.2] (2.7.4-1ubuntu0.3 Ubuntu:26.04/resolute-security [amd64])".
// A package without [old version] is a new one, not an update.
var aptInstLine = regexp.MustCompile(`^Inst (\S+) \[\S+\] \((\S+) (.+) \[(\S+)\]\)`)

// aptPending runs apt-get as facts/updates.go does, from the host's metadata as it is (apt-get
// never refreshes it), and answers the updates by "name:arch".
func (c *collector) aptPending(ctx context.Context) (map[string]debPending, error) {
	output, err := c.run(ctx, "apt-get", "--simulate", "-o", "Debug::NoLocking=true", "--quiet", "--quiet", "dist-upgrade")
	if err != nil {
		return nil, err
	}

	return parseAptSimulate(output), nil
}

func parseAptSimulate(output []byte) map[string]debPending {
	pending := make(map[string]debPending)

	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		match := aptInstLine.FindStringSubmatch(scanner.Text())
		if match == nil {
			continue
		}

		// A foreign-architecture package is printed with its architecture ("libc6:i386"),
		// a native one without it.
		name, _, _ := strings.Cut(match[1], ":")
		pending[name+":"+match[4]] = debPending{version: match[2], origin: aptPocket(match[3])}
	}

	return pending
}

// aptPocket classifies the archives offering a candidate, e.g.
// "Ubuntu:26.04/resolute-security, Ubuntu:26.04/resolute-updates": security first.
func aptPocket(archives string) string {
	best := PendingOther
	rank := map[string]int{PendingSecurity: 0, PendingESMSecurity: 1, PendingUpdates: 2, PendingOther: 3}

	for archive := range strings.SplitSeq(archives, ",") {
		label, suite, _ := strings.Cut(strings.TrimSpace(archive), ":")
		if _, after, found := strings.Cut(suite, "/"); found {
			suite = after
		}

		pocket := PendingOther

		switch {
		case !isDistributionOrigin(label):
		case strings.HasPrefix(label, "UbuntuESM") && strings.HasSuffix(suite, "-security"):
			pocket = PendingESMSecurity
		case strings.HasSuffix(suite, "-security"):
			pocket = PendingSecurity
		default:
			pocket = PendingUpdates
		}

		if rank[pocket] < rank[best] {
			best = pocket
		}
	}

	return best
}

// isDistributionOrigin tells the archives of the distribution itself, Ubuntu Pro's included,
// by their Origin or Label.
func isDistributionOrigin(origin string) bool {
	switch origin {
	case "Ubuntu", "Debian", "Debian-Security", "Debian Backports":
		return true
	}

	return strings.HasPrefix(origin, "UbuntuESM") || strings.HasPrefix(origin, "UbuntuFIPS")
}

// aptLocal answers the installed packages no repository provides any more, by "name:arch":
// apt list flags them [installed,local].
func (c *collector) aptLocal(ctx context.Context) (map[string]bool, error) {
	output, err := c.run(ctx, "apt", "list", "--installed")
	if err != nil {
		return nil, err
	}

	return parseAptListLocal(output), nil
}

// parseAptListLocal reads lines such as "libssl3/now 3.0.2-0ubuntu1.18 amd64 [installed,local]".
func parseAptListLocal(output []byte) map[string]bool {
	local := make(map[string]bool)

	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || !strings.Contains(fields[0], "/") {
			continue
		}

		flags := strings.Trim(fields[3], "[]")
		if slices.Contains(strings.Split(flags, ","), "local") {
			name, _, _ := strings.Cut(fields[0], "/")
			local[name+":"+fields[2]] = true
		}
	}

	return local
}

// packagesIndexSuffixes are what follows "_Packages" in the name of an index apt stores,
// uncompressed or not; the other files (diffs, translations, sources) are not package indexes.
var packagesIndexSuffixes = []string{"", ".lz4", ".gz", ".xz", ".zst", ".bz2", ".lzma"} //nolint:gochecknoglobals

// readAptLists reads the repositories apt knows: the Packages index of every repository whose
// Release file does not prove it is the distribution's (those of the distribution are large,
// and not read), telling which versions they provide.
//
// A repository is the distribution's by the Origin of its Release file only. Its suite cannot
// tell: Docker's repository, and many private ones, use the distribution's codename. A
// repository without Origin (the field is optional) or without Release file (a flat, trusted
// repository) is not proven to be the distribution's.
func (c *collector) readAptLists() (*aptLists, error) {
	dir := c.hostPath(aptListsDir)

	releases, err := filepath.Glob(filepath.Join(dir, "*Release"))
	if err != nil {
		return nil, err
	}

	// The Origin of each repository, by the path its files start with.
	origins := make(map[string]string)

	for _, release := range releases {
		if !strings.HasSuffix(release, "_Release") && !strings.HasSuffix(release, "_InRelease") {
			continue
		}

		origin, err := readReleaseOrigin(release)
		if err != nil {
			return nil, err
		}

		origins[strings.TrimSuffix(strings.TrimSuffix(release, "_InRelease"), "_Release")] = origin
	}

	indexes, err := filepath.Glob(filepath.Join(dir, "*_Packages*"))
	if err != nil {
		return nil, err
	}

	lists := &aptLists{thirdParty: make(map[string]string)}

	for _, index := range indexes {
		suffix := index[strings.LastIndex(index, "_Packages")+len("_Packages"):]
		if !slices.Contains(packagesIndexSuffixes, suffix) {
			continue
		}

		origin := repositoryOrigin(index, origins)
		if isDistributionOrigin(origin) {
			continue
		}

		read, err := readPackagesIndex(index, origin, lists.thirdParty)
		if err != nil {
			return nil, err
		}

		if !read {
			lists.incomplete = true
		}
	}

	return lists, nil
}

// aptRefreshedAt is when the host last refreshed its lists, zero when it cannot be told: the
// success stamp where update-notifier-common writes one, else the directory apt downloads the
// lists to, which every update changes (a failed one too).
//
// Not the date of the Release files: apt gives them the date the repository published them.
func (c *collector) aptRefreshedAt() time.Time {
	for _, path := range []string{aptUpdateStamp, aptListsPartialDir} {
		if info, err := os.Stat(c.hostPath(path)); err == nil {
			return info.ModTime().UTC()
		}
	}

	return time.Time{}
}

// repositoryOrigin answers the Origin of the repository an index belongs to, empty when it has
// none or no Release file. The index of a repository is named after its Release file, e.g.
// "host_dists_suite_main_binary-amd64_Packages" for "host_dists_suite_InRelease": the longest
// match is its own, a suite may be named after another ("resolute", "resolute_backports").
func repositoryOrigin(index string, origins map[string]string) string {
	var origin string

	longest := -1

	for prefix, value := range origins {
		if len(prefix) > longest && strings.HasPrefix(index, prefix+"_") {
			origin, longest = value, len(prefix)
		}
	}

	return origin
}

func readReleaseOrigin(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	var origin string

	err = readParagraphs(file, map[string]bool{"Origin": true}, func(p map[string]string) {
		if origin == "" {
			origin = p["Origin"]
		}
	})

	return origin, err
}

// readPackagesIndex adds the versions an index provides; false when it is compressed in a
// format that is not read.
func readPackagesIndex(path string, origin string, into map[string]string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()

	var reader io.Reader = file

	switch filepath.Ext(path) {
	case ".lz4":
		reader = lz4.NewReader(file)
	case ".gz":
		gzipReader, err := gzip.NewReader(file)
		if err != nil {
			return false, err
		}
		defer gzipReader.Close()

		reader = gzipReader
	case ".xz", ".zst", ".bz2", ".lzma":
		// Not decompressed: apt stores its lists uncompressed, or as lz4, unless configured
		// otherwise.
		return false, nil
	}

	err = readParagraphs(reader, map[string]bool{"Package": true, "Version": true}, func(p map[string]string) {
		key := p["Package"] + "\x00" + p["Version"]

		// A repository that tells its Origin wins over one that does not.
		if into[key] == "" {
			into[key] = origin
		}
	})

	return true, err
}

var linuxImage = regexp.MustCompile(`^linux-image-(?:unsigned-)?(\d\S*)$`)

// kernelFlavour answers the flavour of a Debian or Ubuntu kernel release: what follows its
// version and ABI, e.g. "generic" for "6.8.0-45-generic" and "cloud-amd64" for
// "6.12.38+deb13-cloud-amd64".
func kernelFlavour(release string) string {
	fields := strings.Split(release, "-")

	for i, field := range fields {
		if field == "" || field[0] < '0' || field[0] > '9' {
			return strings.Join(fields[i:], "-")
		}
	}

	return ""
}

// debKernelAndReboot fills the installed kernels and the reboot state. The kernels are the
// linux-image packages (not the metapackages, whose name has no version). The running kernel is
// only compared with the images of its own flavour: a host may keep a cloud and a generic
// flavour installed and boot either.
func (c *collector) debKernelAndReboot(doc *Document, packages []debPackage) {
	var (
		latestRelease, latestVersion, latestPackage string
		updateNotifier                              bool
	)

	runningFlavour := kernelFlavour(doc.Kernel.Running)

	for _, pkg := range packages {
		if pkg.name == "update-notifier-common" {
			updateNotifier = true
		}

		match := linuxImage.FindStringSubmatch(pkg.name)
		if match == nil {
			continue
		}

		doc.Kernel.Installed = append(doc.Kernel.Installed, match[1])

		if kernelFlavour(match[1]) != runningFlavour {
			continue
		}

		if latestVersion == "" || compareDebVersions(pkg.version, latestVersion) > 0 {
			latestRelease, latestVersion, latestPackage = match[1], pkg.version, pkg.name
		}
	}

	doc.Kernel.Installed = slices.Compact(slices.Sorted(slices.Values(doc.Kernel.Installed)))

	if latestRelease != "" && doc.Kernel.Running != "" {
		doc.Kernel.RunningIsLatest = new(latestRelease == doc.Kernel.Running)
	}

	if c.readRebootRequiredFile(doc) {
		return
	}

	switch {
	case updateNotifier:
		// update-notifier writes the file whenever a reboot is needed: no file, no reboot.
		doc.Reboot = Reboot{Required: new(false), Source: "reboot-required-file"}
	case doc.Kernel.RunningIsLatest != nil:
		doc.Reboot = Reboot{Required: new(!*doc.Kernel.RunningIsLatest), Source: "kernel-comparison"}
		if !*doc.Kernel.RunningIsLatest {
			doc.Reboot.RequiredBy = []string{latestPackage}
		}
	}
}

// readRebootRequiredFile reads /run/reboot-required and the packages asking for it; false when
// the file is absent.
func (c *collector) readRebootRequiredFile(doc *Document) bool {
	for _, dir := range []string{"run", "var/run"} {
		info, err := os.Stat(c.hostPath(filepath.Join(dir, "reboot-required")))
		if err != nil {
			continue
		}

		since := info.ModTime().UTC()
		doc.Reboot = Reboot{Required: new(true), Since: &since, Source: "reboot-required-file"}

		content, err := os.ReadFile(c.hostPath(filepath.Join(dir, "reboot-required.pkgs")))
		if err == nil {
			for line := range strings.SplitSeq(string(content), "\n") {
				if name := strings.TrimSpace(line); name != "" && !slices.Contains(doc.Reboot.RequiredBy, name) {
					doc.Reboot.RequiredBy = append(doc.Reboot.RequiredBy, name)
				}
			}
		}

		return true
	}

	return false
}

// run runs a command of the host, never in a container (its package database is not there),
// in the C locale so that its output can be parsed.
func (c *collector) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	return c.options.Runner.Run(ctx, gloutonexec.Option{SkipInContainer: true, Environ: cLocaleEnviron(), GraceDelay: time.Second}, name, args...)
}

// runFullStderr is run, the error ending with all the command wrote on stderr.
func (c *collector) runFullStderr(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	return c.options.Runner.Run(ctx, gloutonexec.Option{SkipInContainer: true, Environ: cLocaleEnviron(), GraceDelay: time.Second, FullStderr: true}, name, args...)
}

func cLocaleEnviron() []string {
	environ := make([]string, 0, len(os.Environ())+1)

	for _, variable := range os.Environ() {
		if strings.HasPrefix(variable, "LANG=") || strings.HasPrefix(variable, "LC_") || strings.HasPrefix(variable, "LANGUAGE=") {
			continue
		}

		environ = append(environ, variable)
	}

	return append(environ, "LC_ALL=C")
}
