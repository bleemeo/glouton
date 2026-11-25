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

package metricfilter

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bleemeo/glouton/discovery"
)

const webUIKeyMetricsCatalog = "../../webui/src/dashboard/keyMetricsCatalog.ts"

var (
	// catalogServiceRE matches the start of a service entry: `  redis: [`.
	catalogServiceRE = regexp.MustCompile(`^  ([a-z0-9_]+): \[$`)
	// catalogMetricRE matches a metric of the current entry: `      metric: "redis_memory",`.
	catalogMetricRE = regexp.MustCompile(`^\s+metric: "([^"]+)",$`)
)

// TestKeyMetricsCatalogNames checks that every metric of the web UI's service
// drawer is one Glouton emits by default for that service. The drawer hides the
// card of a metric without data, so a wrong name would go unnoticed.
func TestKeyMetricsCatalogNames(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(webUIKeyMetricsCatalog)
	if err != nil {
		t.Fatal(err)
	}

	defaultMetrics := getServicesMetrics()
	service := ""
	checked := 0

	for line := range strings.SplitSeq(string(content), "\n") {
		if m := catalogServiceRE.FindStringSubmatch(line); m != nil {
			service = m[1]

			continue
		}

		m := catalogMetricRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}

		if service == "" {
			t.Fatalf("metric %q found outside of a service entry", m[1])
		}

		metrics, ok := defaultMetrics[discovery.ServiceName(service)]
		if !ok {
			t.Errorf("service %q has no default metrics", service)
		} else if !slices.Contains(metrics, m[1]) {
			t.Errorf("metric %q isn't a default metric of service %q", m[1], service)
		}

		checked++
	}

	// Guard against the regexps no longer matching the file's layout.
	if checked < 20 {
		t.Errorf("only %d metrics found in %s, the parsing is probably broken", checked, webUIKeyMetricsCatalog)
	}
}
