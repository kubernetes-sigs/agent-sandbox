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

package snapshots

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/go-logr/logr"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"

	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

// Client creates sandboxes with GKE snapshot support. CreateSandbox and
// GetSandbox return snapshot-aware handles; DeleteSandbox, DeleteAll, and
// EnableAutoCleanup also clean up recorded manual triggers. Other methods
// come from the embedded core SDK client unchanged.
type Client struct {
	*sandbox.Client
	k8s *sandbox.K8sHelper
	log logr.Logger
	// namespace is the effective Options.Namespace, used when a call passes
	// an empty namespace.
	namespace string

	mu         sync.Mutex
	wrappers   map[wrapperKey]*Sandbox
	stopSignal context.CancelFunc // non-nil when the signal handler is active
}

// wrapperKey identifies one claim's wrapper so repeated GetSandbox calls
// reuse the same Engine and its recorded triggers.
type wrapperKey struct {
	namespace string
	claim     string
}

// NewClient validates that the PodSnapshot CRD is installed, then builds
// the core SDK client over the same K8sHelper.
func NewClient(ctx context.Context, opts sandbox.Options) (*Client, error) {
	h := opts.K8sHelper
	if h == nil {
		var err error
		h, err = sandbox.NewK8sHelper(opts.RestConfig, opts.Logger)
		if err != nil {
			return nil, err
		}
	}
	if h.RestConfig == nil {
		return nil, fmt.Errorf("snapshots: K8sHelper.RestConfig is required for CRD discovery")
	}
	if err := checkCRD(ctx, h.RestConfig); err != nil {
		return nil, err
	}
	opts.K8sHelper = h
	base, err := sandbox.NewClient(ctx, opts)
	if err != nil {
		return nil, err
	}
	ns := opts.Namespace
	if ns == "" {
		ns = "default"
	}
	return &Client{Client: base, k8s: h, log: h.Log, namespace: ns}, nil
}

// resolveNamespace mirrors the core client's empty-namespace default.
func (c *Client) resolveNamespace(namespace string) string {
	if namespace == "" {
		return c.namespace
	}
	return namespace
}

// CreateSandbox creates a sandbox through the core SDK and wraps it with
// snapshot support.
func (c *Client) CreateSandbox(ctx context.Context, warmPool, namespace string, opts ...sandbox.CreateOption) (*Sandbox, error) {
	sb, err := c.Client.CreateSandbox(ctx, warmPool, namespace, opts...)
	if err != nil {
		return nil, err
	}
	return c.wrap(ctx, sb, namespace), nil
}

// GetSandbox re-attaches to an existing sandbox by claim name and wraps it
// with snapshot support.
func (c *Client) GetSandbox(ctx context.Context, claimName, namespace string) (*Sandbox, error) {
	sb, err := c.Client.GetSandbox(ctx, claimName, namespace)
	if err != nil {
		return nil, err
	}
	return c.wrap(ctx, sb, namespace), nil
}

// DeleteSandbox cleans up the cached wrapper's manual triggers, deletes the
// claim through the core SDK, and evicts the wrapper.
func (c *Client) DeleteSandbox(ctx context.Context, claimName, namespace string) error {
	namespace = c.resolveNamespace(namespace)
	key := wrapperKey{namespace: namespace, claim: claimName}
	c.mu.Lock()
	target := c.wrappers[key]
	c.mu.Unlock()

	if target != nil {
		c.cleanupTriggers([]*Sandbox{target})
	}
	err := c.Client.DeleteSandbox(ctx, claimName, namespace)
	if err == nil {
		c.mu.Lock()
		// Identity check like onClosed: a replacement cached meanwhile stays.
		if c.wrappers[key] == target {
			delete(c.wrappers, key)
		}
		c.mu.Unlock()
	}
	return err
}

// DeleteAll closes the core-client handles, cleans up their manual triggers,
// and evicts their wrappers. Handles that fail to close keep their wrapper
// and trigger records.
func (c *Client) DeleteAll(ctx context.Context) {
	c.mu.Lock()
	covered := make(map[wrapperKey]*Sandbox, len(c.wrappers))
	maps.Copy(covered, c.wrappers)
	c.mu.Unlock()

	c.Client.DeleteAll(ctx)

	var closed []*Sandbox
	c.mu.Lock()
	for k, w := range covered {
		// Evict only handles the core actually closed: a successful Close
		// clears the claim name. Handles that failed to close keep their
		// wrapper and trigger records.
		if c.wrappers[k] == w && w.core().ClaimName() == "" {
			delete(c.wrappers, k)
			closed = append(closed, w)
		}
	}
	c.mu.Unlock()
	c.cleanupTriggers(closed)
}

// EnableAutoCleanup cleans up recorded manual triggers and deletes tracked
// sandboxes on SIGINT/SIGTERM, keeping caller-owned named claims like the
// core client. Call the returned function to stop the signal handler.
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

	var mu sync.Mutex
	var coreStop func()
	go func() {
		select {
		case sig := <-ch:
			signal.Stop(ch)
			c.mu.Lock()
			ws := make([]*Sandbox, 0, len(c.wrappers))
			for _, w := range c.wrappers {
				ws = append(ws, w)
			}
			c.mu.Unlock()
			c.cleanupTriggers(ws)
			if ctx.Err() == nil {
				// Register the core handler after trigger cleanup so its
				// re-raised signal cannot cut the cleanup short.
				stop := c.Client.EnableAutoCleanup()
				mu.Lock()
				coreStop = stop
				mu.Unlock()
			}
			p, _ := os.FindProcess(os.Getpid())
			_ = p.Signal(sig)
		case <-ctx.Done():
			signal.Stop(ch)
		}
	}()
	return func() {
		cancel()
		mu.Lock()
		defer mu.Unlock()
		if coreStop != nil {
			coreStop()
			coreStop = nil
		}
	}
}

// cleanupTriggers deletes the given wrappers' recorded manual triggers with
// a detached budget, logging failures without blocking the caller.
func (c *Client) cleanupTriggers(ws []*Sandbox) {
	if len(ws) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeCleanupBudget)
	defer cancel()
	for _, w := range ws {
		if err := w.Snapshots().CleanupTriggers(ctx); err != nil {
			c.log.Error(err, "manual trigger cleanup failed", "claim", w.core().ClaimName())
		}
	}
}

// wrap reuses the cached cleanup state while the claim UID and sandbox UID
// are unchanged, so the Engine keeps its recorded triggers across GetSandbox
// calls even when the core client re-attaches with a new handle pointer.
// The embedded handle stays immutable per wrapper: reattachment returns a
// new wrapper sharing the engine and lifecycle lock. A changed identity
// gets fresh cleanup state.
func (c *Client) wrap(ctx context.Context, sb *sandbox.Sandbox, namespace string) *Sandbox {
	namespace = c.resolveNamespace(namespace)
	key := wrapperKey{namespace: namespace, claim: sb.ClaimName()}
	claimUID, sandboxUID := c.objectUIDs(ctx, sb, namespace)

	c.mu.Lock()
	defer c.mu.Unlock()
	w := newSandbox(sb, c.k8s, namespace, c.log)
	w.client, w.cacheKey = c, key
	w.claimUID, w.sandboxUID = claimUID, sandboxUID
	if prev := c.wrappers[key]; prev != nil {
		switch {
		case claimUID != "" && prev.claimUID == claimUID && prev.sandboxUID == sandboxUID:
			w.engine = prev.engine
			w.lifecycleMu = prev.lifecycleMu
		case claimUID == "" || prev.claimUID == "":
			// Identity unconfirmed on either side: keep lifecycle exclusion and
			// retain the known identity so a later successful read still matches.
			// Cleanup state stays fail-safe fresh.
			w.lifecycleMu = prev.lifecycleMu
			if claimUID == "" {
				w.claimUID, w.sandboxUID = prev.claimUID, prev.sandboxUID
			}
		}
	}
	if c.wrappers == nil {
		c.wrappers = make(map[wrapperKey]*Sandbox)
	}
	c.wrappers[key] = w
	c.installEviction(w, key)
	return w
}

// reregister moves a wrapper to the claim identity Open just created, so
// DeleteAll and auto-cleanup still clean up its triggers.
func (c *Client) reregister(ctx context.Context, s *Sandbox) {
	ns := s.Snapshots().namespace
	claimUID, sandboxUID := c.objectUIDs(ctx, s.core(), ns)
	key := wrapperKey{namespace: ns, claim: s.ClaimName()}

	c.mu.Lock()
	defer c.mu.Unlock()
	if old := s.cacheKey; old != key && c.wrappers[old] == s {
		delete(c.wrappers, old)
	}
	s.claimUID, s.sandboxUID = claimUID, sandboxUID
	s.cacheKey = key
	if c.wrappers == nil {
		c.wrappers = make(map[wrapperKey]*Sandbox)
	}
	c.wrappers[key] = s
	c.installEviction(s, key)
}

// installEviction evicts w on successful Close, but only this instance: an
// old handle must not drop a replacement that reused the claim name.
func (c *Client) installEviction(w *Sandbox, key wrapperKey) {
	w.onClosed = func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.wrappers[key] == w {
			delete(c.wrappers, key)
		}
	}
}

// objectUIDs reads the claim and sandbox UIDs so wrap can tell a reattach
// from a same-name replacement. Read failures yield empty UIDs, which never
// match, so the caller gets fresh cleanup state.
func (c *Client) objectUIDs(ctx context.Context, sb *sandbox.Sandbox, namespace string) (claimUID, sandboxUID types.UID) {
	claim, err := c.k8s.ExtensionsClient.SandboxClaims(namespace).Get(ctx, sb.ClaimName(), metav1.GetOptions{})
	if err != nil {
		return "", ""
	}
	cr, err := c.k8s.AgentsClient.Sandboxes(namespace).Get(ctx, sb.SandboxName(), metav1.GetOptions{})
	if err != nil {
		return "", ""
	}
	return claim.UID, cr.UID
}

// checkCRD fails unless the cluster serves the PodSnapshot kind. A missing
// or forbidden group means the GKE Pod Snapshot Controller is not installed.
func checkCRD(ctx context.Context, cfg *rest.Config) error {
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return fmt.Errorf("snapshots: build discovery client: %w", err)
	}
	resources, err := disc.ServerResourcesForGroupVersionWithContext(ctx, podSnapshotGroup+"/"+podSnapshotVersion)
	if err != nil {
		if k8serrors.IsNotFound(err) || k8serrors.IsForbidden(err) {
			return fmt.Errorf("%w: %v", ErrCRDNotInstalled, err)
		}
		return fmt.Errorf("snapshots: discover podsnapshot resources: %w", err)
	}
	for _, r := range resources.APIResources {
		if r.Kind == "PodSnapshot" {
			return nil
		}
	}
	return fmt.Errorf("%w: %s/%s serves no PodSnapshot kind", ErrCRDNotInstalled, podSnapshotGroup, podSnapshotVersion)
}
