// Copyright 2026 The Kubernetes Authors.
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

package authz

import (
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func testAuthorizationTarget(namespace, sandboxName string) AuthorizationTarget {
	return AuthorizationTarget{
		Namespace:   namespace,
		SandboxName: sandboxName,
		// Target authorization requires the cache-resolved UID; tests
		// that exercise an unresolved target clear it explicitly.
		SandboxUID: "uid-" + namespace + "-" + sandboxName,
		Port:       8888,
		Method:     "GET",
		Path:       "/",
	}
}
