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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uber-go/tally"

	tangoerrors "github.com/uber/tango/core/errors"
	"github.com/uber/tango/core/storage"
	"github.com/uber/tango/entity"
	"github.com/uber/tango/orchestrator"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
)

const (
	testJobOp    = "test_job"
	testJobToken = "token"
	testJobKey   = "jobs/test/token"
	testJobRepo  = "repo"
)

func newJobTestController(t *testing.T, appCtx context.Context, st storage.Storage, orch orchestrator.Orchestrator) *controller {
	t.Helper()
	return NewController(appCtx, Params{
		Logger:               zaptest.NewLogger(t),
		Storage:              st,
		Orchestrator:         orch,
		JobHeartbeatInterval: 100 * time.Millisecond,
	}).(*controller)
}

func TestSubmitJob_ExistingStatus(t *testing.T) {
	cases := []struct {
		name         string
		status       entity.JobStatus
		bypassCache  bool
		resultExists bool
		want         entity.JobState
		starts       bool
	}{
		{name: "active job returns RUNNING", status: entity.JobStatus{State: entity.JobStateRunning, LastUpdated: time.Now()}, want: entity.JobStateRunning},
		{name: "completed with result returns COMPLETED", status: entity.JobStatus{State: entity.JobStateCompleted}, resultExists: true, want: entity.JobStateCompleted},
		{name: "completed without result starts a job", status: entity.JobStatus{State: entity.JobStateCompleted}, want: entity.JobStateRunning, starts: true},
		{name: "completed bypass_cache starts a job", status: entity.JobStatus{State: entity.JobStateCompleted}, bypassCache: true, resultExists: true, want: entity.JobStateRunning, starts: true},
		{name: "failed starts a job", status: entity.JobStatus{State: entity.JobStateFailed}, want: entity.JobStateRunning, starts: true},
		{name: "stale running starts a job", status: entity.JobStatus{State: entity.JobStateRunning, LastUpdated: time.Now().Add(-time.Minute)}, want: entity.JobStateRunning, starts: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := storage.NewMemoryStorage()
			tc.status.ResultKey = "result"
			if tc.resultExists {
				require.NoError(t, st.Put(t.Context(), storage.UploadRequest{Key: "result", Reader: strings.NewReader("graph")}))
			}
			c := newJobTestController(t, context.Background(), st, nil)
			require.NoError(t, c.jobStorage.Put(t.Context(), testJobKey, tc.status))

			token, status, err := c.submitJob(t.Context(), testJobOp, testJobToken, testJobKey, testJobRepo, nil, tc.bypassCache,
				func(context.Context, *zap.Logger) (string, error) {
					if !tc.starts {
						t.Error("submit must not start a new computation")
					}
					return "", errors.New("compute failed")
				})
			require.NoError(t, err)
			assert.Equal(t, testJobToken, token)
			assert.Equal(t, tc.want, status.State)
		})
	}
}

func TestSubmitJob_StartedAt(t *testing.T) {
	recent := time.Now().Add(-10 * time.Minute)
	stale := time.Now().Add(-time.Minute)
	cases := []struct {
		name   string
		status *entity.JobStatus
		// want is zero when the job gets a new start time.
		want time.Time
	}{
		{name: "new job starts now"},
		{name: "active job keeps its start time", status: &entity.JobStatus{State: entity.JobStateRunning, LastUpdated: time.Now(), StartedAt: recent}, want: recent},
		{name: "stale job keeps its start time", status: &entity.JobStatus{State: entity.JobStateRunning, LastUpdated: stale, StartedAt: recent}, want: recent},
		{name: "stale job older than the job timeout starts now", status: &entity.JobStatus{State: entity.JobStateRunning, LastUpdated: stale, StartedAt: time.Now().Add(-24 * time.Hour)}},
		{name: "stale job without a start time starts now", status: &entity.JobStatus{State: entity.JobStateRunning, LastUpdated: stale}},
		{name: "completed job without its result starts now", status: &entity.JobStatus{State: entity.JobStateCompleted, LastUpdated: stale, StartedAt: recent, ResultKey: "missing"}},
		{name: "failed job starts now", status: &entity.JobStatus{State: entity.JobStateFailed, LastUpdated: stale, StartedAt: recent}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newJobTestController(t, t.Context(), storage.NewMemoryStorage(), nil)
			if tc.status != nil {
				require.NoError(t, c.jobStorage.Put(t.Context(), testJobKey, *tc.status))
			}

			before := time.Now()
			_, status, err := c.submitJob(t.Context(), testJobOp, testJobToken, testJobKey, testJobRepo, nil, false,
				func(context.Context, *zap.Logger) (string, error) { return "result", nil })
			require.NoError(t, err)
			if tc.want.IsZero() {
				assert.False(t, status.StartedAt.Before(before), "the job must get a new start time")
				return
			}
			assert.True(t, tc.want.Equal(status.StartedAt))
		})
	}
}

func TestRunJob(t *testing.T) {
	runningStatus := entity.JobStatus{
		State:                 entity.JobStateRunning,
		RepositoryID:          testJobRepo,
		StartedAt:             time.Now(),
		ChangedTargetsRequest: &entity.GetChangedTargetsRequest{First: entity.BuildDescription{BaseSha: "sha1"}},
	}

	t.Run("success writes COMPLETED", func(t *testing.T) {
		c := newJobTestController(t, context.Background(), storage.NewMemoryStorage(), nil)
		c.runJob(zaptest.NewLogger(t), testJobOp, testJobKey, runningStatus,
			func(context.Context, *zap.Logger) (string, error) { return "result", nil })

		got, err := c.jobStorage.Get(t.Context(), testJobKey)
		require.NoError(t, err)
		assert.Equal(t, entity.JobStateCompleted, got.State)
		assert.Equal(t, "result", got.ResultKey)
		assert.Equal(t, testJobRepo, got.RepositoryID)
		assert.True(t, runningStatus.StartedAt.Equal(got.StartedAt))
		assert.Equal(t, runningStatus.ChangedTargetsRequest, got.ChangedTargetsRequest)
	})

	t.Run("heartbeat keeps the request and the start time", func(t *testing.T) {
		c := newJobTestController(t, context.Background(), storage.NewMemoryStorage(), nil)
		var heartbeat entity.JobStatus
		c.runJob(zaptest.NewLogger(t), testJobOp, testJobKey, runningStatus,
			func(ctx context.Context, _ *zap.Logger) (string, error) {
				assert.Eventually(t, func() bool {
					status, err := c.jobStorage.Get(ctx, testJobKey)
					heartbeat = status
					return err == nil
				}, 5*time.Second, 10*time.Millisecond, "no heartbeat")
				return "result", nil
			})
		assert.True(t, runningStatus.StartedAt.Equal(heartbeat.StartedAt))
		assert.Equal(t, runningStatus.ChangedTargetsRequest, heartbeat.ChangedTargetsRequest)
	})

	t.Run("compute error writes FAILED", func(t *testing.T) {
		c := newJobTestController(t, context.Background(), storage.NewMemoryStorage(), nil)
		c.runJob(zaptest.NewLogger(t), testJobOp, testJobKey, runningStatus,
			func(context.Context, *zap.Logger) (string, error) {
				return "", tangoerrors.NewUser(errors.New("bad request"))
			})

		got, err := c.jobStorage.Get(t.Context(), testJobKey)
		require.NoError(t, err)
		assert.Equal(t, entity.JobStateFailed, got.State)
		assert.Equal(t, tangoerrors.ErrorUser, got.ErrorCode)
		assert.True(t, runningStatus.StartedAt.Equal(got.StartedAt))
		assert.Equal(t, runningStatus.ChangedTargetsRequest, got.ChangedTargetsRequest)
	})

	t.Run("timeout writes FAILED", func(t *testing.T) {
		c := NewController(context.Background(), Params{
			Logger:     zaptest.NewLogger(t),
			Storage:    storage.NewMemoryStorage(),
			JobTimeout: 50 * time.Millisecond,
		}).(*controller)
		c.runJob(zaptest.NewLogger(t), testJobOp, testJobKey, runningStatus,
			func(ctx context.Context, _ *zap.Logger) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			})

		got, err := c.jobStorage.Get(t.Context(), testJobKey)
		require.NoError(t, err)
		assert.Equal(t, entity.JobStateFailed, got.State)
	})
}

func TestRunJob_DurationMetric(t *testing.T) {
	scope := tally.NewTestScope("", nil)
	c := NewController(context.Background(), Params{
		Logger:  zaptest.NewLogger(t),
		Storage: storage.NewMemoryStorage(),
		Scope:   scope,
	}).(*controller)
	c.runJob(zaptest.NewLogger(t), testJobOp, testJobKey, entity.JobStatus{State: entity.JobStateRunning, RepositoryID: testJobRepo},
		func(context.Context, *zap.Logger) (string, error) { return "result", nil })

	assert.Contains(t, scope.Snapshot().Histograms(), "controller.test_job.duration+repo=repo")
}
