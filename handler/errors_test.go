// Copyright (c) 2025 Uber Technologies, Inc.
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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	tangoerrors "github.com/uber/tango/core/errors"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestLogRPCError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want zapcore.Level
	}{
		{name: "user error", err: tangoerrors.NewUser(errors.New("bad request")), want: zapcore.WarnLevel},
		{name: "cancelled", err: context.Canceled, want: zapcore.WarnLevel},
		{name: "infra error", err: tangoerrors.NewInfra(errors.New("storage down")), want: zapcore.ErrorLevel},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			logRPCError(zap.New(core), "RPC failed", tc.err)
			if assert.Equal(t, 1, logs.Len()) {
				assert.Equal(t, tc.want, logs.All()[0].Level)
			}
		})
	}
}
