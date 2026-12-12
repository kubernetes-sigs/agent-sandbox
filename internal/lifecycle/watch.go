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

package lifecycle

// SandboxWatchForbiddenError identifies an authorization failure when starting
// a Sandbox watch. It wraps the Kubernetes error unless cancellation or a
// deadline has already ended the wait.
type SandboxWatchForbiddenError struct {
	Err error
}

func (e *SandboxWatchForbiddenError) Error() string { return e.Err.Error() }

func (e *SandboxWatchForbiddenError) Unwrap() error { return e.Err }
