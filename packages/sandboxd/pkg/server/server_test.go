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

package server

import (
	"context"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
)

// idleShutdownBudget stays well under processShutdownGrace: an idle daemon
// should not come close to the child grace period.
const idleShutdownBudget = processShutdownGrace / 4

func newIdleServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(Options{RootDir: t.TempDir(), Log: logr.Discard()})
	require.NoError(t, err)
	return s
}

func TestShutdownProcessesSkipsGraceWhenIdle(t *testing.T) {
	s := newIdleServer(t)

	start := time.Now()
	s.ShutdownProcesses(context.Background())
	elapsed := time.Since(start)

	require.Less(t, elapsed, idleShutdownBudget,
		"an idle daemon must not wait out the %v child grace period", processShutdownGrace)
}

func TestShutdownProcessesTerminatesARecordedChild(t *testing.T) {
	s := newIdleServer(t)

	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, s.registry.StartChild(cmd, cmd.Start))

	s.ShutdownProcesses(context.Background())

	var exitErr *exec.ExitError
	require.ErrorAs(t, s.registry.WaitChild(cmd), &exitErr)
	require.Equal(t, syscall.SIGTERM, exitErr.Sys().(syscall.WaitStatus).Signal())
}
