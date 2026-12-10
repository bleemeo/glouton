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
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bleemeo/glouton/crashreport"
	"github.com/bleemeo/glouton/logger"
	"github.com/bleemeo/glouton/types"
)

// Cadence of the collection (contract §3 and §6).
const (
	// pollInterval is how often the watched files are checked for a change: a stat each.
	pollInterval = time.Minute
	// minInterval is the least time between two collections triggered by changes: a package
	// transaction often comes in several hooks, and unattended-upgrades runs several.
	minInterval = 10 * time.Minute
	// maxJitter is the most a collection is delayed past its due time, so that the hosts of a
	// fleet updated by the same morning run, or restarted by the same upgrade, spread their
	// sends.
	maxJitter = 5 * time.Minute
	// refreshInterval is the longest a document goes without a collection: what no watched file
	// tells (a reboot, a package dnf now marks extra) still gets in.
	refreshInterval = 6 * time.Hour
	// unknownAccountMaxAge is how long the root job's request is kept while the account's
	// configuration is unknown: past it, the account may well be gone (the agent deleted), and
	// the job would run for nobody.
	unknownAccountMaxAge = 3 * time.Hour
)

// errPendingNowUnknown is why a collection that succeeded did not replace the last document.
var errPendingNowUnknown = errors.New("the pending updates are no longer known (dnf has no cache), the previous document is kept")

// Manager collects the inventory when the host's packages change, and keeps the last document
// for the Bleemeo connector to send.
type Manager struct {
	options Options
	now     func() time.Time
	jitter  func() time.Duration
	collect func(ctx context.Context) (Document, error)
	// allowed tells whether the inventory may be collected at all: the account has the feature.
	// known is false while the account's configuration is not known yet.
	allowed func() (allowed bool, known bool)

	wake chan struct{}

	l             sync.Mutex
	latest        *Document
	latestBody    []byte
	lastError     error
	lastCollectAt time.Time
	lastSignature string
	// dueAt is when the next collection runs; zero when none is due.
	dueAt time.Time
	// retryDelay is the wait before the next attempt after a collection that failed, whole or
	// in part; zero after one that did not.
	retryDelay time.Duration
	// dueForChange tells that dueAt already accounts for a change since the last collection:
	// the change is seen again at each poll until then, and must not draw a new jitter.
	dueForChange bool
	// invalidated is set by Invalidate until the next collection.
	invalidated bool
}

// NewManager returns a manager, whose first collection is due after a random delay. Nothing is
// collected while allowed returns false: the commands are not run for an account without the
// feature, nor before the account's configuration is known. A nil allowed allows it.
func NewManager(options Options, allowed func() (allowed bool, known bool)) *Manager {
	m := &Manager{
		options: options,
		allowed: allowed,
		now:     time.Now,
		jitter:  func() time.Duration { return rand.N(maxJitter) }, //nolint:gosec // Spreading, not security.
		wake:    make(chan struct{}, 1),
	}
	m.collect = func(ctx context.Context) (Document, error) { return Collect(ctx, m.collectOptions()) }
	m.dueAt = m.now().Add(m.jitter())

	return m
}

// collectOptions are the options of the next collection, with the services of the last
// document.
func (m *Manager) collectOptions() Options {
	options := m.options

	m.l.Lock()
	if m.latest != nil {
		options.previousServices = m.latest.Services
	}
	m.l.Unlock()

	return options
}

// Invalidate tells the manager the packages may have changed: the package manager's hook sends
// Glouton a SIGHUP after each transaction.
func (m *Manager) Invalidate() {
	m.l.Lock()
	m.invalidated = true
	m.l.Unlock()

	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// LatestEncoded returns the last document collected and its body as sent: JSON, gzip-compressed.
func (m *Manager) LatestEncoded() (Document, []byte, bool) {
	m.l.Lock()
	defer m.l.Unlock()

	if m.latest == nil {
		return Document{}, nil, false
	}

	return *m.latest, m.latestBody, true
}

// Latest returns the last document collected, false before the first one.
func (m *Manager) Latest() (Document, bool) {
	m.l.Lock()
	defer m.l.Unlock()

	if m.latest == nil {
		return Document{}, false
	}

	return *m.latest, true
}

// Run collects the inventory whenever it is due, until ctx is done.
func (m *Manager) Run(ctx context.Context) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for ctx.Err() == nil {
		if m.due(m.now()) {
			m.runCollection(ctx)
		}

		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-m.wake:
		}
	}

	return nil
}

// due tells whether a collection must run now, and schedules the next one when the watched
// files changed or the manager was invalidated.
func (m *Manager) due(now time.Time) bool {
	allowed, known := true, true
	if m.allowed != nil {
		allowed, known = m.allowed()
	}

	// While the account's configuration is unknown, as on a first start or a new registration,
	// the request and the output are left as they are: removing them would lose the output of
	// the job's last run until its next one. Not for ever though: the request's date, renewed
	// while the account allows the inventory, tells since when it is unconfirmed, across
	// reloads and restarts.
	if !m.options.InContainer {
		if known {
			requestPrivileged(m.options.PrivilegedDirectory, allowed, now)
		} else {
			withdrawUnconfirmedPrivileged(m.options.PrivilegedDirectory, now, unknownAccountMaxAge)
		}
	}

	allowed = allowed && known

	// What is due stays due until the account allows the collection.
	if !allowed {
		return false
	}

	signature := m.signature()

	m.l.Lock()
	defer m.l.Unlock()

	changed := m.invalidated || (m.lastSignature != "" && signature != m.lastSignature)

	switch {
	case changed && !m.dueForChange:
		// A change is collected after minInterval, sooner than a retry scheduled later: a
		// source that keeps failing must not hold back a package installed meanwhile.
		due := later(now, m.lastCollectAt.Add(minInterval)).Add(m.jitter())
		if m.dueAt.IsZero() || due.Before(m.dueAt) {
			m.dueAt = due
		}

		m.dueForChange = true
	case !m.dueAt.IsZero():
		// Already scheduled.
	case now.Sub(m.lastCollectAt) >= refreshInterval:
		m.dueAt = now.Add(m.jitter())
	}

	return !m.dueAt.IsZero() && !now.Before(m.dueAt)
}

func (m *Manager) runCollection(ctx context.Context) {
	defer crashreport.ProcessPanic()

	// Read before collecting: a change during the collection triggers another one.
	signature := m.signature()

	// Cleared before collecting too: an Invalidate during the collection triggers another one.
	m.l.Lock()
	m.invalidated = false
	m.l.Unlock()

	doc, err := m.collect(ctx)

	var body []byte

	if err == nil {
		body, err = Encode(doc)
	}

	m.l.Lock()
	defer m.l.Unlock()

	m.lastCollectAt = m.now()
	m.lastSignature = signature
	m.dueAt = time.Time{}
	m.dueForChange = false
	m.lastError = err

	// A failed source leaves out what it should have told, such as a new service whose owner
	// the package database could not be asked for: retry it rather than wait for the next
	// change or refresh, less often while it keeps failing. Only a failure that may pass: not
	// Glouton in a container, a command the host lacks, nor what the root job's output tells.
	if err != nil || doc.RetryWanted {
		m.retryDelay = min(max(2*m.retryDelay, minInterval), refreshInterval)
		m.dueAt = m.lastCollectAt.Add(m.retryDelay).Add(m.jitter())
	} else {
		m.retryDelay = 0
	}

	if err != nil {
		logger.V(1).Printf("Unable to collect the software inventory: %v", err)

		return
	}

	// The host lost what it knew of its pending updates (dnf's cache was cleaned): the
	// document that told them is kept, as after a failed collection.
	if doc.PendingUnknown && m.latest != nil && !m.latest.PendingUnknown {
		m.lastError = errPendingNowUnknown

		logger.V(1).Printf("Software inventory: %v", errPendingNowUnknown)

		return
	}

	m.latest = &doc
	m.latestBody = body
}

// Encode returns the document as sent: JSON, gzip-compressed (the contract makes it mandatory).
func Encode(doc Document) ([]byte, error) {
	var buffer bytes.Buffer

	writer := gzip.NewWriter(&buffer)

	if err := json.NewEncoder(writer).Encode(doc); err != nil {
		return nil, fmt.Errorf("encode the inventory: %w", err)
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("compress the inventory: %w", err)
	}

	return buffer.Bytes(), nil
}

// signature sums up the files whose change means the inventory may have: the package
// databases, the package manager's metadata and locks, the reboot flag (a stat each), what the
// root job collected, the discovered services where the packages owning them can be told, and
// the images the containers use.
func (m *Manager) signature() string {
	c := &collector{options: m.options}

	var parts []string

	// The rpm database files only: the lock and journal files next to them (__db.*, -shm, -wal)
	// change on every read, ours included.
	patterns := slices.Concat([]string{
		dpkgStatusPath,
		aptExtendedStates,
		aptListsDir + "/*Release",
		aptUpdateStamp,
		aptListsPartialDir,
		"etc/dnf/plugins/versionlock.list",
		"etc/dnf/versionlock.toml",
		"run/reboot-required",
		"var/run/reboot-required",
	}, dnfCacheMetadata, rpmDatabases)

	for _, pattern := range patterns {
		matches, _ := filepath.Glob(c.hostPath(pattern))
		for _, match := range matches {
			if info, err := os.Stat(match); err == nil {
				parts = append(parts, fmt.Sprintf("%s:%d:%d", match, info.Size(), info.ModTime().UnixNano()))
			}
		}
	}

	if !m.options.InContainer {
		if part := privilegedSignature(m.options.PrivilegedDirectory, m.now()); part != "" {
			parts = append(parts, part)
		}
	}

	// Where no owner can be told, a service changes nothing in the document.
	if m.options.Services != nil && c.ownersKnowable() {
		resolve := func(path string) string { return c.resolveExecutable(path).resolved }

		if part := servicesSignature(m.options.Services(), resolve); part != "" {
			parts = append(parts, part)
		}
	}

	if part := imagesSignature(context.Background(), m.options.Containers); part != "" {
		parts = append(parts, part)
	}

	return strings.Join(parts, "\n")
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}

	return b
}

// DiagnosticArchive writes the last document and when it was collected.
func (m *Manager) DiagnosticArchive(_ context.Context, archive types.ArchiveWriter) error {
	file, err := archive.Create("inventory.json")
	if err != nil {
		return err
	}

	m.l.Lock()
	defer m.l.Unlock()

	obj := struct {
		LastCollectAt time.Time `json:"last_collect_at"`
		NextDueAt     time.Time `json:"next_due_at"`
		LastError     string    `json:"last_error,omitempty"`
		Document      *Document `json:"document"`
	}{
		LastCollectAt: m.lastCollectAt,
		NextDueAt:     m.dueAt,
		Document:      m.latest,
	}

	if m.lastError != nil {
		obj.LastError = m.lastError.Error()
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")

	return enc.Encode(obj)
}
