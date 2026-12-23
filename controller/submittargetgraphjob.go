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

	"github.com/uber/tango/config"
	"github.com/uber/tango/core/cachekey"
	"github.com/uber/tango/entity"
	"github.com/uber/tango/observability/metrics"
	"go.uber.org/zap"
)

// SubmitTargetGraphJob starts a GetTargetGraph job unless one is already active.
func (c *controller) SubmitTargetGraphJob(ctx context.Context, request entity.GetTargetGraphRequest, repoCfg config.RepositoryConfig) (string, entity.JobStatus, error) {
	token := cachekey.GetTargetGraphJobToken(request)
	return c.submitJob(ctx, opTargetGraphJob, token, cachekey.GetTargetGraphJobPath(token), repoCfg.RepositoryID, nil, request.BypassCache,
		func(ctx context.Context, _ *zap.Logger) (string, error) {
			return c.computeTargetGraph(ctx, request, repoCfg.RepositoryID)
		})
}

func (c *controller) computeTargetGraph(ctx context.Context, request entity.GetTargetGraphRequest, repositoryID string) (string, error) {
	e := c.emitter.Tagged(map[string]string{metrics.TagRepo: repositoryID})
	var key string
	if !request.BypassCache {
		var err error
		key, err = c.graphKey(ctx, e, request, repositoryID)
		if err != nil {
			return "", err
		}
		if key != "" {
			exists, err := c.storage.Exists(ctx, key)
			if err != nil {
				return "", fmt.Errorf("check graph: %w", err)
			}
			if exists {
				return key, nil
			}
		}
	}
	graphReader, err := c.orchestrator.GetTargetGraph(ctx, request)
	if err != nil {
		return "", fmt.Errorf("get target graph: %w", err)
	}
	// The graph is in storage before GetTargetGraph returns, so the job does not read it.
	if graphReader != nil {
		_ = graphReader.Close()
	}
	if key == "" {
		key, err = c.graphKey(ctx, e, request, repositoryID)
		if err != nil {
			return "", err
		}
		if key == "" {
			return "", errors.New("treehash not found after graph fetch")
		}
	}
	return key, nil
}

// graphKey returns the TGB graph key, or "" if the treehash is not in storage.
func (c *controller) graphKey(ctx context.Context, e *metrics.Emitter, request entity.GetTargetGraphRequest, repositoryID string) (string, error) {
	treehash, err := readTreehash(ctx, c.storage, request.Build, repositoryID, e, opGetTargetGraph)
	if err != nil || treehash == "" {
		return "", err
	}
	return cachekey.GetTGBGraphByTreeHash(repositoryID, treehash, request.Build.Strategy, request.ExcludeFilesRegex), nil
}
