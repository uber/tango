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

package targethasher

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/uber/tango/core/bazel"
)

// recordedInputsSuffix names the file that holds a repo's marker contents
// inside Bazel's repo contents cache, next to the cached repo directory.
const recordedInputsSuffix = ".recorded_inputs"

// ReadRepoMarkerHashes resolves the Bazel output base, then reads the
// external repo marker files and returns a map from canonical repo name
// to a hash derived from the stable lines of each marker file.
// This hash changes whenever the repo's version, URL, or patch file
// contents change. See readMarkerHash for the lines that are excluded for
// cross-environment and cross-workspace stability. startupOptions must match
// the query's, since they can relocate the output base.
func ReadRepoMarkerHashes(
	ctx context.Context,
	workspacePath, bazelCommand string,
	startupOptions []string,
) (map[string][]byte, error) {
	outputBase, err := bazel.OutputBase(ctx, workspacePath, bazelCommand, startupOptions)
	if err != nil {
		return nil, fmt.Errorf("bazel output base: %w", err)
	}
	return readRepoMarkerHashes(filepath.Join(outputBase, "external"))
}

// readRepoMarkerHashes reads repo metadata from an output base's external
// directory. A repo's metadata is its @<repo>.marker file. When the repo
// contents cache is enabled, Bazel instead moves a cacheable repo's
// directory and marker into the cache, leaving external/<repo> as a symlink
// to <cache>/<predeclared inputs hash>/<entry> with the marker contents in
// the sibling file <entry>.recorded_inputs. Repos with neither, such as
// --override_repository targets, get no hash.
func readRepoMarkerHashes(externalDir string) (map[string][]byte, error) {
	entries, err := os.ReadDir(externalDir)
	if err != nil {
		return nil, fmt.Errorf("read marker dir %s: %w", externalDir, err)
	}

	hashes := make(map[string][]byte)
	hasMarker := make(map[string]bool)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".marker") {
			continue
		}
		repo := strings.TrimPrefix(strings.TrimSuffix(name, ".marker"), "@")
		if repo == "" {
			continue
		}
		hasMarker[repo] = true

		h, err := readMarkerHash(filepath.Join(externalDir, name))
		if err != nil {
			return nil, fmt.Errorf("read marker for repo %s: %w", repo, err)
		}
		if len(h) == 0 {
			continue
		}
		hashes[repo] = h
	}

	for _, e := range entries {
		repo := e.Name()
		if e.Type()&os.ModeSymlink == 0 || hasMarker[repo] {
			continue
		}
		path, ok, err := recordedInputsPath(filepath.Join(externalDir, repo))
		if err != nil {
			return nil, fmt.Errorf("resolve recorded inputs for repo %s: %w", repo, err)
		}
		if !ok {
			continue
		}

		h, err := readMarkerHash(path)
		if err != nil {
			return nil, fmt.Errorf("read recorded inputs for repo %s: %w", repo, err)
		}
		if len(h) == 0 {
			continue
		}
		hashes[repo] = h
	}

	return hashes, nil
}

// recordedInputsPath returns the repo contents cache recorded inputs file for
// the repo symlink at link, and false when the symlink does not point at a
// cache entry.
func recordedInputsPath(link string) (string, bool, error) {
	target, err := os.Readlink(link)
	if err != nil {
		return "", false, err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	path := filepath.Clean(target) + recordedInputsSuffix
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, nil
	}
	return path, true, nil
}

// localInputPrefixes mark the marker lines for inputs that live in the main
// repo. Bazel records a repo rule's file-system inputs as KIND:@@<repo>//<path>
// (the main repo's canonical name is empty), where KIND is FILE for a file,
// DIRTREE for a directory tree and DIRENTS for a directory listing. Main-repo
// inputs are checked-in sources such as patches, so their hashes are the same
// in any checkout. Inputs in other repos can be generated during the fetch,
// and inputs outside any repo are recorded as absolute paths.
var localInputPrefixes = []string{
	"FILE:@@//",
	"DIRTREE:@@//",
	"DIRENTS:@@//",
}

func isLocalInput(line string) bool {
	for _, p := range localInputPrefixes {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

// readMarkerHash computes a hash from the stable lines of a marker file.
// The first line is a hash of the repo rule's declarative inputs (URL,
// version, patch paths) but does NOT include the content hashes of patch
// files. Those appear on FILE: lines alongside their SHA-256 content
// hashes. ENV: lines are skipped because environment variables can differ
// between CI environments and would cause unnecessary hash instability.
// Only inputs local to the main repo are hashed, see localInputPrefixes.
func readMarkerHash(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	h := newHash()
	hasContent := false
	seenHeader := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		isHeader := !seenHeader // first line: hash of the repo rule's declarative inputs
		seenHeader = true
		if !isHeader && !isLocalInput(line) {
			continue
		}
		h.Write([]byte(line))
		hasContent = true
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !hasContent {
		return nil, nil
	}
	return h.Sum(nil), nil
}
