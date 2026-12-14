// Copyright (c) 2025 Uber Technologies, Inc.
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

package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"pgregory.net/rapid"
)

type runnerCall struct {
	kind  string // "run" | "output" | "runWithStdin" | "stream"
	dir   string
	name  string
	args  []string
	stdin []byte
}

type mockRunner struct {
	calls []runnerCall
	out   []byte
	err   error
	// returnCtxErr, if true, makes run/output/runWithStdin return ctx.Err()
	// instead of err — simulating what an exec-based runner returns when
	// its command is killed by a canceled/expired context.
	returnCtxErr bool
}

func (m *mockRunner) run(ctx context.Context, dir string, name string, args ...string) error {
	m.calls = append(m.calls, runnerCall{kind: "run", dir: dir, name: name, args: append([]string(nil), args...)})
	if m.returnCtxErr {
		return ctx.Err()
	}
	return m.err
}
func (m *mockRunner) output(ctx context.Context, dir string, name string, args ...string) ([]byte, error) {
	m.calls = append(m.calls, runnerCall{kind: "output", dir: dir, name: name, args: append([]string(nil), args...)})
	if m.returnCtxErr {
		return nil, ctx.Err()
	}
	return append([]byte(nil), m.out...), m.err
}
func (m *mockRunner) runWithStdin(ctx context.Context, dir string, name string, stdin []byte, args ...string) error {
	m.calls = append(m.calls, runnerCall{kind: "runWithStdin", dir: dir, name: name, args: append([]string(nil), args...), stdin: append([]byte(nil), stdin...)})
	if m.returnCtxErr {
		return ctx.Err()
	}
	return m.err
}

func (m *mockRunner) stream(ctx context.Context, dir string, name string, args []string, fn func(io.Reader) error) error {
	m.calls = append(m.calls, runnerCall{kind: "stream", dir: dir, name: name, args: append([]string(nil), args...)})
	if m.returnCtxErr {
		return ctx.Err()
	}
	if m.err != nil {
		return m.err
	}
	return fn(bytes.NewReader(m.out))
}

func TestCheckout_wrapsErrTimeoutWhenTimeoutElapses(t *testing.T) {
	// A parent deadline already in the past causes the derived timeout
	// context to be immediately Done with context.DeadlineExceeded, before
	// the runner is even invoked.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
	defer cancel()
	m := &mockRunner{returnCtxErr: true}
	g := &impl{directory: "/repo", runner: m}
	err := g.Checkout(ctx, "feature")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrTimeout)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestCheckout_doesNotWrapErrTimeoutOnParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := &mockRunner{returnCtxErr: true}
	g := &impl{directory: "/repo", runner: m}
	err := g.Checkout(ctx, "feature")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTimeout)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestWrapError_marksFatalExitCodesAsErrFatal(t *testing.T) {
	tests := []struct {
		name      string
		exitCode  int
		wantFatal bool
	}{
		{name: "fatal error exit code", exitCode: 128, wantFatal: true},
		{name: "usage error exit code", exitCode: 129, wantFatal: true},
		{name: "generic/conditional exit code", exitCode: 1, wantFatal: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runErr := exec.Command("sh", "-c", fmt.Sprintf("exit %d", tt.exitCode)).Run()
			require.Error(t, runErr)

			err := wrapError(context.Background(), []string{"checkout", "feature"}, runErr)
			require.Error(t, err)
			if tt.wantFatal {
				assert.ErrorIs(t, err, ErrFatal)
			} else {
				assert.NotErrorIs(t, err, ErrFatal)
			}
		})
	}
}

func TestClone_usesRunnerWithDirAndArgs(t *testing.T) {
	m := &mockRunner{}
	g := &impl{directory: "/repo", runner: m}
	require.NoError(t, g.Clone(context.Background(), "target", "/dest", "--depth=1"))
	require.Len(t, m.calls, 1)
	c := m.calls[0]
	require.Equal(t, "run", c.kind)
	require.Equal(t, "/repo", c.dir)
	require.Equal(t, "git", c.name)
	assert.EqualValues(t, []string{"clone", "--depth=1", "target", "/dest"}, c.args)
}

func TestCheckout_usesDashCAndRunner(t *testing.T) {
	m := &mockRunner{}
	g := &impl{directory: "/repo", runner: m}
	require.NoError(t, g.Checkout(context.Background(), "feature", "--force"))
	require.Len(t, m.calls, 1)
	c := m.calls[0]
	assert.EqualValues(t, []string{"checkout", "feature", "--force"}, c.args)
}

func TestFetch_callsRunnerWithDir(t *testing.T) {
	m := &mockRunner{}
	g := &impl{directory: "/repo", runner: m}
	require.NoError(t, g.Fetch(context.Background(), "origin", "refs/heads/main"))
	require.Len(t, m.calls, 1)
	c := m.calls[0]
	require.Equal(t, "run", c.kind)
	require.Equal(t, "/repo", c.dir)
	require.True(t, reflect.DeepEqual([]string{"fetch", "origin", "refs/heads/main"}, c.args))
}

func TestDiff_returnsRunnerOutput(t *testing.T) {
	m := &mockRunner{out: []byte("diff-output")}
	g := &impl{directory: "/repo", runner: m}
	out, err := g.Diff(context.Background(), "base", "head", "--name-only")
	require.NoError(t, err)
	require.Equal(t, []byte("diff-output"), out)
	require.Len(t, m.calls, 1)
	c := m.calls[0]
	require.Equal(t, "output", c.kind)
	require.Equal(t, "/repo", c.dir)
	require.True(t, reflect.DeepEqual([]string{"diff", "base", "head", "--name-only"}, c.args))
}

func TestApplyPatch_passesPatchViaStdin(t *testing.T) {
	m := &mockRunner{}
	g := &impl{directory: "/repo", runner: m}
	patch := []byte("fake-patch")
	require.NoError(t, g.ApplyPatch(context.Background(), patch))
	require.Len(t, m.calls, 1)
	c := m.calls[0]
	require.Equal(t, "runWithStdin", c.kind)
	require.Equal(t, "/repo", c.dir)
	require.Equal(t, "git", c.name)
	require.True(t, reflect.DeepEqual([]string{"apply", "--3way", "--whitespace", "nowarn", "--index", "-"}, c.args))
	require.True(t, reflect.DeepEqual(patch, c.stdin))
}

func TestMerge_preservesOptionsAndError(t *testing.T) {
	wantErr := errors.New("merge failed")
	m := &mockRunner{err: wantErr}
	g := &impl{directory: "/repo", runner: m}
	err := g.Merge(context.Background(), "pinned-head", "--no-ff", "--strategy=ort")
	require.ErrorIs(t, err, wantErr)
	require.Len(t, m.calls, 1)
	assert.Equal(t, runnerCall{kind: "run", dir: "/repo", name: "git",
		args: []string{"merge", "--no-ff", "--strategy=ort", "--", "pinned-head"}}, m.calls[0])
}

func TestRevParse_returnsStringFromRunner(t *testing.T) {
	m := &mockRunner{out: []byte("abc123\n")}
	g := &impl{directory: "/repo", runner: m}
	got, err := g.RevParse(context.Background(), "HEAD")
	require.NoError(t, err)
	require.Equal(t, "abc123", got)
	require.Len(t, m.calls, 1)
	c := m.calls[0]
	require.Equal(t, "output", c.kind)
	require.Equal(t, "/repo", c.dir)
	require.True(t, reflect.DeepEqual([]string{"rev-parse", "HEAD"}, c.args))
}

func TestCommit_usesRunnerWithDirAndArgs(t *testing.T) {
	m := &mockRunner{}
	g := &impl{directory: "/repo", runner: m}
	require.NoError(t, g.Commit(context.Background(), "commit message"))
	require.Len(t, m.calls, 1)
	c := m.calls[0]
	require.Equal(t, "run", c.kind)
	require.Equal(t, "/repo", c.dir)
	require.Equal(t, "git", c.name)
	assert.EqualValues(t, []string{"commit", "-am", "commit message"}, c.args)
}

func TestSubmoduleUpdate_usesRunnerWithDirAndArgs(t *testing.T) {
	m := &mockRunner{}
	g := &impl{directory: "/repo", runner: m}
	require.NoError(t, g.SubmoduleUpdate(context.Background()))
	require.Len(t, m.calls, 1)
	c := m.calls[0]
	require.Equal(t, "run", c.kind)
	require.Equal(t, "/repo", c.dir)
	require.Equal(t, "git", c.name)
	assert.EqualValues(t, []string{"submodule", "update", "--init", "--recursive"}, c.args)
}

func TestRestoreWorktree_usesDestructiveCleanupSequence(t *testing.T) {
	m := &mockRunner{out: []byte(" M tracked.txt\n")}
	require.NoError(t, restoreWorktree(context.Background(), "/repo", m))

	require.Len(t, m.calls, 6)
	assert.Equal(t, "output", m.calls[0].kind)
	assert.EqualValues(t, []string{"status", "--porcelain", "--untracked-files=all", "--ignored", "--ignore-submodules=none"}, m.calls[0].args)
	assert.EqualValues(t, []string{"reset", "--hard", "HEAD"}, m.calls[1].args)
	assert.EqualValues(t, []string{"clean", "-ffdx"}, m.calls[2].args)
	assert.EqualValues(t, []string{"submodule", "foreach", "--recursive", "git", "reset", "--hard", "HEAD"}, m.calls[3].args)
	assert.EqualValues(t, []string{"submodule", "foreach", "--recursive", "git", "clean", "-ffdx"}, m.calls[4].args)
	assert.EqualValues(t, []string{"submodule", "update", "--init", "--recursive", "--force"}, m.calls[5].args)
	for _, call := range m.calls[1:] {
		assert.Equal(t, "run", call.kind)
		assert.Equal(t, "/repo", call.dir)
		assert.Equal(t, "git", call.name)
	}
}

func TestRestoreWorktree_skipsCleanupWhenAlreadyClean(t *testing.T) {
	m := &mockRunner{}
	require.NoError(t, restoreWorktree(context.Background(), "/repo", m))

	require.Len(t, m.calls, 1)
	assert.Equal(t, "output", m.calls[0].kind)
	assert.Equal(t, "/repo", m.calls[0].dir)
	assert.Equal(t, "git", m.calls[0].name)
	assert.EqualValues(t, []string{"status", "--porcelain", "--untracked-files=all", "--ignored", "--ignore-submodules=none"}, m.calls[0].args)
}

func TestRestoreWorktree_removesTrackedAndUntrackedChanges(t *testing.T) {
	repoDir := t.TempDir()
	runGit(t, repoDir, "init")
	runGit(t, repoDir, "config", "user.email", "test@example.com")
	runGit(t, repoDir, "config", "user.name", "Test User")
	runGit(t, repoDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("ignored.txt\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("original\n"), 0o644))
	runGit(t, repoDir, "add", ".gitignore", "tracked.txt")
	runGit(t, repoDir, "commit", "-m", "initial")

	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("dirty\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "untracked.txt"), []byte("untracked\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "ignored.txt"), []byte("ignored\n"), 0o644))
	runGit(t, repoDir, "add", "tracked.txt")

	require.NoError(t, RestoreWorktree(context.Background(), repoDir))

	content, err := os.ReadFile(filepath.Join(repoDir, "tracked.txt"))
	require.NoError(t, err)
	assert.Equal(t, "original\n", string(content))
	assert.NoFileExists(t, filepath.Join(repoDir, "untracked.txt"))
	assert.NoFileExists(t, filepath.Join(repoDir, "ignored.txt"))

	cmd := exec.Command("git", "status", "--porcelain", "--untracked-files=all")
	cmd.Dir = repoDir
	output, err := cmd.Output()
	require.NoError(t, err)
	assert.Empty(t, output)
}

func TestDiffWithStatus_parsesNameStatusOutput(t *testing.T) {
	tests := []struct {
		name    string
		output  []byte
		want    []DiffEntry
		wantErr bool
	}{
		{
			name:   "modified and added files",
			output: []byte("M\x00src/foo.go\x00A\x00src/bar.go\x00"),
			want: []DiffEntry{
				{Status: "M", Path: "src/foo.go"},
				{Status: "A", Path: "src/bar.go"},
			},
		},
		{
			name:   "rename uses destination path",
			output: []byte("R100\x00old/path.go\x00new/path.go\x00"),
			want:   []DiffEntry{{Status: "R", Path: "new/path.go"}},
		},
		{
			name:   "empty diff returns nil",
			output: []byte(""),
			want:   nil,
		},
		{
			name:    "runner error propagates",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var runErr error
			if tt.wantErr {
				runErr = errors.New("git error")
			}
			m := &mockRunner{out: tt.output, err: runErr}
			g := &impl{directory: "/repo", runner: m}
			got, err := g.DiffWithStatus(context.Background(), "base", "head")
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGetCommitTimeSecond_parsesUnixTimestamp(t *testing.T) {
	m := &mockRunner{out: []byte("1700000000\n")}
	g := &impl{directory: "/repo", runner: m}
	got, err := g.GetCommitTimeSecond(context.Background(), "HEAD")
	require.NoError(t, err)
	assert.Equal(t, int64(1700000000), got)
	require.Len(t, m.calls, 1)
	assert.EqualValues(t, []string{"log", "-1", "--format=%ct", "HEAD"}, m.calls[0].args)
}

func TestGetCommitTimeSecond_errorPropagates(t *testing.T) {
	m := &mockRunner{err: assert.AnError}
	g := &impl{directory: "/repo", runner: m}
	_, err := g.GetCommitTimeSecond(context.Background(), "HEAD")
	require.Error(t, err)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestDefaultGit_FileHashes(t *testing.T) {
	tests := []struct {
		name       string
		giveOutput []byte
		wantHashes map[string][]byte
		wantError  error
	}{
		{
			name: "happy case",
			giveOutput: []byte(
				"100644 blob d236\tfile1\x00100644 blob 9bcc\tfile2\x00"),
			wantHashes: map[string][]byte{
				"file1": []byte{0xd2, 0x36},
				"file2": []byte{0x9b, 0xcc},
			},
		},
		{
			name:       "ignore bad format",
			giveOutput: []byte("100644 blob d236 file1\x00"),
			wantHashes: map[string][]byte{},
		},
		{
			name:       "ignore bad hex",
			giveOutput: []byte("100644 blob not_a_hex\tfile1\x00"),
			wantHashes: map[string][]byte{},
		},
		{
			name:      "git error",
			wantError: assert.AnError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			m := &mockRunner{}
			g := &impl{
				directory: "/repo",
				runner:    m,
				logger:    zap.NewNop(),
			}
			m.out = tt.giveOutput
			m.err = tt.wantError
			gotHashes, err := g.FileHashes(ctx, tt.name)
			if tt.wantError != nil {
				require.Error(t, err)
				assert.ErrorIs(t, err, tt.wantError)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantHashes, gotHashes)
		})
	}
}

func TestWalkTree(t *testing.T) {
	const output = "100644 blob d236\tfile1\x00120000 blob 9bcc\tlink with space\x00160000 commit ab12\tsub\x00" +
		"100644 blob zz\tbad hex\x00100644 blob d236 no tab\x00100644 blob 0a0b\tnew\nline"
	want := []TreeEntry{
		{Path: "file1", Mode: "100644", Hash: []byte{0xd2, 0x36}},
		{Path: "link with space", Mode: "120000", Hash: []byte{0x9b, 0xcc}},
		{Path: "sub", Mode: "160000", Hash: []byte{0xab, 0x12}},
		{Path: "new\nline", Mode: "100644", Hash: []byte{0x0a, 0x0b}},
	}

	t.Run("passes every well-formed entry in order", func(t *testing.T) {
		m := &mockRunner{out: []byte(output)}
		g := &impl{directory: "/repo", runner: m, logger: zap.NewNop()}
		var got []TreeEntry
		require.NoError(t, g.WalkTree(context.Background(), "HEAD", func(e TreeEntry) error {
			got = append(got, e)
			return nil
		}))
		assert.Equal(t, want, got)
		require.Len(t, m.calls, 1)
		assert.Equal(t, []string{"ls-tree", "--full-tree", "-r", "-z", "HEAD"}, m.calls[0].args)
	})

	t.Run("returns the callback error unwrapped and stops", func(t *testing.T) {
		g := &impl{directory: "/repo", runner: &mockRunner{out: []byte(output)}, logger: zap.NewNop()}
		stop := errors.New("stop")
		calls := 0
		err := g.WalkTree(context.Background(), "HEAD", func(TreeEntry) error {
			calls++
			return stop
		})
		assert.Same(t, stop, err)
		assert.Equal(t, 1, calls)
	})

	t.Run("wraps a git failure", func(t *testing.T) {
		g := &impl{directory: "/repo", runner: &mockRunner{err: assert.AnError}, logger: zap.NewNop()}
		err := g.WalkTree(context.Background(), "nosuchref", func(TreeEntry) error { return nil })
		require.ErrorIs(t, err, assert.AnError)
		assert.ErrorContains(t, err, "git ls-tree --full-tree -r -z nosuchref")
	})

	t.Run("rejects a record over the size limit", func(t *testing.T) {
		long := "100644 blob d236\t" + strings.Repeat("a", _maxTreeRecordBytes)
		g := &impl{directory: "/repo", runner: &mockRunner{out: []byte(long)}, logger: zap.NewNop()}
		err := g.WalkTree(context.Background(), "HEAD", func(TreeEntry) error { return nil })
		require.ErrorIs(t, err, bufio.ErrTooLong)
	})
}

func TestWalkTree_realGit(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "--quiet")
	runGit(t, repo, "config", "user.email", "tango-test@example.com")
	runGit(t, repo, "config", "user.name", "Tango Test")
	runGit(t, repo, "config", "commit.gpgsign", "false")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "real"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "real", "f.txt"), []byte("x"), 0o644))
	require.NoError(t, os.Symlink("real", filepath.Join(repo, "alias")))
	runGit(t, repo, "add", "--all")
	runGit(t, repo, "commit", "--quiet", "-m", "init")

	modes := map[string]string{}
	require.NoError(t, New(repo, zap.NewNop()).WalkTree(t.Context(), "HEAD", func(e TreeEntry) error {
		modes[e.Path] = e.Mode
		return nil
	}))
	assert.Equal(t, map[string]string{"alias": "120000", "real/f.txt": "100644"}, modes)

	err := New(repo, zap.NewNop()).WalkTree(t.Context(), "nosuchref", func(TreeEntry) error { return nil })
	require.ErrorIs(t, err, ErrFatal)
}

func TestGitPathnames_roundTripAcrossRealGitBoundary(t *testing.T) {
	paths := []string{
		"file .txt",
		"file\tname.txt",
		"file\"name.txt",
		"file\\name.txt",
		"nested/é雪.txt",
	}
	repo := t.TempDir()

	runGit(t, repo, "init", "--quiet")
	runGit(t, repo, "config", "user.email", "tango-test@example.com")
	runGit(t, repo, "config", "user.name", "Tango Test")
	// A dev image's system git config can enable commit signing, which cannot
	// run inside the bazel test sandbox; repo-local config overrides it for
	// every git subprocess touching this repo.
	runGit(t, repo, "config", "commit.gpgsign", "false")
	runGit(t, repo, "commit", "--quiet", "--allow-empty", "-m", "base")
	for _, path := range paths {
		absolutePath := filepath.Join(repo, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(absolutePath), 0o755))
		require.NoError(t, os.WriteFile(absolutePath, []byte(path), 0o644))
	}
	runGit(t, repo, "add", "--all")
	runGit(t, repo, "commit", "--quiet", "-m", "paths")

	client := New(repo, zap.NewNop())
	diff, err := client.DiffWithStatus(t.Context(), "HEAD^", "HEAD")
	require.NoError(t, err)
	diffPaths := make(map[string]string, len(diff))
	for _, entry := range diff {
		diffPaths[entry.Path] = entry.Status
	}

	hashes, err := client.FileHashes(t.Context(), "HEAD")
	require.NoError(t, err)
	hashPaths := make(map[string]struct{}, len(hashes))
	for path := range hashes {
		hashPaths[path] = struct{}{}
	}

	wantDiffPaths := make(map[string]string, len(paths))
	wantHashPaths := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		wantDiffPaths[path] = "A"
		wantHashPaths[path] = struct{}{}
	}
	require.Equal(t, wantDiffPaths, diffPaths, "DiffWithStatus must preserve exact paths")
	require.Equal(t, wantHashPaths, hashPaths, "FileHashes must preserve exact paths")
}

func TestDiffWithStatus_reportsRenameAsDeleteAndAdd(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "--quiet")
	runGit(t, repo, "config", "user.email", "tango-test@example.com")
	runGit(t, repo, "config", "user.name", "Tango Test")
	runGit(t, repo, "config", "commit.gpgsign", "false")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "old"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "old", "BUILD.bazel"), []byte("filegroup(name = \"x\")\n"), 0o644))
	runGit(t, repo, "add", "--all")
	runGit(t, repo, "commit", "--quiet", "-m", "base")
	runGit(t, repo, "mv", "old", "new")
	runGit(t, repo, "commit", "--quiet", "-m", "move")

	diff, err := New(repo, zap.NewNop()).DiffWithStatus(t.Context(), "HEAD^", "HEAD")
	require.NoError(t, err)
	assert.ElementsMatch(t, []DiffEntry{
		{Status: "D", Path: "old/BUILD.bazel"},
		{Status: "A", Path: "new/BUILD.bazel"},
	}, diff)
}

func TestDiffWithStatus_preservesGeneratedPathnames(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		paths := rapid.SliceOfNDistinct(
			legalGitPath(),
			1,
			4,
			func(path string) string { return path },
		).Draw(t, "paths")

		var output bytes.Buffer
		for _, path := range paths {
			output.WriteString("A")
			output.WriteByte(0)
			output.WriteString(path)
			output.WriteByte(0)
		}
		client := &impl{directory: "/repo", runner: &mockRunner{out: output.Bytes()}}
		diff, err := client.DiffWithStatus(t.Context(), "base", "head")
		require.NoError(t, err)
		diffPaths := make(map[string]string, len(diff))
		for _, entry := range diff {
			diffPaths[entry.Path] = entry.Status
		}

		wantDiffPaths := make(map[string]string, len(paths))
		for _, path := range paths {
			wantDiffPaths[path] = "A"
		}
		require.Equal(t, wantDiffPaths, diffPaths, "DiffWithStatus must preserve exact paths")
	})
}

func legalGitPath() *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		depth := rapid.SampledFrom([]int{0, 1, 1, 2, 2}).Draw(t, "depth")
		components := make([]string, 0, depth+1)
		for i := range depth {
			components = append(components, "dir"+legalGitPathToken(t, "directory", i))
		}
		components = append(components, "file"+legalGitPathToken(t, "file", depth)+".txt")
		return filepath.ToSlash(filepath.Join(components...))
	})
}

func legalGitPathToken(t *rapid.T, kind string, index int) string {
	return rapid.SampledFrom([]string{
		" ", " ", "\t", "\"", "'", "\\", "é", "雪",
	}).Draw(t, kind+string(rune('0'+index)))
}

func runGit(t *testing.T, directory string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = directory
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, output)
}

// BenchmarkFileHashes_RealRepo lists the tree of the repository named by
// TANGO_BENCH_REPO at HEAD, e.g. a large monorepo checkout.
func BenchmarkFileHashes_RealRepo(b *testing.B) {
	repo := os.Getenv("TANGO_BENCH_REPO")
	if repo == "" {
		b.Skip("TANGO_BENCH_REPO not set")
	}
	client := New(repo, zap.NewNop())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hashes, err := client.FileHashes(b.Context(), "HEAD")
		require.NoError(b, err)
		b.ReportMetric(float64(len(hashes)), "files")
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	b.ReportMetric(float64(mem.Sys)/(1<<20), "go-MiB-from-os")
}
