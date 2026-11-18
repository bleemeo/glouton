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

package api

import (
	"cmp"
	"errors"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bleemeo/glouton/config"
	"github.com/bleemeo/glouton/discovery"
	"github.com/bleemeo/glouton/facts"
	"github.com/bleemeo/glouton/logger"
	"github.com/bleemeo/glouton/types"

	"github.com/go-chi/render"
	"gopkg.in/yaml.v3"
)

type Data struct {
	api *API
}

var (
	errContainerRuntime = errors.New("container runtime is not available")
	errContainer        = errors.New("can not retrieve containers")
	errProcesses        = errors.New("can not retrieve processes")
	errFacts            = errors.New("can not retrieve facts")
	errServices         = errors.New("can not retrieve services")
	errAgentInformation = errors.New("can not retrieve agent information")
	errTags             = errors.New("can not retrieve tags")
	errAgentStatus      = errors.New("can not retrieve agent status")
	errMetrics          = errors.New("can not retrieve metrics")
	errPoints           = errors.New("can not retrieve points")
)

// Containers have 4 query parameters :
// - offset (string) : The offset of the first element to return.
// - limit (string) : The maximum number of elements to return.
// - allContainers (bool) : If true, return all containers, otherwise only running containers.
// - search (string) : The search string to filter containers.
func (d *Data) Containers(w http.ResponseWriter, r *http.Request) {
	offset, limit := 0, -1

	if offsetParam := r.URL.Query().Get("offset"); offsetParam != "" {
		offsetValue, err := strconv.Atoi(offsetParam)
		if err == nil {
			offset = offsetValue
		}
	}

	if limitParam := r.URL.Query().Get("limit"); limitParam != "" {
		limitValue, err := strconv.Atoi(limitParam)
		if err == nil {
			limit = limitValue
		}
	}

	allContainers, err := strconv.ParseBool(r.URL.Query().Get("allContainers"))
	if err != nil {
		allContainers = false
	}

	var search string
	if searchParam := r.URL.Query().Get("search"); searchParam != "" {
		search = searchParam
	}

	if d.api.ContainerRuntime == nil {
		logger.V(2).Printf("Container runtime is not available")

		err := render.Render(w, r, ErrInternalServerError(errContainerRuntime))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	containers, err := d.api.ContainerRuntime.Containers(r.Context(), time.Hour, false)
	if err != nil {
		logger.V(2).Printf("Can not retrieve containers: %v", err)

		err := render.Render(w, r, ErrInternalServerError(errContainer))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	containersRes := []*Container{}

	sort.Slice(containers, func(i, j int) bool {
		return strings.Compare(containers[i].ContainerName(), containers[j].ContainerName()) < 0
	})

	nbContainers := 0
	nbCurrentContainers := 0

	for _, container := range containers {
		if allContainers || container.State().IsRunning() {
			nbContainers++
		}

		cmdString := strings.Join(container.Command(), " ")
		if (allContainers || container.State().IsRunning()) && (strings.Contains(container.ContainerName(), search) || strings.Contains(container.ImageName(), search) || strings.Contains(container.ID(), search) || strings.Contains(cmdString, search)) {
			nbCurrentContainers++

			createdAt := container.CreatedAt()
			startedAt := container.StartedAt()
			finishedAt := container.FinishedAt()

			listenAddrs := make([]string, 0, len(container.ListenAddresses()))
			for _, addr := range container.ListenAddresses() {
				listenAddrs = append(listenAddrs, addr.String())
			}

			c := &Container{
				Command:         cmdString,
				CreatedAt:       &createdAt,
				ID:              container.ID(),
				Image:           container.ImageName(),
				InspectJSON:     container.ContainerJSON(),
				Name:            container.ContainerName(),
				StartedAt:       &startedAt,
				State:           container.State().String(),
				FinishedAt:      &finishedAt,
				PrimaryAddress:  container.PrimaryAddress(),
				ListenAddresses: listenAddrs,
			}

			c, err = d.containerInformation(container, c)
			if err != nil {
				err := render.Render(w, r, ErrInternalServerError(err))
				if err != nil {
					logger.V(2).Printf("Can not render error: %v", err)
				}

				return
			}

			containersRes = append(containersRes, c)
		}
	}

	pagination := Pagination{
		Offset: offset,
		Limit:  limit,
	}

	containersRes = paginateInformation(&pagination, containersRes)

	err = render.Render(w, r, &Containers{Containers: containersRes, Count: nbContainers, CurrentCount: nbCurrentContainers})
	if err != nil {
		logger.V(2).Printf("Can not render error: %v", err)
	}
}

func paginateInformation(input *Pagination, containersRes []*Container) []*Container {
	if input == nil {
		return containersRes
	}

	// Normalize untrusted offset/limit (they come straight from query
	// parameters) so out-of-range or negative values cannot panic the slice.
	offset := max(input.Offset, 0)

	limit := input.Limit
	if limit < 0 {
		// Any negative limit (including the -1 "no limit" sentinel) means "all".
		limit = len(containersRes)
	}

	if offset >= len(containersRes) {
		return []*Container{}
	}

	to := offset + limit
	// Clamp to the slice length; the `to < offset` check also catches an
	// offset+limit overflow (e.g. limit=math.MaxInt), which would wrap negative.
	if to > len(containersRes) || to < offset {
		to = len(containersRes)
	}

	return containersRes[offset:to]
}

func (d *Data) containerInformation(container facts.Container, c *Container) (*Container, error) {
	containerMetrics := []string{
		"container_io_write_bytes",
		"container_io_read_bytes",
		"container_net_bits_recv",
		"container_net_bits_sent",
		"container_mem_used_perc",
		"container_cpu_used",
		"container_cpu_throttled_perc",
	}

	for _, m := range containerMetrics {
		metricFilters := map[string]string{
			types.LabelItem: container.ContainerName(),
			types.LabelName: m,
		}

		metrics, err := d.api.DB.Metrics(metricFilters)
		if err != nil {
			logger.V(2).Printf("Can not retrieve metrics: %v", err)

			return c, errMetrics
		}

		if len(metrics) > 0 {
			points, err := metrics[0].Points(time.Now().UTC().Add(-15*time.Minute), time.Now().UTC())
			if err != nil {
				logger.V(2).Printf("Can not retrieve points: %v", err)

				return c, errPoints
			}

			var point float64

			if len(points) > 0 {
				point = points[len(points)-1].Value
			}

			switch m {
			case "container_io_write_bytes":
				c.IoWriteBytes = point
			case "container_io_read_bytes":
				c.IoReadBytes = point
			case "container_net_bits_recv":
				c.NetBitsRecv = point
			case "container_net_bits_sent":
				c.NetBitsSent = point
			case "container_mem_used_perc":
				c.MemUsedPerc = point
			case "container_cpu_used":
				c.CPUUsedPerc = point
			}
		}
	}

	return c, nil
}

// Processes returns a list of topInfo, they have 1 query parameter :
// - search (string) : The container ID to filter processes.
func (d *Data) Processes(w http.ResponseWriter, r *http.Request) {
	var containerID *string
	if containerIDParam := r.URL.Query().Get("search"); containerIDParam != "" {
		containerID = &containerIDParam
	}

	if d.api.PsFact == nil {
		err := render.Render(w, r, ErrInternalServerError(errProcesses))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	topInfo := d.api.PsFact.TopInfo()
	processes := topInfo.Processes
	processesRes := []*Process{}

	for _, process := range processes {
		if containerID == nil || *containerID == process.ContainerID {
			p := &Process{
				Pid:         process.PID,
				Ppid:        process.PPID,
				CreateTime:  process.CreateTime,
				Cmdline:     process.CmdLine,
				Name:        process.Name,
				MemoryRss:   int64(process.MemoryRSS), //nolint:gosec // MemoryRSS fits in int64
				CPUPercent:  process.CPUPercent,
				CPUTime:     process.CPUTime,
				Status:      string(process.Status),
				Username:    process.Username,
				Executable:  process.Executable,
				ContainerID: process.ContainerID,
			}
			processesRes = append(processesRes, p)
		}
	}

	cpuRes := &CPUUsage{
		Nice:      topInfo.CPU.Nice,
		System:    topInfo.CPU.System,
		User:      topInfo.CPU.User,
		Idle:      topInfo.CPU.Idle,
		IOWait:    topInfo.CPU.IOWait,
		Guest:     topInfo.CPU.Guest,
		GuestNice: topInfo.CPU.GuestNice,
		Irq:       topInfo.CPU.IRQ,
		SoftIrq:   topInfo.CPU.SoftIRQ,
		Steal:     topInfo.CPU.Steal,
	}
	memoryRes := &MemoryUsage{
		Total:   topInfo.Memory.Total,
		Used:    topInfo.Memory.Used,
		Free:    topInfo.Memory.Free,
		Buffers: topInfo.Memory.Buffers,
		Cached:  topInfo.Memory.Cached,
	}
	swapRes := &SwapUsage{
		Total: topInfo.Swap.Total,
		Free:  topInfo.Swap.Free,
		Used:  topInfo.Swap.Used,
	}

	err := render.Render(w, r, &Topinfo{
		Time: time.Unix(topInfo.Time, topInfo.Time), Uptime: topInfo.Uptime, Loads: topInfo.Loads, Users: topInfo.Users,
		CPU: cpuRes, Memory: memoryRes, Swap: swapRes, Processes: processesRes,
	})
	if err != nil {
		logger.V(2).Printf("Can not render error: %v", err)
	}
}

// Facts returns a list of facts discovered by agent.
func (d *Data) Facts(w http.ResponseWriter, r *http.Request) {
	if d.api.FactProvider == nil {
		err := render.Render(w, r, ErrInternalServerError(errFacts))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	facts, err := d.api.FactProvider.Facts(r.Context(), time.Hour)
	if err != nil {
		logger.V(2).Printf("Can not retrieve facts: %v", err)

		err := render.Render(w, r, ErrInternalServerError(errFacts))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	factsRes := []render.Renderer{}

	for k, v := range facts {
		f := &Fact{
			Name:  k,
			Value: v,
		}
		factsRes = append(factsRes, f)
	}

	err = render.RenderList(w, r, factsRes)
	if err != nil {
		logger.V(2).Printf("Can not render error: %v", err)
	}
}

// Services returns a list services discovered by agent
// They can be filtered by active flag.
func (d *Data) Services(w http.ResponseWriter, r *http.Request) {
	var isActive bool

	isActiveParam := r.URL.Query().Get("isActive")
	if isActiveParam == "" {
		isActive = true
	}

	isActiveParamValue, err := strconv.ParseBool(isActiveParam)
	if err == nil {
		isActive = isActiveParamValue
	}

	if d.api.Discovery == nil || d.api.DB == nil {
		err := render.Render(w, r, ErrInternalServerError(errServices))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	allMetrics, err := d.api.DB.Metrics(map[string]string{})
	if err != nil {
		logger.V(2).Printf("Can not retrieve services: %v", err)

		err := render.Render(w, r, ErrInternalServerError(errServices))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	metricItems := serviceMetricItems(allMetrics)

	services, _ := d.api.Discovery.GetLatestDiscovery()
	sortServices(services)

	servicesRes := []render.Renderer{}

	for _, service := range services {
		if !isActive || service.Active {
			s := serviceFromDiscovery(service)

			if items, ok := metricItems[discovery.NameInstance{Name: service.Name, Instance: service.Instance}]; ok {
				s.MetricItems = items
			}

			metrics, err := d.api.DB.Metrics(map[string]string{types.LabelName: types.MetricServiceStatus, types.LabelService: service.Name, types.LabelServiceInstance: service.Instance})
			if err != nil {
				logger.V(2).Printf("Can not retrieve services: %v", err)

				err := render.Render(w, r, ErrInternalServerError(errServices))
				if err != nil {
					logger.V(2).Printf("Can not render error: %v", err)
				}

				return
			}

			if len(metrics) > 0 {
				annotations := metrics[0].Annotations()
				if annotations.Status.CurrentStatus.IsSet() {
					s.Status = float64(annotations.Status.CurrentStatus.NagiosCode())
					s.StatusDescription = &annotations.Status.StatusDescription
				}
			}

			servicesRes = append(servicesRes, s)
		}
	}

	err = render.RenderList(w, r, servicesRes)
	if err != nil {
		logger.V(2).Printf("Can not render error: %v", err)
	}
}

// sortServices sorts services by name then instance. The discovery returns them in
// map order, which would change the order shown in the web UI on every refresh.
func sortServices(services []discovery.Service) {
	slices.SortFunc(services, func(a, b discovery.Service) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Instance, b.Instance))
	})
}

// serviceFromDiscovery converts a discovered service to its API model, without its status.
func serviceFromDiscovery(service discovery.Service) *Service {
	netAddrs := make([]string, 0, len(service.ListenAddresses))

	for _, addr := range service.ListenAddresses {
		netAddrs = append(netAddrs, addr.String())
	}

	return &Service{
		Name:            service.Name,
		Instance:        service.Instance,
		ContainerID:     service.ContainerID,
		IPAddress:       service.IPAddress,
		ListenAddresses: netAddrs,
		ExePath:         service.ExePath,
		Active:          service.Active,
		MetricItems:     []string{},
	}
}

// serviceMetricItems returns, for each service, the sorted item label values of its metrics.
// A metric belongs to the service named in its annotations, the link Bleemeo uses too:
// service metrics don't carry the service as labels. service_status is left out,
// it's selected by its service and service_instance labels.
func serviceMetricItems(metrics []types.Metric) map[discovery.NameInstance][]string {
	itemSets := make(map[discovery.NameInstance]map[string]struct{})

	for _, metric := range metrics {
		annotations := metric.Annotations()
		if annotations.ServiceName == "" {
			continue
		}

		labels := metric.Labels()
		if labels[types.LabelName] == types.MetricServiceStatus {
			continue
		}

		key := discovery.NameInstance{Name: annotations.ServiceName, Instance: annotations.ServiceInstance}

		if itemSets[key] == nil {
			itemSets[key] = make(map[string]struct{})
		}

		itemSets[key][labels[types.LabelItem]] = struct{}{}
	}

	result := make(map[discovery.NameInstance][]string, len(itemSets))

	for key, set := range itemSets {
		result[key] = slices.Sorted(maps.Keys(set))
	}

	return result
}

// AgentInformation returns some information about agent registration to Bleemeo Cloud.
func (d *Data) AgentInformation(w http.ResponseWriter, r *http.Request) {
	if d.api.AgentInfo == nil {
		err := render.Render(w, r, ErrInternalServerError(errAgentInformation))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	registrationAt := d.api.AgentInfo.BleemeoRegistrationAt()
	lastReport := d.api.AgentInfo.BleemeoLastReport()
	connected := d.api.AgentInfo.BleemeoConnected()
	agentInfo := &AgentInfo{
		RegistrationAt: &registrationAt,
		LastReport:     &lastReport,
		IsConnected:    connected,
	}

	err := render.Render(w, r, agentInfo)
	if err != nil {
		logger.V(2).Printf("Can not render error: %v", err)
	}
}

// StoreInfo describes the available local history depth so the UI can
// gate time-range buttons on what is actually queryable.
type StoreInfo struct {
	Persistent       bool  `json:"persistent"`
	RetentionSeconds int64 `json:"retention_seconds"`
	OldestPointMs    int64 `json:"oldest_point_ms"`
}

// Render is a no-op required by go-chi/render.
func (StoreInfo) Render(http.ResponseWriter, *http.Request) error { return nil }

// ThresholdRule describes a single active threshold on the agent.
// All four bound fields use a nullable float so the wire format can
// represent "unset bound" as JSON null (NaN is invalid JSON).
type ThresholdRule struct {
	MetricName string `json:"metricName"`
	LabelsText string `json:"labelsText,omitempty"`
	// Item is the value of the `item` label when present (e.g. the
	// mountpoint for disk metrics, the interface name for network
	// metrics). Empty for rules that apply to a metric as a whole.
	Item         string   `json:"item,omitempty"`
	Source       string   `json:"source"`
	LowCritical  *float64 `json:"lowCritical"`
	LowWarning   *float64 `json:"lowWarning"`
	HighWarning  *float64 `json:"highWarning"`
	HighCritical *float64 `json:"highCritical"`
	// Soft periods, in seconds: a value must stay outside the band
	// for at least this long before the status flips. 0 = immediate.
	WarningDelaySec  int64 `json:"warningDelaySec"`
	CriticalDelaySec int64 `json:"criticalDelaySec"`
}

// ThresholdState is the current status of a single threshold-tracked
// series. The *Since fields use ISO timestamps and are null when the
// state has not been entered.
type ThresholdState struct {
	MetricName    string     `json:"metricName"`
	LabelsText    string     `json:"labelsText,omitempty"`
	Item          string     `json:"item,omitempty"`
	Status        string     `json:"status"` // "ok" | "warning" | "critical" | "unknown"
	WarningSince  *time.Time `json:"warningSince,omitempty"`
	CriticalSince *time.Time `json:"criticalSince,omitempty"`
	LastUpdate    *time.Time `json:"lastUpdate,omitempty"`
	// LastValue is the metric value at the last threshold evaluation
	// (~scrape cadence, default 10s). Null when no evaluation has
	// happened yet.
	LastValue *float64 `json:"lastValue,omitempty"`
}

// ThresholdsResponse is the payload returned by /data/thresholds.
type ThresholdsResponse struct {
	Thresholds []ThresholdRule  `json:"thresholds"`
	States     []ThresholdState `json:"states"`
}

// Render is a no-op required by go-chi/render.
func (ThresholdsResponse) Render(http.ResponseWriter, *http.Request) error { return nil }

// Monitor describes a blackbox target as seen by the UI. The `instance`
// label on the resulting probe_* metrics matches the name.
type Monitor struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Module string `json:"module"`
	Scheme string `json:"scheme"`
	// Source identifies where the target was provisioned from. "config"
	// = local `blackbox.targets` config. "bleemeo" = monitor pushed by
	// the Bleemeo Cloud platform (the agent received it via sync).
	Source string `json:"source"`
}

// MonitorsResponse is the payload returned by /data/monitors.
type MonitorsResponse struct {
	Monitors []Monitor `json:"monitors"`
}

// Render is a no-op required by go-chi/render.
func (MonitorsResponse) Render(http.ResponseWriter, *http.Request) error { return nil }

// Monitors returns the active probe targets so the UI can build the
// Uptime Monitoring tab. When the blackbox manager is available (the
// usual case when blackbox.enable is on) we read directly from it,
// which transparently covers both the local `blackbox.targets` config
// AND any dynamic monitors provisioned by Bleemeo Cloud. As a fallback
// — typically when blackbox is disabled at the agent level — we still
// return the static config so the tab has something to show.
func (d *Data) Monitors(w http.ResponseWriter, r *http.Request) {
	out := MonitorsResponse{Monitors: []Monitor{}}

	if d.api.Monitors != nil {
		for _, t := range d.api.Monitors.Targets() {
			name := t.Name
			if name == "" {
				name = t.URL
			}

			source := "config"
			if t.BleemeoAgentID != "" {
				source = "bleemeo"
			}

			out.Monitors = append(out.Monitors, Monitor{
				Name:   name,
				URL:    t.URL,
				Module: t.Module,
				Scheme: t.Scheme,
				Source: source,
			})
		}
	} else {
		for _, t := range d.api.Config.Blackbox.Targets {
			name := t.Name
			if name == "" {
				name = t.URL
			}

			scheme := ""
			if i := strings.Index(t.URL, "://"); i > 0 {
				scheme = strings.ToLower(t.URL[:i])
			}

			out.Monitors = append(out.Monitors, Monitor{
				Name:   name,
				URL:    t.URL,
				Module: t.Module,
				Scheme: scheme,
				Source: "config",
			})
		}
	}

	sort.Slice(out.Monitors, func(i, j int) bool { return out.Monitors[i].Name < out.Monitors[j].Name })

	if err := render.Render(w, r, out); err != nil {
		logger.V(2).Printf("Can not render monitors: %v", err)
	}
}

// inMemoryRetention mirrors the maxPointsAge of the in-memory store
// in agent.go. Kept in sync manually; if it grows the UI will see
// more recent history available even without a TSDB.
const inMemoryRetention = 3 * time.Minute

// Config writes the merged in-memory configuration as YAML, with
// secrets redacted (keys matching key/secret/password/passwd are
// replaced with "*****"). Same payload that ships in the diagnostic
// archive's config.yaml, exposed as its own endpoint so the panel
// can link to it.
func (d *Data) Config(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if _, err := w.Write([]byte("# Glouton merged configuration (defaults + files + environment).\n# Secrets are redacted server-side.\n\n")); err != nil {
		logger.V(2).Printf("Can not write config preamble: %v", err)

		return
	}

	enc := yaml.NewEncoder(w)
	enc.SetIndent(4)

	if err := enc.Encode(config.Dump(d.api.Config)); err != nil {
		logger.V(2).Printf("Can not encode config: %v", err)
	}

	if err := enc.Close(); err != nil {
		logger.V(2).Printf("Can not close config encoder: %v", err)
	}
}

// StoreInfo returns metadata about the local metric store.
func (d *Data) StoreInfo(w http.ResponseWriter, r *http.Request) {
	info := StoreInfo{
		Persistent:       false,
		RetentionSeconds: int64(inMemoryRetention.Seconds()),
		OldestPointMs:    time.Now().Add(-inMemoryRetention).UnixMilli(),
	}

	if ls := d.api.LocalStore; ls != nil {
		info.Persistent = true
		info.RetentionSeconds = int64(ls.Retention().Seconds())

		if oldest := ls.OldestPointMs(); oldest > 0 {
			info.OldestPointMs = oldest
		}
	}

	if err := render.Render(w, r, info); err != nil {
		logger.V(2).Printf("Can not render store info: %v", err)
	}
}

// Thresholds returns every threshold rule currently active on the
// agent, both Bleemeo-pushed (per-instance) and locally configured
// (per-metric-name). The UI uses this to color KPI cards from the
// real bounds and to draw warn/crit reference zones on charts.
func (d *Data) Thresholds(w http.ResponseWriter, r *http.Request) {
	out := ThresholdsResponse{
		Thresholds: []ThresholdRule{},
		States:     []ThresholdState{},
	}

	if d.api.Threshold != nil {
		for _, e := range d.api.Threshold.AllThresholds() {
			out.Thresholds = append(out.Thresholds, ThresholdRule{
				MetricName:       e.MetricName,
				LabelsText:       e.LabelsText,
				Item:             itemFromLabelsText(e.LabelsText),
				Source:           e.Source,
				LowCritical:      nullableFloat(e.LowCritical),
				LowWarning:       nullableFloat(e.LowWarning),
				HighWarning:      nullableFloat(e.HighWarning),
				HighCritical:     nullableFloat(e.HighCritical),
				WarningDelaySec:  int64(e.WarningDelay.Seconds()),
				CriticalDelaySec: int64(e.CriticalDelay.Seconds()),
			})
		}

		for _, s := range d.api.Threshold.AllStates() {
			out.States = append(out.States, ThresholdState{
				MetricName:    s.MetricName,
				LabelsText:    s.LabelsText,
				Item:          itemFromLabelsText(s.LabelsText),
				Status:        statusToString(s.CurrentStatus),
				WarningSince:  nullableTime(s.WarningSince),
				CriticalSince: nullableTime(s.CriticalSince),
				LastUpdate:    nullableTime(s.LastUpdate),
				LastValue:     nullableValueWhenUpdated(s.LastValue, s.LastUpdate),
			})
		}
	}

	sort.Slice(out.Thresholds, func(i, j int) bool {
		return lessByMetricLabels(
			out.Thresholds[i].MetricName, out.Thresholds[i].LabelsText,
			out.Thresholds[j].MetricName, out.Thresholds[j].LabelsText,
		)
	})

	sort.Slice(out.States, func(i, j int) bool {
		return lessByMetricLabels(
			out.States[i].MetricName, out.States[i].LabelsText,
			out.States[j].MetricName, out.States[j].LabelsText,
		)
	})

	if err := render.Render(w, r, out); err != nil {
		logger.V(2).Printf("Can not render thresholds: %v", err)
	}
}

// lessByMetricLabels gives both the rules and the states tables a
// deterministic order: metric name first, then labels. Same order as
// the threshold engine itself, so a user comparing the JSON to its
// internal state lines up.
func lessByMetricLabels(metricA, labelsA, metricB, labelsB string) bool {
	if metricA != metricB {
		return metricA < metricB
	}

	return labelsA < labelsB
}

// itemFromLabelsText pulls the `item` label out of a canonical labels
// text representation. Returns empty when the label is absent — which
// is the normal case for config-source thresholds that target a
// metric name as a whole.
func itemFromLabelsText(labelsText string) string {
	if labelsText == "" {
		return ""
	}

	return types.TextToLabels(labelsText)[types.LabelItem]
}

// statusToString mirrors types.Status.String() but folds the internal
// "unset" sentinel into "unknown" so the wire vocabulary stays at the
// four values the front-end's ThresholdStatus union expects.
func statusToString(s types.Status) string {
	if s == types.StatusUnset {
		return "unknown"
	}

	return s.String()
}

func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}

	return &t
}

// nullableValueWhenUpdated returns the value only when the engine has
// actually evaluated this metric at least once (i.e. LastUpdate is
// set). A bare zero value when no evaluation has happened would be
// misleading — the agent could not have observed a real "0".
func nullableValueWhenUpdated(value float64, lastUpdate time.Time) *float64 {
	if lastUpdate.IsZero() {
		return nil
	}

	if math.IsNaN(value) {
		return nil
	}

	return &value
}

// nullableFloat serialises NaN as JSON null. NaN is the Threshold
// package's convention for "this bound is unset" — encoding/json
// would otherwise emit NaN which is invalid JSON.
func nullableFloat(v float64) *float64 {
	if math.IsNaN(v) {
		return nil
	}

	return &v
}

// Tags returns a list of tags from system.
func (d *Data) Tags(w http.ResponseWriter, r *http.Request) {
	if d.api.AgentInfo == nil {
		err := render.Render(w, r, ErrInternalServerError(errTags))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	tags := d.api.AgentInfo.Tags()
	tagsResult := []render.Renderer{}

	for _, tag := range tags {
		t := &Tag{
			TagName: tag,
		}
		tagsResult = append(tagsResult, t)
	}

	err := render.RenderList(w, r, tagsResult)
	if err != nil {
		logger.V(2).Printf("Can not render error: %v", err)
	}
}

// AgentStatus returns an integer that represent global server status over several metrics.
func (d *Data) AgentStatus(w http.ResponseWriter, r *http.Request) {
	if d.api.DB == nil {
		err := render.Render(w, r, ErrInternalServerError(errAgentStatus))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	metrics, err := d.api.DB.Metrics(map[string]string{})
	if err != nil {
		logger.V(2).Printf("Can not retrieve metrics: %v", err)

		err := render.Render(w, r, ErrInternalServerError(errAgentStatus))
		if err != nil {
			logger.V(2).Printf("Can not render error: %v", err)
		}

		return
	}

	agentStatus := []render.Renderer{}

	for _, metric := range metrics {
		status := metric.Annotations().Status
		if !status.CurrentStatus.IsSet() {
			continue
		}

		name := metric.Annotations().ServiceName
		a := &AgentStatus{
			ServiceName:       name,
			Status:            float64(status.CurrentStatus.NagiosCode()),
			StatusDescription: status.StatusDescription,
		}

		agentStatus = append(agentStatus, a)
	}

	err = render.RenderList(w, r, agentStatus)
	if err != nil {
		logger.V(2).Printf("Can not render error: %v", err)
	}
}

func (d *Data) Logs(w http.ResponseWriter, _ *http.Request) {
	buffer := logger.BufferCurrLevel()

	_, err := w.Write(buffer)
	if err != nil {
		logger.V(2).Printf("Can not write logs: %v", err)
	}
}

type ErrResponse struct {
	Err            error `json:"-"` // low-level runtime error
	HTTPStatusCode int   `json:"-"` // http response status code

	StatusText string `json:"status"`          // user-level status message
	AppCode    int64  `json:"code,omitempty"`  // application-specific error code
	ErrorText  string `json:"error,omitempty"` // application-level error message, for debugging
}

func (e *ErrResponse) Render(_ http.ResponseWriter, r *http.Request) error {
	render.Status(r, e.HTTPStatusCode)

	return nil
}

func ErrInternalServerError(err error) render.Renderer {
	return &ErrResponse{
		Err:            err,
		HTTPStatusCode: 500,
		StatusText:     "Internal Server Error",
		ErrorText:      err.Error(),
	}
}
