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
	"testing"
	"time"

	"github.com/bleemeo/glouton/facts"
	"github.com/google/go-cmp/cmp"
)

// detailedContainer is a container whose runtime describes the image.
type detailedContainer struct {
	facts.FakeContainer

	details facts.ImageDetails
	err     error
}

func (c detailedContainer) ImageDetails(context.Context) (facts.ImageDetails, error) {
	return c.details, c.err
}

func imageCreatedAt() time.Time { return time.Date(2026, 11, 3, 14, 2, 31, 0, time.UTC) }

func hostContainers() []facts.Container {
	nginx := detailedContainer{
		FakeRuntimeName: "docker", FakeImageID: "sha256:4b1c", FakeImageName: "nginx:1.27",
		details: facts.ImageDetails{
			RepoDigests: []string{"nginx@sha256:a9e1"},
			Platform:    "linux/amd64",
			CreatedAt:   imageCreatedAt().Add(123 * time.Millisecond),
			Labels: map[string]string{
				"org.opencontainers.image.version": "1.27.5",
				"org.opencontainers.image.source":  "https://github.com/nginx/docker-nginx",
				"maintainer":                       "NGINX Docker Maintainers",
			},
		},
	}

	return []facts.Container{
		nginx,
		// A second container on the same image: one entry.
		nginx,
		// Built locally: no repo digest.
		detailedContainer{
			FakeRuntimeName: "docker", FakeImageID: "sha256:77aa", FakeImageName: "local/app:dev",
			details: facts.ImageDetails{Platform: "linux/amd64"},
		},
		// The image was removed: what the container tells is still sent.
		detailedContainer{
			FakeRuntimeName: "docker", FakeImageID: "sha256:9f00", FakeImageName: "redis:7",
			err: errors.New("No such image"), //nolint:err113
		},
		facts.FakeContainer{
			FakeRuntimeName: "containerd", FakeImageID: "sha256:c0de", FakeImageName: "registry.k8s.io/pause:3.10",
		},
		// No image ID: left out.
		facts.FakeContainer{FakeRuntimeName: "docker", FakeImageName: "broken"},
		// A runtime the schema does not know: left out.
		facts.FakeContainer{FakeRuntimeName: "podman", FakeImageID: "sha256:1111", FakeImageName: "alpine"},
	}
}

func collectWithContainers(t *testing.T, containers ContainersFunc) Document {
	t.Helper()

	doc, err := Collect(t.Context(), Options{
		HostRootPath:   debHost(t),
		Runner:         fakeRunner{outputs: debOutputs()},
		GloutonVersion: "26.12.01.000000",
		Containers:     containers,
		Now:            func() time.Time { return time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC) },
		KernelRelease:  func() (string, error) { return "7.0.0-42-generic", nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	validate(t, doc)

	return doc
}

func TestCollectContainerImages(t *testing.T) {
	t.Parallel()

	doc := collectWithContainers(t, func(context.Context) ([]facts.Container, error) { return hostContainers(), nil })

	want := []ContainerImage{
		{ImageID: "sha256:77aa", Reference: "local/app:dev", Platform: "linux/amd64", Runtime: "docker"},
		{ImageID: "sha256:9f00", Reference: "redis:7", Runtime: "docker"},
		{ImageID: "sha256:c0de", Reference: "registry.k8s.io/pause:3.10", Runtime: "containerd"},
		{
			ImageID: "sha256:4b1c", Reference: "nginx:1.27", RepoDigests: []string{"nginx@sha256:a9e1"},
			Platform: "linux/amd64", CreatedAt: new(imageCreatedAt()), Runtime: "docker",
			// The OCI labels the contract lists, no other.
			Labels: map[string]string{
				"org.opencontainers.image.version": "1.27.5",
				"org.opencontainers.image.source":  "https://github.com/nginx/docker-nginx",
			},
		},
	}
	if diff := cmp.Diff(want, doc.ContainerImages); diff != "" {
		t.Errorf("container images (-want +got):\n%s", diff)
	}

	if len(doc.Collector.Errors) != 0 {
		t.Errorf("errors = %v", doc.Collector.Errors)
	}
}

func TestCollectContainerImagesFailure(t *testing.T) {
	t.Parallel()

	doc := collectWithContainers(t, func(context.Context) ([]facts.Container, error) {
		return nil, errors.New("docker is not running") //nolint:err113
	})

	if doc.ContainerImages != nil {
		t.Errorf("container images = %+v", doc.ContainerImages)
	}

	want := []CollectorError{{Source: sourceContainerImages, Message: "docker is not running"}}
	if diff := cmp.Diff(want, doc.Collector.Errors); diff != "" {
		t.Errorf("errors (-want +got):\n%s", diff)
	}
}

func TestImagesSignature(t *testing.T) {
	t.Parallel()

	list := func(containers ...facts.Container) ContainersFunc {
		return func(context.Context) ([]facts.Container, error) { return containers, nil }
	}

	nginx := facts.FakeContainer{FakeRuntimeName: "docker", FakeImageID: "sha256:4b1c", FakeImageName: "nginx:1.27"}
	redis := facts.FakeContainer{FakeRuntimeName: "docker", FakeImageID: "sha256:9f00", FakeImageName: "redis:7"}
	newer := facts.FakeContainer{FakeRuntimeName: "docker", FakeImageID: "sha256:5d2e", FakeImageName: "nginx:1.27"}

	ctx := t.Context()

	if imagesSignature(ctx, list(nginx, redis)) != imagesSignature(ctx, list(redis, nginx, nginx)) {
		t.Error("the order or the number of containers changes the signature")
	}

	if imagesSignature(ctx, list(nginx, redis)) == imagesSignature(ctx, list(newer, redis)) {
		t.Error("a new build of the same tag does not change the signature")
	}

	if imagesSignature(ctx, nil) != "" || imagesSignature(ctx, list()) != "" {
		t.Error("no container has a signature")
	}
}

func TestCollectContainerImagesOneEntryPerImage(t *testing.T) {
	t.Parallel()

	// postgres:16 and postgres:16.4 are the same image: one entry, whichever order the runtime
	// lists the containers in, so that the content hash does not change with it.
	details := facts.ImageDetails{RepoDigests: []string{"postgres@sha256:aa01"}}
	short := detailedContainer{FakeRuntimeName: "docker", FakeImageID: "sha256:5e9a", FakeImageName: "postgres:16", details: details}
	long := detailedContainer{FakeRuntimeName: "docker", FakeImageID: "sha256:5e9a", FakeImageName: "postgres:16.4", details: details}

	collect := func(containers ...facts.Container) Document {
		return collectWithContainers(t, func(context.Context) ([]facts.Container, error) { return containers, nil })
	}

	want := []ContainerImage{{ImageID: "sha256:5e9a", Reference: "postgres:16", RepoDigests: []string{"postgres@sha256:aa01"}, Runtime: "docker"}}

	for _, doc := range []Document{collect(short, long), collect(long, short)} {
		if diff := cmp.Diff(want, doc.ContainerImages); diff != "" {
			t.Errorf("container images (-want +got):\n%s", diff)
		}
	}

	if collect(short, long).ContentHash != collect(long, short).ContentHash {
		t.Error("the order of the containers changes the content hash")
	}
}

func TestCollectContainerImagesCreatedFrom(t *testing.T) {
	t.Parallel()

	containers := []facts.Container{
		// nginx:1.27 was re-pulled since: its name leads to the new image, the container runs
		// the one it was created from.
		detailedContainer{
			FakeID: "k8s.io/web", FakeRuntimeName: "containerd", FakeImageID: "sha256:0e3w", FakeImageName: "docker.io/library/nginx:1.27",
			details: facts.ImageDetails{ImageID: "sha256:01d0"},
		},
		// Its image was removed: still sent, with the image it was created from.
		detailedContainer{
			FakeID: "k8s.io/cache", FakeRuntimeName: "containerd", FakeImageName: "docker.io/library/redis:7",
			details: facts.ImageDetails{ImageID: "sha256:9f00"},
		},
	}

	doc := collectWithContainers(t, func(context.Context) ([]facts.Container, error) { return containers, nil })

	want := []ContainerImage{
		{ImageID: "sha256:01d0", Reference: "docker.io/library/nginx:1.27", Runtime: "containerd"},
		{ImageID: "sha256:9f00", Reference: "docker.io/library/redis:7", Runtime: "containerd"},
	}
	if diff := cmp.Diff(want, doc.ContainerImages); diff != "" {
		t.Errorf("container images (-want +got):\n%s", diff)
	}
}
