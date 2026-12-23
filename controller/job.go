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
	"fmt"
	"time"

	tangoerrors "github.com/uber/tango/core/errors"
	"github.com/uber/tango/core/storage"
	"github.com/uber/tango/entity"
	"github.com/uber/tango/observability/metrics"
	"go.uber.org/zap"
)

func (c *controller) setJobStatus(ctx context.Context, key string, status entity.JobStatus) error {
	ctx, cancel := context.WithTimeout(ctx, c.jobHeartbeatInterval)
	defer cancel()
	status.LastUpdated = time.Now()
	return c.jobStorage.Put(ctx, key, status)
}

func (c *controller) isJobStale(status entity.JobStatus) bool {
	return status.State == entity.JobStateRunning && time.Since(status.LastUpdated) > 3*c.jobHeartbeatInterval
}

func (c *controller) submitJob(ctx context.Context, op, token, key, repositoryID string, changedTargetsRequest *entity.GetChangedTargetsRequest, bypassCache bool, compute func(context.Context, *zap.Logger) (string, error)) (string, entity.JobStatus, error) {
	logger := c.logger.With(zap.String("repository", repositoryID), zap.String("job_token", token))
	startedAt := time.Now()
	status, err := c.jobStorage.Get(ctx, key)
	switch {
	case storage.IsNotFound(err):
	case err != nil:
		return "", entity.JobStatus{}, fmt.Errorf("read job status: %w", err)
	case status.State == entity.JobStateRunning && !c.isJobStale(status):
		logger.Info("Job already active")
		return token, status, nil
	case status.State == entity.JobStateRunning && time.Since(status.StartedAt) < c.jobTimeout:
		// The clients of a stale job may have waited since its first submit. After
		// the job timeout none of them still wait.
		startedAt = status.StartedAt
	case status.State == entity.JobStateCompleted && !bypassCache:
		exists, err := c.storage.Exists(ctx, status.ResultKey)
		if err != nil {
			return "", entity.JobStatus{}, fmt.Errorf("check job result: %w", err)
		}
		if exists {
			logger.Info("Job already completed")
			return token, status, nil
		}
	}

	runningStatus := entity.JobStatus{
		State:                 entity.JobStateRunning,
		RepositoryID:          repositoryID,
		StartedAt:             startedAt,
		ChangedTargetsRequest: changedTargetsRequest,
	}
	if err := c.setJobStatus(ctx, key, runningStatus); err != nil {
		return "", entity.JobStatus{}, fmt.Errorf("write job status: %w", err)
	}
	logger.Info("Job submitted")
	go c.runJob(logger, op, key, runningStatus, compute)
	return token, runningStatus, nil
}

type jobOutcome struct {
	resultKey string
	err       error
}

func (c *controller) runJob(logger *zap.Logger, op, key string, runningStatus entity.JobStatus, compute func(context.Context, *zap.Logger) (string, error)) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(c.appCtx, c.jobTimeout)
	defer cancel()
	done := make(chan jobOutcome, 1)
	go func() {
		resultKey, err := compute(ctx, logger)
		done <- jobOutcome{resultKey: resultKey, err: err}
	}()

	ticker := time.NewTicker(c.jobHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := c.setJobStatus(ctx, key, runningStatus); err != nil {
				logger.Warn("Failed to renew job status", zap.Error(err))
			}
		case o := <-done:
			c.finishJob(ctx, logger, op, key, runningStatus, start, o)
			return
		case <-ctx.Done():
			c.finishJob(ctx, logger, op, key, runningStatus, start, jobOutcome{err: context.Cause(ctx)})
			return
		}
	}
}

func (c *controller) finishJob(ctx context.Context, logger *zap.Logger, op, key string, runningStatus entity.JobStatus, start time.Time, o jobOutcome) {
	c.emitter.Tagged(map[string]string{metrics.TagRepo: runningStatus.RepositoryID}).
		DurationHistogram(op, "duration", metrics.SlowDurationBuckets).
		RecordDuration(time.Since(start))
	final := runningStatus
	if o.err != nil {
		final.State = entity.JobStateFailed
		final.ErrorCode = tangoerrors.GetErrorCode(o.err)
		final.ErrorMessage = o.err.Error()
	} else {
		final.State = entity.JobStateCompleted
		final.ResultKey = o.resultKey
	}
	if err := c.setJobStatus(context.WithoutCancel(ctx), key, final); err != nil {
		logger.Warn("Failed to write final job status", zap.Stringer("state", final.State), zap.Error(err))
	}
}

var errStaleJob = errors.New("job has no live worker")

// pollJobStatus reads the job status at key for a poll. A missing status is a user error, and a stale RUNNING status is an error.
func (c *controller) pollJobStatus(ctx context.Context, key string) (entity.JobStatus, error) {
	status, err := c.jobStorage.Get(ctx, key)
	if storage.IsNotFound(err) {
		return entity.JobStatus{}, tangoerrors.NewUser(err)
	}
	if err != nil {
		return entity.JobStatus{}, fmt.Errorf("read job status: %w", err)
	}
	if c.isJobStale(status) {
		return status, errStaleJob
	}
	return status, nil
}
