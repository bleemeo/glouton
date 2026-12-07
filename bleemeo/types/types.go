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

package types

import (
	"context"
	"time"

	"github.com/bleemeo/bleemeo-go"
	"github.com/bleemeo/glouton/config"
	"github.com/bleemeo/glouton/discovery"
	"github.com/bleemeo/glouton/facts"
	"github.com/bleemeo/glouton/prometheus/exporter/snmp"
	"github.com/bleemeo/glouton/threshold"
	"github.com/bleemeo/glouton/types"

	paho "github.com/eclipse/paho.mqtt.golang"
	"golang.org/x/oauth2"
)

// GlobalOption are option user by most component of bleemeo.Connector.
type GlobalOption struct {
	Config                  config.Config
	ConfigItems             []config.Item
	State                   State
	Facts                   FactProvider
	Process                 ProcessProvider
	Docker                  DockerProvider
	SNMP                    []*snmp.Target
	SNMPOnlineTarget        func() int
	Store                   Store
	Discovery               discovery.PersistentDiscoverer
	MonitorManager          MonitorManager
	NotifyFirstRegistration func()
	NotifyHooksUpdate       func()
	BlackboxScraperName     string
	ReloadState             BleemeoReloadState
	WriteDiagnosticArchive  func(ctx context.Context, archive types.ArchiveWriter) error
	VSphereDevices          func(ctx context.Context, maxAge time.Duration) []VSphereDevice
	FindVSphereDevice       func(ctx context.Context, vSphere, moid string) VSphereDevice
	LastVSphereChange       func(ctx context.Context) time.Time
	VSphereEndpointsInError func() map[string]bool

	UpdateMetricResolution         func(defaultResolution time.Duration)
	UpdateThresholds               func(thresholds map[string]threshold.Threshold, firstUpdate bool)
	UpdateUnits                    func(units map[string]threshold.Unit)
	IsContainerEnabled             func(facts.Container) (bool, bool)
	IsContainerNameRecentlyDeleted func(name string) bool
	PahoLastPingCheckAt            func() time.Time
	LastMetricAnnotationChange     func() time.Time
	// IsMetricAllowed returns whether a metric is allowed or not in the config files.
	IsMetricAllowed func(lbls map[string]string) bool
	// ConfigWarnings returns the current configuration warnings, sent as the config status.
	ConfigWarnings func() []error
	// Inventory is the host's software inventory; nil when Glouton does not collect it.
	Inventory InventorySource
}

// InventorySource is what the Bleemeo connector needs of the software inventory.
type InventorySource interface {
	// LocallyEnabled tells whether the host's configuration allows the inventory
	// (inventory.enable): when it does not, Bleemeo is asked once to delete it.
	LocallyEnabled() bool
	// Latest returns the last document collected, false before the first one.
	Latest() (InventoryDocument, bool)
}

// InventoryDocument is a collected inventory, ready to send.
type InventoryDocument struct {
	// Body is the document as JSON, gzip-compressed.
	Body                []byte
	ContentHash         string
	SchemaVersion       string
	GeneratedAt         time.Time
	MetadataRefreshedAt *time.Time
	// PendingUnknown tells a document without the pending updates because the host cannot
	// tell them: it never replaces a document that told them.
	PendingUnknown bool
}

// MonitorManager is the interface used by Bleemeo to update the dynamic monitors list.
type MonitorManager interface {
	// UpdateDynamicTargets updates the list of dynamic monitors to watch.
	UpdateDynamicTargets(monitors []types.Monitor) error
}

// State is the interface used by Bleemeo to access State.
type State interface {
	Set(key string, object any) error
	Get(key string, result any) error
	GetByPrefix(keyPrefix string, resultType any) (map[string]any, error)
	Delete(key string) error
	BleemeoCredentials() (string, string)
	SetBleemeoCredentials(agentUUID string, password string) error
}

// FactProvider is the interface used by Bleemeo to access facts.
type FactProvider interface {
	Facts(ctx context.Context, maxAge time.Duration) (facts map[string]string, err error)
}

// ProcessProvider is the interface used by Bleemeo to access processes.
type ProcessProvider interface {
	TopInfo() facts.TopInfo
}

// DockerProvider is the interface used by Bleemeo to access Docker containers.
type DockerProvider interface {
	Containers(ctx context.Context, maxAge time.Duration, includeIgnored bool) (containers []facts.Container, err error)
	ContainerLastKill(containerID string) time.Time
	LastUpdate() time.Time
	ContainerExists(containerID string) bool
}

// Store is the interface used by Bleemeo to access Metric Store.
type Store interface {
	Metrics(filters map[string]string) (result []types.Metric, err error)
	MetricsCount() int
	DropMetrics(labelsList []map[string]string)
	AddNotifiee(cb func([]types.MetricPoint)) int
	RemoveNotifiee(id int)
}

// AgentID is an agent UUID.
// This type exists for the sole purpose of making type definitions clearer.
type AgentID string

// DisableReason is a list of status why Bleemeo connector may be (temporary) disabled.
type DisableReason int

// List of possible value for DisableReason.
const (
	NotDisabled DisableReason = iota
	DisableDuplicatedAgent
	DisableTooManyErrors
	DisableTooManyRequests
	DisableAgentTooOld
	DisableAuthenticationError
	DisableTimeDrift
	DisableRequestReconnection
)

func (r DisableReason) String() string {
	switch r {
	case DisableDuplicatedAgent:
		return "duplicated state.json"
	case DisableTooManyErrors:
		return "too many errors"
	case DisableTooManyRequests:
		return "too many requests - client is throttled"
	case DisableAgentTooOld:
		return "this agent is too old, and cannot be connected to our managed service"
	case DisableAuthenticationError:
		return "authentication error with Bleemeo API"
	case DisableTimeDrift:
		return "local time is too different from actual time"
	case DisableRequestReconnection:
		return "request MQTT reconnection"
	case NotDisabled:
		return "not disabled"
	default:
		return "unspecified reason"
	}
}

// DisabledError is returned when the Bleemeo connector can't do something until Until because of Reason.
type DisabledError struct {
	Until  time.Time
	Reason DisableReason
}

func (e *DisabledError) Error() string {
	return "bleemeo connector is disabled: " + e.Reason.String()
}

// DenyReason is the reason why a metric was denied.
type DenyReason int

const (
	NotDenied DenyReason = iota
	DenyNotAvailableInCurrentPlan
	DenyErrorOccurred
	DenyNoDockerIntegration
	DenyItemTooLong
	DenyMissingContainerID
)

func (d DenyReason) String() string {
	switch d {
	case DenyNotAvailableInCurrentPlan:
		return "not available in the current plan"
	case DenyErrorOccurred:
		return "an unexpected error occurred"
	case DenyNoDockerIntegration:
		return "docker integration is not available in the current plan"
	case DenyItemTooLong:
		return "item too long"
	case DenyMissingContainerID:
		return "temporarily denied, waiting to detect the associated container"
	case NotDenied:
		return "not denied"
	default:
		return "unspecified reason"
	}
}

type GloutonAccountConfig struct {
	LiveProcessResolution  time.Duration
	LiveProcess            bool
	ApplicationIntegration bool
	DockerIntegration      bool
	SNMPIntegration        bool
	VSphereIntegration     bool
	Suspended              bool
	AgentConfigByName      map[bleemeo.AgentType]GloutonAgentConfig
	AgentConfigByID        map[string]GloutonAgentConfig
	MaxCustomMetrics       int
	// SendRegistrationStatus is true only when the account's config is the boolean true: a
	// missing config disables the feature.
	SendRegistrationStatus bool
	// SendConfigStatus is true only when the account's config is the boolean true: a missing
	// config disables the feature.
	SendConfigStatus bool
	// SendInventory is true only when the account's config is the boolean true: a missing
	// config disables the feature.
	SendInventory bool
}

type GloutonAgentConfig struct {
	MetricsAllowlist map[string]bool
	MetricResolution time.Duration
}

type GloutonProbeAccountConfig struct {
	MetricResolution time.Duration
	MetricsAllowlist map[string]bool
	Suspended        bool
}

// BleemeoReloadState is used to keep some Bleemeo components alive during reloads.
type BleemeoReloadState interface {
	MQTTReloadState() MQTTReloadState
	SetMQTTReloadState(client MQTTReloadState)
	NextFullSync() time.Time
	SetNextFullSync(t time.Time)
	FullSyncCount() int
	SetFullSyncCount(count int)
	Token() *oauth2.Token
	SetToken(token *oauth2.Token)
	Close()
}

// MQTTReloadState allows changing some event handlers at runtime.
type MQTTReloadState interface {
	SetMQTT(mqtt MQTTClient)
	OnConnect(cli paho.Client)
	ConnectChannel() <-chan paho.Client
	OnNotification(cli paho.Client, msg paho.Message)
	NotificationChannel() <-chan paho.Message
	PopPendingPoints() []types.MetricPoint
	SetPendingPoints(points []types.MetricPoint)
	ClientState() types.MQTTReloadState
	Close()
}

type MQTTClient interface {
	PublishAsJSON(topic string, payload any, retry bool) error
	PublishBytes(ctx context.Context, topic string, payload []byte, retry bool) error
	Run(ctx context.Context)
	IsConnectionOpen() bool
	DiagnosticArchive(ctx context.Context, archive types.ArchiveWriter) error
	LastReport() time.Time
	Disable(until time.Time)
	DisabledUntil() time.Time
	ConnectionStatus() types.MQTTConnectionStatus
	Disconnect(timeout time.Duration)
	ForceReconnect()
}

type VSphereDevice interface {
	// Kind returns the type of the VSphereDevice (VirtualMachine, HostSystem, ...).
	Kind() string
	FQDN() string
	// Source returns the host address of the vCenter/ESXI from which this VSphereDevice was described.
	Source() string
	// MOID returns the Managed Object ID of this VSphereDevice,
	// which is an internal VMware identifier generated by vSphere.
	MOID() string
	Name() string

	Facts() map[string]string

	IsPoweredOn() bool
	LatestError() error
}
