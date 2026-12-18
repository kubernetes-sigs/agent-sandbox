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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ktesting "k8s.io/client-go/testing"

	fakeextensions "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned/fake"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

func openIdleSandbox(t *testing.T, opts Options) (*Sandbox, *fakeextensions.Clientset) {
	t.Helper()
	sb, agents, claims := newTestSandbox(opts)
	setupWatchWithReactor(agents, claims, readySandbox("test-sandbox"))
	require.NoError(t, sb.Open(t.Context()))
	sandboxName := sb.SandboxName()
	agents.PrependReactor("get", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, readySandbox(sandboxName), nil
	})
	return sb, claims
}

func watchIdle(ctx context.Context, t *testing.T, sb *Sandbox) <-chan error {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- sb.CloseWhenIdle(ctx, time.Minute) }()
	synctest.Wait()
	sb.mu.Lock()
	monitoring := sb.idle.monitor != nil
	sb.mu.Unlock()
	require.True(t, monitoring)
	return result
}

func TestCloseWhenIdleTracksOverlappingOperations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sb, claims := openIdleSandbox(t, defaultTestOpts())
		uid := sb.claimUID
		first := sb.trackOp()
		result := watchIdle(t.Context(), t, sb)
		second := sb.trackOp()
		time.Sleep(2 * time.Minute)
		first()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		require.True(t, sb.IsReady())
		second()
		time.Sleep(59 * time.Second)
		require.True(t, sb.IsReady())
		// A failed operation is still activity on this session.
		_, err := sb.Commands().Start(t.Context(), "ignored")
		require.ErrorIs(t, err, ErrUnsupportedByRuntime)
		time.Sleep(59 * time.Second)
		require.True(t, sb.IsReady())
		time.Sleep(time.Second)
		require.NoError(t, <-result)
		require.Empty(t, sb.ClaimName())
		var deletes int
		for _, a := range claims.Actions() {
			if a.GetVerb() == "delete" {
				deletes++
				opts := a.(ktesting.DeleteAction).GetDeleteOptions()
				require.NotNil(t, opts.Preconditions)
				require.Equal(t, uid, *opts.Preconditions.UID)
			}
		}
		require.Equal(t, 1, deletes)
	})
}

func TestCloseWhenIdleCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sb, _ := openIdleSandbox(t, defaultTestOpts())
		require.Error(t, sb.CloseWhenIdle(t.Context(), 0))
		ctx, cancel := context.WithCancel(t.Context())
		result := watchIdle(ctx, t, sb)
		require.Error(t, sb.CloseWhenIdle(t.Context(), time.Minute))
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		time.Sleep(2 * time.Minute)
		require.True(t, sb.IsReady())
		result = watchIdle(t.Context(), t, sb)
		require.NoError(t, sb.Disconnect(t.Context()))
		require.NoError(t, sb.Open(t.Context()))
		require.ErrorIs(t, <-result, ErrNotReady)
		result = watchIdle(t.Context(), t, sb)
		require.NoError(t, sb.Close(t.Context()))
		require.ErrorIs(t, <-result, ErrNotReady)
	})
}

func TestCloseWhenIdleRejectsNamedOrReattachedClaim(t *testing.T) {
	opts := defaultTestOpts()
	opts.ClaimName = "caller-owned"
	named, _ := openIdleSandbox(t, opts)
	require.Error(t, named.CloseWhenIdle(t.Context(), time.Millisecond))
	require.True(t, named.IsReady())
	require.NoError(t, named.Close(t.Context()))

	synctest.Test(t, func(t *testing.T) {
		sb, _ := openIdleSandbox(t, defaultTestOpts())
		c, err := NewClient(t.Context(), sb.opts)
		require.NoError(t, err)
		sb.owner = c
		sb.trackClaim()
		result := watchIdle(t.Context(), t, sb)
		sb.connector.SetLastError(errors.New("lost tunnel"))
		attached, err := c.GetSandbox(t.Context(), sb.ClaimName(), sb.opts.Namespace)
		require.NoError(t, err)
		require.NotSame(t, sb, attached)
		time.Sleep(time.Minute)
		require.ErrorIs(t, <-result, ErrNotReady)
		require.Error(t, attached.CloseWhenIdle(t.Context(), time.Second))
		require.True(t, attached.IsReady())
		require.NoError(t, attached.Close(t.Context()))
	})
}

func TestCloseWhenIdleDeleteConflict(t *testing.T) {
	for _, replaced := range []bool{true, false} {
		name := "retry original"
		if replaced {
			name = "replacement"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sb, claims := openIdleSandbox(t, defaultTestOpts())
				original := sb.claimUID
				claimName := sb.ClaimName()
				var attempts int
				claims.PrependReactor("delete", "sandboxclaims", func(a ktesting.Action) (bool, runtime.Object, error) {
					opts := a.(ktesting.DeleteAction).GetDeleteOptions()
					if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != original {
						t.Error("delete did not pin the original claim UID")
					}
					attempts++
					if attempts == 1 {
						return true, nil, k8serrors.NewConflict(schema.GroupResource{Resource: "sandboxclaims"}, claimName, errors.New("conflict"))
					}
					return true, nil, nil
				})
				if replaced {
					claims.PrependReactor("get", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
						return true, &extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{UID: "replacement"}}, nil
					})
				}
				err := sb.CloseWhenIdle(t.Context(), time.Minute)
				if replaced {
					require.NoError(t, err)
					require.Equal(t, 1, attempts)
				} else {
					require.True(t, k8serrors.IsConflict(err))
					require.Equal(t, claimName, sb.ClaimName())
					require.NoError(t, sb.Close(t.Context()))
					require.Equal(t, 2, attempts)
				}
				require.Empty(t, sb.ClaimName())
			})
		})
	}
}

func TestCloseWhenIdleRechecksActivityAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sb, _ := openIdleSandbox(t, defaultTestOpts())
		sb.lifecycleSem <- struct{}{}
		require.ErrorIs(t, sb.CloseWhenIdle(t.Context(), time.Minute), ErrNotReady)
		<-sb.lifecycleSem
		result := watchIdle(t.Context(), t, sb)
		sb.lifecycleSem <- struct{}{}
		time.Sleep(time.Minute)
		synctest.Wait()
		done := sb.trackOp()
		done()
		<-sb.lifecycleSem
		synctest.Wait()
		time.Sleep(59 * time.Second)
		require.True(t, sb.IsReady())
		time.Sleep(time.Second)
		require.NoError(t, <-result)
	})
}

func TestCloseWhenIdleWatchStream(t *testing.T) {
	opts := defaultTestOpts()
	opts.Runtime = RuntimeSandboxd
	sb, _ := openIdleSandbox(t, opts)
	svc := newFakeWatcherService()
	startFakeWatcherServer(t, sb, svc)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events, err := sb.WatchDir(ctx, ".", false)
	require.NoError(t, err)
	svc.waitForHandler(t, 3*time.Second)
	sb.mu.Lock()
	active := sb.idle.active
	sb.mu.Unlock()
	require.Equal(t, 1, active)
	cancel()
	for range events {
	}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	require.NoError(t, sb.CloseWhenIdle(ctx, time.Millisecond))
}

func TestCloseWhenIdleRejectsWorkWhileDeleting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sb, claims := openIdleSandbox(t, defaultTestOpts())
		started, release := make(chan struct{}), make(chan struct{})
		claims.PrependReactor("delete", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
			close(started)
			<-release
			return true, nil, nil
		})
		result := watchIdle(t.Context(), t, sb)
		<-started
		_, runErr := sb.Run(t.Context(), "true")
		_, readErr := sb.Read(t.Context(), "file")
		_, watchErr := sb.WatchDir(t.Context(), ".", false)
		close(release)
		require.NoError(t, <-result)
		for _, err := range []error{runErr, readErr, watchErr} {
			require.ErrorIs(t, err, ErrNotReady)
		}
	})
}

func TestCloseWhenIdleManagedRetry(t *testing.T) {
	for _, method := range []string{"DeleteSandbox", "DeleteAll"} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := defaultTestOpts()
				opts.WaitForTermination = true
				sb, claims := openIdleSandbox(t, opts)
				client, err := NewClient(t.Context(), sb.opts)
				require.NoError(t, err)
				sb.owner = client
				sb.trackClaim()
				name, uid := sb.ClaimName(), sb.claimUID
				resource := schema.GroupResource{Resource: "sandboxclaims"}
				attempts := 0
				claims.PrependReactor("delete", "sandboxclaims", func(a ktesting.Action) (bool, runtime.Object, error) {
					attempts++
					options := a.(ktesting.DeleteAction).GetDeleteOptions()
					if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != uid {
						t.Error("managed cleanup must target the original UID")
					}
					if options.PropagationPolicy == nil || *options.PropagationPolicy != metav1.DeletePropagationForeground {
						t.Error("managed cleanup must honor WaitForTermination")
					}
					if attempts == 1 {
						return true, nil, k8serrors.NewConflict(resource, name, errors.New("conflict"))
					}
					return true, nil, nil
				})
				unavailable := errors.New("unavailable")
				claims.PrependReactor("get", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
					if attempts == 1 {
						return true, nil, unavailable
					}
					return true, nil, k8serrors.NewNotFound(resource, name)
				})
				require.ErrorIs(t, sb.CloseWhenIdle(t.Context(), time.Minute), unavailable)
				if method == "DeleteSandbox" {
					require.NoError(t, client.DeleteSandbox(t.Context(), name, opts.Namespace))
				} else {
					client.DeleteAll(t.Context())
				}
				require.Equal(t, 2, attempts)
				require.Empty(t, sb.ClaimName())
			})
		})
	}
}
