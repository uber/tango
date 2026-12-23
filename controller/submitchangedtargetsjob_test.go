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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/uber/tango/config"
	"github.com/uber/tango/core/cachekey"
	tangoerrors "github.com/uber/tango/core/errors"
	"github.com/uber/tango/core/storage"
	"github.com/uber/tango/entity"
	orchestratormock "github.com/uber/tango/orchestrator/orchestratormock"
	"go.uber.org/mock/gomock"
)

func TestSubmitChangedTargetsJob(t *testing.T) {
	repo := config.RepositoryConfig{Remote: "repo:example", RepositoryID: testRepositoryID("repo:example")}
	request := entity.GetChangedTargetsRequest{
		First:  entity.BuildDescription{Remote: repo.Remote, BaseSha: "sha1"},
		Second: entity.BuildDescription{Remote: repo.Remote, BaseSha: "sha2"},
	}
	firstGraphKey := cachekey.GetTargetGraphJobPath(cachekey.GetTargetGraphJobToken(entity.GetTargetGraphRequest{Build: request.First}))
	cases := []struct {
		name        string
		graphStatus *entity.JobStatus
		chunks      map[string][]entity.GetTargetGraphResponse
		errs        map[string]error
		wantState   entity.JobState
		wantCode    tangoerrors.ErrorCode
	}{
		{
			name:      "completes",
			chunks:    map[string][]entity.GetTargetGraphResponse{"sha1": tgbTestGraphChunks(tgbHash2Old), "sha2": tgbTestGraphChunks(tgbHash2New)},
			wantState: entity.JobStateCompleted,
		},
		{
			// The RUNNING status has no worker, so it becomes stale while the job polls it.
			name:        "restarts a stale graph job",
			graphStatus: &entity.JobStatus{State: entity.JobStateRunning, LastUpdated: time.Now()},
			chunks:      map[string][]entity.GetTargetGraphResponse{"sha1": tgbTestGraphChunks(tgbHash2Old), "sha2": tgbTestGraphChunks(tgbHash2New)},
			wantState:   entity.JobStateCompleted,
		},
		{
			name:      "graph job failure fails the job",
			chunks:    map[string][]entity.GetTargetGraphResponse{"sha1": tgbTestGraphChunks(tgbHash2Old)},
			errs:      map[string]error{"sha2": tangoerrors.NewUser(errors.New("bad revision"))},
			wantState: entity.JobStateFailed,
			wantCode:  tangoerrors.ErrorUser,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := storage.NewMemoryStorage()
			orch := orchestratormock.NewMockOrchestrator(gomock.NewController(t))
			expectGraphCompute(t, orch, st, tc.chunks, tc.errs)
			c := newJobTestController(t, context.Background(), st, orch)
			if tc.graphStatus != nil {
				require.NoError(t, c.jobStorage.Put(t.Context(), firstGraphKey, *tc.graphStatus))
			}

			token, status, err := c.SubmitChangedTargetsJob(t.Context(), request, repo)
			require.NoError(t, err)
			assert.Equal(t, &request, status.ChangedTargetsRequest)

			got := waitForJobState(t, c, cachekey.GetChangedTargetsJobPath(token), tc.wantState)
			assert.Equal(t, tc.wantCode, got.ErrorCode)
			// Wait for the sha1 graph job so that its compute runs before the test ends.
			waitForJobState(t, c, firstGraphKey, entity.JobStateCompleted)
		})
	}
}
