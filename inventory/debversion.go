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
	"strconv"
	"strings"
)

// compareDebVersions orders two Debian package versions as dpkg does ([epoch:]upstream[-revision]):
// negative when a < b, 0 when equal, positive when a > b.
func compareDebVersions(a, b string) int {
	epochA, upstreamA, revisionA := splitDebVersion(a)
	epochB, upstreamB, revisionB := splitDebVersion(b)

	if epochA != epochB {
		if epochA < epochB {
			return -1
		}

		return 1
	}

	if c := compareDebPart(upstreamA, upstreamB); c != 0 {
		return c
	}

	return compareDebPart(revisionA, revisionB)
}

func splitDebVersion(version string) (epoch int, upstream string, revision string) {
	if before, after, found := strings.Cut(version, ":"); found {
		epoch, _ = strconv.Atoi(before)
		version = after
	}

	if i := strings.LastIndex(version, "-"); i >= 0 {
		return epoch, version[:i], version[i+1:]
	}

	return epoch, version, ""
}

// compareDebPart compares alternating non-digit and digit runs: non-digits by debOrder, digits
// numerically.
func compareDebPart(a, b string) int {
	for a != "" || b != "" {
		var textA, textB string

		textA, a = splitWhile(a, isNotDigit)
		textB, b = splitWhile(b, isNotDigit)

		if c := compareDebText(textA, textB); c != 0 {
			return c
		}

		var numA, numB string

		numA, a = splitWhile(a, isDigit)
		numB, b = splitWhile(b, isDigit)

		if c := compareDebNumbers(numA, numB); c != 0 {
			return c
		}
	}

	return 0
}

func compareDebText(a, b string) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var charA, charB byte

		if i < len(a) {
			charA = a[i]
		}

		if i < len(b) {
			charB = b[i]
		}

		if orderA, orderB := debOrder(charA), debOrder(charB); orderA != orderB {
			return orderA - orderB
		}
	}

	return 0
}

// debOrder is the weight of a character: ~ before the end of the string, which is before
// letters, which are before the other characters.
func debOrder(c byte) int {
	switch {
	case c == '~':
		return -1
	case c == 0:
		return 0
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		return int(c)
	default:
		return int(c) + 256
	}
}

func compareDebNumbers(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")

	if len(a) != len(b) {
		return len(a) - len(b)
	}

	return strings.Compare(a, b)
}

func splitWhile(s string, keep func(byte) bool) (string, string) {
	i := 0
	for i < len(s) && keep(s[i]) {
		i++
	}

	return s[:i], s[i:]
}

func isDigit(c byte) bool    { return c >= '0' && c <= '9' }
func isNotDigit(c byte) bool { return !isDigit(c) }
