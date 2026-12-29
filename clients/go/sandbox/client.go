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
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/trace"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Key identifies a tracked sandbox in the registry.
type Key struct {
	Namespace string
	ClaimName string
}

// Client manages sandbox lifecycles and tracks active handles.
type Client struct {
	opts    Options
	k8s     *K8sHelper
	log     logr.Logger
	tracer  trace.Tracer
	svcName string

	mu       sync.Mutex
	registry map[Key]*Sandbox
	// namedClaims records claims requested with WithClaimName. Ownership is
	// kept here rather than on the handle because GetSandbox re-attaches
	// with a fresh handle.
	namedClaims map[Key]struct{}
	stopSignal  context.CancelFunc // non-nil when signal handler is active
}

// NewClient creates a Client with shared configuration.
func NewClient(_ context.Context, opts Options) (*Client, error) {
	if opts.ClaimName != "" || opts.AdoptExisting {
		return nil, errors.New("sandbox: ClaimName and AdoptExisting are per-sandbox; use WithClaimName and WithAdoptExisting with CreateSandbox")
	}
	opts.setDefaults()
	if err := opts.validateCommon(); err != nil {
		return nil, err
	}

	k8s := opts.K8sHelper
	if k8s == nil {
		var err error
		k8s, err = NewK8sHelper(opts.RestConfig, opts.Logger)
		if err != nil {
			return nil, err
		}
	}

	tracer, svcName := newTracer(opts)

	return &Client{
		opts:        opts,
		k8s:         k8s,
		log:         opts.Logger,
		tracer:      tracer,
		svcName:     svcName,
		registry:    make(map[Key]*Sandbox),
		namedClaims: make(map[Key]struct{}),
	}, nil
}

// CreateSandbox provisions a new sandbox and returns a managed handle.
// Optional CreateOption values override or merge onto the Client's base
// Options for this call. On failure, a claim with a generated name is
// cleaned up, and the Client keeps tracking it if that delete fails. A claim
// named with WithClaimName is left in place, and the Client tracks it only
// once CreateSandbox succeeds. DeleteAll and auto-cleanup also delete a claim
// with a generated name while CreateSandbox waits for its sandbox, and
// CreateSandbox then returns an error.
func (c *Client) CreateSandbox(ctx context.Context, warmPoolName, namespace string, opts ...CreateOption) (*Sandbox, error) {
	if namespace == "" {
		namespace = c.opts.Namespace
	}

	var co createOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&co)
		}
	}
	sandboxOpts := c.opts
	co.apply(&sandboxOpts)
	sandboxOpts.WarmPoolName = warmPoolName
	sandboxOpts.Namespace = namespace
	sandboxOpts.K8sHelper = c.k8s

	sb, err := New(ctx, sandboxOpts)
	if err != nil {
		return nil, err
	}

	// A failed Open leaves a named claim in place, so it is recorded first.
	if sandboxOpts.ClaimName != "" {
		c.mu.Lock()
		c.namedClaims[Key{Namespace: namespace, ClaimName: sandboxOpts.ClaimName}] = struct{}{}
		c.mu.Unlock()
	}

	sb.owner = c
	if err := sb.Open(ctx); err != nil {
		return nil, err
	}

	key := Key{Namespace: namespace, ClaimName: sb.ClaimName()}
	// Key may already be in the registry from a concurrent attach to this
	// claim, adopting an already-tracked claim, or a stale handle from a
	// deleted claim of the same name.
	return c.trackOrAdoptRace(key, sb), nil
}

// GetSandbox retrieves an existing sandbox by claim name. It reads the claim
// and returns the cached handle if that handle holds the same claim object,
// the claim is not being deleted, and the handle is connected or suspended.
// Otherwise it re-attaches. Re-attaching returns ErrSandboxDeleted if the
// claim is being deleted or was replaced. A suspended sandbox returns a
// handle that is not ready; call Resume on it. If reading the claim or
// re-attaching fails, the Client keeps tracking the previous handle so that
// DeleteAll still deletes its claim. It stops tracking that handle if the
// claim is gone or was replaced.
func (c *Client) GetSandbox(ctx context.Context, claimName, namespace string) (*Sandbox, error) {
	if namespace == "" {
		namespace = c.opts.Namespace
	}
	key := Key{Namespace: namespace, ClaimName: claimName}

	c.mu.Lock()
	existing := c.registry[key]
	c.mu.Unlock()
	var heldUID types.UID
	if existing != nil {
		heldUID = existing.heldClaimUID()
	}

	sandboxOpts := c.opts
	sandboxOpts.Namespace = namespace
	sandboxOpts.K8sHelper = c.k8s

	// Verify claim exists and resolve sandbox name before constructing handle.
	claim, err := c.k8s.verifyClaimExists(ctx, claimName, namespace, c.tracer, c.svcName)
	if existing != nil {
		switch {
		case err == nil && claimIdentityFailure(claim, existing.heldClaimUID()) == nil && (existing.IsReady() || existing.suspendedLocally()):
			return existing, nil
		// Stop tracking a handle whose claim is gone or was replaced. Keep it
		// on other errors, which say nothing about the claim.
		case errors.Is(err, ErrSandboxDeleted) || err == nil && claim.UID != heldUID:
			c.mu.Lock()
			if c.registry[key] == existing && existing.heldClaimUID() == heldUID {
				delete(c.registry, key)
			}
			c.mu.Unlock()
		}
	}
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to verify claim %q in %q: %w", claimName, namespace, err)
	}
	sandboxName, err := c.k8s.resolveSandboxName(ctx, claimName, namespace, claim.UID, sandboxOpts.SandboxReadyTimeout, c.tracer, c.svcName)
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to resolve sandbox for claim %q: %w", claimName, err)
	}

	sb, err := New(ctx, sandboxOpts)
	if err != nil {
		return nil, err
	}

	// Inject identity so Open() takes the reconnect path.
	sb.setClaim(claim)
	sb.mu.Lock()
	sb.sandboxName = sandboxName
	sb.mu.Unlock()

	if err := sb.Open(ctx); err != nil && !sb.suspendedLocally() {
		return nil, fmt.Errorf("sandbox: failed to re-attach to claim %q in %q: %w", claimName, namespace, err)
	}

	sb.owner = c
	// A concurrent GetSandbox/CreateSandbox for the same key may have installed
	// a handle while we were attaching; adopt it if so.
	return c.trackOrAdoptRace(key, sb), nil
}

// trackOrAdoptRace resolves the registry race that both CreateSandbox and
// GetSandbox can hit: another goroutine may have installed a handle for key
// while sb was being opened/attached. Under the lock it re-checks for a tracked
// handle that holds the same claim and is ready, or suspended while sb is not
// ready; if one exists it adopts that handle and tears down only
// sb's redundant transport (Disconnect), returning the tracked handle.
// Otherwise it returns sb, and registers it if sb still holds the key's claim.
//
// Disconnect (not Close) is deliberate: sb and the tracked handle reference the
// SAME shared claim, so Close would deleteClaim and destroy the sandbox out from
// under the handle we return. Disconnect runs on a detached context because the
// caller's ctx may already be cancelled/near-deadline, which would make
// Disconnect bail before tearing down the transport — leaking the very handle we
// discard.
func (c *Client) trackOrAdoptRace(key Key, sb *Sandbox) *Sandbox {
	c.mu.Lock()
	if tracked := c.registry[key]; keepTracked(tracked, sb) {
		c.mu.Unlock()
		if derr := sb.Disconnect(context.Background()); derr != nil {
			c.log.Error(derr, "disconnecting redundant handle after registry race", "claim", key.ClaimName, "namespace", key.Namespace)
		}
		return tracked
	}
	// A concurrent DeleteAll may have closed sb since it was opened.
	if name := sb.ClaimName(); name != "" && name == key.ClaimName {
		c.registry[key] = sb
	}
	c.mu.Unlock()
	return sb
}

// keepTracked reports whether tracked, the handle under a registry key, keeps
// the key instead of sb. Callers pass an sb that has just created, adopted or
// verified its claim, so it wins over a tracked handle that holds another
// claim object.
func keepTracked(tracked, sb *Sandbox) bool {
	return tracked != nil && tracked != sb && tracked.heldClaimUID() == sb.heldClaimUID() &&
		(tracked.IsReady() || (tracked.suspendedLocally() && !sb.IsReady()))
}

// claimChanged is called by a handle this Client owns when the claim it holds
// changes from oldName to newName, so the registry follows the claims that
// handles hold.
func (c *Client) claimChanged(sb *Sandbox, oldName, newName string) {
	ns := sb.opts.Namespace
	c.mu.Lock()
	defer c.mu.Unlock()
	if key := (Key{Namespace: ns, ClaimName: oldName}); c.registry[key] == sb {
		delete(c.registry, key)
	}
	if newName == "" {
		return
	}
	key := Key{Namespace: ns, ClaimName: newName}
	// A named handle can open its claim again after DeleteAll or
	// DeleteSandbox forgot the name.
	if sb.opts.ClaimName != "" {
		c.namedClaims[key] = struct{}{}
	}
	if !keepTracked(c.registry[key], sb) {
		c.registry[key] = sb
	}
}

// ListActiveSandboxes returns the connected and suspended handles, and stops
// tracking the other handles the caller disconnected.
func (c *Client) ListActiveSandboxes() []Key {
	c.mu.Lock()
	defer c.mu.Unlock()

	active := make([]Key, 0, len(c.registry))
	for key, sb := range c.registry {
		// Keep suspended handles: pruning them would make DeleteAll miss
		// their claims.
		if !sb.IsReady() && !sb.suspendedLocally() {
			// A handle that lost its transport without the caller letting
			// go, such as one whose port-forward died, also still owns its
			// claim.
			if sb.releasedByCaller() {
				delete(c.registry, key)
			}
			continue
		}
		active = append(active, key)
	}
	return active
}

// ListAllSandboxes lists SandboxClaim names in the given namespace, optionally
// narrowed with WithLabelSelector.
func (c *Client) ListAllSandboxes(ctx context.Context, namespace string, opts ...ListOption) ([]string, error) {
	if namespace == "" {
		namespace = c.opts.Namespace
	}
	var lo listOptions
	for _, opt := range opts {
		opt(&lo)
	}
	list, err := c.k8s.ExtensionsClient.SandboxClaims(namespace).List(ctx, metav1.ListOptions{LabelSelector: lo.labelSelector})
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to list claims in %q: %w", namespace, err)
	}
	names := make([]string, len(list.Items))
	for i := range list.Items {
		names[i] = list.Items[i].Name
	}
	return names, nil
}

// DeleteSandbox deletes whichever claim currently has the name claimName. If
// the Client tracks a handle that holds the claim, DeleteSandbox closes the
// handle. If Close fails, the Client keeps tracking the handle, so calling
// DeleteSandbox again retries it. A tracked handle that has moved to a claim
// with another name is left alone.
func (c *Client) DeleteSandbox(ctx context.Context, claimName, namespace string) error {
	if namespace == "" {
		namespace = c.opts.Namespace
	}
	key := Key{Namespace: namespace, ClaimName: claimName}

	c.mu.Lock()
	sb := c.registry[key]
	delete(c.namedClaims, key)
	c.mu.Unlock()

	if sb != nil {
		if replaced, err := sb.close(ctx, claimName); err != nil || !replaced {
			return err
		}
	}
	return c.deleteClaimByName(ctx, claimName, namespace)
}

// deleteClaimByName deletes the claim named claimName. With
// WaitForTermination, it deletes the claim in the foreground and waits until
// the claim it deleted is gone. A claim that isn't terminating after the
// delete was created afterwards.
func (c *Client) deleteClaimByName(ctx context.Context, claimName, namespace string) error {
	if !c.opts.WaitForTermination {
		return c.k8s.deleteClaim(ctx, claimName, namespace)
	}
	if _, err := c.k8s.deleteHeldClaim(ctx, claimName, namespace, "", true); err != nil {
		return err
	}
	claim, err := c.k8s.getClaim(ctx, claimName, namespace, c.tracer, c.svcName)
	if k8serrors.IsNotFound(err) || err == nil && claim.DeletionTimestamp == nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sandbox: failed to get claim %s: %w", claimName, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, c.opts.CleanupTimeout)
	defer cancel()
	return c.k8s.waitForClaimDeleted(waitCtx, claimName, namespace, claim.UID)
}

// DeleteAll closes every tracked handle, which deletes its claim. Best-effort:
// the Client keeps tracking a handle whose Close fails, so a later DeleteAll
// retries it.
func (c *Client) DeleteAll(ctx context.Context) {
	c.closeTracked(ctx, false)
}

// closeTracked closes every tracked handle. With keepNamed, handles of named
// claims are disconnected and no longer tracked, so a later DeleteAll keeps
// their claims.
func (c *Client) closeTracked(ctx context.Context, keepNamed bool) {
	type tracked struct {
		key  Key
		sb   *Sandbox
		keep bool
	}
	c.mu.Lock()
	snapshot := make([]tracked, 0, len(c.registry))
	for key, sb := range c.registry {
		_, named := c.namedClaims[key]
		keep := keepNamed && named
		snapshot = append(snapshot, tracked{key: key, sb: sb, keep: keep})
		if keep {
			delete(c.registry, key)
		}
		if !keepNamed {
			delete(c.namedClaims, key)
		}
	}
	c.mu.Unlock()

	// Close concurrently so a slow WaitForTermination wait on one claim cannot
	// delay the deletes of the rest.
	var wg sync.WaitGroup
	for _, t := range snapshot {
		wg.Go(func() {
			var err error
			if t.keep {
				err = t.sb.Disconnect(ctx)
				// An Open or Resume that finished while Disconnect waited
				// for the lifecycle lock tracks the handle again.
				c.mu.Lock()
				if c.registry[t.key] == t.sb {
					delete(c.registry, t.key)
				}
				c.mu.Unlock()
			} else {
				err = t.sb.Close(ctx)
			}
			if err != nil {
				c.log.Error(err, "cleanup failed", "claim", t.key.ClaimName, "namespace", t.key.Namespace)
			}
		})
	}
	wg.Wait()
}

// EnableAutoCleanup deletes tracked sandboxes on SIGINT/SIGTERM. Claims
// created with WithClaimName are caller-owned: their handles are
// disconnected but the claims are kept.
// Call the returned function to stop the signal handler.
func (c *Client) EnableAutoCleanup() (stop func()) {
	c.mu.Lock()
	if c.stopSignal != nil {
		c.mu.Unlock()
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.stopSignal = cancel
	c.mu.Unlock()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		select {
		case sig := <-ch:
			c.log.Info("signal received, cleaning up sandboxes", "signal", sig.String())
			c.closeTracked(context.Background(), true)
			signal.Stop(ch)
			// Re-raise so the default handler terminates the process.
			p, _ := os.FindProcess(os.Getpid())
			_ = p.Signal(sig)
		case <-ctx.Done():
			signal.Stop(ch)
		}
	}()

	return func() {
		cancel()
	}
}
