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

package scrapper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"github.com/bleemeo/glouton/prometheus/registry"
	"github.com/bleemeo/glouton/types"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	prometheusModel "github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/protobuf/proto"
)

const testOccurrence = "occurrence"

func Test_Host_Port(t *testing.T) {
	url, _ := url.Parse("https://example.com:8080")
	want := "example.com:8080"

	if got := HostPort(url); got != want {
		t.Errorf("An error occurred: expected %s, got %s", want, got)
	}
}

// parserReaderReference is the previous implementation used.
func parserReaderReference(data []byte, filter func(lbls labels.Labels) bool) ([]*dto.MetricFamily, error) {
	// filter isn't used by TextToMetricFamilies
	_ = filter

	parser := expfmt.NewTextParser(prometheusModel.LegacyValidation)

	resultMap, err := parser.TextToMetricFamilies(bytes.NewReader(data))
	if err != nil {
		return nil, TargetError{
			DecodeErr: err,
		}
	}

	result := make([]*dto.MetricFamily, 0, len(resultMap))

	for _, family := range resultMap {
		result = append(result, family)
	}

	return result, nil
}

func Test_parserReader(t *testing.T) { //nolint:maintidx
	t.Parallel()

	tests := []struct {
		filename string
		want     []*dto.MetricFamily
	}{
		{
			filename: "sample.txt",
			want: []*dto.MetricFamily{
				{
					Name: new("http_requests_total"),
					Help: new("The total number of HTTP requests."),
					Type: dto.MetricType_COUNTER.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: proto.Int64(1395066363000),
							Label: []*dto.LabelPair{
								{Name: new("code"), Value: new("200")},
								{Name: new("method"), Value: new("post")},
							},
							Counter: &dto.Counter{
								Value: proto.Float64(1027),
							},
						},
						{
							TimestampMs: proto.Int64(1395066363000),
							Label: []*dto.LabelPair{
								{Name: new("code"), Value: new("400")},
								{Name: new("method"), Value: new("post")},
							},
							Counter: &dto.Counter{
								Value: proto.Float64(3),
							},
						},
					},
				},
				{
					Name: new("msdos_file_access_time_seconds"),
					Help: nil,
					Type: dto.MetricType_UNTYPED.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: nil,
							Label: []*dto.LabelPair{
								{Name: new("error"), Value: new("Cannot find file:\n\"FILE.TXT\"")},
								{Name: new("path"), Value: new("C:\\DIR\\FILE.TXT")},
							},
							Untyped: &dto.Untyped{
								Value: new(1.458255915e9),
							},
						},
					},
				},
				{
					Name: new("metric_without_timestamp_and_labels"),
					Help: nil,
					Type: dto.MetricType_UNTYPED.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: nil,
							Untyped: &dto.Untyped{
								Value: new(12.47),
							},
						},
					},
				},
				{
					Name: new("something_weird"),
					Help: nil,
					Type: dto.MetricType_UNTYPED.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: proto.Int64(3982045),
							Label: []*dto.LabelPair{
								{Name: new("problem"), Value: new("division by zero")},
							},
							Untyped: &dto.Untyped{
								Value: new(math.Inf(1)),
							},
						},
					},
				},
				{
					Name: new("http_request_duration_seconds"),
					Help: new("A histogram of the request duration."),
					Type: dto.MetricType_HISTOGRAM.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: nil,
							Histogram: &dto.Histogram{
								SampleCount: proto.Uint64(144320),
								SampleSum:   proto.Float64(53423),
								Bucket: []*dto.Bucket{
									{
										CumulativeCount: proto.Uint64(24054),
										UpperBound:      new(0.05),
									},
									{
										CumulativeCount: proto.Uint64(33444),
										UpperBound:      new(0.1),
									},
									{
										CumulativeCount: proto.Uint64(100392),
										UpperBound:      new(0.2),
									},
									{
										CumulativeCount: proto.Uint64(129389),
										UpperBound:      new(0.5),
									},
									{
										CumulativeCount: proto.Uint64(133988),
										UpperBound:      proto.Float64(1),
									},
									{
										CumulativeCount: proto.Uint64(144320),
										UpperBound:      new(math.Inf(1)),
									},
								},
							},
						},
					},
				},
				{
					Name: new("rpc_duration_seconds"),
					Help: new("A summary of the RPC duration in seconds."),
					Type: dto.MetricType_SUMMARY.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: nil,
							Summary: &dto.Summary{
								SampleCount: proto.Uint64(2693),
								SampleSum:   new(1.7560473e+07),
								Quantile: []*dto.Quantile{
									{
										Quantile: new(0.01),
										Value:    proto.Float64(3102),
									},
									{
										Quantile: new(0.05),
										Value:    proto.Float64(3272),
									},
									{
										Quantile: new(0.5),
										Value:    proto.Float64(4773),
									},
									{
										Quantile: new(0.9),
										Value:    proto.Float64(9001),
									},
									{
										Quantile: new(0.99),
										Value:    proto.Float64(76656),
									},
								},
							},
						},
					},
				},
			},
		},
		{
			filename: "sample2.txt",
			want: []*dto.MetricFamily{
				{
					Name: new("metric1"),
					Help: new("Help text of metric1"),
					Type: dto.MetricType_UNTYPED.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: nil,
							Label: []*dto.LabelPair{
								{Name: new(testOccurrence), Value: new("1")},
							},
							Untyped: &dto.Untyped{
								Value: proto.Float64(1),
							},
						},
						{
							TimestampMs: nil,
							Label: []*dto.LabelPair{
								{Name: new(testOccurrence), Value: new("2")},
							},
							Untyped: &dto.Untyped{
								Value: new(1.2),
							},
						},
					},
				},
				{
					Name: new("metric2"),
					Help: new("Help text of metric2 with TYPE"),
					Type: dto.MetricType_GAUGE.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: nil,
							Label: []*dto.LabelPair{
								{Name: new(testOccurrence), Value: new("1")},
							},
							Gauge: &dto.Gauge{
								Value: proto.Float64(2),
							},
						},
						{
							TimestampMs: nil,
							Label: []*dto.LabelPair{
								{Name: new(testOccurrence), Value: new("2")},
							},
							Gauge: &dto.Gauge{
								Value: new(2.2),
							},
						},
					},
				},
				{
					Name: new("metric3"),
					Help: new("late help for metric3"),
					Type: dto.MetricType_UNTYPED.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: nil,
							Label: []*dto.LabelPair{
								{Name: new(testOccurrence), Value: new("1")},
							},
							Untyped: &dto.Untyped{
								Value: proto.Float64(3),
							},
						},
						{
							TimestampMs: nil,
							Label: []*dto.LabelPair{
								{Name: new(testOccurrence), Value: new("2")},
							},
							Untyped: &dto.Untyped{
								Value: new(3.2),
							},
						},
					},
				},
				{
					Name: new("metric4"),
					Help: new("help of metric4"),
					Type: dto.MetricType_COUNTER.Enum(),
					Metric: []*dto.Metric{
						{
							TimestampMs: nil,
							Counter: &dto.Counter{
								Value: proto.Float64(4),
							},
						},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			t.Parallel()

			data, err := os.ReadFile(filepath.Join("testdata", tt.filename))
			if err != nil {
				t.Fatal(err)
			}

			var got []*dto.MetricFamily

			got, err = parserReader(data, nil, 0)
			if err != nil {
				t.Fatalf("parserReader() error = %v", err)
			}

			want := tt.want

			referenceGot, err := parserReaderReference(data, nil)
			if err != nil {
				t.Fatal(err)
			}

			// Our parser don't support histogram & summary
			want = flattenHistogramAndSummary(want)
			referenceGot = flattenHistogramAndSummary(referenceGot)

			// parser.TextToMetricFamilies does not sort labels
			sortLabels(referenceGot)

			if diff := types.DiffMetricFamilies(want, got, false, true); diff != "" {
				t.Errorf("parserReader missmatch (-want +got):\n%s", diff)
			}

			if diff := types.DiffMetricFamilies(referenceGot, got, false, true); diff != "" {
				t.Errorf("parserReader missmatch with reference (-want +got):\n%s", diff)
			}
		})
	}
}

func sortLabels(mfs []*dto.MetricFamily) {
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			sort.Slice(m.Label, func(i, j int) bool { //nolint:protogetter
				return m.Label[i].GetName() < m.Label[j].GetName() //nolint:protogetter
			})
		}
	}
}

// flattenHistogramAndSummary convert histogram & summary to untype. This function is rather hackish and work only on limited
// value (mosty have a simple histogram and single summary value).
func flattenHistogramAndSummary(mfs []*dto.MetricFamily) []*dto.MetricFamily {
	// When native histogram aren't supported, flatten them
	flatMFS := make([]*dto.MetricFamily, 0, len(mfs))

	for _, mf := range mfs {
		if mf.GetType().String() != dto.MetricType_HISTOGRAM.String() && mf.GetType().String() != dto.MetricType_SUMMARY.String() {
			flatMFS = append(flatMFS, mf)

			continue
		}

		metric := mf.GetMetric()[0]

		if mf.GetType().String() == dto.MetricType_HISTOGRAM.String() {
			flatMFS = append(flatMFS, &dto.MetricFamily{
				Name: new(mf.GetName() + "_sum"),
				Help: nil,
				Type: dto.MetricType_UNTYPED.Enum(),
				Metric: []*dto.Metric{
					{
						Label: metric.GetLabel(),
						Untyped: &dto.Untyped{
							Value: new(metric.GetHistogram().GetSampleSum()),
						},
					},
				},
			})
			flatMFS = append(flatMFS, &dto.MetricFamily{
				Name: new(mf.GetName() + "_count"),
				Help: nil,
				Type: dto.MetricType_UNTYPED.Enum(),
				Metric: []*dto.Metric{
					{
						Label: metric.GetLabel(),
						Untyped: &dto.Untyped{
							Value: new(float64(metric.GetHistogram().GetSampleCount())),
						},
					},
				},
			})

			bucketMetrics := make([]*dto.Metric, 0, len(metric.GetHistogram().GetBucket()))
			for _, b := range metric.GetHistogram().GetBucket() {
				bucketMetrics = append(bucketMetrics, &dto.Metric{
					Label: append(
						metric.GetLabel(),
						&dto.LabelPair{
							Name:  new("le"),
							Value: new(formatFloat(b.GetUpperBound())),
						},
					),
					Untyped: &dto.Untyped{
						Value: new(float64(b.GetCumulativeCount())),
					},
				})
			}

			flatMFS = append(flatMFS, &dto.MetricFamily{
				Name:   new(mf.GetName() + "_bucket"),
				Help:   nil,
				Type:   dto.MetricType_UNTYPED.Enum(),
				Metric: bucketMetrics,
			})
		}

		if mf.GetType().String() == dto.MetricType_SUMMARY.String() {
			flatMFS = append(flatMFS, &dto.MetricFamily{
				Name: new(mf.GetName() + "_sum"),
				Help: nil,
				Type: dto.MetricType_UNTYPED.Enum(),
				Metric: []*dto.Metric{
					{
						Label: metric.GetLabel(),
						Untyped: &dto.Untyped{
							Value: new(metric.GetSummary().GetSampleSum()),
						},
					},
				},
			})
			flatMFS = append(flatMFS, &dto.MetricFamily{
				Name: new(mf.GetName() + "_count"),
				Help: nil,
				Type: dto.MetricType_UNTYPED.Enum(),
				Metric: []*dto.Metric{
					{
						Label: metric.GetLabel(),
						Untyped: &dto.Untyped{
							Value: new(float64(metric.GetSummary().GetSampleCount())),
						},
					},
				},
			})

			quantileMetrics := make([]*dto.Metric, 0, len(metric.GetSummary().GetQuantile()))
			for _, q := range metric.GetSummary().GetQuantile() {
				quantileMetrics = append(quantileMetrics, &dto.Metric{
					Label: append(
						metric.GetLabel(),
						&dto.LabelPair{
							Name:  new("quantile"),
							Value: new(fmt.Sprint(q.GetQuantile())),
						},
					),
					Untyped: &dto.Untyped{
						Value: new(q.GetValue()),
					},
				})
			}

			flatMFS = append(flatMFS, &dto.MetricFamily{
				Name: new(mf.GetName()),
				// summary quantile kept the help because the name is unchanged.
				// This test code is made to match what parser does. But we don't really care
				// about help or type, only name, labels & value matter.
				Help:   new(mf.GetHelp()),
				Type:   dto.MetricType_UNTYPED.Enum(),
				Metric: quantileMetrics,
			})
		}
	}

	sortLabels(flatMFS)

	return flatMFS
}

func formatFloat(f float64) string {
	res := strconv.FormatFloat(f, 'f', -1, 64)
	if math.Round(f) != f || math.IsInf(f, 1) || math.IsInf(f, -1) {
		return res
	}

	return res + ".0"
}

func Benchmark_parserReader(b *testing.B) {
	for _, filename := range []string{"sample.txt", "large.txt"} {
		for _, useRef := range []bool{true, false} {
			name := filename

			if useRef {
				name += "-ref-impl"
			}

			b.Run(name, func(b *testing.B) {
				data, err := os.ReadFile(filepath.Join("testdata", filename))
				if err != nil {
					b.Fatal(err)
				}

				b.ResetTimer()

				for b.Loop() {
					if useRef {
						_, err = parserReaderReference(data, nil)
					} else {
						_, err = parserReader(data, nil, 0)
					}

					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func TestReadAllBodySize(t *testing.T) {
	t.Parallel()

	chunk := bytes.Repeat([]byte("# padding\n"), 1024)

	tests := []struct {
		name    string
		size    int // -1 sends without end.
		wantErr error
	}{
		{name: "at limit", size: maxBodySize},
		{name: "over limit", size: maxBodySize + 1, wantErr: errBodyTooLarge},
		{name: "endless", size: -1, wantErr: errBodyTooLarge},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for sent := 0; tt.size < 0 || sent < tt.size; {
					n := len(chunk)
					if tt.size >= 0 {
						n = min(n, tt.size-sent)
					}

					if _, err := w.Write(chunk[:n]); err != nil || r.Context().Err() != nil {
						return
					}

					sent += n
				}
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), defaultGatherTimeout)
			defer cancel()

			body, err := New(u, nil).readAll(ctx)

			var readErr error
			if targetErr, ok := errors.AsType[TargetError](err); ok {
				readErr = targetErr.ReadErr
			}

			if !errors.Is(readErr, tt.wantErr) {
				t.Fatalf("readAll() error = %v, want %v", err, tt.wantErr)
			}

			if tt.wantErr == nil && len(body) != tt.size {
				t.Errorf("readAll() read %d bytes, want %d", len(body), tt.size)
			}
		})
	}
}

func TestGatherMaxSeries(t *testing.T) {
	t.Parallel()

	const maxSeries = 1000

	series := func(count int) []byte {
		var buf bytes.Buffer

		for i := range count {
			fmt.Fprintf(&buf, "a{b=\"%d\"} 1\n", i)
		}

		return buf.Bytes()
	}

	families := func(count int) []byte {
		var buf bytes.Buffer

		for i := range count {
			fmt.Fprintf(&buf, "# TYPE a%d gauge\n", i)
		}

		return buf.Bytes()
	}

	// Keeps the series whose label b is even.
	evenOnly := func(lbls labels.Labels) bool {
		b, err := strconv.Atoi(lbls.Get("b"))

		return err == nil && b%2 == 0
	}

	tests := []struct {
		name      string
		data      []byte
		maxSeries int
		filter    func(lbls labels.Labels) bool
		wantErr   error
	}{
		// One family holds every series.
		{name: "at limit", data: series(maxSeries - 1), maxSeries: maxSeries},
		{name: "over limit", data: series(maxSeries), maxSeries: maxSeries, wantErr: errTooManySeries},
		{name: "no limit", data: series(10 * maxSeries)},
		{name: "families without series", data: families(maxSeries + 1), maxSeries: maxSeries, wantErr: errTooManySeries},
		{
			name:      "filtered out series do not count",
			data:      series(2 * (maxSeries - 1)),
			maxSeries: maxSeries,
			filter:    evenOnly,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			target := NewMock(tt.data, nil)
			target.MaxSeries = tt.maxSeries

			_, err := target.GatherWithState(t.Context(), registry.GatherState{HintMetricFilter: tt.filter})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("GatherWithState() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
