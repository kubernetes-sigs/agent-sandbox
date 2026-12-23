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
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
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

// apiReaderPodReads lists functions ("file.go:Func") that read Pods through
// APIReader, which returns the full Pod spec, so reading stripped fields is safe.
var apiReaderPodReads = map[string]bool{}

// TestControllersReadOnlyCachedPodSpecFields fails when controller code reads
// a Pod spec field that PodCacheTransform strips, because the cached client
// returns the zero value for it without an error.
//
// It flags any read of "<expr>.Spec.<Field>" where <expr> has type Pod or *Pod,
// except in apiReaderPodReads. It does not follow a spec copied into another variable.
func TestControllersReadOnlyCachedPodSpecFields(t *testing.T) {
	kept := keptPodSpecFields(t)
	if !kept["NodeName"] {
		t.Fatalf("PodCacheTransform no longer keeps NodeName, kept %v", kept)
	}

	fset := token.NewFileSet()
	imp := exportDataImporter(t, fset)
	for _, dir := range []string{".", "../extensions/controllers"} {
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		var files []*ast.File
		for _, m := range matches {
			if strings.HasSuffix(m, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, m, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		info := typeCheck(t, fset, imp, dir, files)
		for _, f := range files {
			for _, msg := range podSpecReads(fset, f, info, kept, apiReaderPodReads) {
				t.Error(msg)
			}
		}
	}
}

// exportDataImporter imports dependencies from the compiler export data that
// "go list -export" builds, which is much faster than type-checking from source.
func exportDataImporter(t *testing.T, fset *token.FileSet) types.Importer {
	t.Helper()
	out, err := exec.Command("go", "list", "-deps", "-export", "-f", "{{.ImportPath}}={{.Export}}", ".", "../extensions/controllers").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	exports := map[string]string{}
	for line := range strings.SplitSeq(string(out), "\n") {
		if path, file, ok := strings.Cut(line, "="); ok && file != "" {
			exports[path] = file
		}
	}
	return importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		file, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(file)
	})
}

func typeCheck(t *testing.T, fset *token.FileSet, imp types.Importer, name string, files []*ast.File) *types.Info {
	t.Helper()
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	conf := types.Config{Importer: imp, Error: func(err error) { t.Logf("type-checking %s: %v", name, err) }}
	_, _ = conf.Check(name, fset, files, info)
	return info
}

// podSpecReads returns a message for each read in f of a Pod spec field outside kept.
func podSpecReads(fset *token.FileSet, f *ast.File, info *types.Info, kept, allow map[string]bool) []string {
	var msgs []string
	writes := map[ast.Expr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok && a.Tok == token.ASSIGN {
			for _, l := range a.Lhs {
				writes[l] = true
			}
		}
		return true
	})
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && allow[filepath.Base(fset.Position(f.Pos()).Filename)+":"+fn.Name.Name] {
			continue
		}
		ast.Inspect(d, func(n ast.Node) bool {
			field, ok := n.(*ast.SelectorExpr)
			if !ok || writes[field] || kept[field.Sel.Name] {
				return true
			}
			spec, ok := field.X.(*ast.SelectorExpr)
			if !ok || spec.Sel.Name != "Spec" || !isPod(info.TypeOf(spec.X)) {
				return true
			}
			msgs = append(msgs, fmt.Sprintf("%s reads Pod spec field %s, which PodCacheTransform strips", fset.Position(field.Pos()), field.Sel.Name))
			return true
		})
	}
	return msgs
}

// isPod reports whether typ is corev1.Pod or a pointer to it.
func isPod(typ types.Type) bool {
	if p, ok := typ.(*types.Pointer); ok {
		typ = p.Elem()
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Pkg().Path() == "k8s.io/api/core/v1" && named.Obj().Name() == "Pod"
}

func TestPodSpecReads(t *testing.T) {
	src := `package p

import corev1 "k8s.io/api/core/v1"

func byVariable(p *corev1.Pod, item corev1.Pod) {
	_ = p.Spec.Containers
	_ = item.Spec.Volumes
	_ = p.Spec.NodeName
	p.Spec.Containers = nil
}

func fromAPIReader(p *corev1.Pod) { _ = p.Spec.Containers }

func notAPod(s *corev1.PodTemplateSpec) { _ = s.Spec.Containers }

func compound(p *corev1.Pod) { p.Spec.Hostname += "-x" }

var readHost = func(p *corev1.Pod) string { return p.Spec.Hostname }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := typeCheck(t, fset, exportDataImporter(t, fset), "p", []*ast.File{f})
	kept := map[string]bool{"NodeName": true}

	if got := podSpecReads(fset, f, info, kept, nil); len(got) != 5 {
		t.Errorf("got %d reads, want 5 (byVariable x2, fromAPIReader, compound, readHost): %v", len(got), got)
	}
	allow := map[string]bool{"p.go:fromAPIReader": true}
	if got := podSpecReads(fset, f, info, kept, allow); len(got) != 4 {
		t.Errorf("got %d reads with allowlist, want 4: %v", len(got), got)
	}
}
