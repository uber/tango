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

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/uber/tango/config"
	"github.com/uber/tango/core/cachekey"
	"github.com/uber/tango/core/storage"
	"github.com/uber/tango/entity"
	orchestratormock "github.com/uber/tango/orchestrator/orchestratormock"
	"go.uber.org/mock/gomock"
)

func waitForJobState(t *testing.T, c *controller, key string, state entity.JobState) entity.JobStatus {
	t.Helper()
	var got entity.JobStatus
	require.Eventually(t, func() bool {
		status, err := c.jobStorage.Get(t.Context(), key)
		got = status
		return err == nil && status.State == state
	}, 5*time.Second, 10*time.Millisecond, "job did not reach %s", state)
	return got
}

func expectGraphCompute(t *testing.T, orch *orchestratormock.MockOrchestrator, st storage.Storage, chunksBySha map[string][]entity.GetTargetGraphResponse, errBySha map[string]error) {
	t.Helper()
	repositoryID := testRepositoryID("repo:example")
	orch.EXPECT().GetTargetGraph(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, req entity.GetTargetGraphRequest) (storage.GraphReader, error) {
			if err := errBySha[req.Build.BaseSha]; err != nil {
				return nil, err
			}
			treehash := "treehash-" + req.Build.BaseSha
			chunks := chunksBySha[req.Build.BaseSha]
			require.NoError(t, st.Put(ctx, storage.UploadRequest{
				Key:    cachekey.GetTreehashCachePath(repositoryID, req.Build),
				Reader: strings.NewReader(treehash),
			}))
			require.NoError(t, storage.WriteTGBGraph(ctx, st,
				cachekey.GetTGBGraphByTreeHash(repositoryID, treehash, req.Build.Strategy, req.ExcludeFilesRegex), chunks))
			return nil, nil
		}).Times(len(chunksBySha) + len(errBySha))
}

func TestSubmitTargetGraphJob_Completes(t *testing.T) {
	repo := config.RepositoryConfig{Remote: "repo:example", RepositoryID: testRepositoryID("repo:example")}
	request := entity.GetTargetGraphRequest{Build: entity.BuildDescription{Remote: repo.Remote, BaseSha: "sha1"}}
	graphKey := cachekey.GetTGBGraphByTreeHash(repo.RepositoryID, "treehash-sha1", request.Build.Strategy, nil)
	chunks := tgbTestGraphChunks(tgbHash2Old)
	for _, tc := range []struct {
		name   string
		cached bool
	}{
		{name: "computes a missing graph"},
		{name: "cached graph skips compute", cached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := storage.NewMemoryStorage()
			orch := orchestratormock.NewMockOrchestrator(gomock.NewController(t))
			if tc.cached {
				require.NoError(t, st.Put(t.Context(), storage.UploadRequest{Key: cachekey.GetTreehashCachePath(repo.RepositoryID, request.Build), Reader: strings.NewReader("treehash-sha1")}))
				require.NoError(t, storage.WriteTGBGraph(t.Context(), st, graphKey, chunks))
			} else {
				expectGraphCompute(t, orch, st, map[string][]entity.GetTargetGraphResponse{"sha1": chunks}, nil)
			}
			c := newJobTestController(t, context.Background(), st, orch)

			token, _, err := c.SubmitTargetGraphJob(t.Context(), request, repo)
			require.NoError(t, err)
			assert.Equal(t, cachekey.GetTargetGraphJobToken(request), token)

			got := waitForJobState(t, c, cachekey.GetTargetGraphJobPath(token), entity.JobStateCompleted)
			assert.Equal(t, repo.RepositoryID, got.RepositoryID)
			assert.Equal(t, graphKey, got.ResultKey)
		})
	}
}
