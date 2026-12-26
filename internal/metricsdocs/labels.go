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

package metricsdocs

import (
	"fmt"
	"go/ast"
	"slices"
	"strings"
)

const (
	labelsHeading  = "Labels:"
	requiresPrefix = "Requires: "

	requiresNone       = "none"
	requiresExtensions = "--extensions"
)

// declarationDoc returns the doc comment of a var declaration. The parser
// attaches it to the enclosing GenDecl when the var is not in a group.
func declarationDoc(decl *ast.GenDecl, spec *ast.ValueSpec) string {
	if !decl.Lparen.IsValid() {
		return decl.Doc.Text()
	}
	return spec.Doc.Text()
}

// describeLabels fills in the label docs of f from the doc comment of its
// declaration, which has to list them like this:
//
//	// Labels:
//	// - namespace: the namespace of the sandbox
//	// - result: "ready" | "error", with longer text
//	//   continued on indented lines.
//
// Every label has to be described and every description has to name a label, so
// a label added, renamed or removed without its comment fails the run.
func describeLabels(f *family, doc string) error {
	lines := strings.Split(strings.TrimSpace(doc), "\n")
	for i := 0; i < len(lines); i++ {
		if lines[i] == labelsHeading {
			if f.LabelDocs != nil {
				return fmt.Errorf("metric %s: comment has more than one %q list", f.Name, labelsHeading)
			}
			end := i + 1
			for end < len(lines) && lines[end] != "" {
				end++
			}
			docs, err := parseLabels(lines[i+1 : end])
			if err != nil {
				return fmt.Errorf("metric %s: %w", f.Name, err)
			}
			f.LabelDocs = docs
			i = end
		}
	}

	labels := slices.Concat(f.Labels, f.ConstLabels)
	for _, label := range labels {
		if f.LabelDocs[label] == "" {
			return fmt.Errorf("metric %s: label %s is not described under %q in its comment", f.Name, label, labelsHeading)
		}
		if strings.Count(f.LabelDocs[label], `"`)%2 != 0 {
			return fmt.Errorf("metric %s: label %s has an unclosed quote in its comment", f.Name, label)
		}
		if strings.Contains(f.LabelDocs[label], `""`) || strings.Contains(f.LabelDocs[label], "`") {
			return fmt.Errorf("metric %s: label %s has an empty quoted value or a backtick in its comment, which cannot be rendered as code", f.Name, label)
		}
	}
	for label := range f.LabelDocs {
		if !slices.Contains(labels, label) {
			return fmt.Errorf("metric %s: comment describes %s, which is not one of its labels", f.Name, label)
		}
	}
	return nil
}

// describeRequires fills in the flag f needs from the "Requires:" line in the
// doc comment of its declaration. A family that needs no flag has to say so, so
// a new one that needs --extensions cannot be published as always available by
// leaving the line out.
func describeRequires(f *family, doc string) error {
	for line := range strings.SplitSeq(doc, "\n") {
		value, ok := strings.CutPrefix(line, requiresPrefix)
		if !ok {
			continue
		}
		if f.Requires != "" {
			return fmt.Errorf("metric %s: comment has more than one %q line", f.Name, requiresPrefix)
		}
		f.Requires = value
	}
	if f.Requires != requiresNone && f.Requires != requiresExtensions {
		return fmt.Errorf("metric %s: comment needs a %q or %q line", f.Name, requiresPrefix+requiresNone, requiresPrefix+requiresExtensions)
	}
	return nil
}

// parseLabels reads the "- name: values" items of a Labels list.
func parseLabels(lines []string) (map[string]string, error) {
	values := make(map[string]string)
	current := ""
	for _, line := range lines {
		// gofmt indents the items when the var is not in a group.
		if item, ok := strings.CutPrefix(strings.TrimLeft(line, " "), "- "); ok {
			name, value, ok := strings.Cut(item, ": ")
			if !ok {
				return nil, fmt.Errorf("label comment %q is not of the form \"- name: values\"", line)
			}
			if _, ok := values[name]; ok {
				return nil, fmt.Errorf("label %s is described twice", name)
			}
			current = name
			values[name] = strings.TrimSpace(value)
			continue
		}
		if current == "" || !strings.HasPrefix(line, " ") {
			return nil, fmt.Errorf("unexpected line %q in the label list; indent continuation lines and end the list with an empty line", line)
		}
		values[current] += " " + strings.TrimSpace(line)
	}
	return values, nil
}
