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

//go:build linux

package server

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"sigs.k8s.io/agent-sandbox/packages/sandboxd/pkg/processmanager"
	processv1 "sigs.k8s.io/agent-sandbox/packages/sandboxd/spec/process/v1"
)

// TestStartKeepsExitStatusWhileReaping runs the orphan reaper without pause,
// as sandboxd does when it runs as PID 1, while a command exits. A command
// the registry does not track is reaped before Start waits for it, and Start
// then reports -1 instead of the command's exit status. The run-as cases need
// root and are skipped otherwise.
func TestStartKeepsExitStatusWhileReaping(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pty   *processv1.PTY
		runAs bool
	}{
		{"pipes", nil, false},
		{"pty", &processv1.PTY{}, false},
		{"pty with size", &processv1.PTY{Cols: 80, Rows: 24}, false},
		{"pipes as another user", nil, true},
		{"pty as another user", &processv1.PTY{Cols: 80, Rows: 24}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.runAs {
				requireRunAsPrivileges(t)
				root = runAsRootDir(t)
			}
			registry := processmanager.NewProcessRegistry()
			processServer := NewProcessServer(root, registry, 0, logr.Discard())
			if tc.runAs {
				processServer.runAs = testRunAsPolicy
			}
			grpcServer := grpc.NewServer()
			processv1.RegisterProcessServiceServer(grpcServer, processServer)
			client := connectProcessClient(t, grpcServer)

			done := make(chan struct{})
			reaperStopped := make(chan struct{})
			go func() {
				defer close(reaperStopped)
				for {
					select {
					case <-done:
						return
					default:
						registry.ReapOrphans()
						time.Sleep(time.Millisecond)
					}
				}
			}()
			t.Cleanup(func() {
				close(done)
				<-reaperStopped
			})

			// The background sleep keeps the command's output open after the
			// command exits, so Start waits for its output for a while before
			// it collects the exit status. That leaves the reaper time to
			// find the exited command. The sleep ignores the SIGHUP that the
			// end of the terminal's session sends it.
			stream, err := client.Start(testCtx(t), &processv1.StartRequest{
				Config: &processv1.ProcessConfig{Command: []string{"sh", "-c", "trap '' HUP; sleep 0.5 & exit 7"}},
				Pty:    tc.pty,
			})
			require.NoError(t, err)
			require.Equal(t, int32(7), drainStart(t, stream).exitCode)
		})
	}
}
