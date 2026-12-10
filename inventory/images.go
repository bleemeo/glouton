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
	"time"

	"github.com/bleemeo/glouton/facts"
	containerTypes "github.com/bleemeo/glouton/facts/container-runtime/types"
	"github.com/bleemeo/glouton/logger"
)

// sourceContainerImages is the collector.errors source of the container images.
const sourceContainerImages = "container-images"

// The schema's bounds on the container images.
const (
	maxContainerImages = 500
	maxRepoDigests     = 50
	maxImageIDLength   = 100
	maxReferenceLength = 500
	maxDigestLength    = 500
	maxPlatformLength  = 64
	maxLabelLength     = 500
)

// imageLabels are the only image labels the inventory sends (inventory contract §4).
var imageLabels = []string{ //nolint:gochecknoglobals
	"org.opencontainers.image.version",
	"org.opencontainers.image.source",
	"org.opencontainers.image.revision",
	"org.opencontainers.image.vendor",
}

// ContainersFunc returns the host's containers, running or stopped.
type ContainersFunc func(ctx context.Context) ([]facts.Container, error)

// collectContainerImages fills one entry per distinct image used by a container: registry
// references and metadata from the runtime, never the image's layers or files (decision of
// 2026-11-26).
func (c *collector) collectContainerImages(ctx context.Context, doc *Document) {
	if c.options.Containers == nil {
		return
	}

	containers, err := c.options.Containers(ctx)
	if err != nil {
		c.fail(doc, sourceContainerImages, err)

		return
	}

	// One entry per image of a runtime, whatever the references its containers were started
	// with (postgres:16 and postgres:16.4 may be one image): the smallest reference, so that
	// the document does not change with the order the runtime lists its containers in.
	entries := make(map[[2]string]ContainerImage)
	details := make(map[[3]string]imageDetailsResult)

	for _, container := range containers {
		described := describeImage(ctx, container, details)

		image, ok := containerImage(container, described.details.ImageID)
		if !ok {
			continue
		}

		key := [2]string{image.Runtime, image.ImageID}

		if entry, ok := entries[key]; ok {
			if image.Reference < entry.Reference {
				entry.Reference = image.Reference
				entries[key] = entry
			}

			continue
		}

		if len(entries) == maxContainerImages {
			c.fail(doc, sourceContainerImages, fmt.Errorf("%w: more than %d images, the others are not sent", errPermanent, maxContainerImages))

			break
		}

		if described.ok {
			addImageDetails(&image, described.details)
		}

		entries[key] = image
	}

	for _, image := range entries {
		doc.ContainerImages = append(doc.ContainerImages, image)
	}
}

type imageDetailsResult struct {
	details facts.ImageDetails
	ok      bool
}

// describeImage asks the container's runtime to describe its image, once per image as the
// container names it.
func describeImage(ctx context.Context, container facts.Container, cache map[[3]string]imageDetailsResult) imageDetailsResult {
	detailer, ok := container.(facts.ImageDetailer)
	if !ok {
		return imageDetailsResult{}
	}

	// The image the container was created from may differ from the one its name leads to now
	// (containerd): the cache is per container then.
	key := [3]string{container.RuntimeName(), container.ImageID(), container.ImageName()}
	if container.RuntimeName() == containerTypes.ContainerDRuntime {
		key[1] = container.ID()
	}

	if result, ok := cache[key]; ok {
		return result
	}

	details, err := detailer.ImageDetails(ctx)

	result := imageDetailsResult{details: details, ok: err == nil}

	switch {
	case err == nil, errors.Is(err, facts.ErrNoImageDetails):
	default:
		// The image was removed since the container was created: the entry stays, with what
		// the container tells.
		logger.V(2).Printf("Software inventory: unable to describe the image %s: %v", container.ImageName(), err)
	}

	cache[key] = result

	return result
}

// containerImage is the entry of a container's image, without the runtime's details; false
// for a container that tells no usable image. createdImageID is the image the container was
// created from when its runtime recorded it, which wins over the image its name leads to now.
func containerImage(container facts.Container, createdImageID string) (ContainerImage, bool) {
	var runtime string

	switch container.RuntimeName() {
	case containerTypes.DockerRuntime:
		runtime = "docker"
	case containerTypes.ContainerDRuntime:
		runtime = "containerd"
	default:
		return ContainerImage{}, false
	}

	imageID := createdImageID
	if imageID == "" {
		imageID = container.ImageID()
	}

	image := ContainerImage{ImageID: imageID, Reference: container.ImageName(), Runtime: runtime}

	if image.ImageID == "" || len(image.ImageID) > maxImageIDLength {
		return ContainerImage{}, false
	}

	if image.Reference == "" {
		image.Reference = image.ImageID
	}

	if len(image.Reference) > maxReferenceLength {
		return ContainerImage{}, false
	}

	return image, true
}

func addImageDetails(image *ContainerImage, details facts.ImageDetails) {
	for _, digest := range details.RepoDigests {
		if digest != "" && len(digest) <= maxDigestLength && len(image.RepoDigests) < maxRepoDigests {
			image.RepoDigests = append(image.RepoDigests, digest)
		}
	}

	if len(details.Platform) <= maxPlatformLength {
		image.Platform = details.Platform
	}

	if !details.CreatedAt.IsZero() {
		image.CreatedAt = new(details.CreatedAt.UTC())
	}

	for _, name := range imageLabels {
		value, ok := details.Labels[name]
		if !ok || value == "" || len(value) > maxLabelLength {
			continue
		}

		if image.Labels == nil {
			image.Labels = make(map[string]string)
		}

		image.Labels[name] = value
	}
}

// imagesSignature sums up the images the host's containers use: a container on a new image is
// worth a collection.
func imagesSignature(ctx context.Context, containers ContainersFunc) string {
	if containers == nil {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	list, err := containers(ctx)
	if err != nil || len(list) == 0 {
		return ""
	}

	keys := make([]string, 0, len(list))

	for _, container := range list {
		if image, ok := containerImage(container, ""); ok {
			keys = append(keys, image.ImageID+"\x00"+image.Reference)
		}
	}

	slices.Sort(keys)
	keys = slices.Compact(keys)

	hash := fnv.New64a()
	_, _ = hash.Write([]byte(strings.Join(keys, "\n")))

	return fmt.Sprintf("images:%x", hash.Sum64())
}
