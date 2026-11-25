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

package synchronizer

import (
	"testing"
	"time"

	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
)

func TestLongDisableMessage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 9, 8, 30, 0, 0, time.UTC)

	tests := []struct {
		name          string
		previousUntil time.Time
		newUntil      time.Time
		want          string
	}{
		{
			name:     "long disable",
			newUntil: now.Add(4*24*time.Hour + 13*time.Hour + 44*time.Minute + 13*time.Second),
			want: "Synchronization with Bleemeo Cloud platform is disabled until 2026-11-13T22:14:13Z (for 109h44m13s) " +
				"due to 'authentication error with Bleemeo API'",
		},
		{
			name:     "short disable",
			newUntil: now.Add(longDisableLogThreshold - time.Second),
		},
		{
			name:          "deadline unchanged",
			previousUntil: now.Add(time.Hour),
			newUntil:      now.Add(time.Hour),
		},
		{
			name:          "deadline extended",
			previousUntil: now.Add(time.Hour),
			newUntil:      now.Add(2 * time.Hour),
			want: "Synchronization with Bleemeo Cloud platform is disabled until 2026-11-09T10:30:00Z (for 2h0m0s) " +
				"due to 'authentication error with Bleemeo API'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := longDisableMessage(tt.previousUntil, tt.newUntil, bleemeoTypes.DisableAuthenticationError, now)
			if got != tt.want {
				t.Errorf("longDisableMessage() =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}
