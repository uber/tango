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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	pb "github.com/uber/tango/tangopb"
)

// TestIntegration_PinnedStack checks the net target graph through the real RPC,
// native workspace, Git, and Bazel paths without a live hosting-service fixture.
func TestIntegration_PinnedStack(t *testing.T) {
	for key, value := range map[string]string{
		"GIT_AUTHOR_NAME": "test", "GIT_AUTHOR_EMAIL": "test@example.com",
		"GIT_COMMITTER_NAME": "test", "GIT_COMMITTER_EMAIL": "test@example.com",
		"GIT_CONFIG_SYSTEM": "/dev/null", "GIT_CONFIG_GLOBAL": "/dev/null",
		"TANGO_GRAPH_FORMAT": "tgb",
	} {
		t.Setenv(key, value)
	}
	source := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = source
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, output)
		return strings.TrimSpace(string(output))
	}
	writeFile := func(name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte(content), 0o644))
	}
	commit := func(message string) string {
		t.Helper()
		runGit("add", "-A")
		runGit("commit", "-m", message)
		return runGit("rev-parse", "HEAD")
	}
	runGit("init", "-b", "main")
	writeFile("MODULE.bazel", "module(name = \"stack_fixture\")\n")
	writeFile(".bazelversion", "8.9.0\n")
	writeFile(".bazelrc", "")
	baseTargets := "filegroup(name = \"base\", srcs = [\"base.txt\"])\nfilegroup(name = \"trunk\", srcs = [\"trunk.txt\"])\n"
	writeFile("BUILD.bazel", baseTargets)
	writeFile("base.txt", "base\n")
	writeFile("trunk.txt", "old trunk\n")
	base := commit("base")
	runGit("checkout", "-b", "first")
	writeFile("created.txt", "first\n")
	writeFile("BUILD.bazel", baseTargets+"filegroup(name = \"created\", srcs = [\"created.txt\"])\n")
	firstHead := commit("first adds a target")
	runGit("checkout", "-b", "second")
	require.NoError(t, os.Remove(filepath.Join(source, "created.txt")))
	writeFile("survivor.txt", "second\n")
	writeFile("BUILD.bazel", baseTargets+"filegroup(name = \"survivor\", srcs = [\"survivor.txt\"])\n")
	secondHead := commit("second replaces the target")
	runGit("checkout", "main")
	writeFile("trunk.txt", "advanced trunk\n")
	advancedBase := commit("advance trunk")
	require.NotEqual(t, base, advancedBase)
	remote := filepath.Join(t.TempDir(), "fixture.git")
	runGit("clone", "--bare", source, remote)
	runGit("push", remote, firstHead+":refs/pull/1/head", secondHead+":refs/pull/2/head")

	client := newClient(t, startServer(t, remote))
	withStack := buildDesc(remote, advancedBase)
	withStack.Requests = []*pb.Request{
		{Url: fmt.Sprintf("github://github.com/test/repo/pull/1/%s", firstHead)},
		{Url: fmt.Sprintf("github://github.com/test/repo/pull/2/%s", secondHead)},
	}
	changed := getChangedTargets(t, client, buildDesc(remote, advancedBase), withStack)
	assert.ElementsMatch(t, []string{"//:survivor", "//:survivor.txt"}, changed.ByType[pb.CHANGE_TYPE_NEW])
	assert.Empty(t, changed.ByType[pb.CHANGE_TYPE_DELETED])
	assert.ElementsMatch(t, []string{"//:BUILD.bazel"}, changed.ByType[pb.CHANGE_TYPE_CHANGED],
		"only the build file changes; advanced trunk and unchanged base must be retained")
}
