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

package internal

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bleemeo/glouton/types"
	"github.com/google/go-cmp/cmp"
	"github.com/influxdata/telegraf"
	tgmetric "github.com/influxdata/telegraf/metric"
)

// Test metric name constants.
const (
	metricNoDerive    = "metricNoDerive"
	metricDeriveFloat = "metricDeriveFloat"
	metricDeriveInt   = "metricDeriveInt"
	metricDeriveUint  = "metricDeriveUint"
	metricDeriveBack  = "metricDeriveBack"
	metricDeriveBack2 = "metricDeriveBack2"
	metricDouble      = "metricDouble"
	metricDuplicate   = "metricDuplicate"

	fieldIOReads  = "io_reads"
	fieldLoad1    = "load1"
	fieldRequests = "requests"

	tagValueStr = "value"
	tagItem     = "item"
	tagDB       = "dbname"
)

// Test disk item names.
const (
	diskSDA     = "sda"
	diskNvme0n1 = "nvme0n1"
)

func TestDefault(t *testing.T) {
	called := false
	finalFunc := func(_ string, fields map[string]any, tags map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		if len(fields) != 1 {
			t.Errorf("len(fields) = %v, want %v", len(fields), 1)
		}

		if len(tags) != 0 {
			t.Errorf("len(tags) = %v, want %v", len(tags), 0)
		}

		if fields["usage_user"] != 64.2 {
			t.Errorf("fields[usage_user] == %v, want %v", fields["usage_user"], 64.2)
		}

		called = true
	}
	acc := Accumulator{}
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc,
		"cpu",
		map[string]any{
			"usage_user": 64.2,
		},
		map[string]string{},
	)

	if !called {
		t.Errorf("finalFunc was not called")
	}
}

func TestRename(t *testing.T) {
	called := false
	transformMetrics := func(currentContext GatherContext, fields map[string]float64, _ map[string]any) map[string]float64 {
		if currentContext.Tags["newTag"] != tagValueStr {
			t.Errorf("tags[newTag] == %#v, want %#v", currentContext.Tags["newTag"], "value")
		}

		for k, v := range fields {
			if k == metricDouble {
				fields[k] = v * 2
			}

			if k == "metricRename" {
				delete(fields, k)
				fields["metricNewName"] = v
			}

			if k == "metricDrop" {
				delete(fields, k)
			}

			if k == metricDuplicate {
				fields["metricDuplicated"] = v
			}
		}

		return fields
	}

	renameGlobal := func(_ GatherContext) (newContext GatherContext, drop bool) {
		return GatherContext{
			Measurement: "cpu2",
			Tags: map[string]string{
				"newTag": tagValueStr,
			},
		}, false
	}
	finalFunc := func(measurement string, fields map[string]any, tags map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		if measurement != "cpu2" {
			t.Errorf("measurement == %#v, want %#v", measurement, "cpu2")
		}

		if tags["newTag"] != tagValueStr {
			t.Errorf("tags[newTag] = %#v, want %#v", tags["newTag"], "value")
		}

		cases := []struct {
			name  string
			value float64
		}{
			{metricDouble, 40.0},
			{"metricNewName", 42.0},
			{metricDuplicate, 5.0},
			{"metricDuplicated", 5.0},
		}

		if len(fields) != len(cases) {
			t.Errorf("len(fields) == %v, want %v", len(fields), len(cases))
		}

		for _, c := range cases {
			if fields[c.name] != c.value {
				t.Errorf("fields[%#v] == %v, want %v", c.name, fields[c.name], c.value)
			}
		}

		called = true
	}

	acc := Accumulator{
		RenameGlobal:     renameGlobal,
		TransformMetrics: transformMetrics,
	}
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc,
		"cpu",
		map[string]any{
			metricDouble:    20.0,
			"metricRename":  42,
			"metricDrop":    42.0,
			metricDuplicate: uint64(5),
		},
		map[string]string{
			"oldTag": tagValueStr,
		},
	)

	if !called {
		t.Errorf("finalFunc was not called")
	}
}

func TestDerive(t *testing.T) {
	called1 := false
	called2 := false
	finalFunc1 := func(_ string, fields map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		cases := []struct {
			name  string
			value float64
		}{
			{metricNoDerive, 42.0},
		}
		if len(fields) != len(cases) {
			t.Errorf("len(fields) == %v, want %v", len(fields), len(cases))
		}

		for _, c := range cases {
			if fields[c.name] != c.value {
				t.Errorf("fields[%#v] == %v, want %v", c.name, fields[c.name], c.value)
			}
		}

		called1 = true
	}

	finalFunc2 := func(_ string, fields map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		cases := []struct {
			name  string
			value float64
		}{
			{metricNoDerive, 12.0},
			{metricDeriveFloat, 1.3},
			{metricDeriveInt, 1.0},
			{metricDeriveUint, 2.0},
		}

		if len(fields) != len(cases) {
			t.Errorf("len(fields) == %v, want %v", len(fields), len(cases))
		}

		for _, c := range cases {
			got, _ := fields[c.name].(float64)
			if math.Abs(got-c.value) > 0.001 {
				t.Errorf("fields[%#v] == %v, want %v", c.name, fields[c.name], c.value)
			}
		}

		called2 = true
	}

	t0 := time.Now()
	t1 := t0.Add(10 * time.Second)
	acc := Accumulator{
		DifferentiatedMetrics: []string{metricDeriveFloat, metricDeriveInt, metricDeriveUint, metricDeriveBack, metricDeriveBack2},
	}
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc1,
		"cpu",
		map[string]any{
			metricNoDerive:    42.0,
			metricDeriveFloat: 10.0,
			metricDeriveInt:   0,
			metricDeriveUint:  uint64(1000000),
			metricDeriveBack:  100.0,
			metricDeriveBack2: uint64(100),
		},
		nil,
		t0,
	)
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc2,
		"cpu",
		map[string]any{
			metricNoDerive:    12.0,
			metricDeriveFloat: 23.0,
			metricDeriveInt:   10,
			metricDeriveUint:  uint64(1000020),
			metricDeriveBack:  42.0,
			metricDeriveBack2: uint64(42),
		},
		nil,
		t1,
	)

	if !called1 {
		t.Errorf("finalFunc1 was not called")
	}

	if !called2 {
		t.Errorf("finalFunc2 was not called")
	}
}

func TestDeriveFunc(t *testing.T) {
	called1 := false
	called2 := false
	finalFunc1 := func(_ string, fields map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		cases := []struct {
			name  string
			value float64
		}{
			{metricNoDerive, 42.0},
		}

		if len(fields) != len(cases) {
			t.Errorf("len(fields) == %v, want %v", len(fields), len(cases))
		}

		for _, c := range cases {
			if fields[c.name] != c.value {
				t.Errorf("fields[%#v] == %v, want %v", c.name, fields[c.name], c.value)
			}
		}

		called1 = true
	}
	finalFunc2 := func(_ string, fields map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		cases := []struct {
			name  string
			value float64
		}{
			{metricNoDerive, 12.0},
			{metricDeriveFloat, 1.3},
			{metricDeriveInt, 1.0},
			{metricDeriveUint, 2.0},
		}

		if len(fields) != len(cases) {
			t.Errorf("len(fields) == %v, want %v", len(fields), len(cases))
		}

		for _, c := range cases {
			got, _ := fields[c.name].(float64)
			if math.Abs(got-c.value) > 0.001 {
				t.Errorf("fields[%#v] == %v, want %v", c.name, fields[c.name], c.value)
			}
		}

		called2 = true
	}
	shouldDifferentiateMetrics := func(_ GatherContext, metricName string) bool {
		return strings.HasSuffix(metricName, "nt")
	}
	t0 := time.Now()
	t1 := t0.Add(10 * time.Second)
	acc := Accumulator{
		DifferentiatedMetrics:      []string{metricDeriveFloat},
		ShouldDifferentiateMetrics: shouldDifferentiateMetrics,
	}
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc1,
		"cpu",
		map[string]any{
			metricNoDerive:    42.0,
			metricDeriveFloat: 10.0,
			metricDeriveInt:   0,
			metricDeriveUint:  uint64(1000000),
		},
		nil,
		t0,
	)
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc2,
		"cpu",
		map[string]any{
			metricNoDerive:    12.0,
			metricDeriveFloat: 23.0,
			metricDeriveInt:   10,
			metricDeriveUint:  uint64(1000020),
		},
		nil,
		t1,
	)

	if !called1 {
		t.Errorf("finalFunc1 was not called")
	}

	if !called2 {
		t.Errorf("finalFunc2 was not called")
	}
}

func TestDeriveMultipleTag(t *testing.T) {
	called1 := 0
	called2 := 0
	finalFunc1 := func(_ string, fields map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		called1++

		if len(fields) != 0 {
			t.Errorf("len(fields) == %v, want %v", len(fields), 0)
		}
	}

	finalFunc2 := func(_ string, fields map[string]any, tags map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		var want float64

		switch tags[tagItem] {
		case diskSDA:
			want = 4.2
		case diskNvme0n1:
			want = 1204.0
		}

		if len(fields) != 1 {
			t.Errorf("len(fields) == %v, want %v", len(fields), 1)
		}

		got, _ := fields[fieldIOReads].(float64)

		if math.Abs(got-want) > 0.001 {
			t.Errorf("fields[%#v] == %v, want %v", fieldIOReads, fields[fieldIOReads], want)
		}

		called2++
	}

	t0 := time.Now()
	t1 := t0.Add(20 * time.Second)
	acc := Accumulator{
		DifferentiatedMetrics: []string{fieldIOReads},
	}

	acc.PrepareGather()
	acc.processMetrics(
		finalFunc1,
		"cpu",
		map[string]any{
			fieldIOReads: 100,
		},
		map[string]string{
			tagItem: diskSDA,
		},
		t0,
	)
	acc.processMetrics(
		finalFunc1,
		"cpu",
		map[string]any{
			fieldIOReads: 5748,
		},
		map[string]string{
			tagItem: diskNvme0n1,
		},
		t0,
	)
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc2,
		"cpu",
		map[string]any{
			fieldIOReads: 100 + int(4.2*20),
		},
		map[string]string{
			tagItem: diskSDA,
		},
		t1,
	)
	acc.processMetrics(
		finalFunc2,
		"cpu",
		map[string]any{
			fieldIOReads: 5748 + int(1204*20),
		},
		map[string]string{
			tagItem: diskNvme0n1,
		},
		t1,
	)

	if called1 != 2 {
		t.Errorf("finalFunc1 was not called twice")
	}

	if called2 != 2 {
		t.Errorf("finalFunc2 was not called twice")
	}
}

// TestDeriveSameFieldDifferentMeasurement reproduces the Vault/OpenBao situation: several
// distinct measurements share the exact same field name and no tags at all.
func TestDeriveSameFieldDifferentMeasurement(t *testing.T) {
	const fieldCount = "count"

	results := map[string]float64{}
	finalFunc := func(measurement string, fields map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		if got, ok := fields[fieldCount].(float64); ok {
			results[measurement] = got
		}
	}

	shouldDerive := func(_ GatherContext, metricName string) bool {
		return metricName == fieldCount
	}

	t0 := time.Now()
	t1 := t0.Add(10 * time.Second)

	acc := Accumulator{
		ShouldDifferentiateMetrics: shouldDerive,
	}

	acc.PrepareGather()
	acc.processMetrics(finalFunc, "vault_core_handle_request", map[string]any{fieldCount: uint64(1000)}, nil, t0)
	acc.processMetrics(finalFunc, "vault_core_check_token", map[string]any{fieldCount: uint64(5000)}, nil, t0)

	if len(results) != 0 {
		t.Fatalf("first gather should produce no rate (no history yet), got %v", results)
	}

	acc.PrepareGather()
	acc.processMetrics(finalFunc, "vault_core_handle_request", map[string]any{fieldCount: uint64(1000 + 10*3)}, nil, t1)
	acc.processMetrics(finalFunc, "vault_core_check_token", map[string]any{fieldCount: uint64(5000 + 10*7)}, nil, t1)

	want := map[string]float64{
		"vault_core_handle_request": 3,
		"vault_core_check_token":    7,
	}

	if diff := cmp.Diff(want, results); diff != "" {
		t.Errorf("results mismatch (-want +got)\n%s", diff)
	}
}

// TestDeriveRenamedToSameMeasurement renames every measurement to the same one, as the StatsD input.
func TestDeriveRenamedToSameMeasurement(t *testing.T) {
	results := map[string]float64{}
	finalFunc := func(_ string, fields map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		for name, value := range fields {
			if got, ok := value.(float64); ok {
				results[name] = got
			}
		}
	}

	acc := Accumulator{
		RenameGlobal: func(gatherContext GatherContext) (GatherContext, bool) {
			gatherContext.Measurement = "statsd"
			gatherContext.Tags = nil

			return gatherContext, false
		},
		DifferentiatedMetrics: []string{tagValueStr},
		TransformMetrics: func(currentContext GatherContext, fields map[string]float64, _ map[string]any) map[string]float64 {
			value, ok := fields[tagValueStr]
			if !ok {
				return nil
			}

			return map[string]float64{currentContext.OriginalMeasurement: value}
		},
	}

	t0 := time.Now()
	t1 := t0.Add(10 * time.Second)

	acc.PrepareGather()
	acc.processMetrics(finalFunc, fieldRequests, map[string]any{tagValueStr: int64(1000)}, nil, t0)
	acc.processMetrics(finalFunc, "errors", map[string]any{tagValueStr: int64(5)}, nil, t0)

	acc.PrepareGather()
	acc.processMetrics(finalFunc, fieldRequests, map[string]any{tagValueStr: int64(1100)}, nil, t1)
	acc.processMetrics(finalFunc, "errors", map[string]any{tagValueStr: int64(15)}, nil, t1)

	want := map[string]float64{
		fieldRequests: 10,
		"errors":      1,
	}

	if diff := cmp.Diff(want, results); diff != "" {
		t.Errorf("results mismatch (-want +got)\n%s", diff)
	}
}

func TestMeasurementMap(t *testing.T) {
	called := 0
	finalFunc := func(measurement string, fields map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		if len(fields) != 1 {
			t.Errorf("len(fields) == %v, want 1", len(fields))
		}

		cases := []struct {
			metricName      string
			measurementName string
		}{
			{fieldLoad1, "system"},
			{"logged", "users"},
			{"no_match", "newDefault"},
		}

		called++

		for _, c := range cases {
			if _, ok := fields[c.metricName]; ok {
				if measurement != c.measurementName {
					t.Errorf("measurement == %#v, want %#v", measurement, c.measurementName)
				}

				return
			}
		}

		t.Errorf("fields == %v, want load1, logged or no_match", fields)
	}
	renameMetrics := func(_ GatherContext, metricName string) (newMeasurement string, newMetricName string) {
		newMetricName = metricName

		switch metricName {
		case fieldLoad1:
			newMeasurement = "system"
		case "n_logged":
			newMeasurement = "users"
			newMetricName = "logged"
		default:
			newMeasurement = "newDefault"
		}

		return
	}
	acc := Accumulator{
		RenameMetrics: renameMetrics,
	}
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc,
		"sys",
		map[string]any{
			fieldLoad1: 20.0,
			"n_logged": 42,
			"no_match": 42.0,
		},
		nil,
	)

	if called != 3 {
		t.Errorf("called == %v, want %v", called, 3)
	}
}

func TestRenameCallback(t *testing.T) {
	called := 0
	want := map[string]string{
		"service":      "mysql",
		"service_name": "mysql_1",
	}
	finalFunc := func(_ string, _ map[string]any, tags map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		if !reflect.DeepEqual(tags, want) {
			t.Errorf("tags == %v, want %v", tags, want)
		}

		called++
	}
	t0 := time.Now()
	t1 := t0.Add(10 * time.Second)
	acc := Accumulator{
		RenameCallbacks: []RenameCallback{
			func(labels map[string]string, annotations types.MetricAnnotations) (map[string]string, types.MetricAnnotations) {
				labels["service_name"] = "mysql_1"
				labels["service"] = "mysql"

				return labels, annotations
			},
		},
	}
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc,
		"mysql",
		map[string]any{
			fieldRequests: 42.0,
		},
		nil,
		t0,
	)
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc,
		"mysql",
		map[string]any{
			fieldRequests: 1337.0,
		},
		nil,
		t1,
	)

	if called != 2 {
		t.Errorf("called == %v, want 2", called)
	}
}

func TestRenameCallback2(t *testing.T) {
	called := 0
	want := map[string]string{
		types.LabelContainerName: "postgres_1",
		"db":                     "dbname",
	}
	wantAnnotation := types.MetricAnnotations{
		ContainerID:     "1234",
		ServiceInstance: "changed",
	}
	finalFunc := func(_ string, _ map[string]any, tags map[string]string, annotations types.MetricAnnotations, _ ...time.Time) {
		if !reflect.DeepEqual(tags, want) {
			t.Errorf("tags == %v, want %v", tags, want)
		}

		if !reflect.DeepEqual(annotations, wantAnnotation) {
			t.Errorf("annotations == %v, want %v", annotations, wantAnnotation)
		}

		called++
	}
	t0 := time.Now()
	t1 := t0.Add(10 * time.Second)
	acc := Accumulator{
		RenameGlobal: func(gatherContext GatherContext) (GatherContext, bool) {
			gatherContext.Annotations = types.MetricAnnotations{
				ServiceInstance: "changed",
			}

			return gatherContext, false
		},
		RenameCallbacks: []RenameCallback{
			func(labels map[string]string, annotations types.MetricAnnotations) (map[string]string, types.MetricAnnotations) {
				labels[types.LabelContainerName] = "postgres_1"
				annotations.ContainerID = "1234"

				return labels, annotations
			},
		},
	}

	tags := map[string]string{"db": tagDB}

	acc.PrepareGather()
	acc.processMetrics(
		finalFunc,
		"postgresql",
		map[string]any{
			fieldRequests: 42.0,
		},
		tags,
		t0,
	)
	acc.PrepareGather()
	acc.processMetrics(
		finalFunc,
		"postgresql",
		map[string]any{
			fieldRequests: 1337.0,
		},
		tags,
		t1,
	)

	if called != 2 {
		t.Errorf("called == %v, want 2", called)
	}
}

func TestLabelsMutation(t *testing.T) {
	called := 0
	want := map[string]string{
		"service":                "postgresql",
		types.LabelContainerName: "name",
		"db":                     "dbname",
	}
	finalFunc := func(_ string, _ map[string]any, tags map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
		if !reflect.DeepEqual(tags, want) {
			t.Errorf("tags == %v, want %v", tags, want)
		}

		called++
	}
	t0 := time.Now()
	acc := Accumulator{
		RenameGlobal: func(gatherContext GatherContext) (GatherContext, bool) {
			gatherContext.Tags = map[string]string{"db": tagDB}

			return gatherContext, false
		},
		RenameCallbacks: []RenameCallback{
			func(labels map[string]string, annotations types.MetricAnnotations) (map[string]string, types.MetricAnnotations) {
				labels["service"] = "postgresql"
				labels[types.LabelContainerName] = "name"

				return labels, annotations
			},
		},
	}
	tags := map[string]string{"db": tagDB}

	acc.PrepareGather()
	acc.processMetrics(
		finalFunc,
		"postgresql",
		map[string]any{
			fieldRequests: 42.0,
		},
		tags,
		t0,
	)

	if called != 1 {
		t.Errorf("called == %v, want 1", called)
	}
}

func BenchmarkProcessMetrics(b *testing.B) {
	finalFunc := func(_ string, _ map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
	}
	renameGlobal := func(gatherContext GatherContext) (GatherContext, bool) {
		gatherContext.Tags["added"] = "new"
		gatherContext.Measurement += "2"

		return gatherContext, false
	}
	transformMetrics := func(_ GatherContext, fields map[string]float64, _ map[string]any) map[string]float64 {
		return fields
	}

	for _, metricCount := range []int{3, 30, 300} {
		b.Run(fmt.Sprintf("metricCount-%d", metricCount), func(b *testing.B) {
			acc := Accumulator{
				RenameGlobal:     renameGlobal,
				TransformMetrics: transformMetrics,
			}
			t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

			b.ResetTimer()

			for b.Loop() {
				t0 = t0.Add(time.Second)

				acc.PrepareGather()

				for i := range metricCount / 3 {
					acc.processMetrics(
						finalFunc,
						"cpu",
						map[string]any{
							"metricA": 20.0,
							"metricB": 42,
							"metricC": uint64(5),
						},
						map[string]string{
							"label1":     "value1",
							"labelCount": strconv.Itoa(i),
						},
						t0,
					)
				}
			}
		})
	}
}

func BenchmarkDeriveFunc(b *testing.B) {
	finalFunc := func(_ string, _ map[string]any, _ map[string]string, _ types.MetricAnnotations, _ ...time.Time) {
	}
	shouldDerivativeMetrics := func(_ GatherContext, metricName string) bool {
		return strings.HasSuffix(metricName, "int")
	}

	for _, metricCount := range []int{3, 30, 300} {
		b.Run(fmt.Sprintf("metricCount-%d", metricCount), func(b *testing.B) {
			metrics := make(map[string]any, metricCount)
			derivatedMetrics := make([]string, 0, metricCount/3)

			for i := range metricCount / 3 {
				name := fmt.Sprintf("metricDeriveFloat-%d", i)
				derivatedMetrics = append(derivatedMetrics, name)
				metrics[name] = 42.0 + i

				name = fmt.Sprintf("metricNoDerive-%d", i)
				metrics[name] = 10.0 + i

				name = fmt.Sprintf("metric-%d-int", i)
				metrics[name] = i
			}

			acc := Accumulator{
				DifferentiatedMetrics:      derivatedMetrics,
				ShouldDifferentiateMetrics: shouldDerivativeMetrics,
			}
			t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

			b.ResetTimer()

			for b.Loop() {
				t0 = t0.Add(time.Second)

				acc.PrepareGather()
				acc.processMetrics(
					finalFunc,
					"cpu",
					metrics,
					map[string]string{
						"label1": "value1",
					},
					t0,
				)
			}
		})
	}
}

// TestAddMetric exercises AddMetric, the method telegraf plugins built on
// metric.NewSeriesGrouper (e.g. inputs/bind's XML/JSON stats parsers) use
// exclusively, bypassing AddFields/AddGauge/... entirely. It used to be an
// unimplemented stub (AddError(errNotImplemented) and nothing else), so any
// such plugin's data was silently dropped -- this checks it now goes through
// the same rename/differentiate pipeline as every other Add* method.
func TestAddMetric(t *testing.T) {
	store := &StoreAccumulator{}
	acc := Accumulator{
		DifferentiatedMetrics: []string{"QUERY"},
		Accumulator:           store,
	}

	t0 := time.Now()
	t1 := t0.Add(10 * time.Second)

	acc.PrepareGather()
	acc.AddMetric(tgmetric.New(
		"bind_counter",
		map[string]string{"type": "opcode"},
		map[string]any{"QUERY": uint64(1000)},
		t0,
	))

	// Discard the first gather: QUERY is a differentiated counter, so it has
	// no rate yet (no history).
	store.Measurement = nil

	acc.PrepareGather()
	acc.AddMetric(tgmetric.New(
		"bind_counter",
		map[string]string{"type": "opcode"},
		map[string]any{"QUERY": uint64(1000 + 100)}, // rate = 10/s
		t1,
	))

	if len(store.Measurement) != 1 {
		t.Fatalf("got %d measurements, want 1: %#v", len(store.Measurement), store.Measurement)
	}

	got := store.Measurement[0]
	if got.Name != "bind_counter" {
		t.Errorf("measurement name = %q, want %q", got.Name, "bind_counter")
	}

	if value, _ := got.Fields["QUERY"].(float64); value != 10 {
		t.Errorf("fields[QUERY] == %v, want 10", got.Fields["QUERY"])
	}
}

// TestAddMetricUntypedDefaultsToFields checks that a metric with no explicit
// ValueType (telegraf.Untyped, e.g. metric.New's default) is routed the same
// way as AddFields, not silently dropped.
func TestAddMetricUntypedDefaultsToFields(t *testing.T) {
	store := &StoreAccumulator{}
	acc := Accumulator{Accumulator: store}

	acc.PrepareGather()
	acc.AddMetric(tgmetric.New(
		"bind_memory",
		nil,
		map[string]any{"total_use": uint64(16663252)},
		time.Now(),
		telegraf.Untyped,
	))

	if len(store.Measurement) != 1 {
		t.Fatalf("got %d measurements, want 1: %#v", len(store.Measurement), store.Measurement)
	}

	if value, _ := store.Measurement[0].Fields["total_use"].(float64); value != 16663252 {
		t.Errorf("fields[total_use] == %v, want 16663252", store.Measurement[0].Fields["total_use"])
	}
}

// TestAddMetricUnknownTypeReportsError checks that a telegraf.ValueType
// outside the known set (e.g. a future telegraf addition, or a non-standard
// telegraf.Metric implementation) is reported via AddError instead of being
// silently dropped.
func TestAddMetricUnknownTypeReportsError(t *testing.T) {
	store := &StoreAccumulator{}
	acc := Accumulator{Accumulator: store}

	acc.PrepareGather()
	acc.AddMetric(tgmetric.New(
		"bogus",
		nil,
		map[string]any{"value": 1.0},
		time.Now(),
		telegraf.ValueType(99),
	))

	if len(store.Measurement) != 0 {
		t.Errorf("got %d measurements, want 0: %#v", len(store.Measurement), store.Measurement)
	}

	if len(store.Errors) != 1 {
		t.Fatalf("got %d errors, want 1: %v", len(store.Errors), store.Errors)
	}
}
