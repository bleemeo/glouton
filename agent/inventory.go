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

package agent

import (
	"context"
	"os"
	"runtime"
	"time"

	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	"github.com/bleemeo/glouton/facts"
	"github.com/bleemeo/glouton/inventory"
	"github.com/bleemeo/glouton/version"
)

// setupInventory creates the software inventory's manager, when the host allows it, and returns
// what the Bleemeo connector reads of it. The inventory covers Linux only (inventory contract
// §1): elsewhere, the connector gets nothing and never calls the inventory endpoints.
func (a *agent) setupInventory() bleemeoTypes.InventorySource {
	if runtime.GOOS != "linux" {
		return nil
	}

	if a.config.Inventory.Enable {
		a.inventoryManager = inventory.NewManager(
			inventory.Options{
				HostRootPath:        a.hostRootPath,
				InContainer:         a.config.Container.Type != "",
				PrivilegedDirectory: privilegedInventoryDirectory(),
				Runner:              a.commandRunner,
				GloutonVersion:      version.Version,
				Services:            a.inventoryServices,
				Containers:          a.inventoryContainers,
			},
			a.inventoryAllowed,
		)
	} else {
		// The local opt-out: the root job stops, and what it collected goes.
		a.stopPrivilegedInventory()
	}

	return inventorySource{enabled: a.config.Inventory.Enable, manager: a.inventoryManager}
}

// stopPrivilegedInventory removes the request for the inventory's root job, and its output: for
// the local opt-out, and when Bleemeo, the only receiver of the inventory, is disabled. Also
// without the job installed: an earlier version may have left them.
func (a *agent) stopPrivilegedInventory() {
	if runtime.GOOS != "linux" || a.config.Container.Type != "" {
		return
	}

	inventory.RequestPrivileged(inventory.PrivilegedDirectory, false)
}

// privilegedInventoryDirectory is where Glouton and the inventory's root job exchange their
// files, empty when the package did not install the job: there is then nothing to merge.
func privilegedInventoryDirectory() string {
	if _, err := os.Stat(inventory.PrivilegedJob); err != nil {
		return ""
	}

	return inventory.PrivilegedDirectory
}

// inventoryAllowed tells whether the account allows the inventory: its commands are not run
// otherwise. known is false while the account's configuration is not known yet.
func (a *agent) inventoryAllowed() (allowed bool, known bool) {
	a.l.Lock()
	connector := a.bleemeoConnector
	a.l.Unlock()

	if connector == nil {
		return false, false
	}

	return connector.InventoryEnabled()
}

// inventoryServices returns the active services discovered outside containers, whose
// executable a host package may own. A service with an executable is made inactive only when
// that file is gone (uninstalled), not when it stops or fails its check.
func (a *agent) inventoryServices() []inventory.DiscoveredService {
	if a.discovery == nil {
		return nil
	}

	services, _ := a.discovery.GetLatestDiscovery()
	result := make([]inventory.DiscoveredService, 0, len(services))

	for _, service := range services {
		if !service.Active || service.ContainerID != "" || service.ExePath == "" {
			continue
		}

		result = append(result, inventory.DiscoveredService{
			Name:     service.Name,
			Instance: service.Instance,
			ExePath:  service.ExePath,
		})
	}

	return result
}

// inventoryContainers returns the host's containers, running or stopped, except those the
// configuration ignores, from the runtime's cache.
func (a *agent) inventoryContainers(ctx context.Context) ([]facts.Container, error) {
	if a.containerRuntime == nil {
		return nil, nil
	}

	return a.containerRuntime.Containers(ctx, time.Hour, false)
}

// inventorySource is the inventory as the Bleemeo connector reads it. With inventory.enable
// false there is no manager: the connector only asks Bleemeo, once, to delete the inventory.
type inventorySource struct {
	enabled bool
	manager *inventory.Manager
}

func (s inventorySource) LocallyEnabled() bool {
	return s.enabled
}

func (s inventorySource) Latest() (bleemeoTypes.InventoryDocument, bool) {
	if s.manager == nil {
		return bleemeoTypes.InventoryDocument{}, false
	}

	doc, body, ok := s.manager.LatestEncoded()
	if !ok {
		return bleemeoTypes.InventoryDocument{}, false
	}

	return bleemeoTypes.InventoryDocument{
		Body:                body,
		ContentHash:         doc.ContentHash,
		SchemaVersion:       doc.SchemaVersion,
		GeneratedAt:         doc.GeneratedAt,
		MetadataRefreshedAt: doc.PackageManager.MetadataRefreshedAt,
		PendingUnknown:      doc.PendingUnknown,
	}, true
}
