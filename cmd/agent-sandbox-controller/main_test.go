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
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"sigs.k8s.io/agent-sandbox/controllers"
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

func TestBuildScopedTokenIssuer(t *testing.T) {
	// Disabled when signing key file is empty.
	issuer, err := buildScopedTokenIssuer("", controllers.DefaultScopedTokenTTL, controllers.DefaultScopedTokenRenewBefore)
	require.NoError(t, err)
	assert.Nil(t, issuer)

	// Rejects non-positive durations even when disabled.
	_, err = buildScopedTokenIssuer("", 0, controllers.DefaultScopedTokenRenewBefore)
	require.ErrorContains(t, err, "--scoped-token-ttl must be positive")
	_, err = buildScopedTokenIssuer("", controllers.DefaultScopedTokenTTL, 0)
	require.ErrorContains(t, err, "--scoped-token-renew-before must be positive")

	// Loads valid signing key JSON file.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keyPath := filepath.Join(t.TempDir(), "signing-key.json")
	content := `{"kid":"2026-12","privateKey":"` + base64.RawURLEncoding.EncodeToString(priv.Seed()) + `"}`
	require.NoError(t, os.WriteFile(keyPath, []byte(content), 0o600))

	issuer, err = buildScopedTokenIssuer(keyPath, time.Hour, 10*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, issuer)
	assert.Equal(t, "2026-12", issuer.KeyID())

	// Rejects renewBefore >= ttl when enabled.
	_, err = buildScopedTokenIssuer(keyPath, 5*time.Minute, 5*time.Minute)
	require.ErrorContains(t, err, "must be less than ttl")
}
