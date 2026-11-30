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

package handler

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uber/tango/config"
	mock_controller "github.com/uber/tango/controller/controllermock"
	tangoerrors "github.com/uber/tango/core/errors"
	"github.com/uber/tango/entity"
	pb "github.com/uber/tango/tangopb"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap/zaptest"
)

func TestSubmitChangedTargetsJob(t *testing.T) {
	cases := []struct {
		name       string
		repoConfig config.RepositoryConfigProvider
		submitErr  error
		wantCall   bool
		wantErr    bool
		wantCode   pb.ErrorCode
	}{
		{
			name:       "returns the token and status",
			repoConfig: allowAnyRepositoryConfigProvider{},
			wantCall:   true,
		},
		{
			name:       "unconfigured remote is a user error",
			repoConfig: rejectAllRepositoryConfigProvider{},
			wantErr:    true,
			wantCode:   pb.ERROR_USER,
		},
		{
			name:       "controller error",
			repoConfig: allowAnyRepositoryConfigProvider{},
			submitErr:  tangoerrors.NewInfra(errors.New("storage down")),
			wantCall:   true,
			wantErr:    true,
			wantCode:   pb.ERROR_INFRA,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := mock_controller.NewMockController(gomock.NewController(t))
			if tc.wantCall {
				ctrl.EXPECT().SubmitChangedTargetsJob(gomock.Any(), gomock.Any(), gomock.Any()).
					Return("token", entity.JobStatus{State: entity.JobStateRunning}, tc.submitErr)
			}
			h := New(Params{Logger: zaptest.NewLogger(t), RepoConfig: tc.repoConfig, Controller: ctrl})

			resp, err := h.SubmitChangedTargetsJob(t.Context(), changedTargetsJobRequest())
			if tc.wantErr {
				require.Error(t, err)
				assert.Equal(t, tc.wantCode, wireErrorCode(t, err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "token", resp.GetToken())
			assert.Equal(t, pb.JOB_STATE_RUNNING, resp.GetStatus().GetState())
		})
	}
}

func changedTargetsJobRequest() *pb.GetChangedTargetsRequest {
	return &pb.GetChangedTargetsRequest{
		FirstRevision:  &pb.BuildDescription{Strategy: pb.COMPUTATION_STRATEGY_UNSET, Remote: "repo:example", BaseSha: "sha1"},
		SecondRevision: &pb.BuildDescription{Strategy: pb.COMPUTATION_STRATEGY_UNSET, Remote: "repo:example", BaseSha: "sha2"},
	}
}
