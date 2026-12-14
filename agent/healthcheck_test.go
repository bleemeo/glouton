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
	"errors"
	"testing"
	"time"

	"github.com/bleemeo/glouton/task"
)

func TestHealthCheckStuckMessage(t *testing.T) {
	got := healthCheckStuckMessage("gatherer registry")
	want := `Glouton seems unhealthy (health check is no longer running, stuck in step "gatherer registry"), killing myself`

	if got != want {
		t.Errorf("healthCheckStuckMessage() = %q, want %q", got, want)
	}
}

func TestCurrentHealthCheckStepBeforeInit(t *testing.T) {
	a := &agent{}

	name, since := a.currentHealthCheckStep()
	if name != "" || !since.IsZero() {
		t.Errorf("currentHealthCheckStep() = %q, %v, want an empty step", name, since)
	}
}

// TestRunHealthCheckBlocked checks that the step of a health check blocked on
// the agent lock is visible without taking that lock.
func TestRunHealthCheckBlocked(t *testing.T) {
	a := &agent{taskIDs: map[string]int{}}

	a.setHealthCheckStep(healthCheckStepWaiting)

	start := time.Now()

	a.l.Lock()

	done := make(chan struct{})

	go func() {
		defer close(done)

		a.runHealthCheck(t.Context())
	}()

	deadline := time.Now().Add(5 * time.Second)

	for {
		name, since := a.currentHealthCheckStep()
		if name == "mandatory tasks" {
			if since.Before(start) {
				t.Errorf("step started at %v, before the health check (%v)", since, start)
			}

			break
		}

		if time.Now().After(deadline) {
			a.l.Unlock()
			t.Fatalf("step = %q, want %q", name, "mandatory tasks")
		}

		time.Sleep(10 * time.Millisecond)
	}

	select {
	case <-done:
		t.Fatal("runHealthCheck returned while the agent lock is held")
	case <-time.After(100 * time.Millisecond):
	}

	if !a.lastHealthCheck.IsZero() {
		t.Errorf("lastHealthCheck = %v, want unset while the health check is blocked", a.lastHealthCheck)
	}

	a.l.Unlock()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runHealthCheck didn't return after the agent lock was released")
	}

	if name, _ := a.currentHealthCheckStep(); name != healthCheckStepWaiting {
		t.Errorf("step = %q, want %q", name, healthCheckStepWaiting)
	}

	a.l.Lock()
	lastHealthCheck := a.lastHealthCheck
	a.l.Unlock()

	if lastHealthCheck.Before(start) {
		t.Errorf("lastHealthCheck = %v, want after %v", lastHealthCheck, start)
	}
}

var errTaskFailed = errors.New("task failed")

// TestRunHealthCheckMandatoryTaskCrashed checks that the agent stops with an
// error when a mandatory task crashed.
func TestRunHealthCheckMandatoryTaskCrashed(t *testing.T) {
	registry := task.NewRegistry(t.Context())
	defer registry.Close()

	id, err := registry.AddTask(func(context.Context) error { return errTaskFailed }, "connector")
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)

	for {
		if running, _ := registry.IsRunning(id); !running {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("task is still running")
		}

		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	a := &agent{
		taskRegistry: registry,
		taskIDs:      map[string]int{"Bleemeo SAAS connector": id},
		cancel:       cancel,
	}

	a.runHealthCheck(ctx)

	if ctx.Err() == nil {
		t.Error("the agent wasn't stopped")
	}

	if !errors.Is(a.stopErr, errMandatoryTaskCrashed) || !errors.Is(a.stopErr, errTaskFailed) {
		t.Errorf("stopErr = %v, want %v wrapping %v", a.stopErr, errMandatoryTaskCrashed, errTaskFailed)
	}
}
