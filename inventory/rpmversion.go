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

import "strings"

// compareRPMEVR orders two rpm packages by epoch, then version, then release, as rpm does.
func compareRPMEVR(epochA int, versionA, releaseA string, epochB int, versionB, releaseB string) int {
	if epochA != epochB {
		if epochA < epochB {
			return -1
		}

		return 1
	}

	if c := rpmvercmp(versionA, versionB); c != 0 {
		return c
	}

	return rpmvercmp(releaseA, releaseB)
}

// rpmvercmp compares two version (or release) strings as rpm's rpmvercmp does: runs of digits
// numerically, runs of letters alphabetically, a digit run newer than a letter run, ~ older
// than anything and ^ newer than the end of the string.
func rpmvercmp(a, b string) int {
	if a == b {
		return 0
	}

	for a != "" || b != "" {
		a = strings.TrimLeftFunc(a, isRPMSeparator)
		b = strings.TrimLeftFunc(b, isRPMSeparator)

		switch {
		case strings.HasPrefix(a, "~") || strings.HasPrefix(b, "~"):
			if !strings.HasPrefix(a, "~") {
				return 1
			}

			if !strings.HasPrefix(b, "~") {
				return -1
			}

			a, b = a[1:], b[1:]

			continue
		case strings.HasPrefix(a, "^") || strings.HasPrefix(b, "^"):
			if a == "" {
				return -1
			}

			if b == "" {
				return 1
			}

			if !strings.HasPrefix(a, "^") {
				return 1
			}

			if !strings.HasPrefix(b, "^") {
				return -1
			}

			a, b = a[1:], b[1:]

			continue
		}

		if a == "" || b == "" {
			break
		}

		numeric := isDigit(a[0])
		class := isRPMLetter

		if numeric {
			class = isDigit
		}

		var segmentA, segmentB string

		segmentA, a = splitWhile(a, class)
		segmentB, b = splitWhile(b, class)

		// Segments of different kinds: the numeric one is newer.
		if segmentB == "" {
			if numeric {
				return 1
			}

			return -1
		}

		var c int
		if numeric {
			c = compareDebNumbers(segmentA, segmentB)
		} else {
			c = strings.Compare(segmentA, segmentB)
		}

		if c != 0 {
			return c
		}
	}

	switch {
	case a == "" && b == "":
		return 0
	case a == "":
		return -1
	default:
		return 1
	}
}

func isRPMLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isRPMSeparator tells the characters rpm skips between segments: anything but ASCII letters,
// digits, ~ and ^.
func isRPMSeparator(r rune) bool {
	isAlnum := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')

	return !isAlnum && r != '~' && r != '^'
}
