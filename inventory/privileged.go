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
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bleemeo/glouton/logger"
	"github.com/bleemeo/glouton/utils/gloutonexec"
)

// What needs root is collected by glouton-inventory-privileged, a root job the package's hook,
// systemd timer and hourly cron run (inventory contract §6): it writes PrivilegedOutputFile in
// PrivilegedDirectory, and Glouton merges it into the document. The job runs only while Glouton
// keeps PrivilegedRequestFile there, which it does only while the inventory is allowed.
const (
	PrivilegedOutputFile  = "inventory-privileged.out"
	PrivilegedRequestFile = "inventory-privileged.wanted"

	// PrivilegedDirectory is the directory the job reads the request from and writes the output
	// to. It is fixed, as the job's is: the package creates it, owned by glouton, whatever the
	// configured agent.state_directory.
	PrivilegedDirectory = "/var/lib/glouton"
	// PrivilegedJob is the root job, as the package installs it.
	PrivilegedJob = "/usr/lib/glouton/glouton-inventory-privileged"

	// privilegedMaxAge is the oldest output still used: the timer (or cron) runs it every
	// hour. Keep errPrivilegedStale in step.
	privilegedMaxAge = 3 * time.Hour
	// privilegedMaxAhead is how far in the future an output may be dated: beyond, the clock went
	// back since the job ran, and how old the output is cannot be told.
	privilegedMaxAhead = 10 * time.Minute

	// privilegedRequestRefresh is how often the request's date is renewed while the account
	// allows the inventory: it tells when it last did.
	privilegedRequestRefresh = 10 * time.Minute

	// sourcePrivileged is the collector.errors source of the output as a whole.
	sourcePrivileged = "inventory-privileged"

	privilegedHeader = "glouton-inventory-privileged 1"
	privilegedEnd    = "==== end"

	// Exit codes of the job's sections: not installed, and stopped by timeout.
	exitNotInstalled = 127
	exitTimeout      = 124
)

var (
	errPrivilegedMissing    = errors.New("not written yet by glouton-inventory-privileged (it runs after each package transaction and hourly)")
	errPrivilegedStale      = errors.New("older than 3 hours: glouton-inventory-privileged no longer runs")
	errPrivilegedAhead      = errors.New("dated in the future: the clock went back since glouton-inventory-privileged ran")
	errPrivilegedMalformed  = errors.New("not written by this version of glouton-inventory-privileged")
	errPrivilegedIncomplete = errors.New("incomplete")
	errProStatus            = errors.New("pro status did not succeed")

	privilegedSectionRE = regexp.MustCompile(`^==== source ([a-z-]+) exit ([0-9]+)$`)
	// systemdUnitRE is a unit name as needs-restarting -s lists them: with its type, so that a
	// word dnf prints (Error:, Done.) is not taken for one.
	systemdUnitRE = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]+\.(service|socket|target|timer|path|mount|automount|swap|slice|scope|device)$`)
)

// privilegedSection is the answer of one command of the root job.
type privilegedSection struct {
	exit   int
	output string
}

// err returns why the command gave no answer to use, nil when it did. A command not installed
// gives none either, but it is no error: see installed.
func (s privilegedSection) err() error {
	switch s.exit {
	case 0:
		return nil
	case exitTimeout:
		return errors.New("stopped after 60 seconds") //nolint:err113
	default:
		return fmt.Errorf("exit status %d", s.exit) //nolint:err113
	}
}

func (s privilegedSection) installed() bool {
	return s.exit != exitNotInstalled
}

// privilegedOutput is the content of PrivilegedOutputFile.
type privilegedOutput struct {
	generatedAt time.Time
	sections    map[string]privilegedSection
}

// parsePrivileged reads the root job's output. A file without its last line was cut short:
// nothing of it is used.
func parsePrivileged(content string) (privilegedOutput, error) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	result := privilegedOutput{sections: make(map[string]privilegedSection)}

	var (
		lineNumber int
		current    string
		output     strings.Builder
		ended      bool
	)

	closeSection := func() {
		if current != "" {
			section := result.sections[current]
			section.output = output.String()
			result.sections[current] = section
		}

		current = ""

		output.Reset()
	}

	for scanner.Scan() {
		line := scanner.Text()
		lineNumber++

		switch {
		case lineNumber == 1:
			if line != privilegedHeader {
				return privilegedOutput{}, errPrivilegedMalformed
			}
		case lineNumber == 2:
			value, ok := strings.CutPrefix(line, "generated_at ")
			if !ok {
				return privilegedOutput{}, errPrivilegedMalformed
			}

			at, err := time.Parse(time.RFC3339, value)
			if err != nil {
				return privilegedOutput{}, fmt.Errorf("%w: %w", errPrivilegedMalformed, err)
			}

			result.generatedAt = at
		case line == privilegedEnd:
			closeSection()

			ended = true
		case privilegedSectionRE.MatchString(line):
			closeSection()

			match := privilegedSectionRE.FindStringSubmatch(line)
			exit, _ := strconv.Atoi(match[2])
			current = match[1]
			result.sections[current] = privilegedSection{exit: exit}
		case current != "":
			output.WriteString(line)
			output.WriteByte('\n')
		}
	}

	if err := scanner.Err(); err != nil {
		return privilegedOutput{}, err
	}

	if !ended {
		return privilegedOutput{}, errPrivilegedIncomplete
	}

	return result, nil
}

// readPrivileged reads the root job's output, if recent enough to be used.
func (c *collector) readPrivileged() (privilegedOutput, error) {
	content, err := os.ReadFile(filepath.Join(c.options.PrivilegedDirectory, PrivilegedOutputFile))
	if errors.Is(err, fs.ErrNotExist) {
		return privilegedOutput{}, errPrivilegedMissing
	}

	if err != nil {
		return privilegedOutput{}, err
	}

	result, err := parsePrivileged(string(content))
	if err != nil {
		return privilegedOutput{}, err
	}

	age := c.options.Now().Sub(result.generatedAt)

	switch {
	case age > privilegedMaxAge:
		return privilegedOutput{}, errPrivilegedStale
	case age < -privilegedMaxAhead:
		return privilegedOutput{}, errPrivilegedAhead
	}

	return result, nil
}

// applyPrivileged merges what the root job collected: the services to restart, the Ubuntu Pro
// state and the live kernel patching state. Glouton in a container has no root job: the
// package that installs it is not on the host.
func (c *collector) applyPrivileged(doc *Document) {
	if c.options.PrivilegedDirectory == "" {
		return
	}

	if c.options.InContainer {
		c.fail(doc, sourcePrivileged, gloutonexec.ErrExecutionSkipped)

		return
	}

	output, err := c.readPrivileged()
	if err != nil {
		c.fail(doc, sourcePrivileged, err)

		return
	}

	c.applyServicesToRestart(doc, output)

	pro := c.applyUbuntuPro(doc, output)

	c.applyLivepatch(doc, output, pro)
}

// applyServicesToRestart fills the services running outdated libraries: needrestart on deb,
// needs-restarting -s on rpm.
func (c *collector) applyServicesToRestart(doc *Document, output privilegedOutput) {
	if section, ok := output.sections["needrestart"]; ok && section.installed() {
		if err := section.err(); err != nil {
			c.fail(doc, "needrestart", err)

			return
		}

		doc.ServicesToRestart = &ServicesToRestart{Source: "needrestart", Units: parseNeedrestart(section.output)}

		return
	}

	if section, ok := output.sections["needs-restarting-services"]; ok && section.installed() {
		if err := section.err(); err != nil {
			c.fail(doc, "needs-restarting-services", err)

			return
		}

		doc.ServicesToRestart = &ServicesToRestart{Source: "needs-restarting", Units: parseNeedsRestartingServices(section.output)}
	}
}

// parseNeedrestart reads needrestart's batch output (-b): one NEEDRESTART-SVC line per service.
func parseNeedrestart(output string) []string {
	units := []string{}

	for line := range strings.Lines(output) {
		if unit, ok := strings.CutPrefix(strings.TrimSpace(line), "NEEDRESTART-SVC:"); ok {
			if unit = strings.TrimSpace(unit); unit != "" {
				units = append(units, unit)
			}
		}
	}

	return units
}

// parseNeedsRestartingServices reads needs-restarting -s: one systemd unit per line, dnf4 and
// dnf5 alike. A line that is not a unit name is not one of them.
func parseNeedsRestartingServices(output string) []string {
	units := []string{}

	for line := range strings.Lines(output) {
		if unit := strings.TrimSpace(line); systemdUnitRE.MatchString(unit) {
			units = append(units, unit)
		}
	}

	return units
}

// proStatus is the part of "pro status --format json" the inventory uses.
type proStatus struct {
	Result   string `json:"result"`
	Attached bool   `json:"attached"`
	Services []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"services"`
}

// serviceStatus is the status of an Ubuntu Pro service: "enabled", "disabled", "n/a"; empty
// when pro does not tell it, as on a machine not attached.
func (p proStatus) serviceStatus(name string) string {
	for _, service := range p.Services {
		if service.Name == name {
			return service.Status
		}
	}

	return ""
}

// applyUbuntuPro fills the Ubuntu Pro attachment and its enabled services, and returns the
// status read, nil when there is none.
func (c *collector) applyUbuntuPro(doc *Document, output privilegedOutput) *proStatus {
	section, ok := output.sections["pro-status"]
	if !ok || !section.installed() {
		return nil
	}

	if err := section.err(); err != nil {
		c.fail(doc, "pro-status", err)

		return nil
	}

	var status proStatus

	if err := json.Unmarshal([]byte(section.output), &status); err != nil {
		c.fail(doc, "pro-status", err)

		return nil
	}

	if status.Result != "" && status.Result != "success" {
		c.fail(doc, "pro-status", errProStatus)

		return nil
	}

	pro := &UbuntuPro{Attached: status.Attached, Services: []string{}}

	for _, service := range status.Services {
		if service.Status == "enabled" {
			pro.Services = append(pro.Services, service.Name)
		}
	}

	doc.OS.UbuntuPro = pro

	return &status
}

// livepatchStatus is the part of "canonical-livepatch status --format json" the inventory
// uses: the state of the patches for each kernel, the running one flagged. The client reports
// the state of the patches as patchState and that of the last check as checkState; state is
// what older clients named patchState.
type livepatchStatus struct {
	Status []struct {
		Kernel    string `json:"kernel"`
		Running   bool   `json:"running"`
		Livepatch struct {
			PatchState string `json:"patchState"`
			CheckState string `json:"checkState"`
			State      string `json:"state"`
		} `json:"livepatch"`
	} `json:"status"`
}

// applyLivepatch fills the live kernel patching state: Canonical Livepatch on Ubuntu, kpatch on
// rpm hosts.
func (c *collector) applyLivepatch(doc *Document, output privilegedOutput, pro *proStatus) {
	if c.applyCanonicalLivepatch(doc, output, pro) {
		return
	}

	section, ok := output.sections["kpatch"]
	if !ok || !section.installed() {
		return
	}

	if err := section.err(); err != nil {
		c.fail(doc, "kpatch", err)

		return
	}

	doc.Kernel.Livepatch = parseKpatchList(section.output, c.runningKernel())
}

// applyCanonicalLivepatch fills the Canonical Livepatch state, and tells whether it did. Ubuntu
// Pro tells whether the service is enabled; the client tells the state of the running kernel.
func (c *collector) applyCanonicalLivepatch(doc *Document, output privilegedOutput, pro *proStatus) bool {
	proState := ""
	if pro != nil {
		proState = pro.serviceStatus("livepatch")
	}

	section, ok := output.sections["livepatch"]
	if !ok || !section.installed() {
		if proState == "disabled" {
			doc.Kernel.Livepatch = &Livepatch{Enabled: false, Source: "canonical-livepatch"}

			return true
		}

		return false
	}

	if err := section.err(); err != nil {
		// The client answers an error when the machine is not enabled: pro tells it disabled
		// on an attached machine, or n/a where Livepatch is not available (the kernel or the
		// release), and an unattached one has no Livepatch.
		if proState == "disabled" || proState == "n/a" || (pro != nil && !pro.Attached) {
			doc.Kernel.Livepatch = &Livepatch{Enabled: false, Source: "canonical-livepatch"}
		} else {
			c.fail(doc, "livepatch", err)
		}

		return true
	}

	var status livepatchStatus

	if err := json.Unmarshal([]byte(section.output), &status); err != nil {
		c.fail(doc, "livepatch", err)

		return true
	}

	livepatch := &Livepatch{Enabled: true, Source: "canonical-livepatch"}

	for _, kernel := range status.Status {
		if kernel.Running {
			patchState := kernel.Livepatch.PatchState
			if patchState == "" {
				patchState = kernel.Livepatch.State
			}

			livepatch.State = livepatchState(patchState, kernel.Livepatch.CheckState)

			break
		}
	}

	doc.Kernel.Livepatch = livepatch

	return true
}

// livepatchState maps a Canonical Livepatch state to the document's; empty, so omitted, for a
// state that tells neither way (checking, applying, unknown). A failed check is an error
// whatever the patches' state.
func livepatchState(patchState string, checkState string) string {
	if strings.EqualFold(checkState, "check-failed") {
		return "error"
	}

	switch strings.ToLower(patchState) {
	case "applied":
		return "applied"
	case "nothing-to-apply":
		return "none"
	case "apply-failed", "check-failed":
		return "error"
	default:
		return ""
	}
}

// runningKernel is the release of the running kernel, empty when unknown.
func (c *collector) runningKernel() string {
	release := c.options.KernelRelease
	if release == nil {
		release = kernelRelease
	}

	running, err := release()
	if err != nil {
		return ""
	}

	return running
}

// parseKpatchList reads "kpatch list": a module listed as [enabled] under "Loaded patch
// modules" is a patch applied to the running kernel. Under "Installed patch modules", each is
// followed by the kernel it is for, in parentheses: only one for the running kernel tells
// live patching is set up for it; with the running kernel unknown, any does.
func parseKpatchList(output string, running string) *Livepatch {
	var (
		section   string
		loaded    bool
		installed bool
	)

	for line := range strings.Lines(output) {
		line = strings.TrimSpace(line)

		switch {
		case line == "":
		case strings.HasPrefix(line, "Loaded patch modules"):
			section = "loaded"
		case strings.HasPrefix(line, "Installed patch modules"):
			section = "installed"
		case section == "loaded" && strings.Contains(line, "[enabled]"):
			loaded = true
		case section == "installed":
			if running == "" || strings.HasSuffix(line, "("+running+")") {
				installed = true
			}
		}
	}

	switch {
	case loaded:
		return &Livepatch{Enabled: true, State: "applied", Source: "kpatch"}
	case installed:
		return &Livepatch{Enabled: true, State: "none", Source: "kpatch"}
	default:
		return &Livepatch{Enabled: false, Source: "kpatch"}
	}
}

// privilegedSignature sums up what the root job's output gives the document at now, not the
// output itself: the hourly run rewrites the file with its date, and the client's answers carry
// some that change every time (Livepatch's last check). Only a change of what the document
// would say is worth a collection, an output getting stale or unusable included.
func privilegedSignature(privilegedDirectory string, now time.Time) string {
	if privilegedDirectory == "" {
		return ""
	}

	c := &collector{options: Options{PrivilegedDirectory: privilegedDirectory, Now: func() time.Time { return now }}}

	var doc Document

	c.applyPrivileged(&doc)

	encoded, err := json.Marshal([]any{doc.ServicesToRestart, doc.OS.UbuntuPro, doc.Kernel.Livepatch, doc.Collector.Errors})
	if err != nil {
		return ""
	}

	hash := fnv.New64a()
	_, _ = hash.Write(encoded)

	return fmt.Sprintf("%s:%x", PrivilegedOutputFile, hash.Sum64())
}

// RequestPrivileged keeps the request for the root job in privilegedDirectory while the
// inventory is allowed, and removes it, with the job's output, otherwise: the job then runs
// none of its commands, and nothing collected stays on the host. Only call it with allowed
// false when the inventory is known not to be allowed: removing the output on a doubt loses
// it until the job's next run.
func RequestPrivileged(privilegedDirectory string, allowed bool) {
	requestPrivileged(privilegedDirectory, allowed, time.Now())
}

// requestPrivileged is RequestPrivileged at now. Kept, the request has its date renewed every
// privilegedRequestRefresh: see withdrawUnconfirmedPrivileged.
func requestPrivileged(privilegedDirectory string, allowed bool, now time.Time) {
	if privilegedDirectory == "" {
		return
	}

	// No directory: the package, hence the job, is not installed.
	if _, err := os.Stat(privilegedDirectory); err != nil {
		return
	}

	request := filepath.Join(privilegedDirectory, PrivilegedRequestFile)

	if allowed {
		info, err := os.Stat(request)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.WriteFile(request, nil, 0o600); err != nil {
				logger.V(1).Printf("Unable to ask for the privileged part of the software inventory: %v", err)

				return
			}
		case err != nil:
			return
		default:
			// Dated in the future: the clock went back, and the date tells nothing.
			if age := now.Sub(info.ModTime()); age >= 0 && age < privilegedRequestRefresh {
				return
			}
		}

		if err := os.Chtimes(request, now, now); err != nil {
			logger.V(1).Printf("Unable to renew the request for the privileged part of the software inventory: %v", err)
		}

		return
	}

	// The output's name covers the temporary files of a run that was stopped while writing.
	outputs, _ := filepath.Glob(filepath.Join(privilegedDirectory, PrivilegedOutputFile+"*"))

	for _, name := range append([]string{request}, outputs...) {
		if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logger.V(1).Printf("Unable to remove %s: %v", name, err)
		}
	}
}

// withdrawUnconfirmedPrivileged withdraws the request, with the output, when no account allowed
// the inventory for longer than maxAge: its configuration may stay unknown for ever (the agent
// deleted), and the job would run for nobody.
func withdrawUnconfirmedPrivileged(privilegedDirectory string, now time.Time, maxAge time.Duration) {
	if privilegedDirectory == "" {
		return
	}

	info, err := os.Stat(filepath.Join(privilegedDirectory, PrivilegedRequestFile))
	if err != nil || now.Sub(info.ModTime()) <= maxAge {
		return
	}

	requestPrivileged(privilegedDirectory, false, now)
}
