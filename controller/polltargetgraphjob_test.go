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

	"github.com/uber/tango/core/cachekey"
	tangoerrors "github.com/uber/tango/core/errors"
	"github.com/uber/tango/core/storage"
	"github.com/uber/tango/entity"
)

func TestPollTargetGraphJob(t *testing.T) {
	graphKey := cachekey.GetTGBGraphByTreeHash("repo", "treehash", entity.ComputationStrategyNative, nil)
	corruptKey := cachekey.GetTGBGraphByTreeHash("repo", "corrupt", entity.ComputationStrategyNative, nil)
	cases := []struct {
		name      string
		status    *entity.JobStatus
		wantGraph bool
		wantCode  tangoerrors.ErrorCode
		wantErr   bool
	}{
		{name: "completed returns the graph", status: &entity.JobStatus{State: entity.JobStateCompleted, ResultKey: graphKey}, wantGraph: true},
		{name: "running returns the status only", status: &entity.JobStatus{State: entity.JobStateRunning, LastUpdated: time.Now()}},
		{name: "missing token is a user error", wantErr: true, wantCode: tangoerrors.ErrorUser},
		{name: "stale running status is an infra error", status: &entity.JobStatus{State: entity.JobStateRunning, LastUpdated: time.Now().Add(-time.Minute)}, wantErr: true, wantCode: tangoerrors.ErrorInfra},
		{name: "corrupt result is an infra error", status: &entity.JobStatus{State: entity.JobStateCompleted, ResultKey: corruptKey}, wantErr: true, wantCode: tangoerrors.ErrorInfra},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := storage.NewMemoryStorage()
			require.NoError(t, storage.WriteTGBGraph(t.Context(), st, graphKey, tgbTestGraphChunks(tgbHash2Old)))
			require.NoError(t, st.Put(t.Context(), storage.UploadRequest{Key: corruptKey, Reader: strings.NewReader("corrupt")}))
			c := newJobTestController(t, context.Background(), st, nil)
			if tc.status != nil {
				require.NoError(t, c.jobStorage.Put(t.Context(), cachekey.GetTargetGraphJobPath("token"), *tc.status))
			}

			status, graphReader, err := c.PollTargetGraphJob(t.Context(), "token")
			if tc.wantErr {
				require.Error(t, err)
				assert.Equal(t, tc.wantCode, tangoerrors.GetErrorCode(err))
				assert.Nil(t, graphReader)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.status.State, status.State)
			if tc.wantGraph {
				assert.NotEmpty(t, drainGraphReader(t, graphReader))
			} else {
				assert.Nil(t, graphReader)
			}
		})
	}
}
