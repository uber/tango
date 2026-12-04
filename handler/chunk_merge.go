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
	"fmt"

	pb "github.com/uber/tango/tangopb"
)

func mergeTargetGraphChunk(dst *pb.PollTargetGraphJobResponse, r *pb.GetTargetGraphResponse) error {
	switch item := r.GetItem().(type) {
	case *pb.GetTargetGraphResponse_Targets:
		if dst.Targets == nil {
			dst.Targets = &pb.OptimizedTargets{}
		}
		dst.Targets.Targets = append(dst.Targets.Targets, item.Targets.GetTargets()...)
	case *pb.GetTargetGraphResponse_Metadata:
		dst.Metadata = mergeMetadata(dst.Metadata, item.Metadata)
	default:
		return fmt.Errorf("unsupported target graph chunk %T", item)
	}
	return nil
}

func mergeChangedTargetsChunk(dst *pb.PollChangedTargetsJobResponse, r *pb.GetChangedTargetsResponse) error {
	switch item := r.GetItem().(type) {
	case *pb.GetChangedTargetsResponse_ChangedTargets:
		if dst.ChangedTargets == nil {
			dst.ChangedTargets = &pb.ChangedTargets{}
		}
		dst.ChangedTargets.ChangedTargets = append(dst.ChangedTargets.ChangedTargets, item.ChangedTargets.GetChangedTargets()...)
	case *pb.GetChangedTargetsResponse_Metadata:
		dst.Metadata = mergeMetadata(dst.Metadata, item.Metadata)
	default:
		return fmt.Errorf("unsupported changed targets chunk %T", item)
	}
	return nil
}

func mergeMetadata(dst, src *pb.Metadata) *pb.Metadata {
	if dst == nil {
		dst = &pb.Metadata{}
	}
	dst.TargetIdMapping = mergeIDMap(dst.TargetIdMapping, src.GetTargetIdMapping())
	dst.RuleTypeMapping = mergeIDMap(dst.RuleTypeMapping, src.GetRuleTypeMapping())
	dst.TagMapping = mergeIDMap(dst.TagMapping, src.GetTagMapping())
	dst.AttributeNameMapping = mergeIDMap(dst.AttributeNameMapping, src.GetAttributeNameMapping())
	dst.AttributeStringValueMapping = mergeIDMap(dst.AttributeStringValueMapping, src.GetAttributeStringValueMapping())
	return dst
}

func mergeIDMap(dst, src map[int32]string) map[int32]string {
	if dst == nil {
		dst = make(map[int32]string, len(src))
	}
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
