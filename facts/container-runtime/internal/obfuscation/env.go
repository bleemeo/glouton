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

package obfuscation

import (
	"strings"

	"github.com/bleemeo/glouton/config"
)

// ObfuscateEnv replaces in place the values of the keys that might be sensitive with '*****',
// and the credentials and secret query parameters of the other values that are URLs.
func ObfuscateEnv(env []string) {
	for i, e := range env {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key, value := parts[0], parts[1]
		if value == "" {
			continue
		}

		if isSensitive(key) {
			env[i] = key + "=" + config.CensoredValue
		} else {
			env[i] = key + "=" + config.CensorURLSecrets(value)
		}
	}
}
