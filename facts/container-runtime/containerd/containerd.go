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

package containerd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bleemeo/glouton/config"
	"github.com/bleemeo/glouton/facts"
	"github.com/bleemeo/glouton/facts/container-runtime/internal/obfuscation"
	containerTypes "github.com/bleemeo/glouton/facts/container-runtime/types"
	"github.com/bleemeo/glouton/logger"
	"github.com/bleemeo/glouton/types"

	v1 "github.com/containerd/cgroups/v3/cgroup1/stats"
	v2 "github.com/containerd/cgroups/v3/cgroup2/stats"
	pbEvents "github.com/containerd/containerd/api/events"
	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/events"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/mitchellh/copystructure"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/prometheus/procfs"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/process"
)

const runtimeName = "containerd"

const (
	metricCPUPeriods          = "container_cpu_periods"
	metricCPUThrottledPeriods = "container_cpu_throttled_periods"
	metricCPUThrottledPerc    = "container_cpu_throttled_perc"
)

var (
	errNotFound         = errors.New("not found")
	errIgnoredContainer = errors.New("container ignored")
	errNoAddresses      = errors.New("not addressed given")
)

// Containerd implement connector to containerd.
type Containerd struct {
	Addresses                 []string
	DeletedContainersCallback func(containersID []string)
	IsContainerIgnored        func(facts.Container) bool

	hostRoot string

	l                 sync.Mutex
	workedOnce        bool
	openConnection    func(ctx context.Context, address string) (cl containerdClient, err error)
	client            containerdClient
	lastUpdate        time.Time
	lastDelete        map[string]time.Time
	lastDestroyedName map[string]time.Time
	containers        map[string]containerObject
	ignoredID         map[string]bool
	notifyC           chan facts.ContainerEvent
	pastMetricValues  []metricValue
}

// ignore "moby" namespace. It contains container managed by Docker, for which
// Docker connector must be used.
// Thought containerd we will be missing important information like name and IP address.
const ignoredNamespace = "moby"

// New returns a new Docker runtime.
func New(
	runtime config.ContainerRuntimeAddresses,
	hostRoot string,
	deletedContainersCallback func(containersID []string),
	isContainerIgnored func(facts.Container) bool,
) *Containerd {
	return newWithOpenner(
		containerTypes.ExpandRuntimeAddresses(runtime, hostRoot),
		hostRoot,
		deletedContainersCallback,
		isContainerIgnored,
		openConnection,
	)
}

func newWithOpenner(
	addresses []string,
	hostRoot string,
	deletedContainersCallback func(containersID []string),
	isContainerIgnored func(facts.Container) bool,
	openConnection func(ctx context.Context, address string) (cl containerdClient, err error),
) *Containerd {
	return &Containerd{
		openConnection:            openConnection,
		Addresses:                 addresses,
		hostRoot:                  hostRoot,
		DeletedContainersCallback: deletedContainersCallback,
		IsContainerIgnored:        isContainerIgnored,
		lastDelete:                make(map[string]time.Time),
		lastDestroyedName:         make(map[string]time.Time),
		containers:                make(map[string]containerObject),
		ignoredID:                 make(map[string]bool),
	}
}

func (c *Containerd) DiagnosticArchive(_ context.Context, archive types.ArchiveWriter) error {
	file, err := archive.Create("containerd.json")
	if err != nil {
		return err
	}

	c.l.Lock()
	defer c.l.Unlock()

	type containerInfo struct {
		ID        string
		Name      string
		IsIgnored bool
		PID       int
		// NetNamespace tells why a container has no network metrics: they're only read for "isolated".
		NetNamespace string
	}

	ctrs := make([]containerInfo, 0, len(c.containers))

	for _, row := range c.containers {
		ctrs = append(ctrs, containerInfo{
			ID:           row.ID(),
			Name:         row.ContainerName(),
			IsIgnored:    c.ignoredID[row.ID()],
			PID:          row.pid,
			NetNamespace: row.netNamespace.String(),
		})
	}

	obj := struct {
		WorkedOnce        bool
		Containers        []containerInfo
		LastDestroyedName map[string]time.Time
		LastUpdate        time.Time
		PastMetricValues  []metricValue
		AllLastDelete     map[string]time.Time
	}{
		WorkedOnce:        c.workedOnce,
		Containers:        ctrs,
		LastDestroyedName: c.lastDestroyedName,
		LastUpdate:        c.lastUpdate,
		PastMetricValues:  c.pastMetricValues,
		AllLastDelete:     c.lastDelete,
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")

	return enc.Encode(obj)
}

func (c *Containerd) ContainerExists(id string) bool {
	c.l.Lock()
	defer c.l.Unlock()

	_, found := c.containers[id]

	return found
}

// LastUpdate return the last time containers list was updated.
func (c *Containerd) LastUpdate() time.Time {
	c.l.Lock()
	defer c.l.Unlock()

	return c.lastUpdate
}

// RuntimeFact will return facts from the ContainerD runtime, like containerd_version.
func (c *Containerd) RuntimeFact(ctx context.Context, currentFact map[string]string) map[string]string {
	_ = currentFact

	c.l.Lock()
	defer c.l.Unlock()

	cl, err := c.getClient(ctx)
	if err != nil {
		return nil
	}

	ns, err := cl.Namespaces(ctx)
	if err != nil {
		return nil
	}

	// If containerD has only moby namespace, ignore it. It likely means this containerD is
	// only here for Docker and Glouton will provide facts from Docker directly.
	if len(ns) == 1 && ns[0] == ignoredNamespace {
		return nil
	}

	version, err := cl.Version(ctx)
	if err != nil {
		if c.client != nil {
			_ = c.client.Close()
		}

		c.client = nil

		return nil
	}

	return map[string]string{
		"containerd_version": version.Version,
		"container_runtime":  runtimeName,
	}
}

// Metrics return metrics in a format similar to the one returned by Telegraf docker input.
// Note that Metrics will never open the connection to ContainerD and will return empty points if not connected.
func (c *Containerd) Metrics(ctx context.Context, now time.Time) ([]types.MetricPoint, error) {
	c.l.Lock()

	cl := c.client

	c.l.Unlock()

	if cl == nil {
		return nil, nil
	}

	// ensure information isn't too much out-dated
	_, err := c.Containers(ctx, 10*time.Minute, false)
	if err != nil {
		return nil, err
	}

	idPerNamespace := make(map[string][]string)
	gloutonIDToName := make(map[string]string)
	gloutonIDToNetNamespace := make(map[string]string)
	netNamespacePIDs := make(map[string][]int)

	c.l.Lock()

	for _, cont := range c.containers {
		if !c.IsContainerIgnored(cont) {
			idPerNamespace[cont.namespace] = append(idPerNamespace[cont.namespace], "id=="+cont.info.ID)

			gloutonIDToName[cont.ID()] = cont.ContainerName()

			if cont.netNamespace == netNamespaceIsolated {
				key := cont.netNamespaceKey()
				gloutonIDToNetNamespace[cont.ID()] = key
				netNamespacePIDs[key] = append(netNamespacePIDs[key], cont.pid)
			}
		}
	}

	c.l.Unlock()

	newValues := make([]metricValue, 0, len(gloutonIDToName))

	// Each network namespace is read once, through the first of its containers whose PID can be read:
	// one of them may have exited since the cache refresh.
	netTrafficByNamespace := make(map[string]netTraffic, len(netNamespacePIDs))

	for key, pids := range netNamespacePIDs {
		for _, pid := range pids {
			if traffic := netTrafficFromProc(pid, c.hostRoot); traffic.found {
				netTrafficByNamespace[key] = traffic

				break
			}
		}
	}

	for ns, ids := range idPerNamespace {
		ctx := namespaces.WithNamespace(ctx, ns)

		r, err := cl.Metrics(ctx, ids)
		if err != nil {
			return nil, err
		}

		for _, metric := range r.GetMetrics() {
			if metric == nil || metric.GetData() == nil {
				continue
			}

			data, err := typeurl.UnmarshalAny(metric.GetData())
			if err != nil {
				logger.V(2).Printf("unable to unmarshal metrics value: %v", err)

				continue
			}

			valueMap, err := convertMetric(data)
			if errors.Is(err, errNotImplemented) {
				logger.V(2).Printf("unexpected type for metric: %s", metric.GetData().GetTypeUrl())

				continue
			}

			if traffic, ok := netTrafficByNamespace[gloutonIDToNetNamespace[ns+"/"+metric.GetID()]]; ok {
				valueMap["container_net_bits_recv"] = traffic.recvBytes * 8
				valueMap["container_net_bits_sent"] = traffic.sentBytes * 8
			}

			newValues = append(newValues, metricValue{
				ContainerNamespace: ns,
				ContainerID:        metric.GetID(),
				Time:               now,
				Values:             valueMap,
			})
		}
	}

	c.l.Lock()
	defer c.l.Unlock()

	points := rateFromMetricValue(gloutonIDToName, c.pastMetricValues, newValues)
	c.pastMetricValues = newValues

	return points, nil
}

func convertMetric(data any) (map[string]uint64, error) {
	valueMap := make(map[string]uint64)

	switch value := data.(type) {
	case *v1.Metrics:
		for _, row := range value.GetNetwork() {
			if row != nil {
				valueMap["container_net_bits_sent"] += row.GetTxBytes() * 8
				valueMap["container_net_bits_recv"] += row.GetRxBytes() * 8
			}
		}

		if value.GetCPU() != nil && value.GetCPU().GetUsage() != nil {
			// Convert value from nano-seconds to micro-second
			valueMap["container_cpu_used"] = value.GetCPU().GetUsage().GetTotal() / 1e3
		}

		if value.GetCPU() != nil && value.GetCPU().GetThrottling() != nil {
			valueMap[metricCPUThrottledPeriods] = value.GetCPU().GetThrottling().GetThrottledPeriods()
			valueMap[metricCPUPeriods] = value.GetCPU().GetThrottling().GetPeriods()
		}

		if value.GetBlkio() != nil {
			for _, row := range value.GetBlkio().GetIoServiceBytesRecursive() {
				if row != nil && row.GetOp() == "Read" {
					valueMap["container_io_read_bytes"] += row.GetValue()
				} else if row != nil && row.GetOp() == "Write" {
					valueMap["container_io_write_bytes"] += row.GetValue()
				}
			}
		}

		if value.GetMemory() != nil && value.GetMemory().GetUsage() != nil {
			valueMap["container_mem_used"] = value.GetMemory().GetUsage().GetUsage()
			valueMap["container_mem_limit"] = value.GetMemory().GetUsage().GetLimit()
		}
	case *v2.Metrics:
		if value.GetCPU() != nil {
			valueMap["container_cpu_used"] = value.GetCPU().GetUsageUsec()
			valueMap[metricCPUThrottledPeriods] = value.GetCPU().GetNrThrottled()
			valueMap[metricCPUPeriods] = value.GetCPU().GetNrPeriods()
		}

		if value.GetIo() != nil {
			for _, row := range value.GetIo().GetUsage() {
				if row != nil {
					valueMap["container_io_read_bytes"] += row.GetRbytes()
					valueMap["container_io_write_bytes"] += row.GetWbytes()
				}
			}
		}

		if value.GetMemory() != nil {
			valueMap["container_mem_used"] = value.GetMemory().GetUsage()
			valueMap["container_mem_limit"] = value.GetMemory().GetUsageLimit()
		}
	default:
		return nil, errNotImplemented
	}

	return valueMap, nil
}

func (c *Containerd) MetricsMinute(_ context.Context, now time.Time) ([]types.MetricPoint, error) {
	_ = now

	return nil, nil
}

// CachedContainer return a container without querying ContainerD, it use in-memory cache which must have been filled by a call to Continers().
func (c *Containerd) CachedContainer(containerID string) (cont facts.Container, found bool) {
	c.l.Lock()
	defer c.l.Unlock()

	cont, found = c.containers[containerID]

	return cont, found
}

// Containers return ContainerD containers.
func (c *Containerd) Containers(ctx context.Context, maxAge time.Duration, includeIgnored bool) (containers []facts.Container, err error) {
	containers, _, _, err = c.EnumerateContainers(ctx, maxAge, includeIgnored)

	return containers, err
}

// EnumerateContainers implements crTypes.RuntimeInterface. mayForgetAbsent always equals complete here: a
// single runtime has no "some other runtime" to exempt.
func (c *Containerd) EnumerateContainers(ctx context.Context, maxAge time.Duration, includeIgnored bool) (containers []facts.Container, complete bool, mayForgetAbsent bool, err error) {
	c.l.Lock()
	defer c.l.Unlock()

	if time.Since(c.lastUpdate) >= maxAge {
		err = c.updateContainers(ctx)
		if err != nil {
			if !c.workedOnce {
				return nil, false, false, nil
			}

			return nil, false, false, err
		}
	}

	containers = make([]facts.Container, 0, len(c.containers))
	for _, cont := range c.containers {
		if includeIgnored || !c.IsContainerIgnored(cont) {
			containers = append(containers, cont)
		}
	}

	// A cache hit (no refresh due this call) counts as complete too: the cache only ever holds a fully
	// successful enumeration, since a failed refresh returns above rather than falling back to it.
	return containers, true, true, nil
}

// IsRuntimeRunning returns whether or not Containerd is available
//
// IsRuntimeRunning will try to open a new connection if it never tried. It will also check that connection is still working (do a ping).
// Note: if ContainerD is running but Glouton can't access it, IsRuntimeRunning will return false.
func (c *Containerd) IsRuntimeRunning(ctx context.Context) bool {
	c.l.Lock()
	defer c.l.Unlock()

	_, err := c.getClient(ctx)
	if err != nil {
		return false
	}

	_, err = c.client.Version(ctx)
	if err != nil {
		if c.client != nil {
			_ = c.client.Close()
		}

		c.client = nil

		return false
	}

	return true
}

// Exec run a command in a container and return stdout+stderr.
func (c *Containerd) Exec(ctx context.Context, containerID string, cmd []string) ([]byte, error) {
	c.l.Lock()
	cl, err := c.getClient(ctx)

	cont, found := c.containers[containerID]

	c.l.Unlock()

	if err != nil {
		return nil, err
	}

	if !found {
		return nil, fmt.Errorf("container %w: %s", errNotFound, containerID)
	}

	// general workflow for exec is inspired by ctr tasks exec command.

	ctx = namespaces.WithNamespace(ctx, cont.namespace)

	container, err := cl.LoadContainer(ctx, cont.info.ID)
	if err != nil {
		return nil, err
	}

	task, err := container.Task(ctx, nil)
	if err != nil {
		return nil, err
	}

	var pspec specs.Process

	if cont.info.Spec.Process != nil {
		pspec = *cont.info.Spec.Process
	}

	pspec.Terminal = false
	pspec.Args = cmd

	buffer := bytes.NewBuffer(nil)

	ioCreator := cio.NewCreator(
		cio.WithStreams(nil, buffer, buffer),
	)

	proc, err := task.Exec(ctx, "glouton-exec-id", &pspec, ioCreator)
	if err != nil {
		return nil, err
	}

	statusC, err := proc.Wait(ctx)
	if err != nil {
		return nil, err
	}

	if err := proc.Start(ctx); err != nil {
		return nil, err
	}

	var status client.ExitStatus

	select {
	case status = <-statusC:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	_, _, err = status.Result()
	if err != nil {
		return nil, err
	}

	return buffer.Bytes(), nil
}

// Events return the channel used to send events. There is only one shared channel (so
// multiple consumer should be implemented by caller).
func (c *Containerd) Events() <-chan facts.ContainerEvent {
	c.l.Lock()
	defer c.l.Unlock()

	if c.notifyC == nil {
		c.notifyC = make(chan facts.ContainerEvent)
	}

	return c.notifyC
}

// ProcessWithCache facts.containerRuntime.
func (c *Containerd) ProcessWithCache() facts.ContainerRuntimeProcessQuerier {
	return &containerdProcessQuerier{
		c:             c,
		pid2container: make(map[int]containerObject),
	}
}

// Run will run connect and listen to ContainerD event until context is cancelled
//
// Any error (unable to connect due to permission issue or ContainerD down) are not returned
// by Run but could be retrieved with LastError.
func (c *Containerd) Run(ctx context.Context) error {
	var (
		lastErrorNotify  time.Time
		sleepDelay       float64
		reconnectAttempt int
	)

	notifyError := func(err error) {
		if time.Since(lastErrorNotify) < time.Hour && reconnectAttempt > 1 {
			return
		}

		if strings.Contains(err.Error(), "permission denied") {
			logger.Printf(
				"The agent is not permitted to access ContainerD, the ContainerD integration will be disabled.",
			)
		} else if isContainerdRunning() {
			logger.Printf("Unable to contact ContainerD: %v", err)
		}

		lastErrorNotify = time.Now()
	}

	// This will initialize d.notifyC
	c.Events()

	for {
		err := c.run(ctx)

		c.l.Lock()

		reconnectAttempt++

		if err != nil {
			notifyError(err)
		}

		sleepDelay = 5 * math.Pow(2, float64(reconnectAttempt))
		if sleepDelay > 60 {
			sleepDelay = 60
		}

		c.l.Unlock()

		select {
		case <-time.After(time.Duration(sleepDelay) * time.Second):
		case <-ctx.Done():
			close(c.notifyC)

			c.l.Lock()

			if c.client != nil {
				_ = c.client.Close()
				c.client = nil
			}

			c.l.Unlock()

			return nil
		}
	}
}

// ContainerLastKill return the last time a container was killed or zero-time if unknown.
// containerd does not provide this information.
func (c *Containerd) ContainerLastKill(containerID string) time.Time {
	_ = containerID

	return time.Time{}
}

// ContainerLastDelete return the last time a container was deleted or zero-time if unknown.
func (c *Containerd) ContainerLastDelete(containerID string) time.Time {
	c.l.Lock()
	defer c.l.Unlock()

	return c.lastDelete[containerID]
}

func (c *Containerd) ContainerByNameLastDelete(name string) time.Time {
	c.l.Lock()
	defer c.l.Unlock()

	return c.lastDestroyedName[name]
}

// ContainerTerminationGracePeriod return the duration between a kill and the forced stop. Use 0 if unknown.
func (c *Containerd) ContainerTerminationGracePeriod(containerID string) time.Duration {
	_ = containerID

	return 0
}

func (c *Containerd) run(ctx context.Context) error {
	c.l.Lock()

	cl, err := c.getClient(ctx)

	c.l.Unlock()

	if err != nil {
		return err
	}

	// Make sure information is recent enough
	_, _ = c.Containers(ctx, time.Minute, false)

	ctx2, cancel := context.WithCancel(ctx)
	defer cancel()

	eventC, errC := cl.Events(ctx2)

	var lastCleanup time.Time

	for {
		if time.Since(lastCleanup) > 10*time.Minute {
			c.l.Lock()

			for k, v := range c.lastDelete {
				if time.Since(v) > 10*time.Minute {
					delete(c.lastDelete, k)
				}
			}

			for k, v := range c.lastDestroyedName {
				if time.Since(v) > 10*time.Minute {
					delete(c.lastDestroyedName, k)
				}
			}

			lastCleanup = time.Now()

			c.l.Unlock()
		}

		select {
		case event, ok := <-eventC:
			if !ok {
				return ctx.Err()
			}

			if !strings.HasPrefix(event.Topic, "/containers/") && !strings.HasPrefix(event.Topic, "/tasks/") {
				continue
			}

			result, err := typeurl.UnmarshalAny(event.Event)
			if err != nil {
				logger.V(2).Printf("unable to decode event payload: %v", err)

				continue
			}

			if event.Namespace == ignoredNamespace {
				continue
			}

			gloutonEvent := facts.ContainerEvent{}

			switch value := result.(type) {
			case *pbEvents.ContainerCreate:
				gloutonEvent.ContainerID = fmt.Sprintf("%s/%s", event.Namespace, value.GetID())
				gloutonEvent.Type = facts.EventTypeCreate
			case *pbEvents.ContainerDelete:
				gloutonEvent.ContainerID = fmt.Sprintf("%s/%s", event.Namespace, value.GetID())
				gloutonEvent.Type = facts.EventTypeDelete
			case *pbEvents.TaskStart:
				gloutonEvent.ContainerID = fmt.Sprintf("%s/%s", event.Namespace, value.GetContainerID())
				gloutonEvent.Type = facts.EventTypeStart
			case *pbEvents.TaskExit:
				gloutonEvent.ContainerID = fmt.Sprintf("%s/%s", event.Namespace, value.GetContainerID())
				gloutonEvent.Type = facts.EventTypeStop
			default:
				continue
			}

			c.l.Lock()

			container, found := c.containers[gloutonEvent.ContainerID]
			if found {
				gloutonEvent.Container = container
			}

			switch gloutonEvent.Type { //nolint:exhaustive,nolintlint
			case facts.EventTypeDelete:
				if gloutonEvent.Container != nil {
					c.lastDestroyedName[gloutonEvent.Container.ContainerName()] = time.Now()
				}

				c.lastDelete[gloutonEvent.ContainerID] = time.Now()

				delete(c.containers, gloutonEvent.ContainerID)
			case facts.EventTypeStop:
				if found {
					tmp, err := c.updateContainer(ctx, container.ID())
					if err == nil {
						container = tmp
						c.containers[gloutonEvent.ContainerID] = container
					} else {
						logger.V(2).Printf("Error while updating container %s: %v", container.ID(), err)
					}

					if container.State() == facts.ContainerRunning {
						// Ignore this event. It's likely a task_exit from "docker exec".
						// We don't want such event to trigger a discovery.
						c.l.Unlock()

						continue
					}
				}
			}

			c.l.Unlock()

			select {
			case c.notifyC <- gloutonEvent:
			case <-ctx.Done():
			}

		case err = <-errC:
			return fmt.Errorf("Events() failed: %w", err)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *Containerd) updateContainer(ctx context.Context, gloutonID string) (containerObject, error) {
	cl, err := c.getClient(ctx)
	if err != nil {
		return containerObject{}, err
	}

	part := strings.SplitN(gloutonID, "/", 2)
	if len(part) != 2 {
		return containerObject{}, fmt.Errorf("%w: %v don't contains /", errIncorrectValue, gloutonID)
	}

	ns := part[0]
	id := part[1]

	ctx = namespaces.WithNamespace(ctx, ns)

	container, err := cl.LoadContainer(ctx, id)
	if err != nil {
		return containerObject{}, err
	}

	return convertToContainerObject(ctx, ns, container, c.hostRoot)
}

func (c *Containerd) updateContainers(ctx context.Context) error {
	cl, err := c.getClient(ctx)
	if err != nil {
		return err
	}

	nsList, err := cl.Namespaces(ctx)
	if err != nil {
		return fmt.Errorf("listing namespaces failed: %w", err)
	}

	ctrs := make(map[string]containerObject)
	ignoredID := make(map[string]bool)

	for _, ns := range nsList {
		if ns == ignoredNamespace {
			continue
		}

		ctx := namespaces.WithNamespace(ctx, ns)

		err := c.addContainersInfo(ctx, ctrs, cl, ns, ignoredID)
		if err != nil {
			return err
		}
	}

	var deletedContainerID []string

	for k := range c.containers {
		if _, ok := ctrs[k]; !ok {
			deletedContainerID = append(deletedContainerID, k)
		}
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if len(deletedContainerID) > 0 && c.DeletedContainersCallback != nil {
		logger.V(2).Printf(
			"ContainerD runtime request to delete %d containers (previous container count was %d, new containers count is %d)",
			len(deletedContainerID),
			len(c.containers),
			len(ctrs),
		)
		c.DeletedContainersCallback(deletedContainerID)
	}

	c.lastUpdate = time.Now()
	c.containers = ctrs
	c.ignoredID = ignoredID

	return nil
}

// hasHostNetwork reports whether the container shares the host's network namespace,
// i.e. was run with the OCI equivalent of Docker's "--net host": the OCI runtime spec
// represents this as the absence of a "network" entry in the container's namespaces,
// as opposed to Docker which exposes it as a network named "host" in NetworkSettings.
func hasHostNetwork(spec *oci.Spec) bool {
	if spec.Linux == nil {
		return false
	}

	for _, ns := range spec.Linux.Namespaces {
		if ns.Type == specs.NetworkNamespace {
			return false
		}
	}

	return true
}

// primaryAddressFromProc returns the first address assigned in the given PID's network
// namespace (IPv4 preferred over IPv6, excluding loopback and link-local), read directly
// from procfs. Since <procfs>/<pid> reflects whatever PID namespace this process shares with
// pid (typically the host's, when Glouton runs with --pid=host), this only requires that
// pid to be visible: <procfs>/<pid>/net/{fib_trie,if_inet6} are plain world-readable files,
// unlike ptrace-gated entries such as <procfs>/<pid>/environ or <procfs>/<pid>/stack which need
// CAP_SYS_PTRACE -- no subprocess needed.
//
// hostRoot is where the host's / is mounted when Glouton runs containerized (as in
// prometheus/process/source_linux.go's own procPath); reading a bare /proc there would resolve pid in
// Glouton's own namespace rather than the host's -- at best failing, at worst matching an unrelated
// process that happens to share the number.
func primaryAddressFromProc(pid int, hostRoot string) string {
	procPath := hostProcPath(hostRoot)

	if address := ipv4LocalAddressFromProc(pid, procPath); address != "" {
		return address
	}

	return globalIPv6AddressFromProc(pid, procPath)
}

// hostProcPath returns where the host's procfs is mounted. An empty hostRoot must resolve to the
// absolute /proc, not to filepath.Join("", "proc") which is the relative "proc".
func hostProcPath(hostRoot string) string {
	if hostRoot == "" {
		return "/proc"
	}

	return filepath.Join(hostRoot, "proc")
}

// netNamespace tells whose network namespace a container's task runs in.
type netNamespace int

const (
	// netNamespaceUnknown is used when the task is stopped or its procfs couldn't be read. Nothing
	// must be read from the task's procfs then: an exited task's PID may have been recycled.
	netNamespaceUnknown netNamespace = iota
	// netNamespaceHost is the host's network namespace ("--net host" or a Kubernetes hostNetwork pod).
	netNamespaceHost
	// netNamespaceIsolated is a network namespace of the container's own, or of its Kubernetes pod.
	netNamespaceIsolated
)

func (ns netNamespace) String() string {
	switch ns {
	case netNamespaceUnknown:
		return "unknown"
	case netNamespaceHost:
		return "host"
	case netNamespaceIsolated:
		return "isolated"
	default:
		return fmt.Sprintf("netNamespace(%d)", int(ns))
	}
}

// netNamespaceFromProc tells whether the given PID runs in the host's network namespace.
//
// The OCI spec isn't enough to tell: under Kubernetes, the containers of a hostNetwork pod don't
// omit their network namespace but join the sandbox's one by path, which happens to be the host's.
// Each network namespace has its own procfs "net" entries, so <procfs>/<pid>/net/dev is the same
// file as the host init's one exactly when pid is in the host's network namespace -- and unlike
// <procfs>/<pid>/ns/net, it can be stat'ed without CAP_SYS_PTRACE.
func netNamespaceFromProc(pid int, hostRoot string) netNamespace {
	procPath := hostProcPath(hostRoot)

	hostNetDev, err := os.Stat(filepath.Join(procPath, "1", "net", "dev"))
	if err != nil {
		logger.V(2).Printf("unable to stat the host network stats: %v", err)

		return netNamespaceUnknown
	}

	netDev, err := os.Stat(filepath.Join(procPath, strconv.Itoa(pid), "net", "dev"))
	if err != nil {
		logger.V(2).Printf("unable to stat network stats of PID %d: %v", pid, err)

		return netNamespaceUnknown
	}

	if os.SameFile(netDev, hostNetDev) {
		return netNamespaceHost
	}

	return netNamespaceIsolated
}

// netTraffic is the cumulative traffic of a network namespace. found is false when it couldn't be
// read or has no interface created by the container runtime (e.g. a container started with
// "--net none"), consistent with Docker which reports no network stats then.
type netTraffic struct {
	recvBytes uint64
	sentBytes uint64
	found     bool
}

// netTrafficFromProc reads the traffic of the given PID's network namespace from the world-readable
// <procfs>/<pid>/net/dev. containerd's task Metrics API only reports cgroup stats, and network isn't
// a cgroup resource (the cgroup v1 network field is never filled by the runc shim).
func netTrafficFromProc(pid int, hostRoot string) netTraffic {
	fs, err := procfs.NewFS(hostProcPath(hostRoot))
	if err != nil {
		logger.V(2).Printf("unable to open procfs: %v", err)

		return netTraffic{}
	}

	proc, err := fs.Proc(pid)
	if err != nil {
		logger.V(2).Printf("unable to read network stats of PID %d: %v", pid, err)

		return netTraffic{}
	}

	netDev, err := proc.NetDev()
	if err != nil {
		logger.V(2).Printf("unable to read network stats of PID %d: %v", pid, err)

		return netTraffic{}
	}

	var traffic netTraffic

	for name, line := range netDev {
		if !isRuntimeInterface(name) {
			continue
		}

		traffic.recvBytes += line.RxBytes
		traffic.sentBytes += line.TxBytes
		traffic.found = true
	}

	return traffic
}

// isRuntimeInterface reports whether an interface of a container's network namespace was created
// by the container runtime: the CRI plugin always names the pod's CNI interface "eth0", nerdctl
// names one interface per network "eth<N>", and Multus names the additional ones "net<N>".
//
// Like Docker, which only counts its own endpoints, other interfaces are left out: loopback, and
// interfaces created from inside the container (e.g. docker0 and veths of a docker:dind service, or
// the tun0/wg0 of a VPN) whose traffic also crosses the runtime's interfaces and would otherwise be
// counted twice.
func isRuntimeInterface(name string) bool {
	for _, prefix := range []string{"eth", "net"} {
		index, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}

		if _, err := strconv.ParseUint(index, 10, 32); err == nil {
			return true
		}
	}

	return false
}

func ipv4LocalAddressFromProc(pid int, procPath string) string {
	data, err := os.ReadFile(filepath.Join(procPath, strconv.Itoa(pid), "net", "fib_trie"))
	if err != nil {
		return ""
	}

	return parseFIBTrieLocalAddress(string(data))
}

// parseFIBTrieLocalAddress extracts the first non-loopback IPv4 address marked
// "host LOCAL" in a /proc/<pid>/net/fib_trie dump -- i.e. an address actually
// assigned to an interface in that network namespace, as opposed to a route
// destination or broadcast address.
func parseFIBTrieLocalAddress(fibTrie string) string {
	lines := strings.Split(fibTrie, "\n")

	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		candidate := fields[len(fields)-1]

		ip := net.ParseIP(candidate)
		if ip == nil || ip.To4() == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}

		if i+1 < len(lines) && strings.Contains(lines[i+1], "host LOCAL") {
			return candidate
		}
	}

	return ""
}

func globalIPv6AddressFromProc(pid int, procPath string) string {
	data, err := os.ReadFile(filepath.Join(procPath, strconv.Itoa(pid), "net", "if_inet6"))
	if err != nil {
		return ""
	}

	return parseIfInet6GlobalAddress(string(data))
}

// parseIfInet6GlobalAddress extracts the first global-scope IPv6 address from a
// /proc/<pid>/net/if_inet6 dump, excluding loopback and link-local addresses.
// Each line has the format "<32 hex chars addr> <ifindex> <prefixlen> <scope> <flags> <ifname>".
func parseIfInet6GlobalAddress(ifInet6 string) string {
	const (
		hexAddrLen  = 32
		globalScope = "00"
	)

	for line := range strings.SplitSeq(ifInet6, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}

		hexAddr, scope := fields[0], fields[3]
		if scope != globalScope || len(hexAddr) != hexAddrLen {
			continue
		}

		parts := make([]string, 0, 8)
		for i := 0; i < len(hexAddr); i += 4 {
			parts = append(parts, hexAddr[i:i+4])
		}

		ip := net.ParseIP(strings.Join(parts, ":"))
		if ip == nil {
			continue
		}

		return ip.String()
	}

	return ""
}

func convertToContainerObject(ctx context.Context, ns string, cont client.Container, hostRoot string) (containerObject, error) {
	info, err := cont.Info(ctx, client.WithoutRefreshedMetadata)
	if err != nil {
		return containerObject{}, fmt.Errorf("Info() on %s/%s failed: %w", ns, cont.ID(), err)
	}

	if info.Spec == nil {
		return containerObject{}, fmt.Errorf("%w: %s/%s has no spec", errIgnoredContainer, ns, cont.ID())
	}

	var imgDigest string

	img, err := cont.Image(ctx)
	if err != nil {
		logger.V(2).Printf("Can't get image %s/%s: %v", ns, cont.ID(), err)
	} else {
		imgDigest = img.Target().Digest.String()
	}

	var spec oci.Spec

	err = typeurl.UnmarshalTo(info.Spec, &spec)
	if err != nil {
		return containerObject{}, fmt.Errorf("%w: %s/%s unable to decode spec (type=%s): %v", errIgnoredContainer, ns, cont.ID(), info.Spec.GetTypeUrl(), err)
	}

	obj := containerObject{
		namespace: ns,
		info: ContainerOCISpec{
			Container: info,
			Spec:      &spec,
		},
		state:          string(client.Unknown),
		imageID:        imgDigest,
		createdImageID: criImageRef(info.Extensions),
	}

	if spec.Process != nil {
		obj.args = spec.Process.Args
	}

	task, err := cont.Task(ctx, nil)
	if err != nil {
		logger.V(2).Printf("container %s/%s, ignore error while fetching task status: %v", ns, cont.ID(), err)

		return obj, nil
	}

	obj.pid = int(task.Pid())

	status, statusErr := task.Status(ctx)
	if statusErr == nil {
		obj.state = string(status.Status)
		obj.exitTime = status.ExitTime
	}

	// Only client.Stopped is excluded below, not everything short of Running: Created, Paused and Pausing
	// all still have a live process behind Pid() whose network namespace is readable -- containerd's own
	// process.Delete refuses those three alongside Running as "must be stopped first" -- so skipping them
	// would drop the address of a merely paused container. Unknown, and a status we couldn't read at all,
	// keep trying: the PID came from a task that did exist.
	taskStopped := statusErr == nil && status.Status == client.Stopped

	// Resolved after the status above so the checks below can use it. Only the procfs reads need guarding:
	// an exited task's Pid() still reports its old PID, which the host may already have recycled for an
	// unrelated process, and reading that PID's network namespace would report a stranger's address or
	// traffic as this container's. The spec check reads no procfs at all, so it is left unconditional.
	switch {
	case hasHostNetwork(&spec):
		obj.netNamespace = netNamespaceHost
	case !taskStopped:
		obj.netNamespace = netNamespaceFromProc(obj.pid, hostRoot)
	}

	switch {
	case obj.netNamespace == netNamespaceHost:
		// Consistent with the Docker runtime: on host networking, the container shares the
		// host's network namespace and a service is generally only expected to be reachable
		// through the loopback interface.
		obj.primaryAddress = "127.0.0.1"
	case !taskStopped:
		obj.primaryAddress = primaryAddressFromProc(obj.pid, hostRoot)
	}

	proc, err := process.NewProcess(int32(obj.pid)) //nolint:gosec // PID fits in int32
	if err != nil {
		logger.Printf("container %s/%s, ignore error while retrieving corresponding process: %v", ns, cont.ID(), err)

		return obj, nil
	}

	startTimeMs, err := proc.CreateTimeWithContext(ctx)
	if err != nil {
		logger.Printf("container %s/%s, ignore error while retrieving process creation time: %v", ns, cont.ID(), err)

		return obj, nil
	}

	obj.startTime = time.UnixMilli(startTimeMs)

	return obj, nil
}

func (c *Containerd) addContainersInfo(ctx context.Context, containers map[string]containerObject, cl containerdClient, ns string, ignoredID map[string]bool) error {
	list, err := cl.Containers(ctx)
	if err != nil {
		return fmt.Errorf("listing containers failed: %w", err)
	}

	for _, cont := range list {
		obj, err := convertToContainerObject(ctx, ns, cont, c.hostRoot)
		if err != nil && !errors.Is(err, errIgnoredContainer) {
			return err
		} else if err != nil {
			logger.Printf("skip container: %v", err)

			continue
		}

		containers[obj.ID()] = obj

		if c.IsContainerIgnored(obj) {
			ignoredID[obj.ID()] = true
		}
	}

	return nil
}

func (c *Containerd) getClient(ctx context.Context) (containerdClient, error) {
	if c.client == nil {
		var firstErr error

		if len(c.Addresses) == 0 {
			firstErr = errNoAddresses
		}

		for _, addr := range c.Addresses {
			cl, err := c.openConnection(ctx, addr)
			if err != nil {
				logger.V(2).Printf("ContainerD openConnection on %s failed: %v", addr, err)

				if firstErr == nil {
					firstErr = err
				}

				continue
			}

			_, err = cl.Version(ctx)
			if err != nil {
				if firstErr == nil {
					logger.V(2).Printf("ContainerD interaction on %s failed: %v", addr, err)

					firstErr = err
				}

				_ = cl.Close()

				continue
			}

			c.client = cl

			break
		}

		if c.client == nil {
			return nil, firstErr
		}
	}

	c.workedOnce = true

	return c.client, nil
}

type containerdClient interface {
	LoadContainer(ctx context.Context, id string) (client.Container, error)
	Containers(ctx context.Context) ([]client.Container, error)
	Version(ctx context.Context) (client.Version, error)
	Namespaces(ctx context.Context) ([]string, error)
	Events(ctx context.Context) (ch <-chan *events.Envelope, errs <-chan error)
	Metrics(ctx context.Context, filters []string) (*tasks.MetricsResponse, error)
	Close() error
}

func openConnection(_ context.Context, address string) (containerdClient, error) {
	if address != "" && (address[0] == '/' || address[1] == '\\') {
		_, err := os.Stat(address)
		if err != nil {
			return nil, fmt.Errorf("unable to access socket %s: %w", address, err)
		}
	}

	cl, err := client.New(address)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to containerd at address %s: %w", address, err)
	}

	return realClient{client: cl}, nil
}

type realClient struct {
	client *client.Client
}

func (cl realClient) Containers(ctx context.Context) ([]client.Container, error) {
	return cl.client.Containers(ctx)
}

func (cl realClient) LoadContainer(ctx context.Context, id string) (client.Container, error) {
	return cl.client.LoadContainer(ctx, id)
}

func (cl realClient) Version(ctx context.Context) (client.Version, error) {
	return cl.client.Version(ctx)
}

func (cl realClient) Metrics(ctx context.Context, filters []string) (*tasks.MetricsResponse, error) {
	return cl.client.TaskService().Metrics(
		ctx,
		&tasks.MetricsRequest{Filters: filters},
	)
}

func (cl realClient) Namespaces(ctx context.Context) ([]string, error) {
	return cl.client.NamespaceService().List(ctx)
}

func (cl realClient) Events(ctx context.Context) (ch <-chan *events.Envelope, errs <-chan error) {
	return cl.client.EventService().Subscribe(ctx)
}

func (cl realClient) Close() error {
	return cl.client.Close()
}

const expectedSpecType = "types.containerd.io/opencontainers/runtime-spec/1/Spec"

type containerObject struct {
	namespace string
	info      ContainerOCISpec
	pid       int
	state     string
	args      []string
	startTime time.Time
	exitTime  time.Time
	imageID   string
	// createdImageID is the image the container was created from, as the CRI plugin
	// recorded it; empty for a container not created through CRI.
	createdImageID string
	primaryAddress string
	netNamespace   netNamespace
}

// ContainerOCISpec contains Info() & unmarshaled oci Spec.
type ContainerOCISpec struct {
	containers.Container

	Spec *oci.Spec `json:"Spec,omitempty"`
}

func (c containerObject) RuntimeName() string {
	return containerTypes.ContainerDRuntime
}

func (c containerObject) Annotations() map[string]string {
	return nil
}

func (c containerObject) Command() []string {
	return c.args
}

func (c containerObject) ContainerJSON() string {
	cpy, err := copystructure.Copy(c.info)
	if err != nil {
		logger.V(2).Printf("Can't copy container info: %v", err)
	}

	info, ok := cpy.(ContainerOCISpec)
	if ok && info.Spec != nil && info.Spec.Process != nil {
		obfuscation.ObfuscateEnv(info.Spec.Process.Env)
	}

	buffer, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		logger.V(2).Printf("unable to marshal container info: %v", err)
	}

	return string(buffer)
}

func (c containerObject) ContainerName() string {
	podName := c.PodName()
	podNamespace := c.PodNamespace()
	containerName := c.info.Labels["io.kubernetes.container.name"]

	if c.info.Labels["io.cri-containerd.kind"] == "sandbox" {
		containerName = "POD"
	}

	if podName != "" && podNamespace != "" && containerName != "" {
		return fmt.Sprintf("k8s_%s_%s_%s", containerName, podName, podNamespace)
	}

	return c.info.ID
}

func (c containerObject) CreatedAt() time.Time {
	return c.info.CreatedAt
}

func (c containerObject) Environment() map[string]string {
	if c.info.Spec == nil || c.info.Spec.Process == nil {
		return nil
	}

	result := make(map[string]string, len(c.info.Spec.Process.Env))

	for _, l := range c.info.Spec.Process.Env {
		part := strings.SplitN(l, "=", 2)
		if len(part) != 2 {
			continue
		}

		result[part[0]] = part[1]
	}

	return result
}

func (c containerObject) FinishedAt() time.Time {
	return c.exitTime
}

func (c containerObject) Health() (facts.ContainerHealth, string) {
	return facts.ContainerNoHealthCheck, ""
}

func (c containerObject) ID() string {
	return fmt.Sprintf("%s/%s", c.namespace, c.info.ID)
}

func (c containerObject) ImageID() string {
	return c.imageID
}

func (c containerObject) ImageName() string {
	return c.info.Image
}

func (c containerObject) ImageTags(_ context.Context) ([]string, error) {
	// containerd doesn't have the concept of image ID,
	// so the tag is simply deduced from the image ref.
	nameSplit := strings.SplitN(c.ImageName(), ":", 2)
	if len(nameSplit) < 2 {
		return []string{"latest"}, nil
	}

	return []string{nameSplit[1]}, nil
}

// ImageDetails gives the image the container was created from, as the CRI plugin recorded it
// (the digest of the image's configuration, as crictl and Docker name an image): imageID is
// looked up by the image's name, so it names the image now behind that name, the one a re-pull
// brought rather than the container's, and nothing once the image is removed. No repo digest
// for the same reason, nor for the containers created without CRI. The platform, build date
// and labels would need a read of the image's configuration from the content store: not given.
func (c containerObject) ImageDetails(_ context.Context) (facts.ImageDetails, error) {
	return facts.ImageDetails{ImageID: c.createdImageID}, nil
}

// criMetadataExtension is the container extension where the CRI plugin keeps its metadata.
const criMetadataExtension = "io.cri-containerd.container.metadata"

// criImageRef reads the image the CRI plugin created the container from, in its metadata
// extension: JSON, {"Version": "v1", "Metadata": {"ImageRef": "sha256:…", …}} in containerd
// 1.x and 2.x. Empty when the container has none or it cannot be read.
func criImageRef(extensions map[string]typeurl.Any) string {
	extension, ok := extensions[criMetadataExtension]
	if !ok || extension == nil {
		return ""
	}

	var metadata struct {
		Version  string
		Metadata struct {
			ImageRef string
		}
	}

	if err := json.Unmarshal(extension.GetValue(), &metadata); err != nil || metadata.Version != "v1" {
		return ""
	}

	if ref := metadata.Metadata.ImageRef; strings.HasPrefix(ref, "sha256:") {
		return ref
	}

	return ""
}

func (c containerObject) Labels() map[string]string {
	return c.info.Labels
}

func (c containerObject) ListenAddresses() []facts.ListenAddress {
	return nil
}

func (c containerObject) LogPath() string {
	return fmt.Sprintf("/var/log/pods/%s.log", c.ID()) // FIXME
}

func (c containerObject) PodName() string {
	return c.info.Labels["io.kubernetes.pod.name"]
}

func (c containerObject) PodNamespace() string {
	return c.info.Labels["io.kubernetes.pod.namespace"]
}

func (c containerObject) PrimaryAddress() string {
	return c.primaryAddress
}

func (c containerObject) StartedAt() time.Time {
	return c.startTime
}

func (c containerObject) State() facts.ContainerState {
	switch client.ProcessStatus(c.state) {
	case client.Created:
		return facts.ContainerCreated
	case client.Paused:
		return facts.ContainerRunning
	case client.Pausing:
		return facts.ContainerRunning
	case client.Running:
		return facts.ContainerRunning
	case client.Stopped:
		return facts.ContainerStopped
	case client.Unknown:
		return facts.ContainerUnknown
	default:
		return facts.ContainerUnknown
	}
}

func (c containerObject) StoppedAndReplaced() bool {
	return false
}

func (c containerObject) PID() int {
	return c.pid
}

// netNamespaceKey identifies the container's network namespace among the ones of other containers.
// All the containers of a Kubernetes pod join the network namespace of the pod sandbox.
func (c containerObject) netNamespaceKey() string {
	if podUID := c.info.Labels["io.kubernetes.pod.uid"]; podUID != "" {
		return "pod/" + podUID
	}

	return c.ID()
}

func isContainerdRunning() bool {
	pids, err := process.Pids()
	if err != nil {
		return false
	}

	for _, pid := range pids {
		p, err := process.NewProcess(pid)
		if err != nil {
			continue
		}

		if n, _ := p.Name(); n == runtimeName {
			return true
		}
	}

	return false
}

var cgroupRE = regexp.MustCompile(
	`(?m:^\d+:(cpu,cpuacct|memory):(.*)$)`,
)

type namespaceContainer struct {
	namespace string
	container client.Container
}

type containerdProcessQuerier struct {
	c                     *Containerd
	containersUpdated     bool
	containersUpdateErr   error
	containersToQueryPIDS []namespaceContainer
	containersToQueryErr  error
	pid2container         map[int]containerObject
}

func (q *containerdProcessQuerier) Processes(context.Context) ([]facts.Process, error) {
	// API don't have top() like Docker. We don't exec "ps" since the binary may not exist in containers.
	return nil, nil
}

func (q *containerdProcessQuerier) ContainerFromCGroup(ctx context.Context, cgroupData string) (facts.Container, error) {
	cgroupPath := ""

	for _, submatches := range cgroupRE.FindAllStringSubmatch(cgroupData, -1) {
		cgroupPath = submatches[2]

		break
	}

	if cgroupPath == "" {
		return nil, nil //nolint: nilnil
	}

	q.c.l.Lock()
	defer q.c.l.Unlock()

	cont, ok := q.getContainerFromCGroupPath(cgroupPath)
	if ok {
		return cont, nil
	}

	if !q.containersUpdated {
		q.containersUpdated = true

		if err := q.c.updateContainers(ctx); err != nil {
			if !q.c.workedOnce {
				return nil, nil //nolint: nilnil
			}

			q.containersUpdateErr = err

			return nil, err
		}

		cont, ok := q.getContainerFromCGroupPath(cgroupPath)
		if ok {
			return cont, nil
		}
	}

	return nil, q.containersUpdateErr
}

func (q *containerdProcessQuerier) getContainerFromCGroupPath(cgroupPath string) (containerObject, bool) {
	// cgroupPath usually ends with /$namespace/$name. Since we use $namespace/$name as key,
	// try direct access first.
	part := strings.Split(cgroupPath, "/")

	if size := len(part); size > 2 {
		candidate := fmt.Sprintf("%s/%s", part[size-2], part[size-1])

		container, ok := q.c.containers[candidate]
		if ok && container.info.Spec.Linux != nil && strings.HasSuffix(cgroupPath, container.info.Spec.Linux.CgroupsPath) {
			return container, true
		}
	}

	for _, c := range q.c.containers {
		if c.info.Spec.Linux != nil && strings.HasSuffix(cgroupPath, c.info.Spec.Linux.CgroupsPath) {
			return c, true
		}
	}

	return containerObject{}, false
}

func (q *containerdProcessQuerier) ContainerFromPID(ctx context.Context, parentContainerID string, pid int) (facts.Container, error) {
	_ = parentContainerID

	q.c.l.Lock()
	defer q.c.l.Unlock()

	if c, ok := q.pid2container[pid]; ok {
		return c, nil
	}

	for _, c := range q.c.containers {
		if c.pid == pid {
			return c, nil
		}
	}

	container, err := q.containerFromPID(ctx, pid)
	if err != nil {
		return nil, err
	}

	if container != nil {
		return container, nil
	}

	if q.containersToQueryPIDS == nil {
		if err := q.listContainers(ctx); err != nil {
			if !q.c.workedOnce {
				return nil, nil //nolint: nilnil
			}

			q.containersToQueryErr = err

			return nil, err
		}
	}

	for len(q.containersToQueryPIDS) > 0 {
		obj := q.containersToQueryPIDS[0]
		q.containersToQueryPIDS = q.containersToQueryPIDS[1:]
		id := fmt.Sprintf("%s/%s", obj.namespace, obj.container.ID())

		cont, ok := q.c.containers[id]
		if !ok {
			continue
		}

		ctx := namespaces.WithNamespace(ctx, cont.namespace)

		task, err := obj.container.Task(ctx, nil)
		if errors.Is(err, errdefs.ErrNotFound) {
			continue
		}

		if err != nil {
			q.containersToQueryErr = err

			return nil, err
		}

		pids, err := task.Pids(ctx)
		if err != nil {
			q.containersToQueryErr = err

			return nil, err
		}

		for _, p := range pids {
			q.pid2container[int(p.Pid)] = cont
		}

		if c, ok := q.pid2container[pid]; ok {
			return c, nil
		}
	}

	if c, ok := q.pid2container[pid]; ok {
		return c, nil
	}

	return nil, q.containersToQueryErr
}

// containerFromPID return the container which had pid as first process. It will update list of containers if needed.
func (q *containerdProcessQuerier) containerFromPID(ctx context.Context, pid int) (facts.Container, error) {
	if !q.containersUpdated {
		q.containersUpdated = true

		if err := q.c.updateContainers(ctx); err != nil {
			if !q.c.workedOnce {
				return nil, nil //nolint: nilnil
			}

			q.containersUpdateErr = err

			return nil, err
		}

		for _, c := range q.c.containers {
			if c.pid == pid {
				return c, nil
			}
		}
	}

	return nil, q.containersUpdateErr
}

func (q *containerdProcessQuerier) listContainers(ctx context.Context) error {
	q.containersToQueryPIDS = make([]namespaceContainer, 0)

	cl, err := q.c.getClient(ctx)
	if err != nil {
		return err
	}

	nsList, err := cl.Namespaces(ctx)
	if err != nil {
		return fmt.Errorf("listing namespace failed: %w", err)
	}

	for _, ns := range nsList {
		if ns == ignoredNamespace {
			continue
		}

		ctx := namespaces.WithNamespace(ctx, ns)

		list, err := cl.Containers(ctx)
		if err != nil {
			return fmt.Errorf("listing containers failed: %w", err)
		}

		for _, c := range list {
			q.containersToQueryPIDS = append(q.containersToQueryPIDS, namespaceContainer{
				namespace: ns,
				container: c,
			})
		}
	}

	return nil
}

type metricValue struct {
	ContainerNamespace string
	ContainerID        string
	Time               time.Time
	Values             map[string]uint64
}

func rateFromMetricValue(gloutonIDToName map[string]string, pastValues []metricValue, newValues []metricValue) []types.MetricPoint {
	memUsage, err := mem.VirtualMemory()
	if err != nil {
		logger.V(2).Printf("unable to get machine memory: %v", err)
	}

	gloutonIDToPast := make(map[string]metricValue, len(pastValues))

	for _, v := range pastValues {
		id := v.ContainerNamespace + "/" + v.ContainerID
		gloutonIDToPast[id] = v
	}

	points := make([]types.MetricPoint, 0, len(newValues)*7)

	for _, newV := range newValues {
		id := newV.ContainerNamespace + "/" + newV.ContainerID

		pastV, ok := gloutonIDToPast[id]
		if !ok {
			continue
		}

		name := gloutonIDToName[id]
		if name == "" {
			continue
		}

		deltaT := newV.Time.Sub(pastV.Time)
		if deltaT < 0 {
			continue
		}

		for k, v := range newV.Values {
			var floatValue float64

			switch {
			case k == "container_mem_limit", k == metricCPUThrottledPeriods, k == metricCPUPeriods:
				// These raw counters aren't emitted, they are only used to derive other metrics.
				continue
			case k == "container_mem_used":
				// It's the only non-derivated value
				floatValue = float64(v)
			case pastV.Values[k] <= v:
				floatValue = float64(v-pastV.Values[k]) / deltaT.Seconds()
			default:
				// assume reset of the counter
				floatValue = float64(v) / deltaT.Seconds()
			}

			if k == "container_cpu_used" {
				// value is in nano-seconds, convert to %
				floatValue = floatValue / 1e6 * 100
			}

			points = append(points, types.MetricPoint{
				Time: newV.Time, Value: floatValue,
				Labels: map[string]string{
					types.LabelName:            k,
					types.LabelItem:            name,
					types.LabelMetaContainerID: id,
				},
				Annotations: types.MetricAnnotations{
					ContainerID: id,
				},
			})

			if k == "container_mem_used" {
				limit := newV.Values["container_mem_limit"]
				if memUsage != nil && (limit > memUsage.Total || limit == 0) {
					limit = memUsage.Total
				} else if limit >= 9e18 {
					limit = 0
				}

				if limit > 0 {
					floatValue = floatValue / float64(limit) * 100
					if floatValue > 100 {
						floatValue = 100
					}

					points = append(points, types.MetricPoint{
						Time: newV.Time, Value: floatValue,
						Labels: map[string]string{
							types.LabelName:            "container_mem_used_perc",
							types.LabelItem:            name,
							types.LabelMetaContainerID: id,
						},
						Annotations: types.MetricAnnotations{
							ContainerID: id,
						},
					})
				}
			}
		}

		// container_cpu_throttled_perc is the ratio of CFS periods during which the
		// container was throttled, in percent. Both counters are monotonic, so we
		// derive the ratio from their deltas over the interval.
		newThrottled := newV.Values[metricCPUThrottledPeriods]
		pastThrottled := pastV.Values[metricCPUThrottledPeriods]
		newPeriods := newV.Values[metricCPUPeriods]
		pastPeriods := pastV.Values[metricCPUPeriods]

		if newThrottled >= pastThrottled && newPeriods > pastPeriods {
			ratio := float64(newThrottled-pastThrottled) / float64(newPeriods-pastPeriods) * 100

			points = append(points, types.MetricPoint{
				Time: newV.Time, Value: ratio,
				Labels: map[string]string{
					types.LabelName:            metricCPUThrottledPerc,
					types.LabelItem:            name,
					types.LabelMetaContainerID: id,
				},
				Annotations: types.MetricAnnotations{
					ContainerID: id,
				},
			})
		}
	}

	return points
}
