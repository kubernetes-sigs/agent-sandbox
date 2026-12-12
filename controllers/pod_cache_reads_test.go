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

package controllers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// keptPodSpecFields returns the Pod spec fields that PodCacheTransform keeps.
func keptPodSpecFields(t *testing.T) map[string]bool {
	t.Helper()
	full := &corev1.Pod{}
	v := reflect.ValueOf(&full.Spec).Elem()
	for _, f := range v.Fields() {
		switch f.Kind() {
		case reflect.String:
			f.SetString("x")
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		case reflect.Map:
			f.Set(reflect.MakeMap(f.Type()))
		case reflect.Pointer:
			f.Set(reflect.New(f.Type().Elem()))
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Int32, reflect.Int64:
			f.SetInt(1)
		case reflect.Struct:
			f.Set(reflect.New(f.Type()).Elem())
		}
	}
	out, err := PodCacheTransform(full)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for sf, f := range reflect.ValueOf(out.(*corev1.Pod).Spec).Fields() {
		if !f.IsZero() {
			kept[sf.Name] = true
		}
	}
	return kept
}

// TestControllersReadOnlyCachedPodSpecFields fails when controller code reads
// a Pod spec field that PodCacheTransform strips, because the cached client
// returns the zero value for it without an error.
//
// The check is syntactic: it flags any read of "<name>.Spec.<Field>" where
// <name> contains "pod". It does not follow a spec copied into another variable.
func TestControllersReadOnlyCachedPodSpecFields(t *testing.T) {
	kept := keptPodSpecFields(t)
	if !kept["NodeName"] {
		t.Fatalf("PodCacheTransform no longer keeps NodeName, kept %v", kept)
	}

	fset := token.NewFileSet()
	for _, dir := range []string{".", "../extensions/controllers"} {
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range matches {
			if strings.HasSuffix(m, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, m, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			writes := map[ast.Expr]bool{}
			ast.Inspect(f, func(n ast.Node) bool {
				if a, ok := n.(*ast.AssignStmt); ok {
					for _, l := range a.Lhs {
						writes[l] = true
					}
				}
				return true
			})
			ast.Inspect(f, func(n ast.Node) bool {
				field, ok := n.(*ast.SelectorExpr)
				if !ok || writes[field] || kept[field.Sel.Name] {
					return true
				}
				spec, ok := field.X.(*ast.SelectorExpr)
				if !ok || spec.Sel.Name != "Spec" || !isPodName(spec.X) {
					return true
				}
				t.Errorf("%s reads Pod spec field %s, which PodCacheTransform strips", fset.Position(field.Pos()), field.Sel.Name)
				return true
			})
		}
	}
}

// isPodName reports whether e is an identifier or field named after a Pod.
// It skips a Sandbox's own PodTemplate, which never comes from the cache.
func isPodName(e ast.Expr) bool {
	var name string
	switch e := e.(type) {
	case *ast.Ident:
		name = e.Name
	case *ast.SelectorExpr:
		name = e.Sel.Name
	}
	name = strings.ToLower(name)
	return strings.Contains(name, "pod") && !strings.Contains(name, "template")
}
