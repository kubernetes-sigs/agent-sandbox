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

package snapshots

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	agentsv1beta1 "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/typed/api/v1beta1"
)

// resolvePodName reads the Sandbox CR instead of the handle's cached pod
// name: the cache is cleared while the sandbox is suspended, but snapshot
// operations still need the name the controller will recreate.
func resolvePodName(ctx context.Context, agents agentsv1beta1.AgentsV1beta1Interface, namespace, sandboxName string) (string, error) {
	sb, err := agents.Sandboxes(namespace).Get(ctx, sandboxName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("snapshots: read sandbox %s: %w", sandboxName, err)
	}
	if name := sb.Annotations[sandbox.PodNameAnnotation]; name != "" {
		return name, nil
	}
	return sb.Name, nil
}

// resolveNameHash parses the controller-written status.selector
// (agents.x-k8s.io/sandbox-name-hash=<hash>), the same source the Python
// SDK reads. The hash groups a sandbox's snapshots across pod recreations.
func resolveNameHash(ctx context.Context, agents agentsv1beta1.AgentsV1beta1Interface, namespace, sandboxName string) (string, error) {
	sb, err := agents.Sandboxes(namespace).Get(ctx, sandboxName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("snapshots: read sandbox %s: %w", sandboxName, err)
	}
	for req := range strings.SplitSeq(sb.Status.LabelSelector, ",") {
		key, value, ok := strings.Cut(req, "=")
		if ok && strings.TrimSpace(key) == sandboxv1beta1.SandboxNameHashLabel {
			if v := strings.TrimSpace(value); v != "" {
				return v, nil
			}
		}
	}
	return "", fmt.Errorf("snapshots: sandbox %s has no %s in status.selector", sandboxName, sandboxv1beta1.SandboxNameHashLabel)
}
