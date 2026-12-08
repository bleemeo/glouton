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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// HashPrefix prefixes the hex SHA-256 of a content hash.
const HashPrefix = "sha256:"

// ContentHash is the hash of what the document says about the host, so that time alone never
// changes it (contract §3): the SHA-256 of the canonical JSON of the normalized document
// without content_hash, generated_at, collector and package_manager.metadata_refreshed_at.
// The canonical JSON has its object keys sorted, no insignificant space and no HTML escaping.
func ContentHash(doc Document) (string, error) {
	// A deep copy: the document shares its lists with the caller, and Normalize sorts them.
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("encode the document: %w", err)
	}

	var clone Document

	if err := json.Unmarshal(raw, &clone); err != nil {
		return "", fmt.Errorf("copy the document: %w", err)
	}

	clone.Normalize()
	clone.PackageManager.MetadataRefreshedAt = nil

	// Through a generic value: maps are encoded with their keys sorted, struct fields are not.
	raw, err = json.Marshal(clone)
	if err != nil {
		return "", fmt.Errorf("encode the document: %w", err)
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	var generic map[string]any

	if err := decoder.Decode(&generic); err != nil {
		return "", fmt.Errorf("decode the document: %w", err)
	}

	delete(generic, "content_hash")
	delete(generic, "generated_at")
	delete(generic, "collector")

	var canonical bytes.Buffer

	encoder := json.NewEncoder(&canonical)
	encoder.SetEscapeHTML(false)

	if err := encoder.Encode(generic); err != nil {
		return "", fmt.Errorf("encode the canonical document: %w", err)
	}

	// Encode ends with a newline, which is not part of the canonical form.
	sum := sha256.Sum256(bytes.TrimSuffix(canonical.Bytes(), []byte("\n")))

	return HashPrefix + hex.EncodeToString(sum[:]), nil
}
