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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/bleemeo/glouton/config"
	"github.com/bleemeo/glouton/store"
	"github.com/bleemeo/glouton/types"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

const (
	deviceNVME0    = "nvme0"
	deviceSDA      = "sda"
	deviceSDB      = "sdb"
	deviceSDD      = "sdd"
	deviceSDE      = "sde"
	modelNVME512GB = "PC401 NVMe SK hynix 512GB"
	modelST1000    = "ST1000LM035"
)

func TestParseIPOutput(t *testing.T) {
	cases := []struct {
		description string
		in          string
		want        string
	}{
		{
			description: `Output from "ip route get 8.8.8.8;ip address show"`,
			in: `8.8.8.8 via 10.0.2.2 dev eth0  src 10.0.2.15 
    cache
1: lo: <LOOPBACK,UP,LOWER_UP> mtu 65536 qdisc noqueue state UNKNOWN group default 
    link/loopback 00:00:00:00:00:00 brd 00:00:00:00:00:00
    inet 127.0.0.1/8 scope host lo
       valid_lft forever preferred_lft forever
    inet6 ::1/128 scope host 
       valid_lft forever preferred_lft forever
2: eth0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc pfifo_fast state UP group default qlen 1000
    link/ether 08:00:27:72:ca:f1 brd ff:ff:ff:ff:ff:ff
    inet 10.0.2.15/24 brd 10.0.2.255 scope global eth0
       valid_lft forever preferred_lft forever
    inet6 fe80::a00:27ff:fe72:caf1/64 scope link 
       valid_lft forever preferred_lft forever
3: docker0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue state UP group default 
    link/ether 02:42:8d:e2:74:26 brd ff:ff:ff:ff:ff:ff
    inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0
       valid_lft forever preferred_lft forever
    inet6 fe80::42:8dff:fee2:7426/64 scope link 
       valid_lft forever preferred_lft forever
5: vethde299e2: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue master docker0 state UP group default
    link/ether fe:b8:9f:9e:36:aa brd ff:ff:ff:ff:ff:ff
    inet6 fe80::fcb8:9fff:fe9e:36aa/64 scope link
       valid_lft forever preferred_lft forever
`,
			want: "08:00:27:72:ca:f1",
		},
		{
			description: "don't crash on invalid input",
			in:          `8.8.8.8 via 10.0.2.2 dev eth0  src`,
			want:        "",
		},
	}
	for _, c := range cases {
		got := parseIPOutput([]byte(c.in))
		if got != c.want {
			t.Errorf("parseIPOutput([case %s]) == %#v, want %#v", c.description, got, c.want)
		}
	}
}

// Test the smart_device_health_status metric description.
func TestSMARTStatus(t *testing.T) {
	t.Parallel()

	now := time.Now()

	tests := []struct {
		name           string
		points         []types.MetricPoint
		expectedMetric []types.MetricPoint
	}{
		{
			name:           "no-points",
			points:         nil,
			expectedMetric: nil,
		},
		{
			name: "multiple-critical-exit",
			points: []types.MetricPoint{
				// nvme0: health bad, exit 0
				{
					Time:  now,
					Value: 0,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthOk,
						types.LabelDevice: deviceNVME0,
						types.LabelModel:  modelNVME512GB,
					},
				},
				{
					Time:  now,
					Value: 0,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceExitStatus,
						types.LabelDevice: deviceNVME0,
						types.LabelModel:  modelNVME512GB,
					},
				},
				// sda: health ok, exit 0
				{
					Time:  now,
					Value: 1,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthOk,
						types.LabelDevice: deviceSDA,
						types.LabelModel:  modelST1000,
					},
				},
				{
					Time:  now,
					Value: 0,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceExitStatus,
						types.LabelDevice: deviceSDA,
						types.LabelModel:  modelST1000,
					},
				},
				// sdb: health bad, exit 0
				{
					Time:  now,
					Value: 0,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthOk,
						types.LabelDevice: deviceSDB,
						types.LabelModel:  modelST1000,
					},
				},
				{
					Time:  now,
					Value: 0,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceExitStatus,
						types.LabelDevice: deviceSDB,
						types.LabelModel:  modelST1000,
					},
				},
				// sdc: health not found, exit 1
				{
					Time:  now,
					Value: 1,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceExitStatus,
						types.LabelDevice: "sdc",
						types.LabelModel:  modelST1000,
					},
				},
				// sdd: health ok, exit 1
				{
					Time:  now,
					Value: 1,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthOk,
						types.LabelDevice: deviceSDD,
						types.LabelModel:  modelST1000,
					},
				},
				{
					Time:  now,
					Value: 1,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceExitStatus,
						types.LabelDevice: deviceSDD,
						types.LabelModel:  modelST1000,
					},
				},
				// sde: health bad, exit 1
				{
					Time:  now,
					Value: 0,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthOk,
						types.LabelDevice: deviceSDE,
						types.LabelModel:  modelST1000,
					},
				},
				{
					Time:  now,
					Value: 1,
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceExitStatus,
						types.LabelDevice: deviceSDE,
						types.LabelModel:  modelST1000,
					},
				},
			},
			expectedMetric: []types.MetricPoint{
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthStatus,
						types.LabelDevice: deviceNVME0,
						types.LabelModel:  modelNVME512GB,
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: "SMART tests failed on nvme0 (PC401 NVMe SK hynix 512GB)",
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusOk.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthStatus,
						types.LabelDevice: deviceSDA,
						types.LabelModel:  modelST1000,
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusOk,
							StatusDescription: "SMART tests passed on sda (ST1000LM035)",
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthStatus,
						types.LabelDevice: deviceSDB,
						types.LabelModel:  modelST1000,
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: "SMART tests failed on sdb (ST1000LM035)",
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusOk.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthStatus,
						types.LabelDevice: deviceSDD,
						types.LabelModel:  modelST1000,
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusOk,
							StatusDescription: "SMART tests passed on sdd (ST1000LM035)",
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:   metricSmartDeviceHealthStatus,
						types.LabelDevice: deviceSDE,
						types.LabelModel:  modelST1000,
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: "SMART tests failed on sde (ST1000LM035)",
						},
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			store := store.New("test store", time.Minute, time.Minute)

			store.PushPoints(t.Context(), test.points)

			gotMetric := statusFromLastPoint(now, store, metricSmartDeviceHealthOk, map[string]string{types.LabelName: metricSmartDeviceHealthStatus}, smartHealthStatus)

			lessFunc := func(x, y types.MetricPoint) bool {
				return x.Labels[types.LabelDevice] < y.Labels[types.LabelDevice]
			}

			if diff := cmp.Diff(test.expectedMetric, gotMetric, cmpopts.SortSlices(lessFunc)); diff != "" {
				t.Fatalf("Got unexpected metric:\n %s", diff)
			}
		})
	}
}

// Test the upsd_battery_status metric description.
func TestUPSDBatteryStatus(t *testing.T) {
	t.Parallel()

	const (
		flagCalibration    = 1 << 0
		flagSmartTrim      = 1 << 1
		flagSmartBoost     = 1 << 2
		flagOnLine         = 1 << 3
		flagOnBattery      = 1 << 4
		flagOverloaded     = 1 << 5
		flagBatteryLow     = 1 << 6
		flagReplaceBattery = 1 << 7
	)

	now := time.Now()

	tests := []struct {
		name           string
		points         []types.MetricPoint
		expectedMetric []types.MetricPoint
	}{
		{
			name:           "no-points",
			points:         nil,
			expectedMetric: nil,
		},
		{
			name: "multiple-critical",
			points: []types.MetricPoint{
				{
					Time: now,
					// On line
					Value: float64(1 << 3),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "on-line-with-service",
					},
					Annotations: types.MetricAnnotations{
						ServiceName: "upsd",
					},
				},
				{
					Time:  now,
					Value: float64(flagCalibration + flagSmartTrim + flagSmartBoost + flagOnLine),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "on-line-calibration-smart-trim-boost",
					},
				},
				{
					Time:  now,
					Value: float64(1 << 4),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "on-battery",
					},
				},
				{
					Time:  now,
					Value: float64(flagOnLine + flagOverloaded),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "overloaded-on-line",
					},
				},
				{
					Time:  now,
					Value: float64(flagOnBattery + flagOverloaded),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "overloaded-on-battery",
					},
				},
				{
					Time:  now,
					Value: float64(flagOnBattery + flagBatteryLow),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "battery-low-on-battery",
					},
				},
				{
					Time:  now,
					Value: float64(flagOnLine + flagOverloaded + flagBatteryLow),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "battery-low-overloaded-on-line",
					},
				},
				{
					Time:  now,
					Value: float64(flagOnLine + flagReplaceBattery),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "replace-battery-on-line",
					},
				},
				{
					Time:  now,
					Value: float64(flagOnBattery + flagOverloaded + flagBatteryLow + flagReplaceBattery),
					Labels: map[string]string{
						types.LabelName:    metricUpsdStatusFlags,
						types.LabelUPSName: "replace-battery-on-battery-overloaded-battery-low",
					},
				},
			},
			expectedMetric: []types.MetricPoint{
				{
					Time:  now,
					Value: float64(types.StatusOk.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "on-line-with-service",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusOk,
							StatusDescription: statusOnLineBatteryOk,
						},
						ServiceName: "upsd",
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusOk.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "on-line-calibration-smart-trim-boost",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusOk,
							StatusDescription: statusOnLineBatteryOk,
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "on-battery",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: "UPS is running on battery",
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "overloaded-on-line",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: statusUPSOverloaded,
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "overloaded-on-battery",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: statusUPSOverloaded,
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "battery-low-on-battery",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: statusBatteryLow,
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "battery-low-overloaded-on-line",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: statusBatteryLow,
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "replace-battery-on-line",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: statusBatteryReplace,
						},
					},
				},
				{
					Time:  now,
					Value: float64(types.StatusCritical.NagiosCode()),
					Labels: map[string]string{
						types.LabelName:    metricUpsdBatteryStatus,
						types.LabelUPSName: "replace-battery-on-battery-overloaded-battery-low",
					},
					Annotations: types.MetricAnnotations{
						Status: types.StatusDescription{
							CurrentStatus:     types.StatusCritical,
							StatusDescription: statusBatteryReplace,
						},
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			store := store.New("test store", time.Minute, time.Minute)

			store.PushPoints(t.Context(), test.points)

			gotMetric := statusFromLastPoint(now, store, metricUpsdStatusFlags, map[string]string{types.LabelName: metricUpsdBatteryStatus}, upsdBatteryStatus)

			lessFunc := func(x, y types.MetricPoint) bool {
				return x.Labels[types.LabelUPSName] < y.Labels[types.LabelUPSName]
			}

			if diff := cmp.Diff(test.expectedMetric, gotMetric, cmpopts.SortSlices(lessFunc)); diff != "" {
				t.Fatalf("Got unexpected metric:\n %s", diff)
			}
		})
	}
}

// reloadStateStub is a ReloadState that only knows about the last reload error.
type reloadStateStub struct {
	ReloadState

	reloadError error
}

func (rs reloadStateStub) ReloadError() error {
	return rs.reloadError
}

// TestGetWarningsWithReloadError checks that a failed reload is reported as a
// config warning: it is the only thing the user sees, as the agent keeps
// running with its previous configuration.
//
//nolint:err113
func TestGetWarningsWithReloadError(t *testing.T) {
	t.Parallel()

	configWarning := errors.New("some config warning")
	reloadError := errors.New("the configuration couldn't be loaded")

	a := &agent{reloadState: reloadStateStub{}}
	a.addWarnings(configWarning)

	if got := a.getWarnings(); len(got) != 1 || !errors.Is(got[0], configWarning) {
		t.Errorf("getWarnings() = %v, want only the config warning", got)
	}

	a.reloadState = reloadStateStub{reloadError: reloadError}

	got := a.getWarnings()
	if len(got) != 2 || !errors.Is(got[1], reloadError) {
		t.Fatalf("getWarnings() = %v, want the config warning and the reload error", got)
	}

	// The reload error must not be kept in the config warnings, otherwise it
	// would be duplicated on the next call and stay after a successful reload.
	if got := a.getWarnings(); len(got) != 2 {
		t.Errorf("getWarnings() = %v, want 2 warnings on the second call too", got)
	}

	a.reloadState = reloadStateStub{}

	if got := a.getWarnings(); len(got) != 1 {
		t.Errorf("getWarnings() = %v, want only the config warning once the reload succeeded", got)
	}
}

// TestGetWarningsIsACopy checks that removeWarning, which rewrites the warnings in place, does
// not change what getWarnings returned: the synchronizer reads it without the lock.
//
//nolint:err113
func TestGetWarningsIsACopy(t *testing.T) {
	t.Parallel()

	first := errors.New("first warning")
	second := errors.New("second warning")

	a := &agent{reloadState: reloadStateStub{}}
	a.addWarnings(first, second)

	got := a.getWarnings()

	a.removeWarning(first)

	if len(got) != 2 || !errors.Is(got[0], first) || !errors.Is(got[1], second) {
		t.Errorf("getWarnings() = %v after removeWarning, want the first and second warnings", got)
	}
}

// bufferArchive is an archive holding a single file.
type bufferArchive struct {
	bytes.Buffer
}

func (b *bufferArchive) Create(string) (io.Writer, error) { return &b.Buffer, nil }
func (b *bufferArchive) CurrentFileName() string          { return "" }

// TestDiagnosticConfigStatus checks that the diagnostic archive holds the configuration warnings,
// the reload error included, with their severity.
//
//nolint:err113
func TestDiagnosticConfigStatus(t *testing.T) {
	t.Parallel()

	warning := errors.New("unable to start receiver")
	reloadError := errors.New("the configuration couldn't be loaded")

	a := &agent{reloadState: reloadStateStub{reloadError: reloadError}}
	a.addWarnings(warning)

	archive := &bufferArchive{}
	if err := a.diagnosticConfigStatus(t.Context(), archive); err != nil {
		t.Fatal(err)
	}

	var got config.Status
	if err := json.Unmarshal(archive.Bytes(), &got); err != nil {
		t.Fatal(err)
	}

	want := config.Status{
		Status: config.SeverityError,
		Issues: []config.Issue{
			{Severity: config.SeverityError, Message: warning.Error()},
			{Severity: config.SeverityError, Message: reloadError.Error()},
		},
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("config-status.json mismatch (-want +got):\n%s", diff)
	}
}

// TestParseLogLevel checks the logging.level values documented for users:
// "INFO", "VERBOSE" and "DEBUG". They must be accepted whatever their case,
// since the documentation writes them in upper case while the switch compares
// lower case ones.
func TestParseLogLevel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		level     string
		wantLevel int
		wantOK    bool
	}{
		{
			name:      "INFO",
			level:     "INFO",
			wantLevel: 0,
			wantOK:    true,
		},
		{
			name:  "VERBOSE",
			level: "VERBOSE",
			// Documentation said that this level cover the gatherer errors: collection
			// failures (vSphere, blackbox, node exporter, facts).
			wantLevel: 1,
			wantOK:    true,
		},
		{
			name:      "DEBUG",
			level:     "DEBUG",
			wantLevel: 2,
			wantOK:    true,
		},
		{
			name:      "lower case info",
			level:     "info",
			wantLevel: 0,
			wantOK:    true,
		},
		{
			name:      "lower case verbose",
			level:     "verbose",
			wantLevel: 1,
			wantOK:    true,
		},
		{
			name:      "mixed case debug",
			level:     "Debug",
			wantLevel: 2,
			wantOK:    true,
		},
		{
			// The default of logging.level must be a value we accept, otherwise
			// Glouton would warn about its own default on every start.
			name:      "config default",
			level:     config.DefaultLogLevel,
			wantLevel: 0,
			wantOK:    true,
		},
		{
			name:      "unknown level",
			level:     "TRACE",
			wantLevel: 0,
			wantOK:    false,
		},
		{
			name:      "empty level",
			level:     "",
			wantLevel: 0,
			wantOK:    false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			gotLevel, gotOK := parseLogLevel(test.level)
			if gotLevel != test.wantLevel || gotOK != test.wantOK {
				t.Errorf(
					"parseLogLevel(%q) = (%d, %t), want (%d, %t)",
					test.level, gotLevel, gotOK, test.wantLevel, test.wantOK,
				)
			}
		})
	}
}
