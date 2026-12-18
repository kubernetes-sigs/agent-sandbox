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

// Binary sandbox-router is the Go reimplementation of the Python sandbox
// reverse proxy. It preserves the X-Sandbox-* header contract used by
// existing clients and adds TLS, mTLS, metrics, tracing, and graceful
// shutdown for enterprise deployments.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
	"sigs.k8s.io/agent-sandbox/internal/version"
	"sigs.k8s.io/agent-sandbox/sandbox-router/authz"
	"sigs.k8s.io/agent-sandbox/sandbox-router/cache"
	"sigs.k8s.io/agent-sandbox/sandbox-router/config"
	"sigs.k8s.io/agent-sandbox/sandbox-router/observability"
	"sigs.k8s.io/agent-sandbox/sandbox-router/proxy"
	"sigs.k8s.io/agent-sandbox/sandbox-router/server"
	"sigs.k8s.io/agent-sandbox/sandbox-router/tlsutil"
)

func main() {
	cfg := config.Defaults()
	zapOpts := zap.Options{Development: false}

	config.RegisterFlags(flag.CommandLine, &cfg, os.LookupEnv)
	zapOpts.BindFlags(flag.CommandLine)

	// Parse the command line first to learn which flags it sets, then apply the
	// config file, then parse again so explicit flags win over file values.
	// Snapshot the pre-CLI values first so file-change reporting compares
	// against the environment or built-in defaults, not the CLI.
	configPath := config.FileFromArgsAndEnv(os.Args[1:], os.Getenv)
	var baseline map[string]string
	if configPath != "" {
		baseline = config.BaselineSnapshot(flag.CommandLine, os.LookupEnv)
	}
	flag.Parse()
	cliFlags := map[string]bool{}
	flag.CommandLine.Visit(func(f *flag.Flag) { cliFlags[f.Name] = true })

	var fileChanges []config.Change
	var configFileMissing bool
	if configPath != "" {
		cfg.ConfigFile = configPath
		var err error
		fileChanges, configFileMissing, err = loadOptionalConfig(configPath, flag.CommandLine, baseline)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config: %v\n", err)
			os.Exit(2)
		}
		// Apply the command line again over the file values.
		flag.Parse()
	}

	if cfg.PrintVersion {
		fmt.Println(version.Print("sandbox-router"))
		return
	}

	// Auto-enable tracing / OTel metrics when the corresponding OTLP
	// endpoint env var is set and the user didn't explicitly pass the
	// flag. Must run after flag.Parse so flag.Visit can tell us which
	// flags were set on the command line.
	config.ApplyPostParseEnvDefaults(flag.CommandLine, &cfg,
		func(k string) (string, bool) { return os.LookupEnv(k) })

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	log := ctrl.Log.WithName("sandbox-router")

	// The config file is applied before the logger exists, so report it here:
	// which settings the file applied and which ones a command-line flag
	// overrides. A missing file is normal: the volume is optional, and the
	// router logs that it is using flags, environment, and defaults.
	if configPath != "" {
		if configFileMissing {
			log.Info("config file not found; using flags, environment, and defaults", "path", configPath)
		} else {
			applied, overridden := splitChanges(fileChanges, cliFlags, flag.CommandLine)
			switch {
			case len(applied) == 0 && len(overridden) == 0:
				log.Info("config file loaded; no settings changed", "path", configPath)
			default:
				kv := []any{"path", configPath}
				if len(applied) > 0 {
					kv = append(kv, "applied", applied)
				}
				if len(overridden) > 0 {
					kv = append(kv, "overriddenByCLI", overridden)
				}
				log.Info("config file loaded", kv...)
			}
		}
	}

	if err := cfg.Validate(); err != nil {
		log.Error(err, "invalid configuration")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, &cfg, log); err != nil {
		log.Error(err, "exited with error")
		os.Exit(1)
	}
}

// loadOptionalConfig applies the config file at path when it exists. A missing
// file is reported via missing=true instead of an error: Deployments mount an
// operator-created sandbox-router-config ConfigMap with optional: true, so the
// path is legitimately absent until someone creates that ConfigMap. The caller
// logs that the file is missing, and the router runs with flags, environment
// values, and defaults. Every other failure — an unreadable file, malformed
// YAML, an unknown key — aborts startup so a broken ConfigMap still fails loud.
func loadOptionalConfig(path string, flagSet *flag.FlagSet, baseline map[string]string) (changes []config.Change, missing bool, err error) {
	changes, err = config.LoadFromFileWithBaseline(path, flagSet, baseline)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true, nil
	}
	return changes, false, err
}

// splitChanges reports the file settings that took effect and the ones a
// command-line flag overrides. fileChanges holds the values the file set before
// flag.Parse ran, so the flag set already reflects any later CLI override.
func splitChanges(fileChanges []config.Change, cliFlags map[string]bool, flagSet *flag.FlagSet) (applied, overridden []string) {
	for _, ch := range fileChanges {
		if !cliFlags[ch.Key] {
			applied = append(applied, ch.String())
			continue
		}
		cliValue := ch.New
		if f := flagSet.Lookup(ch.Key); f != nil {
			cliValue = f.Value.String()
		}
		overridden = append(overridden, fmt.Sprintf("%s: %s overridden by CLI (%s)", ch.Key, ch.New, cliValue))
	}
	return applied, overridden
}

// cacheSyncTimeout bounds the initial pod LIST. A slow API server should not
// fail the pod, but a misconfigured RBAC should fail fast.
const cacheSyncTimeout = 90 * time.Second

// probeStartupTimeout bounds how long the pod may take to become ready before
// /healthz fails. It must exceed cacheSyncTimeout, leaving headroom for the
// other startup steps, so a slow but healthy start does not trigger a restart loop.
const probeStartupTimeout = 120 * time.Second

func run(ctx context.Context, cfg *config.Config, log logr.Logger) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Start probes before the slow steps below (OTel setup, initial cache
	// sync) so /healthz answers while /readyz stays false until the proxy
	// listeners are bound.
	probes := server.NewProbes()
	probes.SetStartupDeadline(time.Now().Add(probeStartupTimeout))
	// A probe listener that dies after startup cancels ctx, so run() exits
	// with an error and the kubelet restarts the container.
	probeErrs := make(chan error, 1)
	// A dead probe listener cancels ctx, so the error from any step below can
	// be a symptom, such as a failed cache sync. Report the probe failure instead.
	defer func() {
		select {
		case perr := <-probeErrs:
			err = fmt.Errorf("probe server: %w", perr)
		default:
		}
	}()
	if cfg.ProbeAddr != "" {
		stopProbes, err := server.StartProbes(cfg.ProbeAddr, probes, log.WithName("probes"), func(err error) {
			probeErrs <- err
			cancel()
		})
		if err != nil {
			return err
		}
		defer stopProbes()
	}

	// --- Tracing -----------------------------------------------------------
	if cfg.EnableTracing {
		initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, cleanup, err := asmetrics.SetupOTel(initCtx, "sandbox-router")
		cancel()
		if err != nil {
			return fmt.Errorf("setup otel: %w", err)
		}
		defer cleanup()
	}

	// --- Metrics -----------------------------------------------------------
	reg := prometheus.NewRegistry()
	metrics := observability.NewMetrics(reg)

	if cfg.EnableOTelMetrics {
		initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		shutdown, err := observability.SetupOTLPMetrics(initCtx, "sandbox-router", reg)
		cancel()
		if err != nil {
			return fmt.Errorf("setup otel metrics: %w", err)
		}
		defer func() {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_ = shutdown(shutCtx)
		}()
	}

	// --- TLS / cert reload --------------------------------------------------
	var tlsConfig *tls.Config
	var metricsTLSConfig *tls.Config
	if cfg.HTTPSAddr != "" || cfg.MetricsSecureServing {
		reloader, err := tlsutil.NewCertReloader(cfg.TLSCertFile, cfg.TLSKeyFile, log.WithName("tls"),
			func(ok bool, _ error) {
				outcome := "success"
				if !ok {
					outcome = "failure"
				}
				metrics.CertReloadsTotal.WithLabelValues(outcome).Inc()
			})
		if err != nil {
			return fmt.Errorf("cert reloader: %w", err)
		}
		if err := reloader.Start(ctx); err != nil {
			return fmt.Errorf("cert watcher: %w", err)
		}
		if cfg.HTTPSAddr != "" {
			tlsConfig, err = tlsutil.BuildServerTLS(cfg, reloader)
			if err != nil {
				return fmt.Errorf("build TLS config: %w", err)
			}
		}
		if cfg.MetricsSecureServing {
			metricsTLSConfig, err = tlsutil.BuildMetricsTLS(cfg, reloader)
			if err != nil {
				return fmt.Errorf("build metrics TLS config: %w", err)
			}
			log.Info("metrics server TLS enabled (--metrics-secure-serving)")
		}
	}

	// --- Kubernetes client (shared by cache + tokenreview) ----------------
	// Build once if either feature needs it so we don't load kubeconfig
	// twice. Nil when neither feature is on; helpers below handle that.
	var k8sClient kubernetes.Interface
	if cfg.CacheEnabled || cfg.AuthzMode == config.AuthzTokenReview {
		c, err := buildKubernetesClient(cfg.Kubeconfig)
		if err != nil {
			return fmt.Errorf("kubernetes client: %w", err)
		}
		k8sClient = c
	}

	// --- Pod-IP cache (optional, KEP-NNNN fast path) ----------------------
	var podCache *cache.Cache
	if cfg.CacheEnabled {
		var err error
		podCache, err = cache.New(cache.Options{
			Client:    k8sClient,
			Log:       log.WithName("cache"),
			Namespace: cfg.CacheNamespace,
		})
		if err != nil {
			return fmt.Errorf("build pod cache: %w", err)
		}
		podCache.Start(ctx)
		// Block readiness on the initial LIST. Use a generous timeout
		// here so a slow API server doesn't make us flap, but bound it
		// so a misconfigured RBAC fails fast at startup rather than
		// silently serving DNS-only.
		syncCtx, syncCancel := context.WithTimeout(ctx, cacheSyncTimeout)
		ok := podCache.WaitForSync(syncCtx)
		syncCancel()
		if !ok {
			return fmt.Errorf("pod cache failed initial sync (check RBAC for pods get/list/watch)")
		}
		log.Info("pod cache synced", "entries", podCache.Len(), "namespace", cfg.CacheNamespace)
	}

	// --- Authorization -----------------------------------------------------
	// tokenLocations is the zero value (both fields "") unless
	// --authz-cookie-name is set, in which case Validate() has already
	// ensured --path-routing-prefix and a non-allow-all --authz-mode are
	// also set. Passed to whichever Authorizer gets built below so it
	// additionally accepts a credential from the query parameter (to
	// bootstrap) or the cookie (every request after) — see the
	// "Browser-session credentials" section of the README.
	tokenLocations := authz.TokenLocations{
		QueryParam: cfg.AuthzCookieQueryParam,
		CookieName: cfg.AuthzCookieName,
	}
	var authorizer authz.Authorizer = authz.AllowAll{}
	if cfg.AuthzMode == config.AuthzTokenReview {
		tr, err := authz.NewTokenReviewAuthorizer(authz.TokenReviewOptions{
			Client:         k8sClient,
			Log:            log.WithName("authz"),
			TTL:            cfg.AuthzTokenReviewTTL,
			CacheSize:      cfg.AuthzTokenReviewCacheSize,
			RequireToken:   cfg.AuthzTokenReviewRequireToken,
			Audiences:      cfg.AuthzTokenReviewAudiences,
			RequestTimeout: 0,
			TokenLocations: tokenLocations,
		})
		if err != nil {
			return fmt.Errorf("build tokenreview authorizer: %w", err)
		}
		authorizer = tr
	}
	if cfg.AuthzMode == config.AuthzScopedToken {
		var secret []byte
		if cfg.AuthzScopedTokenSecretFile != "" {
			var err error
			secret, err = os.ReadFile(cfg.AuthzScopedTokenSecretFile)
			if err != nil {
				return fmt.Errorf("read --authz-scoped-token-secret-file: %w", err)
			}
		}
		var verificationKeys map[string]ed25519.PublicKey
		if cfg.AuthzScopedTokenVerificationKeysFile != "" {
			keyData, err := os.ReadFile(cfg.AuthzScopedTokenVerificationKeysFile)
			if err != nil {
				return fmt.Errorf("read --authz-scoped-token-verification-keys-file: %w", err)
			}
			verificationKeys, err = authz.ParseScopedTokenVerificationKeys(keyData)
			if err != nil {
				return fmt.Errorf("parse --authz-scoped-token-verification-keys-file: %w", err)
			}
		}
		var v1AcceptUntil time.Time
		if cfg.AuthzScopedTokenV1AcceptUntil != "" {
			var err error
			v1AcceptUntil, err = time.Parse(time.RFC3339, cfg.AuthzScopedTokenV1AcceptUntil)
			if err != nil {
				return fmt.Errorf("parse --authz-scoped-token-v1-accept-until: %w", err)
			}
		}
		st, err := authz.NewScopedTokenAuthorizer(authz.ScopedTokenOptions{
			// NewScopedTokenAuthorizer trims whitespace itself, so a
			// mounted Secret with a trailing newline just works.
			Secret:           secret,
			VerificationKeys: verificationKeys,
			V1AcceptUntil:    v1AcceptUntil,
			TokenLocations:   tokenLocations,
		})
		if err != nil {
			return fmt.Errorf("build scoped-token authorizer: %w", err)
		}
		authorizer = st
	}

	// --- Proxy handler -----------------------------------------------------
	proxyOpts := proxy.Options{
		Config:     cfg,
		Metrics:    metrics,
		Propagator: otel.GetTextMapPropagator(),
		Logger:     log.WithName("proxy"),
		Authorizer: authorizer,
	}
	if podCache != nil {
		proxyOpts.Cache = podCache
	}
	handler := proxy.NewHandler(proxyOpts)
	defer handler.Close()

	// Top-level mux: /healthz reuses the probes implementation so the
	// Python router's contract (200 OK with {"status":"ok"}) is preserved.
	// All other paths fall through to the proxy.
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", probes.Healthz)
	mux.Handle("/", handler)

	// Wrap with observability middleware. Layering (outer → inner):
	//   tracing  — opens span, attaches per-request logger w/ trace_id
	//   access   — logs one line per request, reading the trace-aware logger
	//   metrics  — records inflight, request totals, durations
	//   mux      — /healthz fast-path, then proxy handler
	// Access logging skips /healthz, /readyz, /metrics so high-frequency
	// probes don't drown signal.
	var rootHandler http.Handler = mux
	rootHandler = metrics.Middleware(rootHandler)
	if cfg.AccessLog {
		rootHandler = observability.AccessLogMiddleware(
			log.WithName("access"),
			observability.SkipHealthAndMetrics,
		)(rootHandler)
	}
	rootHandler = observability.TracingMiddleware(
		otel.Tracer("sandbox-router"),
		otel.GetTextMapPropagator(),
		log,
	)(rootHandler)
	if cfg.MaxRequestBodyBytes > 0 {
		rootHandler = limitBody(rootHandler, cfg.MaxRequestBodyBytes)
	}

	// --- Server lifecycle --------------------------------------------------
	srv, err := server.New(server.Options{
		Log:              log.WithName("server"),
		Probes:           probes,
		ProxyHandler:     rootHandler,
		MetricsHandler:   promhttp.HandlerFor(reg, promhttp.HandlerOpts{}),
		HTTPAddr:         cfg.HTTPAddr,
		HTTPSAddr:        cfg.HTTPSAddr,
		MetricsAddr:      cfg.MetricsAddr,
		TLSConfig:        tlsConfig,
		MetricsTLSConfig: metricsTLSConfig,
		ShutdownTimeout:  cfg.ShutdownTimeout,
	})
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}

	log.Info("starting sandbox-router",
		"version", version.Get().GitVersion,
		"sha", version.Get().GitSHA,
		"http", cfg.HTTPAddr,
		"https", cfg.HTTPSAddr,
		"metrics", cfg.MetricsAddr,
		"probes", cfg.ProbeAddr,
		"mtls", cfg.MTLSMode,
		"tracing", cfg.EnableTracing,
		"otelMetrics", cfg.EnableOTelMetrics,
		"cache", cfg.CacheEnabled,
		"authz", cfg.AuthzMode,
		"pathRoutingPrefix", cfg.PathRoutingPrefix,
		"pathRoutingPreservePrefix", cfg.PathRoutingPreservePrefix,
		"pathRoutingRewriteResponses", cfg.PathRoutingRewriteResponses,
	)
	return srv.Run(ctx)
}

// buildKubernetesClient returns a typed client built from kubeconfigPath
// when non-empty, or the in-cluster config (ServiceAccount token + the
// kubernetes.default API server) when empty. Mirrors clientcmd's
// standard precedence so operators can run the router locally with
// KUBECONFIG and in-cluster without any flag.
//
// When kubeconfigPath is empty we try rest.InClusterConfig() FIRST.
// clientcmd's loading rules don't fall through to in-cluster
// authentication on their own — they look at $KUBECONFIG, then
// ~/.kube/config, and error out if neither exists. In a Pod with only
// the ServiceAccount mount that path would fail, so we'd never get
// in-cluster mode despite the documented behavior. Only when
// InClusterConfig fails (we're not running in a Pod) do we fall back
// to clientcmd so the local-dev path keeps working.
func buildKubernetesClient(kubeconfigPath string) (kubernetes.Interface, error) {
	restConfig, err := loadRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("build rest config: %w", err)
	}
	return kubernetes.NewForConfig(restConfig)
}

// loadRESTConfig is split out so the precedence logic is testable
// without spinning up a real client.
func loadRESTConfig(kubeconfigPath string) (*rest.Config, error) {
	if kubeconfigPath != "" {
		// Explicit path overrides everything: respect what the
		// operator asked for, even if we happen to be in a Pod.
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		loadingRules.ExplicitPath = kubeconfigPath
		return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
	}
	cfg, err := rest.InClusterConfig()
	if err == nil {
		return cfg, nil
	}
	// Only fall through to local-dev config when InClusterConfig
	// reports "not in a Pod". Any other error (broken SA token
	// mount, malformed CA file, etc.) means we ARE in a Pod but the
	// in-cluster credentials are unusable — silently switching to
	// ~/.kube/config in that case would either authenticate against
	// the wrong cluster or surface a confusing "no kubeconfig found"
	// error instead of the real cause. Fail loud.
	if !errors.Is(err, rest.ErrNotInCluster) {
		return nil, fmt.Errorf("in-cluster config failed: %w", err)
	}
	// Local dev fallback: $KUBECONFIG, then ~/.kube/config.
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{}).ClientConfig()
}

// limitBody applies http.MaxBytesReader to the inbound request body.
func limitBody(next http.Handler, limit int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}
