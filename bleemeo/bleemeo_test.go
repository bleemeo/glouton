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

package bleemeo

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/bleemeo/glouton/agent/state"
	"github.com/bleemeo/glouton/bleemeo/types"
	"github.com/bleemeo/glouton/config"
)

// TestRunInvalidAPIBase checks that Run returns the error of the synchronizer when the API URL is invalid.
func TestRunInvalidAPIBase(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	st, err := state.Load(filepath.Join(dir, "state.json"), filepath.Join(dir, "state.cache.json"))
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{}
	cfg.Bleemeo.APIBase = "https://api.bleemeo.com /"

	c, err := New(types.GlobalOption{
		Config:           cfg,
		State:            st,
		SNMPOnlineTarget: func() int { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	start := time.Now()

	err = c.Run(ctx)
	if err == nil {
		t.Fatal("Run returned no error")
	}

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Run returned after %s, want at once", elapsed.Round(time.Second))
	}
}
