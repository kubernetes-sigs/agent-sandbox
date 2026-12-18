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

package sandbox

import (
	"context"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// The sandbox mutex protects idleState, including updates from operations
// that started before the caller asked to watch for inactivity.
type idleState struct {
	ownedUID   types.UID
	generation uint64
	active     int
	monitor    *idleMonitor
	deleting   bool // Preserve the UID precondition across Close retries.
}

type idleMonitor struct {
	since   time.Time
	stopped chan struct{}
	timer   *time.Timer
	timeout time.Duration
}

// CloseWhenIdle waits for a full timeout without an active SDK operation,
// then closes the sandbox and deletes its claim, even with a Retain policy.
// Only use it for an exclusively owned, automatically named claim created
// through this handle. Other clients and detached work are invisible.
// A running command, process stream or directory watch holds the claim open.
// The clock starts at registration or when the last operation finishes.
//
// Call CloseWhenIdle from a goroutine and check its result. Cancel its context
// and wait for it to return before handing off the session. A lifecycle call
// interrupts monitoring with ErrNotReady. Cancellation cannot undo a committed
// close. If deletion fails, retry with Close. Set Options.ShutdownAfter as a
// separate hard deadline if the client process may exit.
func (s *Sandbox) CloseWhenIdle(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		return errors.New("sandbox: idle timeout must be positive")
	}
	m, err := s.startIdleMonitor(ctx, timeout)
	if err != nil {
		return err
	}
	defer func() {
		s.mu.Lock()
		if s.idle.monitor == m {
			s.idle.monitor = nil
		}
		m.timer.Stop()
		s.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.stopped:
			return ErrNotReady
		case <-m.timer.C:
		}

		select {
		case s.lifecycleSem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		case <-m.stopped:
			return ErrNotReady
		}
		closeNow, err := s.claimIdleClose(ctx, m)
		if closeNow {
			defer func() { <-s.lifecycleSem }()
			return s.closeLocked(ctx)
		}
		<-s.lifecycleSem
		if err != nil {
			return err
		}
	}
}

// claimIdleClose runs with lifecycleSem held. An operation can finish
// after the timer fires but before this check and reset the deadline.
func (s *Sandbox) claimIdleClose(ctx context.Context, m *idleMonitor) (bool, error) {
	if !s.connector.IsConnected() {
		return false, ErrNotReady
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.idle.monitor != m || s.claimUID != s.idle.ownedUID {
		return false, ErrNotReady
	}
	if s.idle.active != 0 || time.Since(m.since) < m.timeout {
		return false, nil
	}
	// trackOp checks deleting under this same lock before admitting work.
	s.idle.deleting = true
	s.idle.monitor = nil
	return true, nil
}

func (s *Sandbox) startIdleMonitor(ctx context.Context, timeout time.Duration) (*idleMonitor, error) {
	s.mu.Lock()
	generation := s.idle.generation
	s.mu.Unlock()
	select {
	case s.lifecycleSem <- struct{}{}:
		defer func() { <-s.lifecycleSem }()
	default:
		return nil, ErrNotReady
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.connector.IsConnected() {
		return nil, ErrNotReady
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation != s.idle.generation || s.released || s.suspended || s.idle.deleting {
		return nil, ErrNotReady
	}
	if s.claimUID == "" || s.claimUID != s.idle.ownedUID || s.opts.ClaimName != "" || s.opts.AdoptExisting {
		return nil, errors.New("sandbox: idle cleanup requires an automatically named claim created by this handle")
	}
	if s.idle.monitor != nil {
		return nil, errors.New("sandbox: already monitoring idle time")
	}
	m := &idleMonitor{since: time.Now(), stopped: make(chan struct{}), timer: time.NewTimer(timeout), timeout: timeout}
	s.idle.monitor = m
	return m, nil
}

// A monitor belongs to one continuous session, even if Open later
// reconnects the same handle to the same claim.
func (s *Sandbox) interruptIdleMonitor() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idle.generation++
	if m := s.idle.monitor; m != nil {
		close(m.stopped)
		s.idle.monitor = nil
	}
}
