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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/trace"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	k8stypes "k8s.io/apimachinery/pkg/types"

	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// Sandbox manages the lifecycle of a single agent-sandbox instance.
// Operations are split across Commands and Files.
type Sandbox struct {
	k8s       *K8sHelper
	connector *connector
	commands  *Commands
	files     *Files
	watchers  *Watchers
	opts      Options
	log       logr.Logger

	claimName   string
	claimUID    k8stypes.UID
	sandboxName string
	sandboxUID  k8stypes.UID
	suspended   bool // set by Suspend or by Open on a suspended sandbox, cleared by Resume, a successful Open, and Close
	released    bool // set by Disconnect, cleared by Close, a new claim, and a successful Open or Resume
	podName     string
	podIP       string
	serviceFQDN string
	annotations map[string]string

	// terminatingClaim is a claim that rollbackOpen deleted in the foreground
	// and that Close still waits for.
	terminatingClaim claimRef

	// owner is the managed Client that tracks this handle's claim. It is set
	// before the handle is shared and is told whenever claimName changes.
	owner *Client

	lifecycleSem chan struct{}
	mu           sync.Mutex
	inflightOps  *sync.WaitGroup
	idle         idleState
	draining     bool // set by Close before drain; checked by trackOp
	// lifecycleCancels holds the cancel functions of lifecycle operations:
	// the one holding the semaphore and any parked waiting for it, so
	// Close and Disconnect can interrupt them all.
	lifecycleCancels   map[int]context.CancelFunc
	lifecycleCancelSeq int

	tracer           trace.Tracer
	traceServiceName string
	lifecycleSpan    trace.Span
	lifecycleCtx     context.Context
}

// Compile-time interface checks.
var (
	_ Handle = (*Sandbox)(nil)
	_ Info   = (*Sandbox)(nil)
)

// New creates a new Sandbox with the given options.
// Call Open() to create a sandbox and establish connectivity.
func New(_ context.Context, opts Options) (*Sandbox, error) {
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

	// Select connection strategy based on options.
	var strategy ConnectionStrategy
	switch {
	case opts.APIURL != "":
		strategy = &DirectStrategy{URL: opts.APIURL}
	case opts.Connectivity.isInCluster():
		// Caller is on the pod network and has opted to dial
		// the runtime on the pod IP.
		ics := &inClusterStrategy{
			httpPort:      opts.ServerPort,
			useServiceDNS: opts.Connectivity == ConnectivityInClusterService,
			log:           opts.Logger,
			tracer:        tracer,
			svcName:       svcName,
		}
		if opts.Runtime == RuntimeSandboxd {
			ics.httpPort = opts.SandboxdRESTPort
			ics.grpcPort = opts.SandboxdGRPCPort
		}
		strategy = ics
	case opts.Connectivity == ConnectivityRouterPortForward:
		// REST and gRPC both go through the sandbox-router.
		strategy = newTunnelStrategy(k8s, opts, tracer, svcName, true)
	case opts.Runtime == RuntimeSandboxd:
		// sandboxd talks to the sandbox pod, not the sandbox-router, and the
		// default transport reaches it without pod-network access: a
		// port-forward directly to the pod (validated earlier: GatewayName is
		// rejected with RuntimeSandboxd).
		strategy = &podTunnelStrategy{
			restPort: opts.SandboxdRESTPort,
			grpcPort: opts.SandboxdGRPCPort,
			log:      opts.Logger,
			tracer:   tracer,
			svcName:  svcName,
			tunnel: &portForwardTunnel{
				name:       "sandboxd pod port-forward",
				coreClient: k8s.CoreClient,
				restConfig: k8s.RestConfig,
				namespace:  opts.Namespace,
				pfTimeout:  opts.PortForwardReadyTimeout,
				log:        opts.Logger,
			},
		}
	case opts.GatewayName != "":
		strategy = &gatewayStrategy{
			dynamicClient:    k8s.DynamicClient,
			gatewayName:      opts.GatewayName,
			gatewayNamespace: opts.GatewayNamespace,
			gatewayScheme:    opts.GatewayScheme,
			timeout:          opts.GatewayReadyTimeout,
			log:              opts.Logger,
			tracer:           tracer,
			svcName:          svcName,
		}
	default:
		strategy = newTunnelStrategy(k8s, opts, tracer, svcName, false)
	}

	serverPort := opts.ServerPort
	routerHeaders := opts.Runtime != RuntimeSandboxd && !opts.Connectivity.isInCluster()
	if opts.Connectivity == ConnectivityRouterPortForward && opts.Runtime == RuntimeSandboxd {
		// X-Sandbox-Port selects sandboxd's REST listener.
		routerHeaders = true
		serverPort = opts.SandboxdRESTPort
	}
	conn := newConnector(connectorConfig{
		Strategy:            strategy,
		Namespace:           opts.Namespace,
		ServerPort:          serverPort,
		SandboxdGRPCPort:    opts.SandboxdGRPCPort,
		RouterHeaders:       routerHeaders,
		SandboxdAuthToken:   opts.SandboxdAuthToken,
		RouterAuthToken:     opts.RouterAuthToken,
		RequestTimeout:      opts.RequestTimeout,
		PerAttemptTimeout:   opts.PerAttemptTimeout,
		HTTPTransport:       opts.HTTPTransport,
		DisablePodIPRouting: opts.DisablePodIPRouting,
		Log:                 opts.Logger,
		Tracer:              tracer,
		TraceServiceName:    svcName,
	})

	// Wire strategy connector references for death notifications (and, for
	// the pod tunnel, gRPC target publication).
	if ts, ok := strategy.(*tunnelStrategy); ok {
		ts.tunnel.onDied = conn.SetLastError
	}
	if pts, ok := strategy.(*podTunnelStrategy); ok {
		pts.connector = conn
		pts.tunnel.onDied = conn.SetLastError
	}
	if ics, ok := strategy.(*inClusterStrategy); ok {
		ics.connector = conn
	}

	s := &Sandbox{
		k8s:              k8s,
		connector:        conn,
		opts:             opts,
		log:              opts.Logger,
		lifecycleSem:     make(chan struct{}, 1),
		inflightOps:      &sync.WaitGroup{},
		tracer:           tracer,
		traceServiceName: svcName,
	}

	errPrefix := s.errPrefix
	trackOp := s.trackOp
	getLifecycleCtx := s.currentLifecycleCtx

	s.commands = &Commands{
		connector:    conn,
		runtime:      opts.Runtime,
		tracer:       tracer,
		svcName:      svcName,
		log:          opts.Logger,
		errPrefix:    errPrefix,
		trackOp:      trackOp,
		lifecycleCtx: getLifecycleCtx,
	}
	s.files = &Files{
		connector:    conn,
		runtime:      opts.Runtime,
		tracer:       tracer,
		svcName:      svcName,
		log:          opts.Logger,
		maxDownload:  opts.MaxDownloadSize,
		maxUpload:    opts.MaxUploadSize,
		errPrefix:    errPrefix,
		trackOp:      trackOp,
		lifecycleCtx: getLifecycleCtx,
	}
	s.watchers = &Watchers{
		trackStream:  func() func() { return s.trackActivity(false) },
		connector:    conn,
		runtime:      opts.Runtime,
		tracer:       tracer,
		svcName:      svcName,
		log:          opts.Logger,
		errPrefix:    errPrefix,
		trackOp:      trackOp,
		lifecycleCtx: getLifecycleCtx,
	}

	// The pod tunnel needs the resolved pod name at Connect time.
	// The in-cluster strategy needs the pod IP.
	if pts, ok := strategy.(*podTunnelStrategy); ok {
		pts.getPodName = s.PodName
	}
	if ics, ok := strategy.(*inClusterStrategy); ok {
		ics.getServiceFQDN = s.ServiceFQDN
		ics.getPodIP = s.PodIP
	}

	return s, nil
}

// Open creates a SandboxClaim and waits for the sandbox to become ready,
// then discovers the API URL based on the configured connection mode.
// On failure after claim creation, a claim with a generated name is
// automatically deleted; if deletion also fails, call Close() to retry.
// A claim named by ClaimName is caller-owned and is left in place.
// Re-opening a handle whose sandbox is suspended returns ErrNotReady and
// keeps the handle, so Resume can bring the sandbox back.
func (s *Sandbox) Open(ctx context.Context) (retErr error) {
	select {
	case s.lifecycleSem <- struct{}{}:
		defer func() { <-s.lifecycleSem }()
	case <-ctx.Done():
		return fmt.Errorf("sandbox[%s/%s]: open cancelled waiting for lifecycle lock: %w", s.opts.Namespace, s.ClaimName(), ctx.Err())
	}

	s.interruptIdleMonitor()
	openCtx, openCancel := context.WithCancel(ctx)
	unregister := s.registerLifecycleCancel(openCancel)
	defer func() {
		openCancel()
		unregister()
	}()

	// Check connectivity outside s.mu to avoid nested lock ordering
	// (s.mu → c.mu). The lifecycleSem serializes all lifecycle operations,
	// so no concurrent mutation is possible between this check and the
	// state reads below.
	if s.connector.IsConnected() {
		return ErrAlreadyOpen
	}

	s.mu.Lock()
	if s.claimName != "" && s.sandboxName == "" {
		s.mu.Unlock()
		return ErrOrphanedClaim
	}
	reconnect := s.claimName != ""
	s.mu.Unlock()

	// Start lifecycle span.
	s.mu.Lock()
	if s.lifecycleSpan != nil {
		s.lifecycleSpan.End()
	}
	lifecycleParent := trace.ContextWithSpan(context.Background(), trace.SpanFromContext(openCtx))
	s.lifecycleCtx, s.lifecycleSpan = s.tracer.Start(lifecycleParent, s.traceServiceName+".lifecycle")
	s.mu.Unlock()

	// Inject lifecycle span into openCtx so child operations inherit it.
	openCtx = trace.ContextWithSpan(openCtx, trace.SpanFromContext(s.lifecycleCtx))

	defer func() {
		if retErr != nil {
			s.mu.Lock()
			if s.lifecycleSpan != nil {
				recordError(s.lifecycleSpan, retErr)
				s.lifecycleSpan.End()
				s.lifecycleSpan = nil
				s.lifecycleCtx = nil
			}
			s.mu.Unlock()
		}
	}()

	if reconnect {
		return s.reconnect(openCtx)
	}

	if err := validateWarmPoolName(s.opts.WarmPoolName); err != nil {
		return err
	}

	// Create claim, or adopt the existing one on conflict when asked to.
	claim, err := s.k8s.createClaim(openCtx, newClaim(&s.opts, time.Now()), s.tracer, s.traceServiceName)
	if err != nil {
		if !s.opts.AdoptExisting || !k8serrors.IsAlreadyExists(err) {
			return err
		}
		if claim, err = s.adoptClaim(openCtx); err != nil {
			return err
		}
	}
	claimName := claim.Name
	s.setClaim(claim)
	if s.opts.ClaimName == "" && !s.opts.AdoptExisting {
		s.mu.Lock()
		s.idle.ownedUID = claim.UID
		s.mu.Unlock()
	}

	// Resolve sandbox name (may differ from claim name with warm pool).
	resolveStart := time.Now()
	sandboxName, err := s.k8s.resolveSandboxName(openCtx, claimName, s.opts.Namespace, claim.UID, s.opts.SandboxReadyTimeout, s.tracer, s.traceServiceName)
	if err != nil {
		return s.rollbackOpen(err)
	}
	s.connector.SetIdentity(sandboxName)

	// Subtract resolution time from the ready timeout budget.
	remainingTimeout := s.opts.SandboxReadyTimeout - time.Since(resolveStart)
	if remainingTimeout <= 0 {
		return s.rollbackOpen(fmt.Errorf("%w: sandbox name resolution consumed the entire timeout budget", ErrTimeout))
	}

	// Wait for sandbox to be ready.
	state, err := s.k8s.waitForSandboxReady(openCtx, sandboxName, s.opts.Namespace, remainingTimeout, 0, "", "", s.tracer, s.traceServiceName)
	if err != nil {
		return s.rollbackOpen(err)
	}
	s.setState(state)
	s.connector.SetPodIP(state.PodIP)

	// Connect transport.
	if err := s.connector.Connect(openCtx); err != nil {
		return s.rollbackOpen(err)
	}
	s.setSuspendedLocally(false)
	s.trackClaim()

	return nil
}

// adoptClaim fetches the existing claim named by ClaimName after a create
// conflict and checks that it is safe to attach to: it must not be
// terminating and must reference exactly the requested warm pool.
func (s *Sandbox) adoptClaim(ctx context.Context) (*extv1beta1.SandboxClaim, error) {
	name, ns := s.opts.ClaimName, s.opts.Namespace
	existing, err := s.k8s.getClaim(ctx, name, ns, s.tracer, s.traceServiceName)
	if err != nil {
		return nil, fmt.Errorf("%w: getting existing claim %s in %s after conflict: %w", ErrClaimFailed, name, ns, err)
	}
	if existing.DeletionTimestamp != nil {
		return nil, fmt.Errorf("%w: existing claim %s in %s is terminating", ErrSandboxDeleted, name, ns)
	}
	if existing.Spec.WarmPoolRef.Name != s.opts.WarmPoolName {
		return nil, fmt.Errorf("%w: existing claim %s in %s references warm pool %q, not %q", ErrClaimFailed, name, ns, existing.Spec.WarmPoolRef.Name, s.opts.WarmPoolName)
	}
	s.log.Info("claim adopted", "claim", name, "namespace", ns)
	return existing, nil
}

func (s *Sandbox) reconnect(ctx context.Context) error {
	ctx, span := startSpan(ctx, s.tracer, s.traceServiceName, "reconnect")
	defer span.End()

	reconnCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var reconnCancel context.CancelFunc
		reconnCtx, reconnCancel = context.WithTimeout(ctx, s.opts.SandboxReadyTimeout)
		defer reconnCancel()
	}

	claimName := s.ClaimName()
	sandboxName := s.SandboxName()
	s.log.Info("reconnecting transport", "claim", claimName, "sandbox", sandboxName)

	claim, err := s.k8s.verifyClaimExists(reconnCtx, claimName, s.opts.Namespace, s.tracer, s.traceServiceName)
	if err != nil {
		s.mu.Lock()
		if k8serrors.IsNotFound(err) {
			s.claimName = ""
			s.claimUID = ""
			s.sandboxName = ""
			s.podName = ""
			s.podIP = ""
			s.serviceFQDN = ""
			s.annotations = nil
			s.mu.Unlock()
			s.notifyOwner(claimName)
			retErr := fmt.Errorf("%w: %w", ErrSandboxDeleted, err)
			recordError(span, retErr)
			return retErr
		}
		s.sandboxName = ""
		s.podName = ""
		s.podIP = ""
		s.serviceFQDN = ""
		s.annotations = nil
		s.mu.Unlock()
		recordError(span, err)
		return fmt.Errorf("%w: %w", ErrOrphanedClaim, err)
	}
	s.mu.Lock()
	wantClaimUID := s.claimUID
	s.mu.Unlock()
	if failure := claimIdentityFailure(claim, wantClaimUID); failure != nil {
		if claim.UID != wantClaimUID {
			// The name now belongs to another claim. Forget it so a later
			// Close does not delete the replacement and GetSandbox does not
			// return this handle as suspended.
			s.mu.Lock()
			s.claimName = ""
			s.claimUID = ""
			s.sandboxName = ""
			s.podName = ""
			s.podIP = ""
			s.serviceFQDN = ""
			s.annotations = nil
			s.suspended = false
			s.mu.Unlock()
			s.notifyOwner(claimName)
		}
		recordError(span, failure)
		return failure
	}

	state, err := s.k8s.verifySandboxAlive(reconnCtx, sandboxName, s.opts.Namespace, s.tracer, s.traceServiceName)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			if cr := s.suspendedSandboxCR(reconnCtx, sandboxName); cr != nil {
				// Suspended, not orphaned: there is no pod to connect to. Keep
				// the identity so Resume can bring the sandbox back, as after
				// this handle's own Suspend.
				s.setState(extractState(cr))
				s.setSuspendedLocally(true)
				s.teardownAfterSuspend()
				retErr := fmt.Errorf("%s: %w: sandbox %s is suspended; call Resume", s.errPrefix(), ErrNotReady, sandboxName)
				recordError(span, retErr)
				return retErr
			}
		}
		s.mu.Lock()
		if k8serrors.IsNotFound(err) {
			s.sandboxName = ""
			s.podName = ""
			s.podIP = ""
			s.serviceFQDN = ""
			s.annotations = nil
		}
		// Non-NotFound: sandboxName preserved so the next Open() can re-verify
		// instead of forcing the caller to Close() a potentially healthy sandbox.
		s.mu.Unlock()
		retErr := fmt.Errorf("%w: %w", ErrOrphanedClaim, err)
		recordError(span, retErr)
		return retErr
	}
	// A same-name replacement must not be adopted: the recorded UID belongs
	// to the sandbox this handle opened, and setState would overwrite it,
	// letting a later Suspend/Resume operate on the replacement.
	s.mu.Lock()
	wantUID := s.sandboxUID
	s.mu.Unlock()
	if wantUID != "" && state.UID != wantUID {
		retErr := fmt.Errorf("%s: %w: sandbox %s was replaced (uid %s, want %s)", s.errPrefix(), ErrSandboxDeleted, sandboxName, state.UID, wantUID)
		recordError(span, retErr)
		return retErr
	}
	s.setState(state)

	s.connector.SetIdentity(sandboxName)
	s.connector.SetPodIP(state.PodIP)
	if err := s.connector.Connect(reconnCtx); err != nil {
		retErr := fmt.Errorf("sandbox: reconnect transport failed (sandbox is alive; retry Open): %w", err)
		recordError(span, retErr)
		return retErr
	}
	// The sandbox is live and the transport works again, so a suspension
	// this handle recorded earlier is over. Leaving the flag set would make
	// Client.GetSandbox hand out this handle after a later Disconnect
	// instead of re-attaching it.
	s.setSuspendedLocally(false)
	s.trackClaim()
	return nil
}

// rollbackOpen undoes a failed Open. Only a claim with a generated name is
// deleted: another Open on the same ClaimName may have adopted a named claim.
func (s *Sandbox) rollbackOpen(originalErr error) error {
	_ = s.connector.Close()

	s.mu.Lock()
	name, uid := s.claimName, s.claimUID
	s.mu.Unlock()

	var cleanupErr error
	if s.opts.ClaimName == "" {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), s.opts.CleanupTimeout)
		defer cancel()

		cleanupErr = s.deleteClaim(cleanupCtx, name, uid)
	}

	s.mu.Lock()
	s.sandboxName = ""
	s.podName = ""
	s.podIP = ""
	s.serviceFQDN = ""
	s.annotations = nil
	if cleanupErr == nil {
		s.claimName = ""
		s.claimUID = ""
		// A Close that interrupted this Open waits for the deletion started here.
		if s.opts.ClaimName == "" && s.opts.WaitForTermination {
			s.terminatingClaim = claimRef{name, uid}
		}
	}
	s.mu.Unlock()
	s.notifyOwner(name)

	if cleanupErr != nil {
		s.log.Error(cleanupErr, "orphaned claim during Open rollback, could not delete", "claim", name)
		return errors.Join(originalErr, fmt.Errorf("sandbox[%s/%s]: open rollback: %w", s.opts.Namespace, name, cleanupErr))
	}
	return originalErr
}

// claimRef identifies one SandboxClaim. The UID tells it apart from a
// same-name replacement.
type claimRef struct {
	name string
	uid  k8stypes.UID
}

// deleteClaim deletes the claim, in the foreground when WaitForTermination is set.
func (s *Sandbox) deleteClaim(ctx context.Context, name string, uid k8stypes.UID) error {
	if s.opts.WaitForTermination {
		return s.k8s.deleteClaimForeground(ctx, name, s.opts.Namespace, uid)
	}
	return s.k8s.deleteClaim(ctx, name, s.opts.Namespace)
}

// Close deletes the SandboxClaim and cleans up resources.
func (s *Sandbox) Close(ctx context.Context) error {
	return s.close(ctx, "")
}

// close implements Close. With a non-empty claimName, close does nothing if
// the handle holds another claim once close has the lifecycle lock. An Open
// queued on the lock ahead of close can move the handle to a new claim.
func (s *Sandbox) close(ctx context.Context, claimName string) error {
	s.interruptLifecycle()

	// Allow up to 2x CleanupTimeout for semaphore acquisition so Close can
	// wait for an in-progress Open that is itself running rollbackOpen with
	// a detached CleanupTimeout context.
	semCtx, semCancel := context.WithTimeout(context.Background(), 2*s.opts.CleanupTimeout)
	defer semCancel()
	select {
	case s.lifecycleSem <- struct{}{}:
		defer func() { <-s.lifecycleSem }()
	default:
		select {
		case s.lifecycleSem <- struct{}{}:
			defer func() { <-s.lifecycleSem }()
		case <-ctx.Done():
			return fmt.Errorf("sandbox[%s/%s]: close cancelled waiting for lifecycle lock: %w", s.opts.Namespace, s.ClaimName(), ctx.Err())
		case <-semCtx.Done():
			return fmt.Errorf("sandbox[%s/%s]: close timed out waiting for lifecycle lock", s.opts.Namespace, s.ClaimName())
		}
	}

	if held := s.ClaimName(); claimName != "" && held != "" && held != claimName {
		return nil
	}

	s.interruptIdleMonitor()
	return s.closeLocked(ctx)
}

// closeLocked requires lifecycleSem. Idle cleanup acquires it before
// checking for new activity so it never races a reconnect.
func (s *Sandbox) closeLocked(ctx context.Context) error {
	// If the delete fails, the managed Client must keep tracking the handle.
	s.setReleased(false)

	// Single deadline for all remaining cleanup (drain + delete).
	closeDeadline := time.Now().Add(s.opts.CleanupTimeout)

	// Tear down transport first so new operations fail fast with
	// ErrNotReady before we swap the WaitGroup. This closes a race
	// where an operation could slip through trackOp (seeing draining=false,
	// adding to the WG) and still reach a live transport.
	_ = s.connector.Close()

	// Atomically mark draining and swap the WaitGroup so trackOp cannot
	// admit new operations to the old (draining) WaitGroup after this point.
	s.mu.Lock()
	s.draining = true
	s.idle.active = 0
	drainWG := s.inflightOps
	s.inflightOps = &sync.WaitGroup{}
	s.mu.Unlock()

	drainDone := make(chan struct{})
	go func() {
		drainWG.Wait()
		close(drainDone)
	}()
	drainBudget := max(
		// reserve half for claim deletion
		time.Until(closeDeadline)/2, 0)
	drainTimer := time.NewTimer(drainBudget)
	defer drainTimer.Stop()
	select {
	case <-drainDone:
	case <-drainTimer.C:
		s.log.Info("in-flight operations did not drain; proceeding with cleanup", "timeout", drainBudget)
	}

	// Delete claim using the remaining time budget.
	s.mu.Lock()
	name, uid := s.claimName, s.claimUID
	terminating := s.terminatingClaim
	deletingIdle := s.idle.deleting
	s.mu.Unlock()

	cleanupCtx, cancel := context.WithDeadline(context.Background(), closeDeadline)
	defer cancel()
	var err error
	if deletingIdle {
		err = s.k8s.deleteIdleClaim(cleanupCtx, name, s.opts.Namespace, uid, s.opts.WaitForTermination)
	} else {
		err = s.deleteClaim(cleanupCtx, name, uid)
	}
	deleteSent := err == nil
	if err == nil && s.opts.WaitForTermination {
		// The delete above ignores ctx so a cancelled caller still cleans
		// up. Only the wait stops when ctx is done.
		waitCtx, cancelWait := context.WithCancel(cleanupCtx)
		if d, ok := ctx.Deadline(); ok {
			waitCtx, cancelWait = context.WithDeadline(cleanupCtx, d)
		}
		defer cancelWait()
		defer context.AfterFunc(ctx, func() {
			if errors.Is(ctx.Err(), context.Canceled) {
				cancelWait()
			}
		})()
		for _, c := range []claimRef{{name, uid}, terminating} {
			if err = s.k8s.waitForClaimDeleted(waitCtx, c.name, s.opts.Namespace, c.uid); err != nil {
				break
			}
		}
	}

	s.mu.Lock()
	s.draining = false
	s.sandboxName = ""
	s.podName = ""
	s.podIP = ""
	s.serviceFQDN = ""
	s.annotations = nil
	// The handle is torn down, so it must stop advertising itself as
	// suspended: the managed Client keeps suspended handles registered and
	// would hand out this closed one from GetSandbox.
	s.suspended = false
	if err != nil && s.claimName != "" {
		if deleteSent {
			s.log.Error(err, "claim is still terminating after Close; retry Close() to wait again", "claim", s.claimName)
		} else {
			s.log.Error(err, "orphaned claim during Close, could not delete; retry Close() to clean up", "claim", s.claimName)
		}
	} else {
		s.claimName = ""
		s.claimUID = ""
	}
	if err == nil {
		s.terminatingClaim = claimRef{}
		s.idle.deleting = false
		s.idle.ownedUID = ""
	}
	s.mu.Unlock()
	s.notifyOwner(name)

	// End lifecycle span.
	s.mu.Lock()
	if s.lifecycleSpan != nil {
		if err != nil {
			recordError(s.lifecycleSpan, err)
		}
		s.lifecycleSpan.End()
		s.lifecycleSpan = nil
		s.lifecycleCtx = nil
	}
	s.mu.Unlock()

	if err != nil {
		return fmt.Errorf("sandbox[%s/%s]: close: %w", s.opts.Namespace, name, err)
	}
	return nil
}

// Disconnect closes the transport connection without deleting the
// SandboxClaim. The sandbox stays alive on the server. Call Open()
// to reconnect. Disconnect is safe to call concurrently with Open;
// an in-progress Open is cancelled before the transport is torn down.
func (s *Sandbox) Disconnect(ctx context.Context) error {
	s.interruptLifecycle()

	timer := time.NewTimer(s.opts.CleanupTimeout)
	defer timer.Stop()
	select {
	case s.lifecycleSem <- struct{}{}:
		defer func() { <-s.lifecycleSem }()
	case <-ctx.Done():
		return fmt.Errorf("sandbox[%s/%s]: disconnect cancelled waiting for lifecycle lock: %w", s.opts.Namespace, s.ClaimName(), ctx.Err())
	case <-timer.C:
		// interruptLifecycle() above signals a stuck lifecycle operation to
		// abort and release the semaphore. We intentionally do NOT call
		// connector.Close() here:
		// it would race with a just-succeeding Open() and tear down a live
		// transport, leaving the caller with a nil error from Open() but a
		// dead connection.
		return fmt.Errorf("sandbox[%s/%s]: disconnect timed out waiting for lifecycle lock", s.opts.Namespace, s.ClaimName())
	}

	s.interruptIdleMonitor()
	s.setReleased(true)

	// End lifecycle span since the session is being suspended.
	// A subsequent Open() (reconnect) will start a new span.
	s.mu.Lock()
	if s.lifecycleSpan != nil {
		s.lifecycleSpan.End()
		s.lifecycleSpan = nil
		s.lifecycleCtx = nil
	}
	s.mu.Unlock()

	return s.connector.Close()
}

// IsReady returns true if the sandbox is ready for communication.
func (s *Sandbox) IsReady() bool {
	return s.connector.IsConnected()
}

// setReleased records whether the caller let go of this handle with
// Disconnect. Close, a new claim, and a successful Open or Resume clear it.
// The managed Client stops tracking only such a handle. A handle that lost
// its transport any other way still owns its claim.
func (s *Sandbox) setReleased(v bool) {
	s.mu.Lock()
	s.released = v
	s.mu.Unlock()
}

// trackClaim clears the released flag and has the managed Client track the
// claim the handle holds. ListActiveSandboxes may have stopped tracking the
// handle after a Disconnect, and the Client learns of a named claim only when
// Open succeeds.
func (s *Sandbox) trackClaim() {
	s.setReleased(false)
	s.notifyOwner("")
}

// releasedByCaller reports the flag set by Disconnect and cleared by Close, a
// new claim, and a successful Open or Resume.
func (s *Sandbox) releasedByCaller() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.released
}

// Commands returns the command execution sub-object.
func (s *Sandbox) Commands() *Commands { return s.commands }

// Files returns the file operations sub-object.
func (s *Sandbox) Files() *Files { return s.files }

// Watchers returns the filesystem event streaming sub-object. Requires the
// sandboxd runtime; WatchDir calls return an error on the legacy runtime.
func (s *Sandbox) Watchers() *Watchers { return s.watchers }

// Convenience aliases that delegate to sub-objects.

func (s *Sandbox) Run(ctx context.Context, command string, opts ...CallOption) (*ExecutionResult, error) {
	return s.commands.Run(ctx, command, opts...)
}
func (s *Sandbox) Write(ctx context.Context, path string, content []byte, opts ...CallOption) error {
	return s.files.Write(ctx, path, content, opts...)
}

// WriteReader streams content from an io.Reader without buffering the entire
// payload. Streaming uploads use a single request attempt because a generic
// reader cannot be replayed safely. Passing WithMaxAttempts with a value
// greater than 1 returns an error; it is not silently reduced to one attempt.
func (s *Sandbox) WriteReader(ctx context.Context, path string, content io.Reader, opts ...CallOption) error {
	return s.files.WriteReader(ctx, path, content, opts...)
}

func (s *Sandbox) Read(ctx context.Context, path string, opts ...CallOption) ([]byte, error) {
	return s.files.Read(ctx, path, opts...)
}

// ReadTo streams a file into a caller-owned io.Writer without buffering the
// complete response. The destination is never closed.
func (s *Sandbox) ReadTo(ctx context.Context, path string, destination io.Writer, opts ...CallOption) (int64, error) {
	return s.files.ReadTo(ctx, path, destination, opts...)
}

func (s *Sandbox) List(ctx context.Context, path string, opts ...CallOption) ([]FileEntry, error) {
	return s.files.List(ctx, path, opts...)
}
func (s *Sandbox) Exists(ctx context.Context, path string, opts ...CallOption) (bool, error) {
	return s.files.Exists(ctx, path, opts...)
}

// Delete removes a file or directory (sandboxd runtime only; the legacy
// python-runtime returns ErrUnsupportedByRuntime). Not part of the Handle
// interface to avoid breaking existing implementers.
func (s *Sandbox) Delete(ctx context.Context, path string, recursive bool, opts ...CallOption) error {
	return s.files.Delete(ctx, path, recursive, opts...)
}

// Mkdir creates a directory, and its missing parents when parents is true
// (sandboxd runtime only). See Files.Mkdir.
func (s *Sandbox) Mkdir(ctx context.Context, path string, parents bool, opts ...CallOption) error {
	return s.files.Mkdir(ctx, path, parents, opts...)
}

// Move renames a file or directory (sandboxd runtime only). See Files.Move.
func (s *Sandbox) Move(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption) error {
	return s.files.Move(ctx, source, destination, overwrite, opts...)
}

// Copy copies a file or directory (sandboxd runtime only). See Files.Copy.
func (s *Sandbox) Copy(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption) error {
	return s.files.Copy(ctx, source, destination, overwrite, opts...)
}

// Extract unpacks a tar archive into a directory (sandboxd runtime only). See
// Files.Extract.
func (s *Sandbox) Extract(ctx context.Context, path string, archive io.Reader, opts ...CallOption) error {
	return s.files.Extract(ctx, path, archive, opts...)
}

// Stat returns the type, size, mode, and modification time of a file or
// directory (sandboxd runtime only). See Files.Stat.
func (s *Sandbox) Stat(ctx context.Context, path string, opts ...CallOption) (*FileEntry, error) {
	return s.files.Stat(ctx, path, opts...)
}

// Health returns sandboxd's report from GET /v1/health. It returns an
// HTTPError while sandboxd is shutting down, and ErrUnsupportedByRuntime on
// the legacy python-runtime. It does not retry unless WithMaxAttempts is set.
// Not part of the Handle interface to avoid breaking existing implementers.
func (s *Sandbox) Health(ctx context.Context, opts ...CallOption) (*Health, error) {
	return getSandboxdJSON[Health](ctx, s, "health", opts)
}

// Metadata returns the workload-scoped configuration sandboxd serves from
// GET /v1/metadata (sandboxd runtime only; the legacy python-runtime returns
// ErrUnsupportedByRuntime). It does not retry unless WithMaxAttempts is set.
// Not part of the Handle interface to avoid breaking existing implementers.
func (s *Sandbox) Metadata(ctx context.Context, opts ...CallOption) (*Metadata, error) {
	md, err := getSandboxdJSON[Metadata](ctx, s, "metadata", opts)
	if err != nil {
		return nil, err
	}
	if md.Env == nil {
		md.Env = map[string]string{}
	}
	return md, nil
}

// getSandboxdJSON GETs the sandboxd REST endpoint /v1/<op> and decodes its
// JSON body into a T. op doubles as the span and error-message operation name.
func getSandboxdJSON[T any](ctx context.Context, s *Sandbox, op string, opts []CallOption) (*T, error) {
	done := s.trackOp()
	if done == nil {
		return nil, ErrNotReady
	}
	defer done()
	ctx, callCancel, maxAttempts := applyCallOptsNoRetry(ctx, opts)
	defer callCancel()
	ctx, span := startSpan(withLifecycleSpan(ctx, s.currentLifecycleCtx()), s.tracer, s.traceServiceName, op)
	defer span.End()

	fail := func(err error) (*T, error) {
		recordError(span, err)
		return nil, err
	}

	if s.opts.Runtime != RuntimeSandboxd {
		return fail(fmt.Errorf("%s: %s: %w: the legacy python-runtime has no %s endpoint", s.errPrefix(), op, ErrUnsupportedByRuntime, op))
	}
	resp, err := s.connector.SendRequest(ctx, http.MethodGet, "v1/"+op, nil, "", maxAttempts)
	if err != nil {
		return fail(fmt.Errorf("%s: %s failed: %w", s.errPrefix(), op, err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fail(fmt.Errorf("%s: %s: %w", s.errPrefix(), op, newHTTPError(resp, op, RuntimeSandboxd)))
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes)) }()

	var out T
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetadataResponseSize)).Decode(&out); err != nil {
		return fail(fmt.Errorf("%s: failed to decode %s response: %w", s.errPrefix(), op, err))
	}
	return &out, nil
}

// WatchDir streams filesystem events for a sandbox-relative directory path.
// When recursive is true, subdirectories are watched too. The returned
// channel is closed when ctx is cancelled or the watch ends.
// Requires the sandboxd runtime. Convenience alias for Watchers().WatchDir.
func (s *Sandbox) WatchDir(ctx context.Context, path string, recursive bool, opts ...CallOption) (<-chan FileEvent, error) {
	return s.watchers.WatchDir(ctx, path, recursive, opts...)
}

// Info accessors.

func (s *Sandbox) ClaimName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claimName
}

func (s *Sandbox) SandboxName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sandboxName
}

func (s *Sandbox) PodName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.podName
}

func (s *Sandbox) PodIP() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.podIP
}

// ServiceFQDN returns the in-cluster DNS name of the Sandbox's headless
// Service, or "" when it has none (spec.service unset or false). Not part of
// the Info interface, which is frozen for backward compatibility.
func (s *Sandbox) ServiceFQDN() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.serviceFQDN
}

func (s *Sandbox) Annotations() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.annotations == nil {
		return nil
	}
	cp := make(map[string]string, len(s.annotations))
	maps.Copy(cp, s.annotations)
	return cp
}

func (s *Sandbox) currentLifecycleCtx() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lifecycleCtx
}

func (s *Sandbox) errPrefix() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimName != "" {
		return fmt.Sprintf("sandbox[%s/%s]", s.opts.Namespace, s.claimName)
	}
	return "sandbox"
}

// trackOp returns nil once idle cleanup has committed to deletion.
// Otherwise, it increments the in-flight counter so Close can drain before
// deleting the claim. The draining flag and WaitGroup swap under s.mu
// in Close guarantee mutual exclusion: trackOp either sees draining
// (no-op) or Close's drain captures the WaitGroup. The gap before
// SendRequest is safe because SendRequest re-checks baseURL per attempt.
func (s *Sandbox) trackOp() func() {
	return s.trackActivity(true)
}

// A directory watch counts as activity until its stream ends. Explicit
// Close only waits for setup, since a reader can stop consuming events.
func (s *Sandbox) trackActivity(drain bool) func() {
	s.mu.Lock()
	if s.idle.deleting {
		s.mu.Unlock()
		return nil
	}
	if s.draining {
		s.mu.Unlock()
		return func() {}
	}
	wg := s.inflightOps
	if drain {
		wg.Add(1)
	}
	s.idle.active++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.inflightOps == wg {
			s.idle.active--
			if m := s.idle.monitor; m != nil && s.idle.active == 0 {
				m.since = time.Now()
				m.timer.Reset(m.timeout)
			}
		}
		s.mu.Unlock()
		if drain {
			wg.Done()
		}
	}
}

func (s *Sandbox) setClaim(claim *extv1beta1.SandboxClaim) {
	s.mu.Lock()
	oldName := s.claimName
	s.claimName = claim.Name
	s.claimUID = claim.UID
	s.released = false
	s.mu.Unlock()
	// A failed Open leaves a named claim in place, so the owner learns of a
	// named claim only when Open succeeds.
	if s.opts.ClaimName == "" {
		s.notifyOwner(oldName)
	}
}

// notifyOwner tells the managed Client which claim the handle holds and that
// it no longer holds oldName.
// The caller must not hold s.mu: Client methods take Client.mu before s.mu.
func (s *Sandbox) notifyOwner(oldName string) {
	if newName := s.ClaimName(); s.owner != nil && newName != oldName {
		s.owner.claimChanged(s, oldName, newName)
	}
}

func (s *Sandbox) setState(state *sandboxState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sandboxName = state.SandboxName
	s.sandboxUID = state.UID
	s.podName = state.PodName
	s.podIP = state.PodIP
	s.serviceFQDN = state.ServiceFQDN
	s.annotations = state.Annotations
}
