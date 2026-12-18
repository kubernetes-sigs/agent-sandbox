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

package benchmarkskopsgcpkata

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerNestedVirtualizationBeforeApply(t *testing.T) {
	// Stop at the first apply. The GCE instance template must already include
	// nested virtualization when kOps creates the managed instance group.
	const lifecycle = `
UNIQUE_SUFFIX=test
kops_install_tools() { :; }
kops_acquire_project() { :; }
kops_register_cleanup() { :; }
kops_setup_images() { :; }
kops_create_bucket() { :; }
kops_create_cluster() { CLUSTER_NAME="$1"; ZONE="test-zone"; }
kops() {
  if [[ "$*" == "edit instancegroup --name sandbox-kata-test nodes-test-zone --set spec.nestedVirtualization=true" ]]; then
    worker_configured=true
  fi
}
kops_apply_and_validate() {
  if [[ "${worker_configured:-false}" != true ]]; then
    echo "worker instance group is missing nested virtualization" >&2
    exit 1
  fi
  exit 0
}
`
	root := t.TempDir()
	dir := filepath.Join(root, "dev", "ci", "shared")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kops-gcp-lifecycle.sh"), []byte(lifecycle), 0644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", `git() { echo "$TEST_ROOT"; }; source ./run`)
	// Keep cloud tools off PATH even if the scenario changes.
	cmd.Env = []string{"TEST_ROOT=" + root, "PATH=" + root}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("running Kata scenario: %v\n%s", err, out)
	}
}
