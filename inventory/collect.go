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
	"strings"
	"time"

	"github.com/bleemeo/glouton/facts"
	"github.com/bleemeo/glouton/utils/gloutonexec"
)

// commandTimeout bounds each command the collection runs (contract §6).
const commandTimeout = 60 * time.Second

// ErrNoHostRoot is returned when Glouton runs in a container without the host's root
// mounted: nothing of the host can be read.
var ErrNoHostRoot = errors.New("glouton runs in a container without the host root path")

// errNoPackages is a package database that answered no package at all: a host of a package
// manager has at least that package manager installed.
var errNoPackages = errors.New("the package database lists no package")

// Runner runs the host's commands; *gloutonexec.Runner is one.
type Runner interface {
	Run(ctx context.Context, option gloutonexec.Option, name string, args ...string) ([]byte, error)
}

// Options are what the collection needs from the agent.
type Options struct {
	// HostRootPath is where the host's root is mounted when Glouton runs in a container, "/"
	// or empty otherwise.
	HostRootPath string
	InContainer  bool
	// PrivilegedDirectory is where Glouton and the root job exchange the request and the output
	// (see PrivilegedOutputFile): PrivilegedDirectory on a host the package installed the job
	// on, whatever agent.state_directory says; empty to collect without it.
	PrivilegedDirectory string
	Runner              Runner
	GloutonVersion      string
	// Services returns the services discovered on the host, outside containers; nil to
	// collect without them.
	Services func() []DiscoveredService
	// Containers returns the host's containers, for the images they use; nil to collect
	// without them.
	Containers ContainersFunc
	// Now and KernelRelease default to the clock and the running kernel; tests replace them.
	Now           func() time.Time
	KernelRelease func() (string, error)

	// previousServices are the services of the previous document, which the manager passes:
	// a service whose owner cannot be told now keeps its entry.
	previousServices []Service
}

type collector struct {
	options Options
}

// Collect builds the host's inventory. Sources that cannot be read are listed in
// collector.errors and the document stays valid without them, as long as it is only partial.
//
// An error is returned when the document would be wrong rather than partial: when the OS
// cannot be told, when the installed packages cannot be listed, or when a command listing the
// pending updates or their advisories ran and failed. The API reads a document without a
// package or a pending update as packages removed and updates applied: the caller keeps its
// previous document instead. The services are not such a source: see collectServices.
func Collect(ctx context.Context, options Options) (Document, error) {
	if options.InContainer && (options.HostRootPath == "" || options.HostRootPath == "/") {
		return Document{}, ErrNoHostRoot
	}

	if options.Now == nil {
		options.Now = time.Now
	}

	if options.KernelRelease == nil {
		options.KernelRelease = kernelRelease
	}

	c := &collector{options: options}

	doc := Document{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   options.Now().UTC(),
		Collector:     Collector{GloutonVersion: options.GloutonVersion, InContainer: options.InContainer},
	}

	osInfo, err := c.readOSRelease()
	if err != nil {
		return Document{}, fmt.Errorf("read os-release: %w", err)
	}

	doc.OS = osInfo

	if release, err := options.KernelRelease(); err != nil {
		c.fail(&doc, "kernel", err)
	} else {
		doc.Kernel.Running = release
	}

	switch {
	case c.exists(dpkgStatusPath):
		err = c.collectDeb(ctx, &doc)
	case c.isRPMHost():
		err = c.collectRPM(ctx, &doc)
	default:
		// No package manager this collector knows (immutable OSes): OS and kernel only, the
		// reboot state stays unknown.
		doc.PackageManager = PackageManager{Family: FamilyNone}
	}

	if err != nil {
		return Document{}, err
	}

	c.applyPrivileged(&doc)

	c.collectServices(ctx, &doc)

	c.collectContainerImages(ctx, &doc)

	doc.Normalize()

	doc.ContentHash, err = ContentHash(doc)
	if err != nil {
		return Document{}, err
	}

	return doc, nil
}

func (c *collector) readOSRelease() (OS, error) {
	var (
		content []byte
		err     error
	)

	for _, path := range []string{"etc/os-release", "usr/lib/os-release"} {
		content, err = os.ReadFile(c.hostPath(path))
		if err == nil {
			break
		}
	}

	if err != nil {
		return OS{}, err
	}

	values, err := facts.DecodeOsRelease(string(content))
	if err != nil {
		return OS{}, err
	}

	if values["ID"] == "" {
		return OS{}, errors.New("os-release has no ID") //nolint:err113
	}

	return OS{
		ID:              values["ID"],
		IDLike:          values["ID_LIKE"],
		VersionID:       values["VERSION_ID"],
		VersionCodename: values["VERSION_CODENAME"],
		PrettyName:      values["PRETTY_NAME"],
	}, nil
}

// kernelRelease is the running kernel, as uname -r tells it: a container shares its host's.
func kernelRelease() (string, error) {
	content, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(content)), nil
}

func (c *collector) hostPath(path string) string {
	root := c.options.HostRootPath
	if root == "" {
		root = "/"
	}

	return filepath.Join(root, path)
}

func (c *collector) exists(path string) bool {
	_, err := os.Stat(c.hostPath(path))

	return err == nil
}

// ownersKnowable tells a host where the packages owning the services can be asked about:
// Glouton on the host (dpkg and rpm are not run from its container) with dpkg or rpm.
func (c *collector) ownersKnowable() bool {
	return !c.options.InContainer && (c.exists(dpkgStatusPath) || c.isRPMHost())
}

// unavailable tells a command that could not run at all on this host: Glouton runs in a
// container, or the host does not have the command. That never changes from a collection to
// the next, unlike a command that ran and failed (a timeout, a locked database).
func unavailable(err error) bool {
	return errors.Is(err, gloutonexec.ErrExecutionSkipped) || errors.Is(err, exec.ErrNotFound)
}

// fail lists a source that could not be read, and asks for a retry when the failure may pass.
func (c *collector) fail(doc *Document, source string, err error) {
	message := err.Error()
	if errors.Is(err, gloutonexec.ErrExecutionSkipped) {
		message = "not run: Glouton runs in a container"
	}

	doc.Collector.Errors = append(doc.Collector.Errors, CollectorError{Source: source, Message: message})

	if retryable(source, err) {
		doc.RetryWanted = true
	}
}

// errPermanent marks a failure that every collection meets again, such as more images than the
// document holds: collecting sooner would not help.
var errPermanent = errors.New("permanent")

// rootJobSources are the sources read from the root job's output: a new output changes the
// signature, which brings a collection, so a failure there is not retried.
var rootJobSources = map[string]bool{ //nolint:gochecknoglobals
	sourcePrivileged:            true,
	"needrestart":               true,
	"needs-restarting-services": true,
	"pro-status":                true,
	"livepatch":                 true,
	"kpatch":                    true,
}

// retryable tells a failure that may pass by the next collection: a timeout, a locked package
// database, a container runtime that did not answer. Not a command the host does not have, nor
// Glouton in a container, nor a failure every collection meets again.
func retryable(source string, err error) bool {
	return !unavailable(err) && !errors.Is(err, errPermanent) && !rootJobSources[source]
}
