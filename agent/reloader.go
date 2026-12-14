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
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/bleemeo/glouton/bleemeo"
	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	"github.com/bleemeo/glouton/config"
	"github.com/bleemeo/glouton/crashreport"
	"github.com/bleemeo/glouton/debouncer"
	"github.com/bleemeo/glouton/logger"
	"github.com/bleemeo/glouton/mqtt/client"
	"github.com/bleemeo/glouton/store/tsdb"
	"github.com/bleemeo/glouton/types"

	"github.com/fsnotify/fsnotify"
)

const (
	reloadDebouncerDelay  = 5 * time.Second
	reloadDebouncerPeriod = 30 * time.Second
)

var (
	errWatcherDisabled = errors.New("reload disabled")
	errStartupFailed   = errors.New("unable to start Glouton")
	// errMandatoryTaskCrashed is returned when the agent stopped because a mandatory task crashed.
	errMandatoryTaskCrashed = errors.New("mandatory task crashed")
)

// ReloadState is used to keep some components alive during reloads.
type ReloadState interface {
	Bleemeo() bleemeoTypes.BleemeoReloadState
	MQTT() types.MQTTReloadState
	LocalStore() *tsdb.Store
	SetLocalStore(store *tsdb.Store)
	DiagnosticArchive(ctx context.Context, archive types.ArchiveWriter) error
	WatcherError() error
	ReloadError() error
	Close()
}

type reloadState struct {
	bleemeo    bleemeoTypes.BleemeoReloadState
	mqtt       types.MQTTReloadState
	localStore *tsdb.Store

	l             sync.Mutex
	watcherError  error
	reloadError   error
	reloadCounter int
	lastReload    time.Time
}

func (rs *reloadState) Bleemeo() bleemeoTypes.BleemeoReloadState {
	return rs.bleemeo
}

// MQTT returns the MQTT reload state used by the client with the open source MQTT mode.
// Note that this is not the reload state used by the Bleemeo MQTT client as it includes its
// own so both MQTT modes can be used at the same time.
func (rs *reloadState) MQTT() types.MQTTReloadState {
	return rs.mqtt
}

func (rs *reloadState) DiagnosticArchive(_ context.Context, archive types.ArchiveWriter) error {
	file, err := archive.Create("reload-state.txt")
	if err != nil {
		return err
	}

	switch err = rs.WatcherError(); {
	case err == nil:
		fmt.Fprintln(file, "The file watcher is running, Glouton will be reloaded on config changes.")
	case errors.Is(err, errWatcherDisabled):
		fmt.Fprintln(file, "Reloading is disabled.")
	default:
		fmt.Fprintf(file, "An error occurred with the file watcher: %v\n", err)
	}

	if err := rs.ReloadError(); err != nil {
		fmt.Fprintf(file, "The last reload failed: %v\n", err)
	}

	if count := rs.reloadCount(); count == 0 {
		fmt.Fprintln(file, "The agent has never been reloaded.")
	} else {
		fmt.Fprintf(file, "The agent has been reloaded %v times.\n", count)
	}

	if lastReload := rs.lastReloadDate(); !lastReload.IsZero() {
		fmt.Fprintf(file, "The last reload was done on %v.\n", lastReload)
	}

	return nil
}

func (rs *reloadState) WatcherError() error {
	rs.l.Lock()
	err := rs.watcherError
	rs.l.Unlock()

	return err
}

func (rs *reloadState) setWatcherError(err error) {
	rs.l.Lock()
	defer rs.l.Unlock()

	rs.watcherError = err
}

// ReloadError returns the error of the last reload attempt, or nil when the
// last one succeeded. It is reported as a config warning by the running agent,
// which still uses the previous configuration.
func (rs *reloadState) ReloadError() error {
	rs.l.Lock()
	defer rs.l.Unlock()

	return rs.reloadError
}

func (rs *reloadState) setReloadError(err error) {
	rs.l.Lock()
	defer rs.l.Unlock()

	rs.reloadError = err
}

func (rs *reloadState) reloadCount() int {
	rs.l.Lock()
	count := rs.reloadCounter
	rs.l.Unlock()

	return count
}

func (rs *reloadState) incrementReloadCount() {
	rs.l.Lock()
	defer rs.l.Unlock()

	rs.reloadCounter++
}

func (rs *reloadState) lastReloadDate() time.Time {
	rs.l.Lock()
	lastReload := rs.lastReload
	rs.l.Unlock()

	return lastReload
}

func (rs *reloadState) setLastReloadDate(lastReload time.Time) {
	rs.l.Lock()
	defer rs.l.Unlock()

	rs.lastReload = lastReload
}

func (rs *reloadState) LocalStore() *tsdb.Store {
	rs.l.Lock()
	defer rs.l.Unlock()

	return rs.localStore
}

func (rs *reloadState) SetLocalStore(s *tsdb.Store) {
	rs.l.Lock()
	defer rs.l.Unlock()

	rs.localStore = s
}

func (rs *reloadState) Close() {
	rs.bleemeo.Close()
	rs.mqtt.Close()

	rs.l.Lock()
	store := rs.localStore
	rs.localStore = nil
	rs.l.Unlock()

	if store != nil {
		if err := store.Close(); err != nil {
			logger.V(1).Printf("local TSDB close: %v", err)
		}
	}
}

type agentReloader struct {
	watcher             *fsnotify.Watcher
	configFilesFromFlag []string
	reloadState         *reloadState

	l              sync.Mutex
	agentIsRunning bool
	// agentErr is the error returned by the last agent run.
	agentErr error
}

// StartReloadManager starts the agent with a config file watcher, the agent is
// reloaded when a change is detected and the config is valid.
func StartReloadManager(configFilesFromFlag []string, reloadDisabled bool) error {
	var (
		watcher *fsnotify.Watcher
		err     error
	)

	if !reloadDisabled {
		watcher, err = fsnotify.NewWatcher()
	} else {
		err = errWatcherDisabled
	}

	a := agentReloader{
		watcher:             watcher,
		agentIsRunning:      false,
		configFilesFromFlag: configFilesFromFlag,
		reloadState: &reloadState{
			bleemeo: bleemeo.NewReloadState(),
			mqtt:    client.NewReloadState(),
		},
	}

	if err == nil && !reloadDisabled {
		defer watcher.Close()
	} else if err != nil {
		a.reloadState.setWatcherError(err)
	}

	logger.SetLevel(0) // limit the verbosity until we load the level from the config

	return a.run()
}

func (a *agentReloader) run() error {
	// The sighup handler needs to be set up very early to catch the SIGHUP signal
	// received from apt post-update hook.
	sighupChan := make(chan os.Signal, 1)
	signal.Notify(sighupChan, syscall.SIGHUP)

	// Start watching config files.
	ctxWatcher, cancelWatcher := context.WithCancel(context.Background())
	defer cancelWatcher()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Stop Glouton when one of these signals is received.
	stopChan := make(chan os.Signal, 1)
	signal.Notify(stopChan, os.Interrupt, syscall.SIGTERM, syscall.SIGINT)

	// Start Windows service.
	initOSSpecificParts(stopChan)

	reload := make(chan struct{}, 1)
	a.watchConfig(ctxWatcher, reload)

	// Run the agent for the first time.
	reload <- struct{}{}

	firstRun := true

	// Ticker needed to quit when the agent exited for another reason than a reload.
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var (
		wg      sync.WaitGroup
		stopErr error
	)

out:
	for {
		select {
		case <-reload:
			// The configuration is loaded before stopping the running agent, so
			// that an invalid configuration leaves it running with the previous
			// one.
			loadedConfig, err := LoadConfig(a.configFilesFromFlag)
			if err != nil {
				logger.Printf("Error while loading configuration: %v", err)

				if firstRun {
					return errStartupFailed //nolint:govet
				}

				logger.Printf("Keeping the previous configuration, the agent is left running")

				// Make the failure visible to the user: the running agent
				// reports it as a config warning.
				a.reloadState.setReloadError(fmt.Errorf(
					"the configuration was modified but couldn't be loaded, Glouton kept the previous configuration: %w",
					err,
				))

				continue
			}

			a.reloadState.setReloadError(nil)

			if !firstRun {
				logger.V(0).Printf("The config files have been modified, reloading agent...")
				a.reloadState.incrementReloadCount()
				a.reloadState.setLastReloadDate(time.Now())

				cancel()
				wg.Wait()

				ctx, cancel = context.WithCancel(context.Background()) //nolint: fatcontext,govet
			}

			a.l.Lock()
			a.agentIsRunning = true
			a.l.Unlock()

			wg.Add(1)

			first := firstRun

			go func() {
				defer crashreport.ProcessPanic()
				defer wg.Done()

				a.runAgent(ctx, loadedConfig, sighupChan, first)
			}()

			firstRun = false

		case <-ticker.C:
			a.l.Lock()
			isRunning := a.agentIsRunning
			agentErr := a.agentErr
			a.l.Unlock()

			if !isRunning {
				stopErr = agentErr

				break out
			}
		case sig := <-stopChan:
			logger.Printf("Received signal %s, stopping...", sig)

			break out
		}
	}

	// Stop Glouton.
	cancel()
	wg.Wait()

	signal.Stop(sighupChan)
	close(sighupChan)
	signal.Stop(stopChan)
	close(stopChan)
	a.reloadState.Close()

	return stopErr
}

func (a *agentReloader) runAgent(ctx context.Context, loadedConfig LoadedConfig, signalChan chan os.Signal, firstRun bool) {
	err := Run(ctx, a.reloadState, loadedConfig, signalChan, firstRun)

	a.l.Lock()
	a.agentIsRunning = false
	a.agentErr = err
	a.l.Unlock()
}

// watchConfig sends an event to the reload channel when the config has changed
// and the agent needs to be reloaded.
func (a *agentReloader) watchConfig(ctx context.Context, reload chan struct{}) {
	if a.watcher == nil {
		return
	}

	// Use the same resolution as the config loading, otherwise the agent could
	// watch files it doesn't load.
	configPaths := config.ResolvePaths(true, a.configFilesFromFlag...)

	// Use a debouncer because fsnotify events are often duplicated.
	// The config isn't validated here: the reload gives up on an invalid
	// configuration without stopping the running agent.
	reloadAgentTarget := func(ctx context.Context) {
		if ctx.Err() == nil {
			reload <- struct{}{}
		}
	}

	reloadDebouncer := debouncer.New(ctx, reloadAgentTarget, reloadDebouncerDelay, reloadDebouncerPeriod)

	go func() {
		defer crashreport.ProcessPanic()

		a.receiveWatcherEvents(ctx, reloadDebouncer)
	}()

	for _, dir := range configPaths {
		fileInfo, err := os.Stat(dir)
		if err != nil {
			logger.V(2).Printf("Failed to stat file %v: %v", dir, err)

			continue
		}

		// Only watch parent dirs, not files to avoid losing notifications when files are renamed.
		if !fileInfo.IsDir() {
			dir = filepath.Dir(dir)
		}

		if err := a.watcher.Add(dir); err != nil {
			logger.V(2).Printf("Failed to add file to watcher: %v", err)
		}
	}
}

func (a *agentReloader) receiveWatcherEvents(ctx context.Context, reload *debouncer.Debouncer) {
	for ctx.Err() == nil {
		select {
		case event, ok := <-a.watcher.Events:
			if !ok {
				return
			}

			if !isValidConfigFile(event.Name) {
				continue
			}

			reload.Trigger()
		case err, ok := <-a.watcher.Errors:
			if !ok {
				return
			}

			a.reloadState.setWatcherError(err)
			logger.V(0).Printf("File watcher error: %v", err)
		case <-ctx.Done():
			return
		}
	}
}

// Match temporary files generated by vim, nano and emacs.
var temporaryFilesRegex = regexp.MustCompile(`.*(\.(sw[a-p]|save)|~)`)

// isValidConfigFile returns whether a configuration file as a valid name.
// Temporary files generated by editors like .swp, ~, are invalid.
func isValidConfigFile(name string) bool {
	isValid := !temporaryFilesRegex.MatchString(name)

	return isValid
}
