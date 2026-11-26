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
	"io"
	"strings"
)

// maxControlLine bounds a line of a control file: package descriptions and Conffiles make
// long ones.
const maxControlLine = 1024 * 1024

// readParagraphs calls fn with each paragraph of a Debian control file (dpkg status, apt
// extended_states, Packages and Release files), restricted to the fields in keep.
// Continuation lines are skipped: none of the fields read here spans several lines.
func readParagraphs(r io.Reader, keep map[string]bool, fn func(map[string]string)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxControlLine)

	paragraph := make(map[string]string)

	flush := func() {
		if len(paragraph) > 0 {
			fn(paragraph)

			paragraph = make(map[string]string)
		}
	}

	for scanner.Scan() {
		line := scanner.Text()

		if strings.TrimSpace(line) == "" {
			flush()

			continue
		}

		if line[0] == ' ' || line[0] == '\t' {
			continue
		}

		key, value, found := strings.Cut(line, ":")
		if !found || !keep[key] {
			continue
		}

		paragraph[key] = strings.TrimSpace(value)
	}

	flush()

	return scanner.Err()
}
