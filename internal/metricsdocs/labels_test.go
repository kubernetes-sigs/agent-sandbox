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
	"testing"

	"github.com/stretchr/testify/require"
)

// TestExtractRejectsIncompleteComments covers the ways a declaration and its
// comment can disagree. Each would otherwise publish a missing or stale row.
func TestExtractRejectsIncompleteComments(t *testing.T) {
	tests := []struct {
		name    string
		comment string
		wantErr string
	}{
		{
			name:    "no comment",
			wantErr: "label result is not described",
		},
		{
			name:    "label without a description",
			comment: "// Labels:\n// - result: r.\n",
			wantErr: "label reason is not described",
		},
		{
			name:    "description of a label that does not exist",
			comment: "// Labels:\n// - result: r.\n// - reason: r.\n// - gone: g.\n",
			wantErr: "comment describes gone, which is not one of its labels",
		},
		{
			name:    "label described twice",
			comment: "// Labels:\n// - result: r.\n// - result: r.\n",
			wantErr: "label result is described twice",
		},
		{
			name:    "two label lists",
			comment: "// Labels:\n// - result: r.\n// - reason: r.\n//\n// Labels:\n// - result: r.\n// - reason: r.\n",
			wantErr: `more than one "Labels:" list`,
		},
		{
			name:    "unclosed quote",
			comment: "// Labels:\n// - result: \"ok\" | \"error.\n// - reason: r.\n",
			wantErr: "label result has an unclosed quote",
		},
		{
			name:    "empty quoted value",
			comment: "// Labels:\n// - result: \"\" when unset.\n// - reason: r.\n",
			wantErr: "label result has an empty quoted value or a backtick",
		},
		{
			name:    "backtick in a description",
			comment: "// Labels:\n// - result: `ok`.\n// - reason: r.\n",
			wantErr: "label result has an empty quoted value or a backtick",
		},
		{
			name:    "item without a separator",
			comment: "// Labels:\n// - result\n",
			wantErr: "is not of the form",
		},
		{
			// Unindented prose straight after the list would otherwise be
			// published as part of the last label, or dropped.
			name:    "list not ended by an empty line",
			comment: "// Labels:\n// - result: r.\n// - reason: r.\n// More prose.\n",
			wantErr: `unexpected line "More prose."`,
		},
		{
			name:    "no requires line",
			comment: "// Labels:\n// - result: r.\n// - reason: r.\n",
			wantErr: `comment needs a "Requires: none" or "Requires: --extensions" line`,
		},
		{
			name:    "unknown required flag",
			comment: "// Requires: extensions\n// Labels:\n// - result: r.\n// - reason: r.\n",
			wantErr: `comment needs a "Requires: none" or "Requires: --extensions" line`,
		},
		{
			name:    "two requires lines",
			comment: "// Requires: none\n// Requires: --extensions\n// Labels:\n// - result: r.\n// - reason: r.\n",
			wantErr: `more than one "Requires: " line`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := extractDeclarations(t, tc.comment+
				`var M = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "m_total", Help: "H."}, []string{"result", "reason"})`)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
