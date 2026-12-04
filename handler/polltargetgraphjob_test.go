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
	mock_controller "github.com/uber/tango/controller/controllermock"
	tangoerrors "github.com/uber/tango/core/errors"
	"github.com/uber/tango/entity"
	pb "github.com/uber/tango/tangopb"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap/zaptest"
)

func TestPollTargetGraphJobMergesChunks(t *testing.T) {
	gc := gomock.NewController(t)
	ctrl := mock_controller.NewMockController(gc)
	h := New(Params{Logger: zaptest.NewLogger(t), RepoConfig: allowAnyRepositoryConfigProvider{}, Controller: ctrl})

	reader := &fakeGraphReader{chunks: []entity.GetTargetGraphResponse{
		{Targets: []entity.OptimizedTarget{{ID: 1}}},
		{Targets: []entity.OptimizedTarget{{ID: 2}}},
		{Metadata: &entity.Metadata{TargetIDMapping: map[int32]string{1: "//a"}}},
		{Metadata: &entity.Metadata{TargetIDMapping: map[int32]string{2: "//b"}}},
	}}
	ctrl.EXPECT().PollTargetGraphJob(gomock.Any(), "token").
		Return(entity.JobStatus{State: entity.JobStateCompleted, RepositoryID: "repo"}, reader, nil)

	resp, err := h.PollTargetGraphJob(t.Context(), &pb.PollJobRequest{Token: "token"})
	require.NoError(t, err)
	assert.Equal(t, pb.JOB_STATE_COMPLETED, resp.GetStatus().GetState())
	assert.Len(t, resp.GetTargets().GetTargets(), 2)
	assert.Len(t, resp.GetMetadata().GetTargetIdMapping(), 2)
	assert.True(t, reader.closed)
}

func TestPollTargetGraphJob(t *testing.T) {
	cases := []struct {
		name     string
		status   entity.JobStatus
		err      error
		want     *pb.JobStatus
		wantCode pb.ErrorCode
	}{
		{name: "running returns the status only", status: entity.JobStatus{State: entity.JobStateRunning}, want: &pb.JobStatus{State: pb.JOB_STATE_RUNNING}},
		{
			name:   "failed returns the error in the status",
			status: entity.JobStatus{State: entity.JobStateFailed, ErrorCode: tangoerrors.ErrorUser, ErrorMessage: "bad revision"},
			want:   &pb.JobStatus{State: pb.JOB_STATE_FAILED, Error: &pb.TangoError{Code: pb.ERROR_USER, Message: "bad revision"}},
		},
		{name: "controller error", err: tangoerrors.NewUser(errors.New("unknown token")), wantCode: pb.ERROR_USER},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := mock_controller.NewMockController(gomock.NewController(t))
			ctrl.EXPECT().PollTargetGraphJob(gomock.Any(), "token").Return(tc.status, nil, tc.err)
			h := New(Params{Logger: zaptest.NewLogger(t), RepoConfig: allowAnyRepositoryConfigProvider{}, Controller: ctrl})

			resp, err := h.PollTargetGraphJob(t.Context(), &pb.PollJobRequest{Token: "token"})
			if tc.err != nil {
				require.Error(t, err)
				assert.Equal(t, tc.wantCode, wireErrorCode(t, err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, &pb.PollTargetGraphJobResponse{Status: tc.want}, resp)
		})
	}
}

func TestPollTargetGraphJob_GraphReadError(t *testing.T) {
	ctrl := mock_controller.NewMockController(gomock.NewController(t))
	reader := &fakeGraphReader{err: errors.New("read failed")}
	ctrl.EXPECT().PollTargetGraphJob(gomock.Any(), "token").Return(entity.JobStatus{State: entity.JobStateCompleted}, reader, nil)
	h := New(Params{Logger: zaptest.NewLogger(t), RepoConfig: allowAnyRepositoryConfigProvider{}, Controller: ctrl})

	_, err := h.PollTargetGraphJob(t.Context(), &pb.PollJobRequest{Token: "token"})
	require.Error(t, err)
	assert.True(t, reader.closed)
}
