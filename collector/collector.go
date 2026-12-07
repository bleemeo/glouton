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

// Package collector does the metric point gathering for all configured input every fixed time interval
package collector

import (
	"context"
	"errors"
	"maps"
	"math"
	"sync"
	"time"

	"github.com/bleemeo/glouton/crashreport"
	"github.com/bleemeo/glouton/inputs"
	"github.com/bleemeo/glouton/logger"
	"github.com/bleemeo/glouton/prometheus/registry"
	"github.com/bleemeo/glouton/types"

	"github.com/influxdata/telegraf"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/util/gate"
)

const keepMetricBecauseOfGatherErrorGraceDelay = 5 * time.Minute

var errTooManyInputs = errors.New("too many inputs in the collectors. Unable to find new slot")

// Collector implement running Gather on inputs every fixed time interval.
type Collector struct {
	acc          telegraf.Accumulator
	inputs       map[int]telegraf.Input
	currentDelay time.Duration
	updateDelayC chan any
	// stopGatherDrainTimeout is how long RemoveInput/Close wait for an input's
	// in-flight Gather to drain before giving up. When it expires, we stop waiting
	// but the input's Stop() is still called later, once the Gather completes (see
	// stopInputAsync). This bounds shutdown/removal latency without ever calling
	// Stop() while a Gather is still running. It is a var so tests can lower it.

	stopGatherDrainTimeout time.Duration
	l                      sync.Mutex
	// map inputID -> measurement -> field name -> tags key/value -> fieldCache
	fieldCaches          map[int]map[string]map[string]map[string]fieldCache
	secretInputsGate     *gate.Gate
	lastSuccessfulGather map[int]time.Time
	// gatherWG tracks in-flight Gather() calls per input, so Stop() can wait for
	// them to drain. Kept in sync with inputs (same keys, same lifetime).
	gatherWG map[int]*sync.WaitGroup
}

// New returns a Collector with default option
//
// By default, no input are added (use AddInput) and collection is done every
// 10 seconds.
func New(acc telegraf.Accumulator, secretInputsGate *gate.Gate) *Collector {
	c := &Collector{
		acc:                    acc,
		inputs:                 make(map[int]telegraf.Input),
		currentDelay:           10 * time.Second,
		updateDelayC:           make(chan any),
		stopGatherDrainTimeout: 10 * time.Second,
		fieldCaches:            make(map[int]map[string]map[string]map[string]fieldCache),
		secretInputsGate:       secretInputsGate,
		lastSuccessfulGather:   make(map[int]time.Time),
		gatherWG:               make(map[int]*sync.WaitGroup),
	}

	return c
}

// AddInput add an input to this collector and return an ID.
func (c *Collector) AddInput(input telegraf.Input, shortName string) (int, error) {
	_ = shortName

	c.l.Lock()
	defer c.l.Unlock()

	if si, ok := input.(telegraf.Initializer); ok {
		if err := si.Init(); err != nil {
			// Don't add the input if the initialization failed.
			return 0, err
		}
	}

	id := 1

	_, ok := c.inputs[id]
	for ok {
		id++
		if id == 0 {
			return 0, errTooManyInputs
		}

		_, ok = c.inputs[id]
	}

	c.inputs[id] = input
	c.gatherWG[id] = &sync.WaitGroup{}
	c.fieldCaches[id] = make(map[string]map[string]map[string]fieldCache)

	if si, ok := input.(telegraf.ServiceInput); ok {
		if err := si.Start(nil); err != nil {
			// The input never started: drop it instead of gathering it forever.
			// Some telegraf inputs panic when gathered after a failed Start()
			// (e.g. docker, whose Start() releases its client on error).
			// Stop() must not be called, since the input was never started.
			delete(c.inputs, id)
			delete(c.gatherWG, id)
			delete(c.fieldCaches, id)

			return 0, err
		}
	}

	return id, nil
}

// RemoveInput removes an input by its ID.
func (c *Collector) RemoveInput(id int) {
	c.l.Lock()

	input, ok := c.inputs[id]
	wg := c.gatherWG[id]

	delete(c.inputs, id)
	delete(c.gatherWG, id)
	delete(c.fieldCaches, id)
	delete(c.lastSuccessfulGather, id)

	c.l.Unlock()

	if !ok {
		logger.V(2).Printf("called RemoveInput with unexisting ID %d", id)

		return
	}

	// Wait (with a deadline) for the input's Gather to drain and Stop() to run.
	// If the deadline expires, Stop() is still called later by the background
	// goroutine, but we don't block the caller any longer.
	select {
	case <-stopInputAsync(input, wg):
	case <-time.After(c.stopGatherDrainTimeout):
		logger.V(2).Printf("input %d still gathering, deferring its Stop() until the gather completes", id)
	}
}

// Close stops all inputs.
func (c *Collector) Close() {
	c.l.Lock()

	oldInputs := c.inputs
	oldGatherWG := c.gatherWG
	c.inputs = make(map[int]telegraf.Input)
	c.gatherWG = make(map[int]*sync.WaitGroup)

	c.l.Unlock()

	// Start draining+stopping every input concurrently, then wait for them all
	// with a single shared deadline so shutdown stays bounded. Inputs that are
	// still gathering past the deadline are stopped later by their background
	// goroutine.
	dones := make([]<-chan struct{}, 0, len(oldInputs))
	for id, input := range oldInputs {
		dones = append(dones, stopInputAsync(input, oldGatherWG[id]))
	}

	deadline := time.After(c.stopGatherDrainTimeout)

	for _, done := range dones {
		select {
		case <-done:
		case <-deadline:
			logger.V(2).Printf("some inputs still gathering at shutdown, deferring their Stop() until the gather completes")

			return
		}
	}
}

// stopInputAsync stops a ServiceInput once its in-flight Gather() calls have
// drained. The drain-then-Stop runs in its own goroutine with no deadline, so
// Stop() is guaranteed to run only when no Gather() is in flight. This avoids a
// nil-pointer crash in some telegraf inputs (e.g. docker) whose Stop() releases
// a client still used by an in-flight Gather goroutine.
//
// It returns a channel closed once Stop() has been called (or immediately for a
// non-ServiceInput), letting the caller wait with its own deadline.
func stopInputAsync(input telegraf.Input, wg *sync.WaitGroup) <-chan struct{} {
	done := make(chan struct{})

	si, ok := input.(telegraf.ServiceInput)
	if !ok {
		close(done)

		return done
	}

	go func() {
		defer crashreport.ProcessPanic()
		defer close(done)

		if wg != nil {
			wg.Wait()
		}

		si.Stop()
	}()

	return done
}

// RunGather run one gather and send metric through the accumulator.
// It returns the errors added to the accumulator since the previous RunGather.
func (c *Collector) RunGather(ctx context.Context, t0 time.Time) error {
	c.runOnce(ctx, t0)

	if errAcc, isErrAcc := c.acc.(inputs.ErrorTakingAccumulator); isErrAcc {
		return errors.Join(errAcc.TakeErrors()...)
	}

	return nil
}

func (c *Collector) runOnce(ctx context.Context, t0 time.Time) {
	c.l.Lock()

	acc := inputs.FixedTimeAccumulator{
		Time: t0,
		Acc:  c.acc,
	}

	var wg sync.WaitGroup

	for id, input := range c.inputs {
		fieldCaches := c.fieldCaches[id]
		lastSuccess, hasSucceeded := c.lastSuccessfulGather[id]
		inputWG := c.gatherWG[id]

		wg.Add(1)
		// Track this Gather on the per-input WaitGroup so RemoveInput/Close can
		// wait for it to drain before calling the input's Stop(). The Add is done
		// under c.l, so it is ordered before any RemoveInput/Close that observes
		// this input (which also takes c.l), guaranteeing a correct drain wait.
		inputWG.Add(1)

		go func() {
			defer crashreport.ProcessPanic()
			defer wg.Done()
			defer inputWG.Done()

			secretInput, hasSecrets := input.(inputs.SecretfulInput)
			if hasSecrets && secretInput.SecretCount() > 0 {
				releaseGate, err := registry.WaitForSecrets(ctx, c.secretInputsGate, secretInput.SecretCount())
				if err != nil {
					return
				}

				defer releaseGate()
			}

			ima := &inactiveMarkerAccumulator{
				FixedTimeAccumulator: acc,
				latestValues:         make(map[string]map[string]map[string]fieldCache),
				fieldCaches:          fieldCaches,
			}

			var skipDeactivation bool

			// Errors are already logged/stored by the input.
			err := input.Gather(ima)
			if err != nil {
				if !hasSucceeded || t0.Sub(lastSuccess) < keepMetricBecauseOfGatherErrorGraceDelay {
					// Allow the input not to send metrics if it has been in error for a few minutes.
					skipDeactivation = true
				}
			}

			ima.deactivateUnseenMetrics(skipDeactivation)

			c.l.Lock()
			c.lastSuccessfulGather[id] = t0
			c.l.Unlock()
		}()
	}

	c.l.Unlock()

	wg.Wait()
}

type accCallback func(acc inputs.FixedTimeAccumulator, measurement string, fields map[string]any, tags map[string]string, t ...time.Time)

type fieldCache struct {
	annotations types.MetricAnnotations
	callback    accCallback
}

// inactiveMarkerAccumulator wraps a telegraf Accumulator while marking inactive metrics it receives as such.
type inactiveMarkerAccumulator struct {
	inputs.FixedTimeAccumulator

	latestValues map[string]map[string]map[string]fieldCache
	fieldCaches  map[string]map[string]map[string]fieldCache
	l            sync.Mutex
}

func (ima *inactiveMarkerAccumulator) deactivateUnseenMetrics(skipDeactivation bool) {
	ima.l.Lock()
	defer ima.l.Unlock()

	if !skipDeactivation {
		// Check if a metric has been seen for each measurement, field and tags "pair".
		for oldMeasurement, oldFields := range ima.fieldCaches {
			for oldField, oldTags := range oldFields {
				for oldTag, cache := range oldTags {
					if _, ok := ima.latestValues[oldMeasurement]; ok {
						if _, ok = ima.latestValues[oldMeasurement][oldField]; ok {
							if _, ok = ima.latestValues[oldMeasurement][oldField][oldTag]; ok {
								continue // This metric has been seen, everything's all right
							}
						}
					}
					// Publish the StaleNaN value to mark the metric as inactive.
					fieldsMap := map[string]any{
						// We need to convert the StaleNaN value to a float this way to avoid
						// the conversion float64(value.StaleNaN) which gives an unexpected result.
						// This would have resulted in the value not being handled as StaleNaN later.
						oldField: math.Float64frombits(value.StaleNaN),
					}
					tagsMap := types.TextToLabels(oldTag)

					if cache.callback != nil {
						cache.callback(ima.FixedTimeAccumulator, oldMeasurement, fieldsMap, tagsMap, ima.Time)
					} else {
						ima.FixedTimeAccumulator.AddFieldsWithAnnotations(oldMeasurement, fieldsMap, tagsMap, cache.annotations, ima.Time)
					}
				}
			}
		}

		// Deleting all entries to prepare for the update with the latest metrics
		for k := range ima.fieldCaches {
			delete(ima.fieldCaches, k)
		}
	}

	// Update the cache with the metrics that are existing right now;
	// we must copy the map value-by-value, because doing `ima.fieldCaches = ima.latestValues`
	// would lose the persistence of ima.fieldCaches, which is an item of the Collector.fieldCaches map.
	for measurement, fields := range ima.latestValues {
		if _, ok := ima.fieldCaches[measurement]; !ok {
			ima.fieldCaches[measurement] = make(map[string]map[string]fieldCache)
		}

		for field, tags := range fields {
			if _, ok := ima.fieldCaches[measurement][field]; !ok {
				ima.fieldCaches[measurement][field] = make(map[string]fieldCache)
			}

			maps.Copy(ima.fieldCaches[measurement][field], tags)
		}
	}

	// ima.latestValues will be dropped as the inactiveMarkerAccumulator itself will be.
} //nolint:wsl

func (ima *inactiveMarkerAccumulator) doAdd(accCb accCallback, measurement string, fields map[string]any, tags map[string]string, t []time.Time, annotations ...types.MetricAnnotations) {
	ima.l.Lock()

	// Using a closure to make the deferred call to unlock happening before the call
	// to the accumulator callback to release the lock a little bit quicker, while
	// keeping the assurance of having the lock released regardless of the behavior.
	func() {
		defer ima.l.Unlock()

		m, ok := ima.latestValues[measurement]
		if !ok {
			m = make(map[string]map[string]fieldCache)
		}

		strTags := types.LabelsToText(tags)

		for field := range fields {
			cache := fieldCache{
				callback: accCb,
			}

			if len(annotations) == 1 {
				cache.annotations = annotations[0]
			}

			if _, ok = m[field]; !ok {
				m[field] = make(map[string]fieldCache)
			}

			m[field][strTags] = cache
		}

		ima.latestValues[measurement] = m
	}()

	if accCb != nil { //nolint:gocritic
		accCb(ima.FixedTimeAccumulator, measurement, fields, tags, t...)
	} else if len(annotations) == 1 {
		ima.FixedTimeAccumulator.AddFieldsWithAnnotations(measurement, fields, tags, annotations[0], ima.Time)
	} else {
		logger.V(2).Printf("No callback or annotations given for %s / %s with fields %v", measurement, types.LabelsToText(tags), fields)
	}
}

func (ima *inactiveMarkerAccumulator) AddFields(measurement string, fields map[string]any, tags map[string]string, t ...time.Time) {
	ima.doAdd(inputs.FixedTimeAccumulator.AddFields, measurement, fields, tags, t)
}

func (ima *inactiveMarkerAccumulator) AddGauge(measurement string, fields map[string]any, tags map[string]string, t ...time.Time) {
	ima.doAdd(inputs.FixedTimeAccumulator.AddGauge, measurement, fields, tags, t)
}

func (ima *inactiveMarkerAccumulator) AddCounter(measurement string, fields map[string]any, tags map[string]string, t ...time.Time) {
	ima.doAdd(inputs.FixedTimeAccumulator.AddCounter, measurement, fields, tags, t)
}

func (ima *inactiveMarkerAccumulator) AddSummary(measurement string, fields map[string]any, tags map[string]string, t ...time.Time) {
	ima.doAdd(inputs.FixedTimeAccumulator.AddSummary, measurement, fields, tags, t)
}

func (ima *inactiveMarkerAccumulator) AddHistogram(measurement string, fields map[string]any, tags map[string]string, t ...time.Time) {
	ima.doAdd(inputs.FixedTimeAccumulator.AddHistogram, measurement, fields, tags, t)
}

func (ima *inactiveMarkerAccumulator) AddFieldsWithAnnotations(measurement string, fields map[string]any, tags map[string]string, annotations types.MetricAnnotations, t ...time.Time) {
	// When given a nil callback but annotations, doAdd() will call ima.FixedTimeAccumulator.AddFieldsWithAnnotations()
	ima.doAdd(nil, measurement, fields, tags, t, annotations)
}
