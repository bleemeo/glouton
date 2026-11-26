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

package facts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bleemeo/glouton/logger"
	"github.com/bleemeo/glouton/utils/gloutonexec"
	"github.com/bleemeo/glouton/version"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	"gopkg.in/yaml.v3"
)

const virtualTypeKVM = "kvm"

const (
	FactKubernetesCluster = "kubernetes_cluster_name"
	FactUpdatedAt         = "fact_updated_at"

	// factUpdatedAtMinInterval is the minimal delay between two changes of the fact_updated_at
	// fact when no other fact changed.
	// The Bleemeo API can't update a fact, so pushing a new value costs one DELETE and one POST.
	// Refreshing fact_updated_at on every collection would pay that price for nothing, and would
	// pay it at the worst possible moment: reconnecting to MQTT triggers a facts collection, so
	// every agent reconnecting at the same time would also update its facts at the same time.
	// The fact is still refreshed regularly, as the Bleemeo synchronizer relies on it to detect
	// two Glouton sharing the same state file.
	factUpdatedAtMinInterval = 30 * time.Minute

	osReleaseName       = "NAME"
	osReleaseVersionID  = "VERSION_ID"
	osReleasePrettyName = "PRETTY_NAME"

	osNameTrueNAS = "TrueNAS"
)

var (
	errAutoUpgradeNotSupported = errors.New("auto upgrade is not supported on this operating system")
	errUnsupportedOS           = errors.New("unsupported OS")

	autoUpgradeTimerRegex = regexp.MustCompile("glouton-auto-upgrade.timer")
	commandNotFoundRegex  = regexp.MustCompile("not found")
)

// FactProvider provider information about system. Mostly static facts like OS version, architecture, ...
//
// It also possible to define fixed facts that this provider won't discover. This is useful for
// fact like "featureX_enabled" that other part of the code may set.
//
// There is also the possibility to add callback that are called on each update.
//
// There is one special fact named "fact_updated_at" which contains the last update of the facts.
type FactProvider struct {
	l sync.Mutex
	// refreshL serializes the refreshes, so concurrent callers wait for a single one
	// instead of each running the checks. It is taken before l, and is never held by
	// a caller that only reads the facts.
	refreshL sync.Mutex

	options Options

	manualFact map[string]string
	callbacks  []FactCallback

	facts           map[string]string
	lastFactsUpdate time.Time
}

// FactCallback is a function called on each update of facts that may return additional facts.
//
// It returns the list of new or updated facts.
type FactCallback func(ctx context.Context, currentFact map[string]string) map[string]string

type Options struct {
	Runner           *gloutonexec.Runner
	FactPath         string
	HostRootPath     string
	IPIndicatorURL   string
	OverrideHostname string
}

// NewFacter creates a new Fact provider
//
// factPath is the path to a yaml file that contains additional facts, usually
// facts that require root privilege to be read.
//
// hostRootPath is the path where host filesystem is visible. When running outside
// any container, it should be "/". When running inside a container it should be the path
// where host root is mounted.
//
// ipIndicatorURL is and URL which return the public IP.
func NewFacter(options Options) *FactProvider {
	return &FactProvider{
		options: options,
	}
}

// AddCallback adds a FactCallback to provide additional facts.
// It currently not possible to remove a callback.
func (f *FactProvider) AddCallback(cb FactCallback) {
	f.l.Lock()
	defer f.l.Unlock()

	f.callbacks = append(f.callbacks, cb)
}

// Facts returns the list of facts for this system.
func (f *FactProvider) Facts(ctx context.Context, maxAge time.Duration) (facts map[string]string, err error) {
	// The cutoff is computed once, so a refresh started by another caller after this one
	// arrived is accepted, even with a maxAge of 0.
	freshnessCutoff := time.Now().Add(-maxAge)

	if current, fresh := f.currentFacts(freshnessCutoff); fresh {
		return current, ctx.Err()
	}

	f.refreshL.Lock()
	defer f.refreshL.Unlock()

	// Another caller may have refreshed the facts while this one waited.
	previous, fresh := f.currentFacts(freshnessCutoff)
	if fresh {
		return previous, ctx.Err()
	}

	// The auto-upgrade checks run commands for up to a minute. They run before taking f.l,
	// so they don't block the callers that only read the facts. previous is safe to read
	// without f.l: f.facts is replaced, never modified.
	autoUpgradeFacts := f.autoUpgradeFacts(ctx, previous)

	f.l.Lock()
	defer f.l.Unlock()

	t := time.Now()

	f.updateFacts(ctx, autoUpgradeFacts)

	logger.V(2).Printf("facts: updateFacts() took %v", time.Since(t))

	return f.facts, ctx.Err()
}

// currentFacts returns the facts and whether their refresh started at or after cutoff.
func (f *FactProvider) currentFacts(cutoff time.Time) (map[string]string, bool) {
	f.l.Lock()
	defer f.l.Unlock()

	return f.facts, !f.lastFactsUpdate.IsZero() && !f.lastFactsUpdate.Before(cutoff)
}

// FastFacts returns an incomplete list of facts for this system. The slowest facts
// are not executed in order to improve the starting time.
func (f *FactProvider) FastFacts(ctx context.Context) (facts map[string]string, err error) {
	f.l.Lock()
	defer f.l.Unlock()

	t := time.Now()

	newFacts := f.fastUpdateFacts(ctx)

	logger.V(2).Printf("Fastfacts: FastUpdateFacts() took %v", time.Since(t))

	return newFacts, nil
}

// SetFact override/add a manual facts
//
// Any fact set using this method is valid until next call to SetFact.
func (f *FactProvider) SetFact(key string, value string) {
	f.l.Lock()
	defer f.l.Unlock()

	if f.manualFact == nil {
		f.manualFact = make(map[string]string)
	}

	if f.facts == nil {
		f.facts = make(map[string]string)
	}

	f.manualFact[key] = value

	// `f.facts` is returned by `Facts` public method, and therefor we can't mutate it
	newFacts := maps.Clone(f.facts)
	newFacts[key] = value
	f.facts = newFacts
}

// RefreshAutoUpgradeFacts runs the auto-upgrade checks again without refreshing the
// other facts. The full refresh is daily, too slow to notice a problem that appeared or a
// repair made without APT, such as "dpkg --configure -a": only APT reloads Glouton after
// a package operation.
//
// fact_updated_at only changes when an auto-upgrade fact does. The checks run without
// holding f.l, so they don't block readers of the facts. Like a full refresh, it holds
// f.refreshL: a full refresh can't start from facts older than this result, nor
// overwrite it with a value computed before it.
func (f *FactProvider) RefreshAutoUpgradeFacts(ctx context.Context) {
	f.refreshL.Lock()
	defer f.refreshL.Unlock()

	f.l.Lock()
	refreshed := !f.lastFactsUpdate.IsZero()
	previous := f.facts
	f.l.Unlock()

	// Before the first full refresh there is nothing to update.
	if !refreshed {
		return
	}

	autoUpgradeFacts := f.autoUpgradeFacts(ctx, previous)

	if ctx.Err() != nil {
		return
	}

	f.mergeAutoUpgradeFacts(autoUpgradeFacts)
}

// mergeAutoUpgradeFacts replaces the auto-upgrade facts with autoUpgradeFacts. Other
// facts, including those set by SetFact meanwhile, are kept.
func (f *FactProvider) mergeAutoUpgradeFacts(autoUpgradeFacts map[string]string) {
	f.l.Lock()
	defer f.l.Unlock()

	newFacts := maps.Clone(f.facts)
	delete(newFacts, factAutoUpgradeEnabled)
	delete(newFacts, factAutoUpgradeStatus)
	maps.Copy(newFacts, autoUpgradeFacts)

	if factsEqualIgnoringUpdatedAt(f.facts, newFacts) {
		return
	}

	newFacts[FactUpdatedAt] = time.Now().UTC().Format(time.RFC3339)
	f.facts = newFacts
}

// autoUpgradeFacts returns factAutoUpgradeEnabled and factAutoUpgradeStatus, or none of
// them when there is no auto-upgrade. previous is the facts of the previous refresh, nil
// when there is none. They run commands, which is why they aren't in fastUpdateFacts:
// neither is needed early enough to justify that on the startup path.
//
// It doesn't need f.l.
func (f *FactProvider) autoUpgradeFacts(ctx context.Context, previous map[string]string) map[string]string {
	enabledCtx, cancel := context.WithTimeout(ctx, autoUpgradeCheckTimeout)
	autoUpgradeEnabled, err := autoUpgradeIsEnabled(enabledCtx, f.options.Runner)

	cancel()

	if errors.Is(err, errAutoUpgradeNotSupported) {
		return nil
	}

	if err != nil {
		logger.V(1).Printf("Failed to check whether the auto-upgrade is enabled: %v", err)
	}

	result := make(map[string]string, 2)

	if value, ok := autoUpgradeEnabledValue(autoUpgradeEnabled, err, previous); ok {
		result[factAutoUpgradeEnabled] = value
	}

	// The status is reported whether or not the auto-upgrade timer is enabled. On an
	// error the fact is left out, see combineVerdicts.
	status, err := f.autoUpgradeStatus(ctx, previous[factAutoUpgradeStatus])
	if err == nil && status != "" {
		result[factAutoUpgradeStatus] = status
	}

	return result
}

// autoUpgradeEnabledValue returns the value of factAutoUpgradeEnabled from the result of
// autoUpgradeIsEnabled, and false when there is none to report. On an error, false would
// tell the API the auto-upgrade is off, which a failing systemctl doesn't show: the
// previous value is kept instead.
func autoUpgradeEnabledValue(enabled bool, err error, previous map[string]string) (string, bool) {
	if err == nil {
		return strconv.FormatBool(enabled), true
	}

	value, ok := previous[factAutoUpgradeEnabled]

	return value, ok
}

// updateFacts refreshes every fact. autoUpgradeFacts is the result of autoUpgradeFacts,
// which the caller computes without holding f.l. lastFactsUpdate records when this
// function started, not when it finished: a fact computed early in the refresh is only
// as recent as that.
//
// Caller must hold f.refreshL and f.l.
func (f *FactProvider) updateFacts(ctx context.Context, autoUpgradeFacts map[string]string) {
	now := time.Now()

	newFacts := f.fastUpdateFacts(ctx)

	maps.Copy(newFacts, autoUpgradeFacts)

	collectCloudProvidersFacts(ctx, newFacts)

	CleanFacts(newFacts)

	if ctx.Err() != nil {
		return
	}

	newFacts[FactUpdatedAt] = f.factUpdatedAt(newFacts)

	f.facts = newFacts
	f.lastFactsUpdate = now
}

// factUpdatedAt returns the value to use for the fact_updated_at fact.
// The previous value is kept when no other fact changed and it's still recent enough,
// see factUpdatedAtMinInterval.
//
// Caller must hold f.l.
func (f *FactProvider) factUpdatedAt(newFacts map[string]string) string {
	previousValue, ok := f.facts[FactUpdatedAt]
	if !ok {
		return newFacts[FactUpdatedAt]
	}

	previousUpdatedAt, err := time.Parse(time.RFC3339, previousValue)
	if err != nil || time.Since(previousUpdatedAt) >= factUpdatedAtMinInterval {
		return newFacts[FactUpdatedAt]
	}

	if !factsEqualIgnoringUpdatedAt(f.facts, newFacts) {
		return newFacts[FactUpdatedAt]
	}

	return previousValue
}

// factsEqualIgnoringUpdatedAt compares two facts maps, ignoring the fact_updated_at fact.
func factsEqualIgnoringUpdatedAt(a, b map[string]string) bool {
	if factsCountIgnoringUpdatedAt(a) != factsCountIgnoringUpdatedAt(b) {
		return false
	}

	for key, valueA := range a {
		if key == FactUpdatedAt {
			continue
		}

		if valueB, ok := b[key]; !ok || valueA != valueB {
			return false
		}
	}

	return true
}

func factsCountIgnoringUpdatedAt(facts map[string]string) int {
	if _, ok := facts[FactUpdatedAt]; ok {
		return len(facts) - 1
	}

	return len(facts)
}

func (f *FactProvider) fastUpdateFacts(ctx context.Context) map[string]string {
	newFacts := make(map[string]string)

	// get a copy of callbacks while lock is held
	callbacks := make([]FactCallback, len(f.callbacks))
	copy(callbacks, f.callbacks)

	if f.options.FactPath != "" {
		if data, err := os.ReadFile(f.options.FactPath); err != nil {
			logger.V(1).Printf("unable to read fact file: %v", err)
		} else {
			var fileFacts map[string]string

			if err := yaml.Unmarshal(data, &fileFacts); err != nil {
				logger.V(1).Printf("fact file is invalid: %v", err)
			} else {
				maps.Copy(newFacts, fileFacts)
			}
		}
	}

	maps.Copy(newFacts, f.platformFacts(ctx))

	f.installedPackagesFacts(ctx, newFacts)

	primaryAddress, primaryMacAddress := f.primaryAddress(ctx)
	newFacts["primary_address"] = primaryAddress
	newFacts["primary_mac_address"] = primaryMacAddress

	if f.options.IPIndicatorURL != "" {
		subctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		newFacts["public_ip"] = urlContent(subctx, f.options.IPIndicatorURL)
	}

	newFacts["architecture"] = runtime.GOARCH

	hostname, fqdn := getFQDN(ctx, f.options.OverrideHostname)
	newFacts["fqdn"] = fqdn
	newFacts["hostname"] = hostname

	if strings.Contains(fqdn, ".") {
		l := strings.SplitN(fqdn, ".", 2)
		newFacts["domain"] = l[1]
	}

	vType, vRole, err := host.VirtualizationWithContext(ctx)
	if err == nil && vRole == "guest" && vType != "" {
		if vType == "vbox" {
			vType = "virtualbox"
		}

		newFacts["virtual"] = vType
	} else {
		gloutonvType := guessVirtual(newFacts)

		if gloutonvType == "physical" && vType == "" && err == nil && vRole == "guest" {
			// Let's default to "kvm", we have no clue on what the hypervisor is.
			gloutonvType = virtualTypeKVM
		}

		newFacts["virtual"] = gloutonvType
	}

	if !version.IsWindows() {
		if s, err := mem.SwapMemoryWithContext(ctx); err == nil {
			if s.Total > 0 {
				newFacts["swap_present"] = labelTrue
			} else {
				newFacts["swap_present"] = labelFalse
			}
		}
	}

	if f.options.HostRootPath != "" {
		newFacts["timezone"] = getTimezone(f.options.HostRootPath)
	}

	newFacts["glouton_version"] = version.Version
	// TODO: drop agent_version. It's deprecated and is replaced by glouton_version
	newFacts["agent_version"] = version.Version
	newFacts[FactUpdatedAt] = time.Now().UTC().Format(time.RFC3339)
	newFacts["glouton_pid"] = strconv.FormatInt(int64(os.Getpid()), 10)

	cpu, err := cpu.Info()
	if err == nil && len(cpu) > 0 {
		newFacts["cpu_model_name"] = cpu[0].ModelName
		newFacts["cpu_cores"] = strconv.Itoa(len(cpu))
	}

	mem, err := mem.VirtualMemory()
	if err == nil && mem != nil {
		newFacts["memory"] = ByteCountDecimal(mem.Total)
	}

	for _, c := range callbacks {
		maps.Copy(newFacts, c(ctx, newFacts))
	}

	maps.Copy(newFacts, f.manualFact)

	CleanFacts(newFacts)

	return newFacts
}

// CleanFacts will remove key with empty values, truncate value
// with 100 characters or more and trim facts.
func CleanFacts(facts map[string]string) {
	for k, v := range facts {
		v = strings.TrimSpace(v)

		if v == "" {
			delete(facts, k)

			continue
		}

		if len(v) >= 100 {
			v = v[:97] + "..."
		}

		facts[k] = v
	}
}

func getTimezone(hostRootPath string) string {
	if v, err := os.ReadFile(filepath.Join(hostRootPath, "etc/timezone")); err == nil {
		return strings.TrimSpace(string(v))
	}

	if v, err := os.ReadFile(filepath.Join(hostRootPath, "var/db/zoneinfo")); err == nil {
		return strings.TrimSpace(string(v))
	}

	if target, err := os.Readlink(filepath.Join(hostRootPath, "etc/localtime")); err == nil {
		return tzFromSymlink(target)
	}

	return ""
}

func tzFromSymlink(target string) string {
	part := strings.Split(target, string(os.PathSeparator))
	for i, component := range part {
		if component == "zoneinfo" {
			return strings.Join(part[i+1:], "/")
		}
	}

	return ""
}

func getFQDN(ctx context.Context, override string) (hostname string, fqdn string) {
	if override == "" {
		hostname, _ = os.Hostname()
	} else {
		hostname = override
	}

	fqdn, err := net.DefaultResolver.LookupCNAME(ctx, hostname)
	if err != nil {
		fqdn = hostname
	}

	if fqdn == "" || fqdn == hostname {
		// With pure-Go resolver, it may happen. Perform what C-resolver seems to do
		if addrs, err := net.DefaultResolver.LookupHost(ctx, hostname); err == nil && len(addrs) > 0 {
			if names, err := net.DefaultResolver.LookupAddr(ctx, addrs[0]); err == nil && len(names) > 0 {
				fqdn = names[0]
			}
		}
	}

	if len(fqdn) > 0 && fqdn[len(fqdn)-1] == '.' {
		fqdn = fqdn[:len(fqdn)-1]
	}

	switch fqdn {
	case "":
		fqdn = hostname
	case "localhost", "localhost.local", "localhost.localdomain":
		if hostname != "localhost" {
			fqdn = hostname
		}
	}

	return hostname, fqdn
}

// DecodeOsRelease parses the content of an os-release file into its keys and values.
func DecodeOsRelease(data string) (map[string]string, error) {
	result := make(map[string]string)

	lines := strings.SplitSeq(data, "\n")
	for line := range lines {
		if line == "" || !strings.Contains(line, "=") {
			continue
		}

		t := strings.SplitN(line, "=", 2)
		key := t[0]

		if t[1] == "" {
			continue
		}

		if t[1][0] == '"' {
			value, err := strconv.Unquote(t[1])
			if err != nil {
				return nil, err
			}

			result[key] = value
		} else {
			result[key] = t[1]
		}
	}

	return result, nil
}

func decodeFreeBSDVersion(data string) (map[string]string, error) {
	if !strings.HasPrefix(data, osNameTrueNAS+"-") {
		return nil, errUnsupportedOS
	}

	part := strings.Split(data, " ")
	part = strings.SplitN(part[0], "-", 2)

	if len(part) < 2 {
		return nil, errUnsupportedOS
	}

	version := part[1]

	return map[string]string{
		osReleaseName:       osNameTrueNAS,
		osReleaseVersionID:  version,
		osReleasePrettyName: osNameTrueNAS + " " + version,
	}, nil
}

func decodeFreeBSDRouteGet(data string) (string, string) {
	lines := strings.Split(data, "\n")
	if len(lines) == 0 {
		return "a", ""
	}

	lastLine := strings.TrimSpace(lines[len(lines)-1])
	if lastLine == "" && len(lines) > 1 {
		lastLine = strings.TrimSpace(lines[len(lines)-2])
	}

	part := strings.Split(lastLine, " ")

	if len(part) != 5 {
		return "", ""
	}

	ifp := part[3]
	ifa := part[4]

	part = strings.Split(ifp, ":")
	if len(part) != 2 {
		return "c", ""
	}

	mac := strings.ReplaceAll(part[1], ".", ":")

	return ifa, mac
}

func bytesToString(buffer []byte) string {
	before, _, _ := bytes.Cut(buffer, []byte{0})

	return string(before)
}

func guessVirtual(facts map[string]string) string {
	vendorName := strings.ToLower(facts["system_vendor"])
	biosVendor := strings.ToLower(facts["bios_vendor"])
	biosVersion := strings.ToLower(facts["bios_version"])

	switch {
	case strings.Contains(vendorName, "qemu"), strings.Contains(vendorName, "bochs"), strings.Contains(vendorName, "digitalocean"):
		return virtualTypeKVM
	case strings.Contains(vendorName, "xen"):
		if strings.Contains(biosVersion, "amazon") {
			return "aws"
		}

		return "xen"
	case strings.Contains(vendorName, "amazon ec2"):
		return "aws"
	case strings.Contains(vendorName, "innotek"):
		return "virtualbox"
	case strings.Contains(vendorName, "microsoft"):
		return "hyper-v"
	case strings.Contains(vendorName, "google"):
		return "gce"
	case strings.Contains(vendorName, "vmware"):
		return "vmware"
	case strings.Contains(vendorName, "openstack"):
		switch {
		case strings.Contains(biosVendor, "bochs"):
			return virtualTypeKVM
		case strings.Contains(strings.ToLower(facts["serial_number"]), "vmware"):
			return "vmware"
		default:
			return "openstack"
		}
	default:
		return "physical"
	}
}

func urlContent(ctx context.Context, url string, headers ...string) string {
	return httpQuery(ctx, url, headers)
}

func httpQuery(ctx context.Context, url string, headers []string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}

	for _, h := range headers {
		splits := strings.SplitN(h, ":", 2)
		if len(splits) != 2 {
			continue
		}

		req.Header.Add(splits[0], splits[1])
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}

	defer func() {
		// drain response, so HTTP connection might be re-used.
		_, err := io.Copy(io.Discard, resp.Body)
		if err != nil {
			logger.V(2).Printf("unable to drain HTTP request to %s", url)
		}

		err = resp.Body.Close()
		if err != nil {
			logger.V(2).Printf("unable to close HTTP request to %s", url)
		}
	}()

	// We refuse to decode messages when the request triggered an error
	if resp.StatusCode >= http.StatusBadRequest {
		return ""
	}

	// limit the amount of data to 1mb
	body, err := io.ReadAll(&io.LimitedReader{R: resp.Body, N: 2 << 20})
	if err != nil {
		return ""
	}

	return string(body)
}

func ByteCountDecimal(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}

	div, exp := int64(unit), 0

	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

func autoUpgradeIsEnabled(ctx context.Context, runner *gloutonexec.Runner) (bool, error) {
	if version.IsFreeBSD() {
		_, err := os.Stat("/etc/cron.d/glouton-auto-upgrade")

		switch {
		case err == nil:
			return true, nil
		case os.IsNotExist(err):
			return false, nil
		default:
			return false, err
		}
	}

	if version.IsWindows() {
		_, err := os.Stat(`C:\ProgramData\glouton\logs\auto_upgrade.log`)
		if err == nil {
			return true, nil
		}

		if os.IsNotExist(err) {
			return false, nil
		}

		return false, err
	}

	if !version.IsLinux() || runner == nil {
		return false, errAutoUpgradeNotSupported
	}

	return linuxAutoUpgradeIsEnabled(ctx, runner.Run)
}

type runFunc func(ctx context.Context, option gloutonexec.Option, name string, arg ...string) ([]byte, error)

// linuxAutoUpgradeIsEnabled returns errAutoUpgradeNotSupported when there is no auto-upgrade mechanism
// (no systemctl, a container, or the glouton-auto-upgrade.timer unit isn't installed, e.g. Glouton isn't
// installed from a package). It returns false when the unit exists but its timer isn't active.
func linuxAutoUpgradeIsEnabled(ctx context.Context, run runFunc) (bool, error) {
	opt := gloutonexec.Option{SkipInContainer: true}

	// "list-timers" without --all doesn't list a disabled timer, so it can't tell "disabled" from "absent".
	// "list-unit-files" exits with 1 when no unit matches.
	out, err := run(ctx, opt, "systemctl", "list-unit-files", "--no-legend", "glouton-auto-upgrade.timer")
	if err != nil {
		// The auto upgrade is not supported on systems without systemctl (this includes containers).
		if commandNotFoundRegex.MatchString(err.Error()) || errors.Is(err, gloutonexec.ErrExecutionSkipped) {
			return false, errAutoUpgradeNotSupported
		}

		var exitErr *exec.ExitError

		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && !autoUpgradeTimerRegex.Match(out) {
			return false, errAutoUpgradeNotSupported
		}

		return false, fmt.Errorf("systemctl list-unit-files: %w", err)
	}

	if !autoUpgradeTimerRegex.Match(out) {
		return false, errAutoUpgradeNotSupported
	}

	out, err = run(ctx, opt, "systemctl", "list-timers", "glouton-auto-upgrade.timer")
	if err != nil {
		return false, fmt.Errorf("systemctl list-timers: %w", err)
	}

	return autoUpgradeTimerRegex.Match(out), nil
}
