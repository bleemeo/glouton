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

// Package inventory builds the host's software inventory: installed packages, pending
// updates, kernels and reboot state, as Bleemeo's inventory contract describes it
// (bleemeo-product-manager, glouton/ideas/inventory-contract.md). The document is checked
// against the API's JSON Schema in the tests (testdata/inventory-1.0.schema.json).
package inventory

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// SchemaVersion is the version of the document this package builds.
const SchemaVersion = "1.0"

// Package manager families.
const (
	FamilyDeb  = "deb"
	FamilyRPM  = "rpm"
	FamilyNone = "none"
)

// Pending origins: the pocket or class of the candidate version.
const (
	PendingSecurity    = "security"
	PendingESMSecurity = "esm-security"
	PendingUpdates     = "updates"
	PendingOther       = "other"
)

// Document is the full inventory of a host at GeneratedAt.
//
// An unknown value is omitted or null, never guessed: partial is fine, wrong is not.
type Document struct {
	// PendingUnknown tells a document that lists the packages without their pending updates,
	// because the host cannot tell them: dnf has no cache of its repositories. Not sent, nor
	// part of the content hash: it is for the sender, which lets such a document be the
	// host's first one but never replace a document that told the updates, since the API
	// would read them as applied.
	PendingUnknown bool `json:"-"`
	// RetryWanted tells a document one of whose sources failed in a way that may pass: the
	// manager collects again sooner than the next change or refresh. Not sent.
	RetryWanted bool `json:"-"`

	SchemaVersion     string             `json:"schema_version"`
	GeneratedAt       time.Time          `json:"generated_at"`
	ContentHash       string             `json:"content_hash"`
	Collector         Collector          `json:"collector"`
	OS                OS                 `json:"os"`
	Kernel            Kernel             `json:"kernel"`
	Reboot            Reboot             `json:"reboot"`
	ServicesToRestart *ServicesToRestart `json:"services_to_restart,omitempty"`
	PackageManager    PackageManager     `json:"package_manager"`
	Services          []Service          `json:"services,omitempty"`
	Packages          []Package          `json:"packages"`
	ContainerImages   []ContainerImage   `json:"container_images,omitempty"`
}

// Collector describes who built the document, and the sources it could not read.
type Collector struct {
	GloutonVersion string           `json:"glouton_version"`
	InContainer    bool             `json:"in_container"`
	Errors         []CollectorError `json:"errors"`
}

// CollectorError is a source that could not be read: the document is valid without it.
type CollectorError struct {
	Source  string `json:"source"`
	Message string `json:"message"`
}

// OS is the identity of the distribution, from os-release.
type OS struct {
	ID              string     `json:"id"`
	IDLike          string     `json:"id_like,omitempty"`
	VersionID       string     `json:"version_id,omitempty"`
	VersionCodename string     `json:"version_codename,omitempty"`
	PrettyName      string     `json:"pretty_name,omitempty"`
	Arch            string     `json:"arch,omitempty"`
	UbuntuPro       *UbuntuPro `json:"ubuntu_pro,omitempty"`
}

// UbuntuPro is the Ubuntu Pro attachment and its enabled services.
type UbuntuPro struct {
	Attached bool     `json:"attached"`
	Services []string `json:"services"`
}

// Kernel is the running kernel and the installed ones.
type Kernel struct {
	Running         string     `json:"running"`
	Installed       []string   `json:"installed,omitempty"`
	RunningIsLatest *bool      `json:"running_is_latest,omitempty"`
	Livepatch       *Livepatch `json:"livepatch,omitempty"`
}

// Livepatch is the live kernel patching state.
type Livepatch struct {
	Enabled bool   `json:"enabled"`
	State   string `json:"state,omitempty"`
	Source  string `json:"source,omitempty"`
}

// Reboot tells whether the host needs a reboot. Required is nil when unknown.
type Reboot struct {
	Required   *bool      `json:"required"`
	Since      *time.Time `json:"since"`
	RequiredBy []string   `json:"required_by,omitempty"`
	Source     string     `json:"source,omitempty"`
}

// ServicesToRestart are the units running outdated libraries.
type ServicesToRestart struct {
	Source string   `json:"source"`
	Units  []string `json:"units"`
}

// PackageManager is the host's package manager. MetadataRefreshedAt is the last refresh of the
// repository metadata the pending updates come from; it is not part of the content hash.
type PackageManager struct {
	Family              string     `json:"family"`
	VersionFormat       string     `json:"version_format,omitempty"`
	MetadataRefreshedAt *time.Time `json:"metadata_refreshed_at,omitempty"`
}

// Service is a discovered service and the package owning its executable; Package is nil when
// no package owns the file.
type Service struct {
	Name        string  `json:"name"`
	Instance    string  `json:"instance"`
	ExePath     string  `json:"exe_path,omitempty"`
	Package     *string `json:"package"`
	PackageArch *string `json:"package_arch,omitempty"`
}

// Package is an installed package and its pending update, if any.
type Package struct {
	Name              string     `json:"name"`
	Version           string     `json:"version"`
	Epoch             *int       `json:"epoch,omitempty"`
	Arch              string     `json:"arch"`
	SourceName        string     `json:"source_name"`
	SourceVersion     string     `json:"source_version"`
	InstalledAt       *time.Time `json:"installed_at,omitempty"`
	Origin            string     `json:"origin,omitempty"`
	PendingVersion    string     `json:"pending_version,omitempty"`
	PendingOrigin     string     `json:"pending_origin,omitempty"`
	PendingAdvisories []Advisory `json:"pending_advisories,omitempty"`
	Obsolete          bool       `json:"obsolete,omitempty"`
	Held              bool       `json:"held,omitempty"`
	AutoInstalled     *bool      `json:"auto_installed,omitempty"`
}

// Advisory is a security advisory covering a pending update (rpm only).
type Advisory struct {
	ID       string `json:"id"`
	Severity string `json:"severity,omitempty"`
}

// ContainerImage is an image used by a container on the host: registry references only.
type ContainerImage struct {
	ImageID     string            `json:"image_id"`
	Reference   string            `json:"reference"`
	RepoDigests []string          `json:"repo_digests,omitempty"`
	Platform    string            `json:"platform,omitempty"`
	CreatedAt   *time.Time        `json:"created_at,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Runtime     string            `json:"runtime"`
}

// Normalize puts the document in its canonical order, the one its hash is computed on:
// packages by (name, arch, version), services by (name, instance), images by their first repo
// digest then image ID, and every list of names sorted. Lists the schema requires are made
// non-nil, so they are sent as [] rather than null. Times are truncated to the second, in UTC:
// a server that parses and encodes the document again (Python keeps microseconds) finds the
// same text, and so the same hash.
func (d *Document) Normalize() {
	d.GeneratedAt = d.GeneratedAt.UTC().Truncate(time.Second)
	d.Reboot.Since = normalizeTime(d.Reboot.Since)
	d.PackageManager.MetadataRefreshedAt = normalizeTime(d.PackageManager.MetadataRefreshedAt)

	for i := range d.Packages {
		d.Packages[i].InstalledAt = normalizeTime(d.Packages[i].InstalledAt)
	}

	for i := range d.ContainerImages {
		d.ContainerImages[i].CreatedAt = normalizeTime(d.ContainerImages[i].CreatedAt)
	}

	if d.Packages == nil {
		d.Packages = []Package{}
	}

	if d.Collector.Errors == nil {
		d.Collector.Errors = []CollectorError{}
	}

	slices.SortFunc(d.Packages, func(a, b Package) int {
		return cmp.Or(
			strings.Compare(a.Name, b.Name),
			strings.Compare(a.Arch, b.Arch),
			strings.Compare(a.Version, b.Version),
		)
	})

	slices.SortFunc(d.Services, func(a, b Service) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Instance, b.Instance))
	})

	slices.SortFunc(d.ContainerImages, func(a, b ContainerImage) int {
		return cmp.Or(
			strings.Compare(firstOrEmpty(a.RepoDigests), firstOrEmpty(b.RepoDigests)),
			strings.Compare(a.ImageID, b.ImageID),
			strings.Compare(a.Runtime, b.Runtime),
			strings.Compare(a.Reference, b.Reference),
		)
	})

	slices.SortFunc(d.Collector.Errors, func(a, b CollectorError) int {
		return cmp.Or(strings.Compare(a.Source, b.Source), strings.Compare(a.Message, b.Message))
	})

	slices.Sort(d.Kernel.Installed)
	slices.Sort(d.Reboot.RequiredBy)

	if d.ServicesToRestart != nil {
		slices.Sort(d.ServicesToRestart.Units)
	}

	if d.OS.UbuntuPro != nil {
		if d.OS.UbuntuPro.Services == nil {
			d.OS.UbuntuPro.Services = []string{}
		}

		slices.Sort(d.OS.UbuntuPro.Services)
	}

	for i := range d.ContainerImages {
		slices.Sort(d.ContainerImages[i].RepoDigests)
	}
}

// normalizeTime answers a copy of the time truncated to the second, in UTC: the pointed time
// may be shared with the caller.
func normalizeTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}

	return new(t.UTC().Truncate(time.Second))
}

func firstOrEmpty(values []string) string {
	if len(values) == 0 {
		return ""
	}

	return slices.Min(values)
}
