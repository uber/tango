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

package cachekey

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/uber/tango/entity"
	"github.com/uber/tango/internal/url"
)

func TestGetTreehashCachePath(t *testing.T) {
	t.Parallel()
	desc := entity.BuildDescription{
		Remote:  "git@github:uber/tango",
		BaseSha: "deadbeef",
		ChangeRequests: []entity.ChangeRequest{
			{URL: "github://github.com/org/repo/pull/1/1111111111111111111111111111111111111111"},
			{URL: "github://github.com/org/repo/pull/2/2222222222222222222222222222222222222222"},
		},
	}
	repositoryID := "test-repository"
	got := GetTreehashCachePath(repositoryID, desc)
	want := filepath.Join(repositoryID, "treehashes", "base-sha-deadbeef") + "_request-urls-git-merge-v1-" + url.GetReqURLsHash(desc.ChangeRequests)
	assert.Equal(t, want, got)
}

func TestGetTreehashCachePath_InvalidatesPatchComposition(t *testing.T) {
	t.Parallel()
	requests := []entity.ChangeRequest{
		{URL: "github://github.com/org/repo/pull/1/1111111111111111111111111111111111111111"},
		{URL: "github://github.com/org/repo/pull/2/2222222222222222222222222222222222222222"},
	}
	for count := 0; count <= len(requests); count++ {
		desc := entity.BuildDescription{BaseSha: "base", ChangeRequests: requests[:count]}
		legacy := filepath.Join("repo", "treehashes", "base-sha-base")
		if count > 0 {
			legacy += "_request-urls-" + url.GetReqURLsHash(desc.ChangeRequests)
			assert.NotEqual(t, legacy, GetTreehashCachePath("repo", desc), "must not reuse patch-composed content")
		} else {
			assert.Equal(t, legacy, GetTreehashCachePath("repo", desc), "base-only content is unchanged")
		}
	}
}

func TestGetComparedTargetsCachePath(t *testing.T) {
	t.Parallel()
	repositoryID := "test-repository"
	got := GetComparedTargetsCachePath(repositoryID, "abc", "def", nil)
	assert.Equal(t, filepath.Join(repositoryID, "compared-targets", "abc_def"), got)

	// Nil/empty list ⇒ legacy path.
	assert.Equal(t, got, GetComparedTargetsCachePath(repositoryID, "abc", "def", []string{}))

	// Different exclude lists ⇒ different keys.
	assert.NotEqual(t, got, GetComparedTargetsCachePath(repositoryID, "abc", "def", []string{"foo.*"}))
}

func TestGetTGBGraphByTreeHash(t *testing.T) {
	t.Parallel()
	treehash := "abcd1234"
	strategy := entity.ComputationStrategyNative
	repositoryID := "test-repository"

	got := GetTGBGraphByTreeHash(repositoryID, treehash, strategy, nil)
	assert.Equal(t, filepath.Join(repositoryID, "graphs", treehash, strategy.String()+"-tgb"), got)
	assert.Equal(t, got, GetTGBGraphByTreeHash(repositoryID, treehash, strategy, []string{}))

	// Different strategies ⇒ different keys.
	assert.NotEqual(t, got, GetTGBGraphByTreeHash(repositoryID, treehash, entity.ComputationStrategyShell, nil))

	// Non-empty list ⇒ suffix appended; different lists ⇒ different keys.
	withRegex := GetTGBGraphByTreeHash(repositoryID, treehash, strategy, []string{"^docs/"})
	assert.NotEqual(t, got, withRegex)
	assert.Contains(t, withRegex, "_requests-options-")
	assert.NotEqual(t, withRegex, GetTGBGraphByTreeHash(repositoryID, treehash, strategy, []string{"bar.*"}))
	// Order-independence: sort before hashing.
	assert.Equal(t,
		GetTGBGraphByTreeHash(repositoryID, treehash, strategy, []string{"a", "b"}),
		GetTGBGraphByTreeHash(repositoryID, treehash, strategy, []string{"b", "a"}),
	)

	assert.True(t, IsTGBGraphPath(got))
	assert.True(t, IsTGBGraphPath(withRegex))
	assert.False(t, IsTGBGraphPath(filepath.Join(repositoryID, "graphs", treehash, strategy.String())))
}
