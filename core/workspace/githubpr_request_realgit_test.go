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

package workspace_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uber/tango/core/git"
	"github.com/uber/tango/core/workspace"
	"go.uber.org/zap"
)

const _testSHALen = 40

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@test.com",
		// Isolate from host git config for hermeticity. In particular, a dev
		// image's system config can enable commit signing (gpg.format x509
		// with an external signing helper), which cannot run inside the bazel
		// test sandbox and fails every `git commit` with exit 128.
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s failed: %s", args, dir, string(out))
	return strings.TrimSpace(string(out))
}

func changeURI(prNumber, headSHA string) string {
	return fmt.Sprintf("github://github.com/test/repo/pull/%s/%s", prNumber, headSHA)
}

func setupBareRepoWithPR(t *testing.T, prContent string) (bareDir, baseSHA, prSHA string) {
	t.Helper()

	workDir := filepath.Join(t.TempDir(), "work")
	bareDir = filepath.Join(t.TempDir(), "bare.git")

	require.NoError(t, os.MkdirAll(workDir, 0o755))
	runGit(t, workDir, "init", "-b", "main")

	require.NoError(t, os.WriteFile(filepath.Join(workDir, "base.txt"), []byte("base"), 0o644))
	runGit(t, workDir, "add", "base.txt")
	runGit(t, workDir, "commit", "-m", "base commit")
	baseSHA = runGit(t, workDir, "rev-parse", "HEAD")

	runGit(t, workDir, "checkout", "-b", "pr-branch")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "pr.txt"), []byte(prContent), 0o644))
	runGit(t, workDir, "add", "pr.txt")
	runGit(t, workDir, "commit", "-m", "PR commit: "+prContent)
	prSHA = runGit(t, workDir, "rev-parse", "HEAD")

	runGit(t, t.TempDir(), "clone", "--bare", workDir, bareDir)
	runGit(t, workDir, "push", bareDir, "HEAD:refs/pull/1/head")
	runGit(t, bareDir, "branch", "-D", "pr-branch")

	return bareDir, baseSHA, prSHA
}

func cloneWorker(t *testing.T, bareDir, baseSHA string) string {
	t.Helper()
	workerDir := filepath.Join(t.TempDir(), "worker")
	runGit(t, t.TempDir(), "clone", bareDir, workerDir)
	runGit(t, workerDir, "checkout", baseSHA)
	runGit(t, workerDir, "config", "user.name", "test")
	runGit(t, workerDir, "config", "user.email", "test@test.com")
	// git.Interface subprocesses don't inherit runGit's config isolation, so
	// host-config commit signing must also be disabled repo-locally.
	runGit(t, workerDir, "config", "commit.gpgsign", "false")
	return workerDir
}

func advancePR(t *testing.T, bareDir, newContent string) {
	t.Helper()
	advanceDir := filepath.Join(t.TempDir(), "advance")
	runGit(t, t.TempDir(), "clone", bareDir, advanceDir)
	runGit(t, advanceDir, "fetch", "origin", "refs/pull/1/head:refs/pull/1/head")
	runGit(t, advanceDir, "checkout", "refs/pull/1/head")
	require.NoError(t, os.WriteFile(filepath.Join(advanceDir, "pr.txt"), []byte(newContent), 0o644))
	runGit(t, advanceDir, "add", "pr.txt")
	runGit(t, advanceDir, "commit", "-m", "advance PR")
	runGit(t, advanceDir, "push", bareDir, "HEAD:refs/pull/1/head")
}

func TestGitHubPR_RealGit_AppliesPinnedContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()

	bareDir, baseSHA, prSHA := setupBareRepoWithPR(t, "pr-content")
	require.Len(t, prSHA, _testSHALen)
	workerDir := cloneWorker(t, bareDir, baseSHA)

	req, err := workspace.NewRequest(changeURI("1", prSHA), git.New(workerDir, logger), bareDir, baseSHA, logger)
	require.NoError(t, err)
	require.NoError(t, req.Apply(ctx))

	content, err := os.ReadFile(filepath.Join(workerDir, "pr.txt"))
	require.NoError(t, err)
	assert.Equal(t, "pr-content", string(content))
}

func TestGitHubPR_RealGit_StableTreeAcrossPRAdvance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()

	bareDir, baseSHA, prSHA1 := setupBareRepoWithPR(t, "version-1")
	require.Len(t, prSHA1, _testSHALen)
	uri := changeURI("1", prSHA1)

	worker1 := cloneWorker(t, bareDir, baseSHA)
	g1 := git.New(worker1, logger)
	req1, err := workspace.NewRequest(uri, g1, bareDir, baseSHA, logger)
	require.NoError(t, err)
	require.NoError(t, req1.Apply(ctx))
	tree1, err := g1.RevParse(ctx, "HEAD^{tree}")
	require.NoError(t, err)

	advancePR(t, bareDir, "version-2")

	worker2 := cloneWorker(t, bareDir, baseSHA)
	g2 := git.New(worker2, logger)
	req2, err := workspace.NewRequest(uri, g2, bareDir, baseSHA, logger)
	require.NoError(t, err)
	require.NoError(t, req2.Apply(ctx))
	tree2, err := g2.RevParse(ctx, "HEAD^{tree}")
	require.NoError(t, err)

	assert.Equal(t, tree1, tree2, "the pinned head SHA must yield the same tree regardless of PR head advancement")

	content, err := os.ReadFile(filepath.Join(worker2, "pr.txt"))
	require.NoError(t, err)
	assert.Equal(t, "version-1", string(content), "the applied content must be the pinned version, not the advanced head")
}

func TestGitHubPR_RealGit_RejectsNonAncestorSHA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()

	bareDir, baseSHA, _ := setupBareRepoWithPR(t, "original")

	sideDir := filepath.Join(t.TempDir(), "side")
	runGit(t, t.TempDir(), "clone", bareDir, sideDir)
	runGit(t, sideDir, "checkout", "-b", "side", baseSHA)
	require.NoError(t, os.WriteFile(filepath.Join(sideDir, "other.txt"), []byte("different"), 0o644))
	runGit(t, sideDir, "add", "other.txt")
	runGit(t, sideDir, "commit", "-m", "side commit")
	sideSHA := runGit(t, sideDir, "rev-parse", "HEAD")
	runGit(t, sideDir, "push", bareDir, "HEAD:refs/heads/side")

	workerDir := cloneWorker(t, bareDir, baseSHA)
	req, err := workspace.NewRequest(changeURI("1", sideSHA), git.New(workerDir, logger), bareDir, baseSHA, logger)
	require.NoError(t, err)
	require.Error(t, req.Apply(ctx))
}

func TestWorkspace_RealGit_ComposesPinnedRequests(t *testing.T) {
	for _, mode := range []string{"edit", "delete", "three heads", "advanced base", "independent", "empty head", "already on base", "invalid redundant pin", "conflict", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			logger := zap.NewNop()
			source := t.TempDir()
			runGit(t, source, "init", "-b", "main")
			writeFile := func(name, content string) {
				require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte(content), 0o644))
			}
			commit := func(message string) string {
				runGit(t, source, "add", "-A")
				runGit(t, source, "commit", "--allow-empty", "-m", message)
				return runGit(t, source, "rev-parse", "HEAD")
			}
			writeFile("base.txt", "base\n")
			base := commit("base")
			runGit(t, source, "checkout", "-b", "first")
			if mode != "empty head" {
				writeFile("created.txt", "first\n")
			}
			if mode == "conflict" {
				writeFile("base.txt", "first\n")
			}
			heads := []string{commit("first")}
			runGit(t, source, "checkout", "-b", "second")
			switch mode {
			case "unrelated":
				runGit(t, source, "checkout", "--orphan", "unrelated")
				runGit(t, source, "rm", "-rf", ".")
				writeFile("unrelated.txt", "unrelated\n")
			case "delete":
				require.NoError(t, os.Remove(filepath.Join(source, "created.txt")))
				writeFile("stays.txt", "second\n")
			case "independent", "conflict":
				runGit(t, source, "checkout", "--detach", base)
				if mode == "conflict" {
					writeFile("base.txt", "second\n")
				} else {
					writeFile("independent.txt", "second\n")
				}
			default:
				writeFile("created.txt", "second\n")
			}
			heads = append(heads, commit("second"))
			expected := map[string]string{"base.txt": "base\n", "created.txt": "second\n"}
			switch mode {
			case "delete":
				delete(expected, "created.txt")
				expected["stays.txt"] = "second\n"
			case "independent":
				expected["created.txt"] = "first\n"
				expected["independent.txt"] = "second\n"
			case "three heads":
				writeFile("created.txt", "third\n")
				heads = append(heads, commit("third"))
				expected["created.txt"] = "third\n"
			case "advanced base":
				runGit(t, source, "checkout", "main")
				writeFile("trunk.txt", "advanced\n")
				base = commit("advance trunk")
				expected["trunk.txt"] = "advanced\n"
			case "already on base":
				base = heads[0]
			}

			// Construct the expected content independently of request application.
			runGit(t, source, "checkout", "--detach", base)
			for _, name := range []string{"base.txt", "created.txt", "stays.txt", "independent.txt", "trunk.txt"} {
				if content, ok := expected[name]; ok {
					writeFile(name, content)
				} else if err := os.Remove(filepath.Join(source, name)); err != nil {
					require.True(t, os.IsNotExist(err), "%v", err)
				}
			}
			commit("expected content")
			expectedTree := runGit(t, source, "rev-parse", "HEAD^{tree}")
			bare := filepath.Join(t.TempDir(), "remote.git")
			runGit(t, t.TempDir(), "clone", "--bare", source, bare)
			for i, head := range heads {
				runGit(t, source, "push", bare, fmt.Sprintf("%s:refs/pull/%d/head", head, i+1))
			}
			if mode == "invalid redundant pin" {
				runGit(t, source, "push", "--force", bare, fmt.Sprintf("%s:refs/pull/1/head", base))
			}
			worker := cloneWorker(t, bare, base)
			g := git.New(worker, logger)
			w := workspace.NewWorkspace(workspace.WorkspaceParams{Path: worker, Git: g, Logger: logger})
			var requests []workspace.Request
			for i, head := range heads {
				request, err := workspace.NewRequest(changeURI(fmt.Sprint(i+1), head), g, bare, base, logger)
				require.NoError(t, err)
				requests = append(requests, request)
			}
			err := w.ApplyRequests(ctx, requests)
			if mode == "conflict" || mode == "invalid redundant pin" || mode == "unrelated" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, expectedTree, runGit(t, worker, "rev-parse", "HEAD^{tree}"))
		})
	}
}
