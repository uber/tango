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
	"context"
	"time"

	"github.com/uber/tango/entity"
	"github.com/uber/tango/mapper/proto"
	"github.com/uber/tango/observability/metrics"
	pb "github.com/uber/tango/tangopb"
	"go.uber.org/zap"
)

func (h *handler) PollChangedTargetsJob(ctx context.Context, request *pb.PollJobRequest) (_ *pb.PollChangedTargetsJobResponse, retErr error) {
	start := time.Now()
	status, chunks, err := h.controller.PollChangedTargetsJob(ctx, request.GetToken())
	if err == nil && status.State == entity.JobStateFailed {
		err = status.Err()
	}
	repo := status.RepositoryID
	if repo == "" {
		repo = unknownRepositoryMetricLabel
	}
	e := h.emitter.Tagged(map[string]string{metrics.TagRepo: repo})
	defer func() {
		metrics.BeginAt(e, opPollChangedTargetsJob, metrics.FastDurationBuckets, start).Complete(retErr)
		if retErr != nil {
			logRPCError(h.logger, "PollChangedTargetsJob failed", retErr, zap.String("repository", repo), zap.String("job_token", request.GetToken()))
			retErr = toWireError(retErr)
		}
	}()
	if err != nil {
		return nil, err
	}

	resp := &pb.PollChangedTargetsJobResponse{Status: proto.JobStatusToProto(status)}
	maxDist := int32(-1)
	if request.GetOutputConfig() != nil {
		maxDist = request.GetOutputConfig().GetMaxDistance()
	}
	for i := range chunks {
		if err := mergeChangedTargetsChunk(resp, trimChangedTargetsResponse(&chunks[i], maxDist, request.GetOutputConfig())); err != nil {
			return nil, err
		}
	}
	return resp, nil
}
