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

package logger

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestUseFileName checks the log is written to the configured file name.
func TestUseFileName(t *testing.T) {
	names := []string{
		"glouton.log",
		"catalog.log",
		"blog.log",
		"agent-log.log",
		"log.log",
		"output.txt",
		"glouton",
	}

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

			var c config

			if err := c.useFile(filepath.Join(dir, name)); err != nil {
				t.Fatalf("useFile() failed: %v", err)
			}

			writer, ok := c.writer.(*rotatingLogs)
			if !ok {
				t.Fatalf("writer is a %T, want a *rotatingLogs", c.writer)
			}

			t.Cleanup(func() { _ = writer.fd.Close() })

			if _, err := writer.Write([]byte("message\n")); err != nil {
				t.Fatalf("Write() failed: %v", err)
			}

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}

			files := make([]string, 0, len(entries))
			for _, entry := range entries {
				files = append(files, entry.Name())
			}

			if !slices.Equal(files, []string{name}) {
				t.Errorf("files written = %v, want [%s]", files, name)
			}
		})
	}
}
