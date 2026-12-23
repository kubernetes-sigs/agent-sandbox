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

package processmanager

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
)

// ErrShuttingDown means the registry has stopped accepting new children.
var ErrShuttingDown = errors.New("sandboxd is shutting down")

// ProcessRegistry provides thread-safe management of virtual process IDs
// and process handles.
type ProcessRegistry struct {
	mu         sync.RWMutex
	processes  map[int32]*ManagedProcess
	pidCounter atomic.Int32

	// childMu guards shutdown and the OS PIDs that StartChild started
	// and WaitChild has not yet collected.
	childMu      sync.Mutex
	children     map[int]int
	childrenDone chan struct{}
	shuttingDown bool
}

// NewProcessRegistry returns an empty registry.
func NewProcessRegistry() *ProcessRegistry {
	return &ProcessRegistry{
		processes:    make(map[int32]*ManagedProcess),
		children:     make(map[int]int),
		childrenDone: closedChildren(),
	}
}

func closedChildren() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// NextPID generates a monotonically incrementing virtual process ID starting
// at 1. Wrap-around after 2^31 starts is acceptable: IDs only need to be
// unique among concurrently live processes in the registry.
func (r *ProcessRegistry) NextPID() int32 {
	return r.pidCounter.Add(1)
}

// Register adds p to the registry, keyed by its virtual ID.
func (r *ProcessRegistry) Register(p *ManagedProcess) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.processes[p.ID] = p
}

// Get looks up a process by virtual ID.
func (r *ProcessRegistry) Get(pid int32) (*ManagedProcess, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.processes[pid]
	return p, ok
}

// Remove deletes a process from the registry.
func (r *ProcessRegistry) Remove(pid int32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.processes, pid)
}

// BeginShutdown stops new launches and reports whether any children remain.
// Use the same lock as StartChild so a launch cannot race the idle check.
func (r *ProcessRegistry) BeginShutdown() bool {
	r.childMu.Lock()
	defer r.childMu.Unlock()
	r.shuttingDown = true
	return len(r.children) != 0
}

// WaitForChildren waits until every child recorded by StartChild has been
// collected, or ctx expires. It returns true when the registry is empty.
func (r *ProcessRegistry) WaitForChildren(ctx context.Context) bool {
	for {
		r.childMu.Lock()
		if len(r.children) == 0 {
			r.childMu.Unlock()
			return true
		}
		done := r.childrenDone
		r.childMu.Unlock()

		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
	}
}

// SignalAll sends sig to the process group of every child recorded by
// StartChild, which covers both Start processes and Execute commands. If the
// group signal fails, it signals the child's PID instead.
func (r *ProcessRegistry) SignalAll(sig syscall.Signal) {
	r.childMu.Lock()
	defer r.childMu.Unlock()
	for pid := range r.children {
		if err := syscall.Kill(-pid, sig); err != nil {
			_ = syscall.Kill(pid, sig)
		}
	}
}
