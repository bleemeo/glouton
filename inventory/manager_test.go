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

package inventory

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bleemeo/glouton/utils/gloutonexec"
)

// clockedManager is a manager on a fake clock, whose collections are counted.
type clockedManager struct {
	*Manager

	now         time.Time
	collections int
}

const testJitter = 2 * time.Minute

func newClockedManager(t *testing.T, root string) *clockedManager {
	t.Helper()

	cm := &clockedManager{now: time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)}

	m := NewManager(Options{HostRootPath: root}, nil)
	m.now = func() time.Time { return cm.now }
	m.jitter = func() time.Duration { return testJitter }
	m.dueAt = cm.now.Add(testJitter)
	m.collect = func(context.Context) (Document, error) {
		cm.collections++

		return Document{ContentHash: "sha256:" + cm.now.String()}, nil
	}

	cm.Manager = m

	return cm
}

// at advances the clock to start+offset and runs a collection when due.
func (cm *clockedManager) at(t *testing.T, start time.Time, offset time.Duration) bool {
	t.Helper()

	cm.now = start.Add(offset)

	if cm.due(cm.now) {
		cm.runCollection(t.Context())

		return true
	}

	return false
}

// collectAt runs the collection an invalidation asked for: due once its jitter has passed.
func (cm *clockedManager) collectAt(t *testing.T, start time.Time, offset time.Duration) {
	t.Helper()

	cm.at(t, start, offset)

	if !cm.at(t, start, offset+testJitter) {
		t.Fatalf("no collection at %s", offset+testJitter)
	}
}

func TestManagerCadence(t *testing.T) {
	t.Parallel()

	root := debHost(t)
	cm := newClockedManager(t, root)
	start := cm.now

	if _, ok := cm.Latest(); ok {
		t.Fatal("a document before the first collection")
	}

	// The first collection waits for its random delay.
	if cm.at(t, start, time.Minute) {
		t.Error("collected before the startup delay")
	}

	if !cm.at(t, start, testJitter) {
		t.Fatal("not collected after the startup delay")
	}

	if _, ok := cm.Latest(); !ok {
		t.Fatal("no document after a collection")
	}

	// Nothing changed: nothing to do.
	if cm.at(t, start, 3*time.Minute) {
		t.Error("collected without a change")
	}

	// A package transaction (SIGHUP) right after a collection waits for the minimum interval,
	// then for the jitter: 2 min + 10 min + 2 min.
	cm.Invalidate()

	// Run wakes up at once on an invalidation.
	if cm.at(t, start, 3*time.Minute) {
		t.Error("collected at once after an invalidation")
	}

	if cm.at(t, start, 13*time.Minute) {
		t.Error("collected before the minimum interval and the jitter")
	}

	if !cm.at(t, start, 14*time.Minute) {
		t.Error("not collected after an invalidation")
	}

	// A file changes: apt update refreshed the metadata.
	partial := filepath.Join(root, aptListsPartialDir)
	if err := os.Chtimes(partial, start.Add(time.Hour), start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	if cm.at(t, start, time.Hour) {
		t.Error("collected without the jitter")
	}

	if !cm.at(t, start, time.Hour+testJitter) {
		t.Error("not collected after a watched file changed")
	}

	// Without any change, still at least every refreshInterval after the last collection (at
	// 1h+jitter), then the jitter.
	lastCollection := time.Hour + testJitter

	if cm.at(t, start, lastCollection+refreshInterval) {
		t.Error("collected before the jitter")
	}

	if !cm.at(t, start, lastCollection+refreshInterval+testJitter) {
		t.Error("not refreshed after refreshInterval")
	}

	if cm.collections != 4 {
		t.Errorf("%d collections, want 4", cm.collections)
	}
}

func TestManagerIgnoresRPMDatabaseJournals(t *testing.T) {
	t.Parallel()

	root := rpmHost(t)
	cm := newClockedManager(t, root)
	start := cm.now
	cm.at(t, start, testJitter)

	// rpm -qa touches the SQLite journal: not a change of the packages.
	shm := filepath.Join(root, "var/lib/rpm/rpmdb.sqlite-shm")
	if err := os.WriteFile(shm, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if cm.at(t, start, time.Hour) || cm.at(t, start, 2*time.Hour) {
		t.Error("collected after a journal change")
	}

	database := filepath.Join(root, "var/lib/rpm/rpmdb.sqlite")
	if err := os.Chtimes(database, start.Add(3*time.Hour), start.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}

	cm.at(t, start, 3*time.Hour)

	if !cm.at(t, start, 3*time.Hour+testJitter) {
		t.Error("not collected after the rpm database changed")
	}
}

func TestManagerKeepsTheLastDocumentOnFailure(t *testing.T) {
	t.Parallel()

	cm := newClockedManager(t, debHost(t))
	start := cm.now
	cm.at(t, start, testJitter)

	first, _ := cm.Latest()

	cm.collect = func(context.Context) (Document, error) { return Document{}, errors.New("boom") } //nolint:err113
	cm.Invalidate()
	cm.collectAt(t, start, time.Hour)

	if got, ok := cm.Latest(); !ok || got.ContentHash != first.ContentHash {
		t.Errorf("Latest() = %v, %v, want the previous document", got.ContentHash, ok)
	}
}

func TestManagerRetriesAFailedSource(t *testing.T) {
	t.Parallel()

	cm := newClockedManager(t, debHost(t))
	start := cm.now

	// The owner packages time out: the document is sent without the new service, and the
	// collection is retried without waiting for a change, less often while it keeps failing.
	failing := true
	cm.collect = func(context.Context) (Document, error) {
		cm.collections++

		doc := Document{ContentHash: "sha256:" + cm.now.String()}
		if failing {
			doc.Collector.Errors = []CollectorError{{Source: sourceOwnerPackages, Message: "timeout"}}
			doc.RetryWanted = true
		}

		return doc, nil
	}

	first := testJitter
	if !cm.at(t, start, first) {
		t.Fatal("not collected after the startup delay")
	}

	// First retry: minInterval, then the jitter.
	if cm.at(t, start, first+minInterval) {
		t.Error("retried before the jitter")
	}

	second := first + minInterval + testJitter
	if !cm.at(t, start, second) {
		t.Fatal("not retried after a failed source")
	}

	// Second retry: twice as long.
	if cm.at(t, start, second+minInterval+testJitter) {
		t.Error("retried as soon after a second failure")
	}

	third := second + 2*minInterval + testJitter
	if !cm.at(t, start, third) {
		t.Fatal("not retried after a second failure")
	}

	// It succeeds: back to collecting on changes only.
	failing = false

	fourth := third + 4*minInterval + testJitter
	if !cm.at(t, start, fourth) {
		t.Fatal("not retried after a third failure")
	}

	if cm.at(t, start, fourth+8*minInterval+testJitter) {
		t.Error("retried after a collection that did not fail")
	}

	if cm.collections != 4 {
		t.Errorf("%d collections, want 4", cm.collections)
	}
}

func TestManagerChangeBeforeARetry(t *testing.T) {
	t.Parallel()

	cm := newClockedManager(t, debHost(t))
	start := cm.now

	// A source that fails on every collection: the retries space out to refreshInterval.
	cm.collect = func(context.Context) (Document, error) {
		cm.collections++

		return Document{ContentHash: "sha256:" + cm.now.String(), RetryWanted: true}, nil
	}

	cm.at(t, start, testJitter)

	retries := []time.Duration{minInterval, 2 * minInterval, 4 * minInterval, 8 * minInterval, 16 * minInterval}
	last := testJitter

	for _, delay := range retries {
		last += delay + testJitter
		if !cm.at(t, start, last) {
			t.Fatalf("not retried after %s", delay)
		}
	}

	// The next retry is refreshInterval away. A package transaction meanwhile is still
	// collected after minInterval and the jitter, not then.
	cm.Invalidate()

	if cm.at(t, start, last+time.Minute) {
		t.Error("collected at once after an invalidation")
	}

	// Polled every minute until then: the change does not draw a new jitter each time.
	for offset := 2 * time.Minute; offset < minInterval+testJitter; offset += time.Minute {
		if cm.at(t, start, last+offset) {
			t.Fatalf("collected %s after the invalidation, before minInterval and the jitter", offset)
		}
	}

	if !cm.at(t, start, last+minInterval+testJitter) {
		t.Error("a change waited for the scheduled retry")
	}
}

func TestManagerDoesNotRetryWhatCannotPass(t *testing.T) {
	t.Parallel()

	cm := newClockedManager(t, debHost(t))
	start := cm.now

	// Glouton in a container: the root job's output is never there.
	cm.collect = func(context.Context) (Document, error) {
		cm.collections++

		return Document{
			ContentHash: "sha256:" + cm.now.String(),
			Collector:   Collector{Errors: []CollectorError{{Source: sourcePrivileged, Message: "not run"}}},
		}, nil
	}

	cm.at(t, start, testJitter)

	for offset := time.Hour; offset < refreshInterval; offset += time.Hour {
		cm.at(t, start, offset)
	}

	if cm.collections != 1 {
		t.Errorf("%d collections, want 1", cm.collections)
	}
}

func TestRetryable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		source string
		err    error
		want   bool
	}{
		{sourceOwnerPackages, gloutonexec.ErrTimeout, true},
		{"apt-get", errors.New("exit status 100"), true},                                 //nolint:err113
		{sourceContainerImages, errors.New("Cannot connect to the Docker daemon"), true}, //nolint:err113
		// Glouton in a container, a command the host lacks.
		{"apt-list", gloutonexec.ErrExecutionSkipped, false},
		{"needs-restarting", exec.ErrNotFound, false},
		// More images than the document holds: every collection meets it again.
		{sourceContainerImages, fmt.Errorf("%w: more than 500 images", errPermanent), false},
		// A new output of the root job changes the signature: it brings its own collection.
		{sourcePrivileged, errors.New("output older than 3h"), false}, //nolint:err113
		{"pro-status", errors.New("exit status 1"), false},            //nolint:err113
	}

	for _, tc := range cases {
		if got := retryable(tc.source, tc.err); got != tc.want {
			t.Errorf("retryable(%s, %v) = %v, want %v", tc.source, tc.err, got, tc.want)
		}
	}
}

func TestManagerKeepsTheDocumentThatToldThePendingUpdates(t *testing.T) {
	t.Parallel()

	cm := newClockedManager(t, debHost(t))
	start := cm.now

	// The first document may be one without the pending updates: the host never knew them.
	unknown := func(context.Context) (Document, error) {
		return Document{ContentHash: "sha256:unknown " + cm.now.String(), PendingUnknown: true}, nil
	}
	complete := cm.collect

	cm.collect = unknown
	cm.at(t, start, testJitter)

	if got, ok := cm.Latest(); !ok || !got.PendingUnknown {
		t.Fatalf("Latest() = %+v, %v, want the first document", got, ok)
	}

	// Another one replaces it, and so does one that tells the updates.
	cm.Invalidate()
	cm.collectAt(t, start, time.Hour)

	second, _ := cm.Latest()
	if !second.PendingUnknown || second.ContentHash == "sha256:unknown "+start.Add(testJitter).String() {
		t.Errorf("Latest() = %+v, want the second document", second)
	}

	cm.collect = complete
	cm.Invalidate()
	cm.collectAt(t, start, 2*time.Hour)

	told, _ := cm.Latest()
	if told.PendingUnknown {
		t.Fatal("the document telling the pending updates did not replace the one that could not")
	}

	// The host lost its cache: the document that told the updates is kept.
	cm.collect = unknown
	cm.Invalidate()
	cm.collectAt(t, start, 3*time.Hour)

	if got, _ := cm.Latest(); got.ContentHash != told.ContentHash {
		t.Errorf("Latest() = %+v, want the document that told the pending updates", got)
	}
}

func TestManagerRunStopsWithItsContext(t *testing.T) {
	t.Parallel()

	m := NewManager(Options{HostRootPath: t.TempDir()}, func() (bool, bool) { return true, true })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)

	go func() { done <- m.Run(ctx) }()

	m.Invalidate()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run() = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestManagerWaitsForTheAccount(t *testing.T) {
	t.Parallel()

	cm := newClockedManager(t, debHost(t))
	start := cm.now
	allowed := false
	cm.allowed = func() (bool, bool) { return allowed, true }

	if cm.at(t, start, time.Hour) {
		t.Error("collected for an account without the feature")
	}

	allowed = true

	if !cm.at(t, start, time.Hour+time.Minute) {
		t.Error("the collection due is not run once the account allows it")
	}
}

// TestManagerKeepsThePrivilegedFilesWhileTheAccountIsUnknown checks that the root job's request
// and output are removed only once the account is known not to allow the inventory.
func TestManagerKeepsThePrivilegedFilesWhileTheAccountIsUnknown(t *testing.T) {
	t.Parallel()

	cm := newClockedManager(t, debHost(t))
	cm.options.PrivilegedDirectory = t.TempDir()
	start := cm.now

	request := filepath.Join(cm.options.PrivilegedDirectory, PrivilegedRequestFile)
	output := filepath.Join(cm.options.PrivilegedDirectory, PrivilegedOutputFile)

	for _, name := range []string{request, output} {
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	allowed, known := false, false
	cm.allowed = func() (bool, bool) { return allowed, known }

	if cm.at(t, start, time.Hour) {
		t.Error("collected before the account's configuration is known")
	}

	for _, name := range []string{request, output} {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("%s went while the account is unknown: %v", name, err)
		}
	}

	known = true

	cm.at(t, start, time.Hour+time.Minute)

	for _, name := range []string{request, output} {
		if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there for an account without the feature: %v", name, err)
		}
	}
}

// TestManagerWithdrawsTheRequestForAnAccountUnknownTooLong checks that an account whose
// configuration stays unknown (the agent deleted) does not keep the root job running for ever,
// reloads included: each makes a new manager.
func TestManagerWithdrawsTheRequestForAnAccountUnknownTooLong(t *testing.T) {
	t.Parallel()

	root := debHost(t)
	privilegedDirectory := t.TempDir()
	request := filepath.Join(privilegedDirectory, PrivilegedRequestFile)

	newManager := func() *clockedManager {
		cm := newClockedManager(t, root)
		cm.options.PrivilegedDirectory = privilegedDirectory

		return cm
	}

	// Last confirmed by an account that allowed the inventory.
	cm := newManager()
	start := cm.now
	cm.allowed = func() (bool, bool) { return true, true }

	if err := os.WriteFile(request, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cm.at(t, start, time.Minute)

	if info, err := os.Stat(request); err != nil || !info.ModTime().Equal(start.Add(time.Minute)) {
		t.Fatalf("the request's date is not renewed: %v %v", info, err)
	}

	// Then unknown, across a reload.
	for _, offset := range []time.Duration{2 * time.Minute, 2 * time.Hour} {
		cm = newManager()
		cm.allowed = func() (bool, bool) { return false, false }
		cm.at(t, start, offset)
	}

	cm.at(t, start, time.Minute+unknownAccountMaxAge)

	if _, err := os.Stat(request); err != nil {
		t.Fatalf("the request went before the limit: %v", err)
	}

	cm.at(t, start, unknownAccountMaxAge+2*time.Minute)

	if _, err := os.Stat(request); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the request is still there: %v", err)
	}
}

func TestEncode(t *testing.T) {
	t.Parallel()

	doc := exampleDocument()

	body, err := Encode(doc)
	if err != nil {
		t.Fatal(err)
	}

	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	var decoded Document

	if err := json.NewDecoder(reader).Decode(&decoded); err != nil {
		t.Fatal(err)
	}

	if decoded.Packages[0].Name != doc.Packages[0].Name || !decoded.GeneratedAt.Equal(doc.GeneratedAt) {
		t.Errorf("decoded %+v", decoded)
	}
}

func TestInvalidateDuringACollection(t *testing.T) {
	t.Parallel()

	cm := newClockedManager(t, t.TempDir())
	start := cm.now

	// The package manager's hook sends a SIGHUP while the collection runs.
	collect := cm.collect
	cm.collect = func(ctx context.Context) (Document, error) {
		cm.Invalidate()

		return collect(ctx)
	}

	if !cm.at(t, start, testJitter) {
		t.Fatal("the first collection did not run")
	}

	cm.collect = collect

	// Scheduled at the next poll, collected at the minimal interval rather than after the
	// refresh interval.
	if cm.at(t, start, testJitter+pollInterval) {
		t.Fatal("collected again before the minimal interval")
	}

	if !cm.at(t, start, testJitter+minInterval+testJitter) {
		t.Error("the invalidation during the collection was lost")
	}
}

func TestCollectOptionsPreviousServices(t *testing.T) {
	t.Parallel()

	m := NewManager(Options{}, nil)

	if got := m.collectOptions().previousServices; got != nil {
		t.Errorf("before the first document: previous services = %+v", got)
	}

	services := []Service{{Name: "nginx", ExePath: "/usr/sbin/nginx", Package: new("nginx")}}
	m.latest = &Document{Services: services}

	if got := m.collectOptions().previousServices; len(got) != 1 || got[0].Name != "nginx" {
		t.Errorf("previous services = %+v, want the last document's", got)
	}
}
