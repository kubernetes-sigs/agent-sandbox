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

// Binary sandboxd is the portable sandbox runtime daemon defined by
// KEP-539.2. It serves the hybrid runtime API from inside a sandbox pod:
//
//	gRPC  :9090  ProcessService    — streaming process execution
//	HTTP  :8080  FilesystemService — stateless file operations & probes
//
// Both listeners bind to --listen-host (default 0.0.0.0), so the daemon is
// reachable through the Pod IP, a Service, or the sandbox-router, which proxies
// both surfaces like any other in-pod service. gRPC callers going through the
// router must send x-sandbox-id and x-sandbox-port on every RPC (see "Native
// gRPC" in sandbox-router/README.md). Containment comes from pod isolation and
// NetworkPolicy, not loopback binding; pass --listen-host=127.0.0.1 to restrict
// to loopback for local development, and --auth-token-sha256 (or
// --auth-token-file) to require a bearer token from clients. The sandbox-router
// strips Authorization before forwarding, so token-protected daemons must be
// reached directly.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"sigs.k8s.io/agent-sandbox/internal/version"
	"sigs.k8s.io/agent-sandbox/packages/sandboxd/pkg/processmanager"
	"sigs.k8s.io/agent-sandbox/packages/sandboxd/pkg/server"
)

// Daemon-level timing knobs. Process-lifecycle grace periods live in one
// const block in pkg/server (they are internal to that package).
const (
	// defaultShutdownTimeout is the default for --shutdown-timeout.
	defaultShutdownTimeout = 10 * time.Second
	// defaultHTTPIdleTimeout is the default for --http-idle-timeout.
	defaultHTTPIdleTimeout = 60 * time.Second
	// readHeaderTimeout bounds reading request headers only. Body transfers
	// are deliberately unbounded: ReadTimeout/WriteTimeout would abort large
	// file PUT/GET streams, which this API exists to serve.
	readHeaderTimeout = 10 * time.Second

	// defaultListenHost is the interface sandboxd binds by default. It is
	// 0.0.0.0 so the daemon is reachable through the Pod IP or a Service.
	// Containment is provided by pod isolation and NetworkPolicy, not by
	// loopback binding.
	// Set --listen-host=127.0.0.1 to restrict to loopback (e.g. local dev).
	defaultListenHost = "0.0.0.0"
)

// config holds the daemon's flag-configurable settings.
type config struct {
	listenHost        string
	grpcPort          int
	restPort          int
	rootDir           string
	metadataEnvPrefix string
	shutdownTimeout   time.Duration
	httpIdleTimeout   time.Duration
	streamChunkSize   int
	authTokenSHA256   string
	authTokenFile     string
	runAsUIDRange     string
	runAsGIDRange     string
	runAsDefaultUser  string
	printVersion      bool
	executionPolicy   server.ExecutionPolicy
}

func main() {
	// sandboxd starts itself again with this argument to run a command as
	// another user. The helper never returns.
	if len(os.Args) > 1 && os.Args[1] == server.RunAsHelperArg {
		server.RunAsHelper(os.Args[2:])
	}

	var cfg config
	zapOpts := zap.Options{Development: false}

	flag.StringVar(&cfg.listenHost, "listen-host", defaultListenHost,
		"Host interface to bind the gRPC and REST listeners on. Defaults to 0.0.0.0 so the daemon is reachable on the pod network; set to 127.0.0.1 to restrict to loopback.")
	flag.IntVar(&cfg.grpcPort, "grpc-port", 9090,
		"Port for the gRPC ProcessService.")
	flag.IntVar(&cfg.restPort, "rest-port", 8080,
		"Port for the Filesystem & Runtime REST API.")
	flag.StringVar(&cfg.rootDir, "root-dir", "/workspace",
		"Sandbox root directory that file operations and working directories are confined to. Created if missing.")
	flag.StringVar(&cfg.metadataEnvPrefix, "metadata-env-prefix", "SANDBOX_",
		"Only environment variables with this prefix are exposed on GET /v1/metadata.")
	flag.DurationVar(&cfg.shutdownTimeout, "shutdown-timeout", defaultShutdownTimeout,
		"Maximum time to wait for in-flight requests and child processes during graceful shutdown.")
	flag.DurationVar(&cfg.httpIdleTimeout, "http-idle-timeout", defaultHTTPIdleTimeout,
		"Close idle HTTP keep-alive connections after this duration.")
	flag.IntVar(&cfg.streamChunkSize, "stream-chunk-size", 0,
		"Buffer size in bytes for streaming process stdout/stderr chunks. 0 selects the default (4096).")
	flag.DurationVar(&cfg.executionPolicy.DefaultTimeLimit, "execute-default-time-limit", 0,
		"Default time limit for unary command execution. 0 leaves the default unset.")
	flag.DurationVar(&cfg.executionPolicy.MaxTimeLimit, "execute-max-time-limit", 0,
		"Maximum unary execution time limit. 0 leaves the maximum unset.")
	flag.Uint64Var(&cfg.executionPolicy.DefaultStdoutLimitBytes, "execute-default-stdout-limit-bytes", 0,
		"Default stdout capture bytes per unary execution. 0 leaves the default unset.")
	flag.Uint64Var(&cfg.executionPolicy.MaxStdoutLimitBytes, "execute-max-stdout-limit-bytes", 0,
		"Maximum stdout capture bytes per unary execution. 0 leaves the maximum unset.")
	flag.Uint64Var(&cfg.executionPolicy.DefaultStderrLimitBytes, "execute-default-stderr-limit-bytes", 0,
		"Default stderr capture bytes per unary execution. 0 leaves the default unset.")
	flag.Uint64Var(&cfg.executionPolicy.MaxStderrLimitBytes, "execute-max-stderr-limit-bytes", 0,
		"Maximum stderr capture bytes per unary execution. 0 leaves the maximum unset.")
	flag.StringVar(&cfg.authTokenSHA256, "auth-token-sha256", "",
		"Hex SHA-256 digest of a bearer token required on every gRPC call and REST request except GET /v1/health. The token itself never reaches the daemon. Mutually exclusive with --auth-token-file; both empty disables authentication.")
	flag.StringVar(&cfg.authTokenFile, "auth-token-file", "",
		"File holding a bearer token (e.g. a mounted Secret), required like --auth-token-sha256. Mutually exclusive with it.")
	flag.StringVar(&cfg.runAsUIDRange, "run-as-uid-range", "",
		"Inclusive range of user IDs, as <min>-<max>, that a request may run its command as. 0 is never allowed. Requires --run-as-gid-range, --run-as-default-user, --auth-token-sha256, and a daemon that runs as root with CAP_SETUID, CAP_SETGID, CAP_KILL and CAP_CHOWN. Empty refuses every request that names a user.")
	flag.StringVar(&cfg.runAsGIDRange, "run-as-gid-range", "",
		"Inclusive range of group IDs, as <min>-<max>, that a request may give its command. 0 is never allowed. Requires --run-as-uid-range.")
	flag.StringVar(&cfg.runAsDefaultUser, "run-as-default-user", "",
		"User and group, as <uid>:<gid>, of a command whose request names no user. Both must be inside the ranges. Requires --run-as-uid-range.")
	flag.BoolVar(&cfg.printVersion, "version", false, "Print version information and exit.")
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()

	if cfg.printVersion {
		fmt.Println(version.Print("sandboxd"))
		return
	}

	ctrllog.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	log := ctrllog.Log.WithName("sandboxd")

	if err := run(&cfg, log); err != nil {
		log.Error(err, "exited with error")
		os.Exit(1)
	}
}

// validatePort rejects out-of-range port numbers before they reach
// net.Listen, where the error message would be less direct.
func validatePort(name string, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("--%s must be in range 1-65535 (got %d)", name, port)
	}
	return nil
}

// authTokenDigest returns the configured bearer token's SHA-256 digest, or
// nil when authentication is off.
func authTokenDigest(cfg *config) ([]byte, error) {
	switch {
	case cfg.authTokenSHA256 != "" && cfg.authTokenFile != "":
		return nil, errors.New("--auth-token-sha256 and --auth-token-file are mutually exclusive")
	case cfg.authTokenSHA256 != "":
		return server.ParseAuthTokenSHA256(cfg.authTokenSHA256)
	case cfg.authTokenFile != "":
		return server.LoadAuthTokenFile(cfg.authTokenFile)
	}
	return nil, nil
}

// parseUser parses a "<uid>:<gid>" flag value such as "1000:1000".
func parseUser(value string) (uid, gid uint32, err error) {
	u, g, ok := strings.Cut(value, ":")
	if !ok {
		return 0, 0, fmt.Errorf("user %q must be <uid>:<gid>", value)
	}
	parsedUID, err := strconv.ParseUint(u, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("user %q: %w", value, err)
	}
	parsedGID, err := strconv.ParseUint(g, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("user %q: %w", value, err)
	}
	return uint32(parsedUID), uint32(parsedGID), nil
}

// runAsPolicy returns the users and groups a request may run its command as
// and the user of a command whose request names none, or nil when none of the
// run-as flags is set.
func runAsPolicy(cfg *config) (*server.RunAsPolicy, error) {
	if cfg.runAsUIDRange == "" && cfg.runAsGIDRange == "" && cfg.runAsDefaultUser == "" {
		return nil, nil
	}
	if cfg.runAsUIDRange == "" || cfg.runAsGIDRange == "" || cfg.runAsDefaultUser == "" {
		return nil, errors.New("--run-as-uid-range, --run-as-gid-range and --run-as-default-user must be set together")
	}
	// The token is all that stops a command from calling the API as another
	// user, and a mounted token file is often readable by every user in the
	// sandbox. With --auth-token-sha256 the sandbox holds no token to read.
	if cfg.authTokenFile != "" {
		return nil, errors.New("--auth-token-file cannot be used with the run-as flags, because a command that can read the file can run commands as every allowed user; use --auth-token-sha256")
	}
	uids, err := server.ParseIDRange(cfg.runAsUIDRange)
	if err != nil {
		return nil, fmt.Errorf("--run-as-uid-range: %w", err)
	}
	gids, err := server.ParseIDRange(cfg.runAsGIDRange)
	if err != nil {
		return nil, fmt.Errorf("--run-as-gid-range: %w", err)
	}
	uid, gid, err := parseUser(cfg.runAsDefaultUser)
	if err != nil {
		return nil, fmt.Errorf("--run-as-default-user: %w", err)
	}
	policy := &server.RunAsPolicy{UIDs: uids, GIDs: gids, DefaultUID: uid, DefaultGID: gid}
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("--run-as-default-user: %w", err)
	}
	return policy, nil
}

func run(cfg *config, log logr.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := validatePort("grpc-port", cfg.grpcPort); err != nil {
		return err
	}
	if err := validatePort("rest-port", cfg.restPort); err != nil {
		return err
	}
	if cfg.grpcPort == cfg.restPort {
		return fmt.Errorf("--grpc-port and --rest-port must differ (both %d)", cfg.grpcPort)
	}

	// Create the sandbox root if missing so a template whose image lacks the
	// directory still starts. MkdirAll errors if the path exists as a file.
	if err := os.MkdirAll(cfg.rootDir, 0o755); err != nil {
		return fmt.Errorf("root dir %q: %w", cfg.rootDir, err)
	}

	authDigest, err := authTokenDigest(cfg)
	if err != nil {
		return err
	}

	runAs, err := runAsPolicy(cfg)
	if err != nil {
		return err
	}

	srv, err := server.New(server.Options{
		RootDir:           cfg.rootDir,
		MetadataEnvPrefix: cfg.metadataEnvPrefix,
		StreamChunkSize:   cfg.streamChunkSize,
		ExecutionPolicy:   cfg.executionPolicy,
		AuthTokenSHA256:   authDigest,
		RunAs:             runAs,
		Log:               log.WithName("rest"),
	})
	if err != nil {
		return fmt.Errorf("build server: %w", err)
	}

	grpcAddr := net.JoinHostPort(cfg.listenHost, strconv.Itoa(cfg.grpcPort))
	restAddr := net.JoinHostPort(cfg.listenHost, strconv.Itoa(cfg.restPort))

	grpcLis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("listen grpc %q: %w", grpcAddr, err)
	}
	restLis, err := net.Listen("tcp", restAddr)
	if err != nil {
		_ = grpcLis.Close()
		return fmt.Errorf("listen rest %q: %w", restAddr, err)
	}

	grpcServer := grpc.NewServer(srv.GRPCServerOptions()...)
	srv.RegisterGRPC(grpcServer)
	reflection.Register(grpcServer)
	httpServer := &http.Server{
		Handler:           srv.RESTHandler(),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       cfg.httpIdleTimeout,
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		if err := grpcServer.Serve(grpcLis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			return fmt.Errorf("grpc server: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		if err := httpServer.Serve(restLis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("rest server: %w", err)
		}
		return nil
	})
	if os.Getpid() == 1 {
		if !processmanager.ProcChildrenAvailable() {
			log.Info("orphaned processes will not be reaped: /proc/<pid>/task/<tid>/children is unavailable")
		}
		g.Go(func() error {
			srv.RunReaper(gctx)
			return nil
		})
	}
	g.Go(func() error {
		<-gctx.Done()
		log.Info("shutting down")

		// Flip readiness first so Kubernetes stops routing, then end child
		// processes and active watches — that closes their Start and
		// WatchDir streams and ends Execute calls, which is what allows
		// GracefulStop to complete.
		// Without ShutdownWatches an open watch would ride out the full
		// shutdown timeout and then be force-closed by Stop, which the
		// client observes as UNAVAILABLE instead of a clean end of stream.
		srv.SetReady(false)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
		defer cancel()
		srv.ShutdownProcesses(shutdownCtx)
		srv.ShutdownWatches()
		// Shutdown is bounded by shutdownCtx; if it expires with connections
		// still open, force-close them so shutdown-timeout is a hard bound,
		// mirroring the gRPC GracefulStop/Stop fallback below.
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Error(err, "rest server graceful shutdown incomplete; forcing close")
			_ = httpServer.Close()
		}

		grpcStopped := make(chan struct{})
		go func() {
			grpcServer.GracefulStop()
			close(grpcStopped)
		}()
		select {
		case <-grpcStopped:
		case <-shutdownCtx.Done():
			log.Info("grpc graceful stop exceeded shutdown-timeout; forcing stop")
			grpcServer.Stop()
			<-grpcStopped
		}
		return nil
	})

	log.Info("sandboxd listening",
		"version", version.Get().GitVersion,
		"sha", version.Get().GitSHA,
		"grpc", grpcLis.Addr().String(),
		"rest", restLis.Addr().String(),
		"rootDir", cfg.rootDir,
		"auth", authDigest != nil,
		"runAs", runAs != nil,
	)
	return g.Wait()
}
