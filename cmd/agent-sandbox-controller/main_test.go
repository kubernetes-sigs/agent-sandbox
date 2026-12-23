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

package main

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

func TestValidateLeaderElectionNamespace(t *testing.T) {
	require.NoError(t, validateLeaderElectionNamespace(nil))
	require.EqualError(t, validateLeaderElectionNamespace(rest.ErrNotInCluster),
		"--leader-election-namespace must be set when running in namespaced mode outside a cluster")

	inClusterConfigErr := errors.New("service account token is unavailable")
	err := validateLeaderElectionNamespace(inClusterConfigErr)
	require.ErrorContains(t, err, "check in-cluster configuration for automatic namespace detection")
	assert.ErrorIs(t, err, inClusterConfigErr)
}

func TestParseWatchNamespaces(t *testing.T) {
	tests := []struct {
		name          string
		flag          string
		env           string
		expected      []string
		expectedError string
	}{
		{
			name:     "empty flag and no env is cluster-scoped",
			expected: nil,
		},
		{
			name:     "single namespace",
			flag:     "team-a",
			expected: []string{"team-a"},
		},
		{
			name:     "multiple namespaces",
			flag:     "team-a,team-b,team-c",
			expected: []string{"team-a", "team-b", "team-c"},
		},
		{
			name:     "trims whitespace and drops empty entries",
			flag:     " team-a , , team-b ,",
			expected: []string{"team-a", "team-b"},
		},
		{
			name:     "deduplicates repeated namespaces",
			flag:     "team-a,team-a",
			expected: []string{"team-a"},
		},
		{
			name:     "deduplicates after trimming",
			flag:     "team-a, team-a ,team-b,team-b",
			expected: []string{"team-a", "team-b"},
		},
		{
			name:     "falls back to WATCH_NAMESPACE env var",
			env:      "team-a,team-b",
			expected: []string{"team-a", "team-b"},
		},
		{
			name:     "flag takes precedence over env var",
			flag:     "team-a",
			env:      "team-b",
			expected: []string{"team-a"},
		},
		{
			name:     "empty env var is cluster-scoped",
			env:      "",
			expected: nil,
		},
		{
			name:          "rejects flag with no namespaces",
			flag:          " , , ",
			env:           "team-a",
			expectedError: "--namespace must contain at least one non-empty namespace",
		},
		{
			name:          "rejects environment variable with no namespaces",
			env:           " , , ",
			expectedError: "WATCH_NAMESPACE must contain at least one non-empty namespace",
		},
		{
			name:          "rejects invalid namespace name",
			flag:          "Team_A",
			expectedError: `--namespace contains invalid namespace "Team_A": a lowercase RFC 1123 label must consist of lower case alphanumeric characters or '-', and must start and end with an alphanumeric character (e.g. 'my-name',  or '123-abc', regex used for validation is '[a-z0-9]([-a-z0-9]*[a-z0-9])?')`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Always set WATCH_NAMESPACE so the result does not depend on the
			// environment inherited from the test runner.
			t.Setenv("WATCH_NAMESPACE", tt.env)
			actual, err := parseWatchNamespaces(tt.flag)
			if tt.expectedError != "" {
				require.EqualError(t, err, tt.expectedError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestParseSandboxRouterPodSelector(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    map[string]string
		wantErr string
	}{
		{name: "empty disables", value: "", want: nil},
		{name: "single label", value: "app=sandbox-router", want: map[string]string{"app": "sandbox-router"}},
		{name: "multiple labels and whitespace", value: " app = sandbox-router , component = proxy ",
			want: map[string]string{"app": "sandbox-router", "component": "proxy"}},
		{name: "missing equals", value: "app", wantErr: "must be key=value"},
		{name: "empty key", value: "=value", wantErr: "must be key=value"},
		{name: "invalid value", value: "app=bad value", wantErr: "is invalid"},
		{name: "duplicate key", value: "app=a,app=b", wantErr: "more than once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSandboxRouterPodSelector(tt.value)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
