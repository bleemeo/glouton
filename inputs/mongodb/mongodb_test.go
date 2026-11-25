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

package mongodb

import (
	"testing"
	"time"

	"github.com/bleemeo/glouton/inputs/internal"
)

// gatherFields runs a gather of fields in the "mongodb" measurement, and returns the fields sent.
func gatherFields(
	acc *internal.Accumulator,
	store *internal.StoreAccumulator,
	at time.Time,
	fields map[string]any,
) map[string]float64 {
	store.Measurement = nil

	acc.PrepareGather()
	acc.AddFields("mongodb", fields, nil, at)

	got := map[string]float64{}

	for _, m := range store.Measurement {
		for field, value := range m.Fields {
			if v, ok := value.(float64); ok {
				got[field] = v
			}
		}
	}

	return got
}

// TestNetworkBytes checks net_in_bytes and net_out_bytes are the rates of net_in_bytes_count and
// net_out_bytes_count, whatever Telegraf's net_in_bytes and net_out_bytes.
func TestNetworkBytes(t *testing.T) {
	store := &internal.StoreAccumulator{}
	acc := newAccumulator()
	acc.Accumulator = store

	// Samples a few milliseconds after multiples of 10 s, when the registry runs the gathers.
	start := time.Date(2026, 11, 17, 14, 7, 10, 0, time.UTC)
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	// rateIn and rateOut are Telegraf's net_in_bytes and net_out_bytes, which differ from the
	// counters' rates.
	gathers := []struct {
		at                time.Time
		rateIn, countIn   int64
		rateOut, countOut int64
		// want is the rate of the counters, absent when there is none.
		wantIn, wantOut float64
		wantNone        bool
	}{
		{at: start.Add(ms(7)), rateIn: 11462, countIn: 1_000_000, rateOut: 2000, countOut: 500_000, wantNone: true},
		{
			at: start.Add(10*time.Second + ms(3)), rateIn: 12735, countIn: 1_114_600,
			rateOut: 2222, countOut: 520_000, wantIn: 11460, wantOut: 2000,
		},
		{
			at: start.Add(20*time.Second + ms(4)), rateIn: 22377, countIn: 1_338_400,
			rateOut: 4000, countOut: 560_000, wantIn: 22380, wantOut: 4000,
		},
		// The counters start over, as when mongod restarts: no rate.
		{at: start.Add(30*time.Second + ms(5)), rateIn: 1000, countIn: 10_000, rateOut: 100, countOut: 1_000, wantNone: true},
	}

	for i, gather := range gathers {
		got := gatherFields(&acc, store, gather.at, map[string]any{
			"open_connections":    int64(12),
			"net_in_bytes":        gather.rateIn,
			"net_in_bytes_count":  gather.countIn,
			"net_out_bytes":       gather.rateOut,
			"net_out_bytes_count": gather.countOut,
		})

		if got["open_connections"] != 12 {
			t.Errorf("gather %d: open_connections = %v, want 12", i, got["open_connections"])
		}

		for _, name := range []string{"net_in_bytes_count", "net_out_bytes_count"} {
			if _, ok := got[name]; ok {
				t.Errorf("gather %d: %s is sent, want only its rate", i, name)
			}
		}

		for name, want := range map[string]float64{"net_in_bytes": gather.wantIn, "net_out_bytes": gather.wantOut} {
			value, ok := got[name]

			switch {
			case gather.wantNone && ok:
				t.Errorf("gather %d: %s = %v, want none", i, name, value)
			case !gather.wantNone && !ok:
				t.Errorf("gather %d: %s missing, want %v", i, name, want)
			case !gather.wantNone && value != want:
				t.Errorf("gather %d: %s = %v, want %v", i, name, value, want)
			}
		}
	}
}

// TestQueries checks queries is the rate of Telegraf's queries counter, whatever queries_per_sec.
func TestQueries(t *testing.T) {
	store := &internal.StoreAccumulator{}
	acc := newAccumulator()
	acc.Accumulator = store

	// Samples a few milliseconds after multiples of 10 s, when the registry runs the gathers.
	start := time.Date(2026, 11, 17, 14, 7, 10, 0, time.UTC)
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	gathers := []struct {
		at      time.Time
		perSec  int64
		counter int64
		// want is the counter's rate, absent when there is none.
		want     float64
		wantNone bool
	}{
		{at: start.Add(ms(7)), perSec: 0, counter: 1000, wantNone: true},
		{at: start.Add(10*time.Second + ms(3)), perSec: 0, counter: 1009, want: 0.9},
		{at: start.Add(20*time.Second + ms(4)), perSec: 22, counter: 1209, want: 20},
		// The counter starts over, as when mongod restarts: no rate.
		{at: start.Add(30*time.Second + ms(5)), perSec: 1, counter: 12, wantNone: true},
	}

	for i, gather := range gathers {
		got := gatherFields(&acc, store, gather.at, map[string]any{
			"queries":         gather.counter,
			"queries_per_sec": gather.perSec,
		})

		if value, ok := got["queries_per_sec"]; ok {
			t.Errorf("gather %d: queries_per_sec = %v is sent, want only queries", i, value)
		}

		value, ok := got["queries"]

		switch {
		case gather.wantNone && ok:
			t.Errorf("gather %d: queries = %v, want none", i, value)
		case !gather.wantNone && !ok:
			t.Errorf("gather %d: queries missing, want %v", i, gather.want)
		case !gather.wantNone && value != gather.want:
			t.Errorf("gather %d: queries = %v, want %v", i, value, gather.want)
		}
	}
}
