// Copyright (c) 2026 Uber Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package integration_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uber-go/tally"
	pb "github.com/uber/tango/tangopb"
	"go.uber.org/zap/zaptest"
)

const (
	_itgApplicableMetric = "orchestrator.get_target_graph.itg_applicable"
	_itgDurationMetric   = "orchestrator.get_target_graph.itg_compute_duration"
	_itgFallbackMetric   = "orchestrator.get_target_graph.itg_fallback_duration"
)

// graphEdges fetches the target graph for build and returns every target name
// mapped to its sorted direct dependency names.
func graphEdges(t *testing.T, client pb.TangoYARPCClient, build *pb.BuildDescription) map[string][]string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	stream, err := client.GetTargetGraph(ctx, &pb.GetTargetGraphRequest{BuildDescription: build})
	require.NoError(t, err, "failed to initiate GetTargetGraph stream")

	raw := drainTargetGraphStream(t, stream)
	require.NotNil(t, raw.metadata, "expected metadata in response")
	names := raw.metadata.GetTargetIdMapping()

	edges := make(map[string][]string, len(raw.targets))
	for _, tgt := range raw.targets {
		deps := make([]string, 0, len(tgt.DirectDependencies))
		for _, id := range tgt.DirectDependencies {
			deps = append(deps, names[id])
		}
		sort.Strings(deps)
		edges[names[tgt.Id]] = deps
	}
	return edges
}

func counterValue(scope tally.TestScope, name string) int64 {
	var total int64
	for _, c := range scope.Snapshot().Counters() {
		if c.Name() == name && c.Tags()["repo"] == "integration-repository" {
			total += c.Value()
		}
	}
	return total
}

func durationSamples(scope tally.TestScope, name string) int {
	var n int
	for _, h := range scope.Snapshot().Histograms() {
		if h.Name() != name || h.Tags()["repo"] != "integration-repository" {
			continue
		}
		for _, count := range h.Durations() {
			n += int(count)
		}
	}
	return n
}

// fixtureWithSourceEdit clones remote at base into a temporary repository and
// commits a one-line edit to an existing source file on top of it. It returns
// the repository path, usable as a remote, and the new commit's SHA.
//
// The shared fixture's head commit adds BUILD files under directories that are
// not packages, which resolves to the root package and always needs a full
// query. A source-only edit is the case the incremental graph serves.
func fixtureWithSourceEdit(t *testing.T, remote, base string) (string, string) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "repo")
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=tango", "-c", "user.email=tango@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return string(out)
	}

	out, err := exec.Command("git", "clone", "--quiet", remote, dir).CombinedOutput()
	require.NoError(t, err, "git clone: %s", out)
	runGit("checkout", "--quiet", "--detach", base)

	src := filepath.Join(dir, "pkg", "strutil", "strutil.go")
	f, err := os.OpenFile(src, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString("\n// An edit that changes no targets or dependencies.\nvar _ = 0\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	runGit("commit", "--quiet", "--all", "--message", "edit strutil")
	// A branch keeps the commit reachable for clones of this repository.
	runGit("branch", "itg-head")
	return dir, strings.TrimSpace(runGit("rev-parse", "HEAD"))
}

// TestIntegration_ITG verifies that, with itg_enabled, the graph at the head
// revision is derived incrementally from the base revision's seeded graph and
// has the same targets and edges as a full query.
func TestIntegration_ITG(t *testing.T) {
	base := fixtureBaseSHA(t)
	remote, head := fixtureWithSourceEdit(t, repoRemote(t), base)

	scope := tally.NewTestScope("", nil)
	itgAddr, itgStore := startServerWithOptions(t, remote, zaptest.NewLogger(t), serverOptions{ITGEnabled: true, Scope: scope})
	itgClient := newClient(t, itgAddr)

	// The first request seeds the ITG cache for the base revision in the
	// background.
	graphEdges(t, itgClient, buildDesc(remote, base))
	require.Eventually(t, func() bool {
		keys, err := itgStore.List(context.Background(), "itg/")
		return err == nil && len(keys) > 0
	}, time.Minute, 100*time.Millisecond, "expected the base graph to be seeded in the ITG cache")

	// The seeding request ran against a cold cache, so it counts as a fallback.
	fallbacksBeforeHead := durationSamples(scope, _itgFallbackMetric)

	itgEdges := graphEdges(t, itgClient, buildDesc(remote, head))

	assert.GreaterOrEqual(t, counterValue(scope, _itgApplicableMetric), int64(1))
	assert.Equal(t, 1, durationSamples(scope, _itgDurationMetric), "head request should be computed incrementally")
	assert.Equal(t, fallbacksBeforeHead, durationSamples(scope, _itgFallbackMetric), "head request should not fall back to the full query")

	fullAddr := startServer(t, remote)
	fullEdges := graphEdges(t, newClient(t, fullAddr), buildDesc(remote, head))
	assert.Equal(t, fullEdges, itgEdges, "incremental graph must match the full-query graph")
}
