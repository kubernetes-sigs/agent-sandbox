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
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// TestSandboxSelectableFields guards the generated CRD's selectableFields so
// clients can filter Sandboxes by spec.operatingMode with a field selector.
func TestSandboxSelectableFields(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "k8s", "crds", "agents.x-k8s.io_sandboxes.yaml"))
	if err != nil {
		t.Fatalf("read CRD: %v", err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatalf("parse CRD: %v", err)
	}
	if len(crd.Spec.Versions) == 0 {
		t.Fatal("CRD has no versions")
	}
	for _, v := range crd.Spec.Versions {
		found := false
		for _, f := range v.SelectableFields {
			if f.JSONPath == ".spec.operatingMode" {
				found = true
			}
		}
		if !found {
			t.Errorf("version %s: selectableFields missing .spec.operatingMode", v.Name)
		}
	}
}
