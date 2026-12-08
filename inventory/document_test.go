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
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The schema is the API's (bleemeo-api, bleemeo/inventory/inventory-1.0.schema.json): copy it
// again when the API changes it.
const schemaPath = "testdata/inventory-1.0.schema.json"

// exampleDocument is the contract's Ubuntu example (§5).
func exampleDocument() Document {
	generated := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
	refreshed := time.Date(2026, 11, 26, 6, 25, 0, 0, time.UTC)
	rebootSince := time.Date(2026, 11, 12, 3, 14, 0, 0, time.UTC)

	return Document{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   generated,
		Collector:     Collector{GloutonVersion: "26.12.01.000000"},
		OS: OS{
			ID:              "ubuntu",
			IDLike:          "debian",
			VersionID:       "26.04",
			VersionCodename: "resolute",
			PrettyName:      "Ubuntu 26.04.1 LTS",
			Arch:            "amd64",
			UbuntuPro:       &UbuntuPro{},
		},
		Kernel: Kernel{
			Running:         "7.0.0-42-generic",
			Installed:       []string{"7.0.0-43-generic", "6.8.0-139-generic", "7.0.0-42-generic"},
			RunningIsLatest: new(false),
			Livepatch:       &Livepatch{State: "none", Source: "canonical-livepatch"},
		},
		Reboot: Reboot{
			Required:   new(true),
			Since:      &rebootSince,
			RequiredBy: []string{"linux-image-7.0.0-43-generic"},
			Source:     "reboot-required-file",
		},
		ServicesToRestart: &ServicesToRestart{Source: "needrestart", Units: []string{"sssd.service"}},
		Services: []Service{
			{Name: "postfix", ExePath: "/usr/lib/postfix/sbin/master", Package: new("postfix"), PackageArch: new("amd64")},
		},
		PackageManager: PackageManager{Family: FamilyDeb, VersionFormat: "dpkg", MetadataRefreshedAt: &refreshed},
		Packages: []Package{
			{Name: "libssl3t64", Version: "3.5.5-1ubuntu3.7", Arch: "amd64", SourceName: "openssl", SourceVersion: "3.5.5-1ubuntu3.7", Origin: "distribution"},
			{
				Name: "libexpat1", Version: "2.7.4-1ubuntu0.2", Arch: "amd64", SourceName: "expat", SourceVersion: "2.7.4-1ubuntu0.2",
				Origin: "distribution", PendingVersion: "2.7.4-1ubuntu0.3", PendingOrigin: PendingSecurity,
			},
			{
				Name: "libssl3", Version: "3.0.2-0ubuntu1.18", Arch: "amd64", SourceName: "openssl", SourceVersion: "3.0.2-0ubuntu1.18",
				Origin: "local", Obsolete: true, AutoInstalled: new(true),
			},
			{Name: "postgresql-16", Version: "16.11-1.pgdg26.04+1", Arch: "amd64", SourceName: "postgresql-16", SourceVersion: "16.11-1.pgdg26.04+1", Origin: "third-party:apt.postgresql.org", Held: true},
		},
		ContainerImages: []ContainerImage{
			{
				ImageID: "sha256:4b1c", Reference: "nginx:1.27", RepoDigests: []string{"nginx@sha256:a9e1"}, Platform: "linux/amd64",
				Labels: map[string]string{"org.opencontainers.image.version": "1.27.5"}, Runtime: "docker",
			},
		},
	}
}

func validate(t *testing.T, doc Document) {
	t.Helper()

	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()

	schemaFile, err := os.Open(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	defer schemaFile.Close()

	schemaDoc, err := jsonschema.UnmarshalJSON(schemaFile)
	if err != nil {
		t.Fatal(err)
	}

	if err := compiler.AddResource(schemaPath, schemaDoc); err != nil {
		t.Fatal(err)
	}

	schema, err := compiler.Compile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}

	if err := schema.Validate(value); err != nil {
		t.Errorf("the document does not follow the API's schema: %v\n%s", err, raw)
	}
}

func hashOf(t *testing.T, doc Document) string {
	t.Helper()

	hash, err := ContentHash(doc)
	if err != nil {
		t.Fatal(err)
	}

	return hash
}

func TestDocumentsFollowTheSchema(t *testing.T) {
	t.Parallel()

	full := exampleDocument()
	full.Normalize()
	full.ContentHash = hashOf(t, full)
	validate(t, full)

	// A host without a package manager: no package, no reboot information.
	minimal := Document{
		SchemaVersion:  SchemaVersion,
		GeneratedAt:    time.Now(),
		Collector:      Collector{GloutonVersion: "26.12.01.000000", InContainer: true},
		OS:             OS{ID: "talos"},
		Kernel:         Kernel{Running: "6.12.0-talos"},
		PackageManager: PackageManager{Family: FamilyNone},
	}
	minimal.Normalize()
	minimal.ContentHash = hashOf(t, minimal)
	validate(t, minimal)
}

func TestNormalizeSendsEmptyListsAsArrays(t *testing.T) {
	t.Parallel()

	doc := Document{OS: OS{UbuntuPro: &UbuntuPro{}}}
	doc.Normalize()

	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`"packages":[]`, `"errors":[]`, `"services":[]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s not in %s", want, raw)
		}
	}
}

func TestContentHashIgnoresTimeAndOrder(t *testing.T) {
	t.Parallel()

	reference := hashOf(t, exampleDocument())

	later := exampleDocument()
	later.GeneratedAt = later.GeneratedAt.Add(24 * time.Hour)
	later.Collector = Collector{GloutonVersion: "27.01.01.000000", Errors: []CollectorError{{Source: "needrestart", Message: "not installed"}}}
	refreshed := time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC)
	later.PackageManager.MetadataRefreshedAt = &refreshed

	shuffled := exampleDocument()
	shuffled.Packages[0], shuffled.Packages[3] = shuffled.Packages[3], shuffled.Packages[0]
	shuffled.Kernel.Installed[0], shuffled.Kernel.Installed[2] = shuffled.Kernel.Installed[2], shuffled.Kernel.Installed[0]

	for name, doc := range map[string]Document{"later": later, "shuffled": shuffled} {
		if got := hashOf(t, doc); got != reference {
			t.Errorf("%s: hash %s, want %s", name, got, reference)
		}
	}

	upgraded := exampleDocument()
	upgraded.Packages[1].Version = "2.7.4-1ubuntu0.3"
	upgraded.Packages[1].PendingVersion = ""

	rebooted := exampleDocument()
	rebooted.Reboot = Reboot{Required: new(false), Source: "reboot-required-file"}

	for name, doc := range map[string]Document{"upgraded": upgraded, "rebooted": rebooted} {
		if got := hashOf(t, doc); got == reference {
			t.Errorf("%s: the hash did not change", name)
		}
	}
}

// TestContentHashIsStable pins the canonical form: another implementation (the API, a test
// tool) computing the hash of the contract's example must find this value. It was checked with
// Python: sha256(json.dumps(doc, sort_keys=True, separators=(",", ":"), ensure_ascii=False)).
func TestContentHashIsStable(t *testing.T) {
	t.Parallel()

	const want = "sha256:64c56ace56327f5b9bdebf7f8701448722ae4b179536aaadf300ab1438da2374"

	if got := hashOf(t, exampleDocument()); got != want {
		t.Errorf("hash = %s, want %s", got, want)
	}
}

func TestContentHashDoesNotChangeTheDocument(t *testing.T) {
	t.Parallel()

	doc := exampleDocument()
	doc.ContentHash = "sha256:previous"
	_ = hashOf(t, doc)

	if doc.ContentHash != "sha256:previous" || doc.Collector.GloutonVersion == "" || doc.PackageManager.MetadataRefreshedAt == nil {
		t.Errorf("ContentHash modified its argument: %+v", doc)
	}

	if doc.Packages[0].Name != "libssl3t64" || doc.Kernel.Installed[0] != "7.0.0-43-generic" {
		t.Errorf("ContentHash sorted its argument's lists: %v %v", doc.Packages[0].Name, doc.Kernel.Installed)
	}
}

func TestNormalizeTruncatesTimes(t *testing.T) {
	t.Parallel()

	paris := time.FixedZone("CET", 3600)
	since := time.Date(2026, 11, 26, 11, 0, 0, 123456789, paris)
	doc := Document{
		GeneratedAt: time.Date(2026, 11, 26, 8, 0, 0, 999, time.UTC),
		Reboot:      Reboot{Since: &since},
		Packages:    []Package{{Name: "a", InstalledAt: &since}},
	}

	doc.Normalize()

	want := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	if *doc.Reboot.Since != want || *doc.Packages[0].InstalledAt != want {
		t.Errorf("since = %v, installed at = %v, want %v", *doc.Reboot.Since, *doc.Packages[0].InstalledAt, want)
	}

	if doc.GeneratedAt.Nanosecond() != 0 {
		t.Errorf("generated at = %v, want whole seconds", doc.GeneratedAt)
	}

	if since.Nanosecond() != 123456789 {
		t.Error("Normalize changed the caller's time")
	}
}
