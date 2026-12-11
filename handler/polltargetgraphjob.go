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
	"fmt"
	"io"
	"time"

	"github.com/uber/tango/entity"
	"github.com/uber/tango/internal/mapper"
	"github.com/uber/tango/mapper/proto"
	"github.com/uber/tango/observability/metrics"
	pb "github.com/uber/tango/tangopb"
	"go.uber.org/zap"
)

func (h *handler) PollTargetGraphJob(ctx context.Context, request *pb.PollJobRequest) (_ *pb.PollTargetGraphJobResponse, retErr error) {
	start := time.Now()
	status, graphReader, err := h.controller.PollTargetGraphJob(ctx, request.GetToken())
	if err == nil && status.State == entity.JobStateFailed {
		err = status.Err()
	}
	repo := status.RepositoryID
	if repo == "" {
		repo = unknownRepositoryMetricLabel
	}
	e := h.emitter.Tagged(map[string]string{metrics.TagRepo: repo})
	defer func() {
		metrics.BeginAt(e, opPollTargetGraphJob, metrics.FastDurationBuckets, start).Complete(retErr)
		if retErr != nil {
			logRPCError(h.logger, "PollTargetGraphJob failed", retErr, zap.String("repository", repo), zap.String("job_token", request.GetToken()))
			retErr = toWireError(retErr)
		}
	}()
	if err != nil {
		return nil, err
	}
	resp := &pb.PollTargetGraphJobResponse{Status: proto.JobStatusToProto(status)}
	if graphReader == nil {
		return resp, nil
	}
	defer func() { _ = graphReader.Close() }()
	for {
		chunk, err := graphReader.Read()
		if err == io.EOF {
			return resp, nil
		}
		if err != nil {
			return nil, fmt.Errorf("graph reader read: %w", err)
		}
		protoResp := mapper.GetTargetGraphResponseToProto(&chunk)
		if err := mergeTargetGraphChunk(resp, applyOptimizedTargetsOutputConfigToChunk(protoResp, request.GetOutputConfig())); err != nil {
			return nil, err
		}
	}
}
