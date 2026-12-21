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

package v1beta1

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// TestCategories guards the agent-sandbox category on the extension CRDs so
// kubectl get agent-sandbox lists them alongside Sandboxes.
func TestCategories(t *testing.T) {
	for _, file := range []string{
		"extensions.agents.x-k8s.io_sandboxclaims.yaml",
		"extensions.agents.x-k8s.io_sandboxtemplates.yaml",
		"extensions.agents.x-k8s.io_sandboxwarmpools.yaml",
	} {
		t.Run(file, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "..", "k8s", "crds", file))
			if err != nil {
				t.Fatalf("read CRD: %v", err)
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(data, &crd); err != nil {
				t.Fatalf("parse CRD: %v", err)
			}
			if !slices.Contains(crd.Spec.Names.Categories, "agent-sandbox") {
				t.Errorf("categories %v missing agent-sandbox", crd.Spec.Names.Categories)
			}
		})
	}
}
