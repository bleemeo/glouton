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

// nonSensitiveKeys are names holding "key" that don't hold a secret.
var nonSensitiveKeys = []string{"pubkey", "publickey", "public-key", "public_key", "keyfile", "key-file", "key_file"} //nolint:gochecknoglobals

// isSensitive returns whether the environment variable key might hold a secret: whether config.IsSecret
// matches it, case ignored, once the nonSensitiveKeys are removed.
func isSensitive(key string) bool {
	key = strings.ToLower(key)

	for _, nonSensitive := range nonSensitiveKeys {
		key = strings.ReplaceAll(key, nonSensitive, "")
	}

	return config.IsSecret(key)
}
