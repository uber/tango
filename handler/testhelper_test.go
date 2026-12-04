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
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uber/tango/config"
	pb "github.com/uber/tango/tangopb"
	"go.uber.org/yarpc/encoding/protobuf"
)

// allowAnyRepositoryConfigProvider resolves every remote to a fixed
// repository, mirroring the stub of the same name in controller's tests.
type allowAnyRepositoryConfigProvider struct{}

func (allowAnyRepositoryConfigProvider) GetRepositoryConfig(remote string) (config.RepositoryConfig, bool) {
	return config.RepositoryConfig{
		Remote:       remote,
		RepositoryID: "test-repository",
	}, true
}

// wireErrorCode returns the code of the TangoError detail in a wire error.
func wireErrorCode(t *testing.T, err error) pb.ErrorCode {
	t.Helper()
	details := protobuf.GetErrorDetails(err)
	require.Len(t, details, 1)
	tangoErr, ok := details[0].(*pb.TangoError)
	require.True(t, ok)
	return tangoErr.Code
}
