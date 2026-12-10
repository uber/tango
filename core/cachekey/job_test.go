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

package cachekey

import (
	"crypto/md5"
	"fmt"
	"hash"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/uber/tango/entity"
	"github.com/uber/tango/internal/url"
)

func TestGetTargetGraphJobToken(t *testing.T) {
	t.Parallel()
	base := entity.GetTargetGraphRequest{
		Build: entity.BuildDescription{
			Remote:   "git@github:uber/tango",
			BaseSha:  "deadbeef",
			Strategy: entity.ComputationStrategyNative,
		},
	}

	got := GetTargetGraphJobToken(base)
	assert.Equal(t, got, GetTargetGraphJobToken(base), "deterministic for identical input")

	diffSha := base
	diffSha.Build.BaseSha = "cafebabe"
	assert.NotEqual(t, got, GetTargetGraphJobToken(diffSha))

	diffStrategy := base
	diffStrategy.Build.Strategy = entity.ComputationStrategyShell
	assert.NotEqual(t, got, GetTargetGraphJobToken(diffStrategy))

	diffRegex := base
	diffRegex.ExcludeFilesRegex = []string{"foo.*"}
	assert.NotEqual(t, got, GetTargetGraphJobToken(diffRegex))

	diffBypass := base
	diffBypass.BypassCache = true
	assert.NotEqual(t, got, GetTargetGraphJobToken(diffBypass))
}

func TestGetChangedTargetsJobToken(t *testing.T) {
	t.Parallel()
	first := entity.BuildDescription{Remote: "git@github:uber/tango", BaseSha: "sha1"}
	second := entity.BuildDescription{Remote: "git@github:uber/tango", BaseSha: "sha2"}

	got := GetChangedTargetsJobToken(first, second, nil, false)
	assert.Equal(t, got, GetChangedTargetsJobToken(first, second, nil, false), "deterministic for identical input")

	assert.NotEqual(t, got, GetChangedTargetsJobToken(second, first, nil, false), "revision order matters")

	assert.NotEqual(t, got, GetChangedTargetsJobToken(first, second, nil, true))
}

func TestJobTokens_InvalidatesPatchComposition(t *testing.T) {
	t.Parallel()
	requests := []entity.ChangeRequest{
		{URL: "github://github.com/org/repo/pull/1/1111111111111111111111111111111111111111"},
		{URL: "github://github.com/org/repo/pull/2/2222222222222222222222222222222222222222"},
	}
	base := entity.BuildDescription{Remote: "remote", BaseSha: "base", Strategy: entity.ComputationStrategyNative}
	for count := 0; count <= len(requests); count++ {
		withRequests := base
		withRequests.ChangeRequests = requests[:count]
		req := entity.GetTargetGraphRequest{Build: withRequests, ExcludeFilesRegex: []string{"excluded"}, BypassCache: true}
		h := md5.New()
		writeLegacyBuildDescription(h, req.Build)
		writeExcludeFilesRegex(h, req.ExcludeFilesRegex)
		writeBool(h, req.BypassCache)
		legacyGraphToken := fmt.Sprintf("%x", h.Sum(nil))
		if count == 0 {
			assert.Equal(t, legacyGraphToken, GetTargetGraphJobToken(req), "base-only job remains compatible")
		} else {
			assert.NotEqual(t, legacyGraphToken, GetTargetGraphJobToken(req), "new submission must not return a patch-composed job")
		}

		for _, descriptions := range [][2]entity.BuildDescription{{base, withRequests}, {withRequests, base}} {
			h := md5.New()
			writeLegacyBuildDescription(h, descriptions[0])
			writeLegacyBuildDescription(h, descriptions[1])
			writeExcludeFilesRegex(h, req.ExcludeFilesRegex)
			writeBool(h, req.BypassCache)
			legacyChangedToken := fmt.Sprintf("%x", h.Sum(nil))
			token := GetChangedTargetsJobToken(descriptions[0], descriptions[1], req.ExcludeFilesRegex, req.BypassCache)
			if count == 0 {
				assert.Equal(t, legacyChangedToken, token, "base-only comparison remains compatible")
			} else {
				assert.NotEqual(t, legacyChangedToken, token, "either nonempty description must invalidate the job")
			}
		}
	}
}

// writeLegacyBuildDescription freezes the pre-merge job identity so these tests
// detect accidentally restoring a fast path to old patch-composed results.
func writeLegacyBuildDescription(h hash.Hash, desc entity.BuildDescription) {
	writeFramedString(h, desc.Remote)
	writeFramedString(h, desc.BaseSha)
	writeFramedString(h, desc.Strategy.String())
	writeFramedString(h, url.GetReqURLsHash(desc.ChangeRequests))
}
