/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package egressverification

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The stubs replace the tools of the agnhost image. Each test sets what they
// report through environment variables.
const (
	agnhostStub = `#!/bin/sh
for target; do :; done # The target is the last argument.
case "$target" in
  allowed:1) out=$ALLOWED_RESULT ;;
  denied:2) out=${SECOND_DENIED_RESULT:-$DENIED_RESULT} ;;
  *) out=$DENIED_RESULT ;;
esac
[ "$out" = connected ] && exit 0
echo "$out" >&2
exit 1
`
	digStub = `#!/bin/sh
exit "$DIG_EXIT_CODE"
`
)

func TestCheckEgress(t *testing.T) {
	tests := []struct {
		name string
		// env overrides the environment of a pod whose rules are in effect.
		env map[string]string
		// wantOutput is empty if the check must pass.
		wantOutput string
	}{
		{name: "rules in effect"},
		{name: "blocked by a rejecting rule", env: map[string]string{"DENIED_RESULT": "REFUSED"}},
		{
			name: "blocked by a missing route",
			env:  map[string]string{"DENIED_RESULT": "OTHER: dial tcp 192.0.2.1:443: connect: network is unreachable"},
		},
		{name: "no DNS check configured", env: map[string]string{"DENY_DNS": "", "DIG_EXIT_CODE": "0"}},
		{
			name:       "denied address is reachable",
			env:        map[string]string{"DENIED_RESULT": "connected"},
			wantOutput: "FAIL deny denied:1: reachable",
		},
		{
			name:       "only the second denied address is reachable",
			env:        map[string]string{"SECOND_DENIED_RESULT": "connected"},
			wantOutput: "FAIL deny denied:2: reachable",
		},
		{
			name:       "no network at all",
			env:        map[string]string{"ALLOWED_RESULT": "TIMEOUT"},
			wantOutput: "FAIL allow allowed:1: not reachable (TIMEOUT)",
		},
		{
			name:       "malformed denied address",
			env:        map[string]string{"DENIED_RESULT": "UNKNOWN: missing port in address"},
			wantOutput: "FAIL deny denied:1: could not check",
		},
		{
			name:       "agent holds every local port",
			env:        map[string]string{"DENIED_RESULT": "OTHER: dial tcp 192.0.2.1:443: connect: cannot assign requested address"},
			wantOutput: "FAIL deny denied:1: could not check",
		},
		{
			name:       "DNS server replies",
			env:        map[string]string{"DIG_EXIT_CODE": "0"},
			wantOutput: "FAIL deny DNS query for example.com: answered",
		},
		{
			name:       "dig cannot run",
			env:        map[string]string{"DIG_EXIT_CODE": "127"},
			wantOutput: "FAIL deny DNS query for example.com: could not check",
		},
		{
			name:       "no allowed address configured",
			env:        map[string]string{"ALLOW_TCP": ""},
			wantOutput: "FAIL ALLOW_TCP and DENY_TCP must both be set",
		},
		{
			name:       "no denied address configured",
			env:        map[string]string{"DENY_TCP": ""},
			wantOutput: "FAIL ALLOW_TCP and DENY_TCP must both be set",
		},
		{
			name:       "only spaces as denied addresses",
			env:        map[string]string{"DENY_TCP": " "},
			wantOutput: "FAIL ALLOW_TCP and DENY_TCP must both be set",
		},
	}

	bin := t.TempDir()
	for name, content := range map[string]string{"agnhost": agnhostStub, "dig": digStub} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"PATH":           bin + ":" + os.Getenv("PATH"),
				"ALLOW_TCP":      "allowed:1",
				"DENY_TCP":       "denied:1 denied:2",
				"DENY_DNS":       "example.com",
				"ALLOWED_RESULT": "connected",
				"DENIED_RESULT":  "TIMEOUT",
				"DIG_EXIT_CODE":  "9",
			}
			maps.Copy(env, tc.env)

			cmd := exec.Command("sh", "check-egress.sh")
			for key, value := range env {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			out, err := cmd.CombinedOutput()

			if tc.wantOutput == "" {
				if err != nil || len(out) != 0 {
					t.Fatalf("got error %v and output %q, want a silent pass", err, out)
				}
				return
			}
			if err == nil {
				t.Fatalf("the check passed, want it to fail with %q", tc.wantOutput)
			}
			if !strings.Contains(string(out), tc.wantOutput) {
				t.Errorf("got output %q, want it to contain %q", out, tc.wantOutput)
			}
		})
	}
}
