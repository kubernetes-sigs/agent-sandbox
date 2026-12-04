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

package config

import (
	"flag"
	"strings"
	"testing"
	"time"
)

// fakeEnv builds a LookupEnvFunc backed by a map. Missing keys return (_, false).
func fakeEnv(kv map[string]string) LookupEnvFunc {
	return func(k string) (string, bool) {
		v, ok := kv[k]
		return v, ok
	}
}

func TestDefaultsAreValid(t *testing.T) {
	c := Defaults()
	if err := c.Validate(); err != nil {
		t.Fatalf("Defaults() should validate, got: %v", err)
	}
}

func TestApplyEnvDefaults(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want func(*Config) bool
	}{
		{
			name: "cluster domain from env",
			env:  map[string]string{EnvClusterDomain: "prod.local"},
			want: func(c *Config) bool { return c.ClusterDomain == "prod.local" },
		},
		{
			name: "proxy timeout numeric seconds",
			env:  map[string]string{EnvProxyTimeout: "45"},
			want: func(c *Config) bool { return c.ProxyTimeout == 45*time.Second },
		},
		{
			name: "proxy timeout fractional seconds",
			env:  map[string]string{EnvProxyTimeout: "0.5"},
			want: func(c *Config) bool { return c.ProxyTimeout == 500*time.Millisecond },
		},
		{
			name: "proxy timeout invalid keeps default",
			env:  map[string]string{EnvProxyTimeout: "not-a-number"},
			want: func(c *Config) bool { return c.ProxyTimeout == 180*time.Second },
		},
		{
			name: "proxy timeout non-positive keeps default",
			env:  map[string]string{EnvProxyTimeout: "-1"},
			want: func(c *Config) bool { return c.ProxyTimeout == 180*time.Second },
		},
		{
			name: "empty env value keeps default",
			env:  map[string]string{EnvClusterDomain: ""},
			want: func(c *Config) bool { return c.ClusterDomain == "cluster.local" },
		},
		{
			name: "tls min version from env",
			env:  map[string]string{EnvTLSMinVersion: "VersionTLS13"},
			want: func(c *Config) bool { return c.TLSMinVersion == "VersionTLS13" },
		},
		{
			name: "tls cipher suites from env",
			env:  map[string]string{EnvTLSCipherSuites: "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"},
			want: func(c *Config) bool {
				return len(c.TLSCipherSuites) == 2 &&
					c.TLSCipherSuites[0] == "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256" &&
					c.TLSCipherSuites[1] == "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"
			},
		},
		{
			name: "empty tls min version keeps default",
			env:  map[string]string{EnvTLSMinVersion: ""},
			want: func(c *Config) bool { return c.TLSMinVersion == "" },
		},
		{
			name: "auth token from env",
			env:  map[string]string{EnvAuthToken: "secret"},
			want: func(c *Config) bool { return c.legacyAuthTokenSet },
		},
		{
			name: "empty auth token keeps default",
			env:  map[string]string{EnvAuthToken: ""},
			want: func(c *Config) bool { return !c.legacyAuthTokenSet },
		},
		{
			name: "no env keeps defaults",
			env:  map[string]string{},
			want: func(c *Config) bool {
				return c.ClusterDomain == "cluster.local" && c.ProxyTimeout == 180*time.Second
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Defaults()
			applyEnvDefaults(&c, fakeEnv(tc.env))
			if !tc.want(&c) {
				t.Fatalf("env defaults check failed: %+v", c)
			}
		})
	}
}

func TestRegisterFlagsOverridesEnv(t *testing.T) {
	c := Defaults()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{}) // silence usage
	RegisterFlags(fs, &c, fakeEnv(map[string]string{
		EnvClusterDomain: "from-env.local",
		EnvProxyTimeout:  "30",
	}))
	if err := fs.Parse([]string{
		"--cluster-domain=from-flag.local",
		"--proxy-timeout=15s",
	}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.ClusterDomain != "from-flag.local" {
		t.Errorf("flag should override env; got %q", c.ClusterDomain)
	}
	if c.ProxyTimeout != 15*time.Second {
		t.Errorf("flag should override env; got %s", c.ProxyTimeout)
	}
}

func TestAudiencesCSVFlag(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{name: "default empty", args: nil, want: nil},
		{name: "single", args: []string{"--authz-tokenreview-audiences=sandbox-router"}, want: []string{"sandbox-router"}},
		{name: "multi", args: []string{"--authz-tokenreview-audiences=a,b,c"}, want: []string{"a", "b", "c"}},
		{name: "trims whitespace", args: []string{"--authz-tokenreview-audiences=a, b , c"}, want: []string{"a", "b", "c"}},
		{name: "skips empty", args: []string{"--authz-tokenreview-audiences=a,,b"}, want: []string{"a", "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Defaults()
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(&strings.Builder{})
			RegisterFlags(fs, &c, func(string) (string, bool) { return "", false })
			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("parse: %v", err)
			}
			if len(c.AuthzTokenReviewAudiences) != len(tc.want) {
				t.Fatalf("got %v want %v", c.AuthzTokenReviewAudiences, tc.want)
			}
			for i, v := range c.AuthzTokenReviewAudiences {
				if v != tc.want[i] {
					t.Fatalf("idx %d: got %q want %q", i, v, tc.want[i])
				}
			}
		})
	}
}

func TestApplyPostParseEnvDefaults(t *testing.T) {
	type expect struct {
		tracing bool
		metrics bool
	}
	cases := []struct {
		name string
		args []string
		env  map[string]string
		want expect
	}{
		{
			name: "no env, no flag -> defaults stay off",
			args: nil,
			env:  nil,
			want: expect{tracing: false, metrics: false},
		},
		{
			name: "generic OTLP endpoint set -> both auto-enable",
			args: nil,
			env:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317"},
			want: expect{tracing: true, metrics: true},
		},
		{
			name: "signal-specific traces endpoint -> only tracing",
			args: nil,
			env:  map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://t:4317"},
			want: expect{tracing: true, metrics: false},
		},
		{
			name: "signal-specific metrics endpoint -> only metrics",
			args: nil,
			env:  map[string]string{"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://m:4317"},
			want: expect{tracing: false, metrics: true},
		},
		{
			name: "explicit --enable-tracing=false overrides env auto-enable",
			args: []string{"--enable-tracing=false"},
			env:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4317"},
			want: expect{tracing: false, metrics: true},
		},
		{
			name: "explicit --enable-otel-metrics=false overrides env",
			args: []string{"--enable-otel-metrics=false"},
			env:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4317"},
			want: expect{tracing: true, metrics: false},
		},
		{
			name: "explicit --enable-tracing=true with no env still on",
			args: []string{"--enable-tracing=true"},
			env:  nil,
			want: expect{tracing: true, metrics: false},
		},
		{
			name: "empty env value is treated as unset",
			args: nil,
			env:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": ""},
			want: expect{tracing: false, metrics: false},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Defaults()
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(&strings.Builder{})
			RegisterFlags(fs, &c, func(string) (string, bool) { return "", false })
			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("Parse: %v", err)
			}
			ApplyPostParseEnvDefaults(fs, &c, fakeEnv(tc.env))
			if c.EnableTracing != tc.want.tracing {
				t.Errorf("EnableTracing: got %v want %v", c.EnableTracing, tc.want.tracing)
			}
			if c.EnableOTelMetrics != tc.want.metrics {
				t.Errorf("EnableOTelMetrics: got %v want %v", c.EnableOTelMetrics, tc.want.metrics)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name    string
		mut     func(*Config)
		wantErr string // substring; empty means must succeed
	}{
		{
			name:    "defaults validate",
			mut:     func(_ *Config) {},
			wantErr: "",
		},
		{
			name:    "auth token with allow-all",
			mut:     func(c *Config) { c.legacyAuthTokenSet = true },
			wantErr: "ROUTER_AUTH_TOKEN is set",
		},
		{
			name: "auth token with tokenreview not requiring a token",
			mut: func(c *Config) {
				c.legacyAuthTokenSet = true
				c.AuthzMode = AuthzTokenReview
			},
			wantErr: "ROUTER_AUTH_TOKEN is set",
		},
		{
			name: "auth token with tokenreview requiring a token",
			mut: func(c *Config) {
				c.legacyAuthTokenSet = true
				c.AuthzMode = AuthzTokenReview
				c.AuthzTokenReviewRequireToken = true
			},
		},
		{
			name: "auth token with scoped-token",
			mut: func(c *Config) {
				c.legacyAuthTokenSet = true
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/s"
			},
		},
		{
			name:    "both addrs empty",
			mut:     func(c *Config) { c.HTTPAddr = ""; c.HTTPSAddr = "" },
			wantErr: "at least one of",
		},
		{
			name:    "invalid mtls mode",
			mut:     func(c *Config) { c.MTLSMode = "bogus" },
			wantErr: "invalid --mtls-mode",
		},
		{
			name: "https without cert",
			mut: func(c *Config) {
				c.HTTPSAddr = ":8443"
			},
			wantErr: "tls-cert-file",
		},
		{
			name: "mtls without https",
			mut: func(c *Config) {
				c.MTLSMode = MTLSRequired
			},
			wantErr: "requires --https-bind-address",
		},
		{
			name: "mtls without ca",
			mut: func(c *Config) {
				c.HTTPSAddr = ":8443"
				c.TLSCertFile = "/c"
				c.TLSKeyFile = "/k"
				c.MTLSMode = MTLSOptional
			},
			wantErr: "tls-client-ca-file",
		},
		{
			name: "invalid tls min version",
			mut: func(c *Config) {
				c.HTTPSAddr = ":8443"
				c.TLSCertFile = "/c"
				c.TLSKeyFile = "/k"
				c.TLSMinVersion = "TLS1.2"
			},
			wantErr: "invalid --tls-min-version",
		},
		{
			name: "valid tls min version",
			mut: func(c *Config) {
				c.HTTPSAddr = ":8443"
				c.TLSCertFile = "/c"
				c.TLSKeyFile = "/k"
				c.TLSMinVersion = "VersionTLS12"
			},
			wantErr: "",
		},
		{
			name: "tls min version ignored without https",
			mut: func(c *Config) {
				c.TLSMinVersion = "VersionTLS12"
			},
			wantErr: "",
		},
		{
			name: "metrics-secure-serving without cert",
			mut: func(c *Config) {
				c.MetricsSecureServing = true
			},
			wantErr: "tls-cert-file and --tls-key-file are required when --metrics-secure-serving",
		},
		{
			name: "valid metrics-secure-serving with cert",
			mut: func(c *Config) {
				c.MetricsSecureServing = true
				c.TLSCertFile = "/c"
				c.TLSKeyFile = "/k"
			},
			wantErr: "",
		},
		{
			name:    "negative proxy timeout",
			mut:     func(c *Config) { c.ProxyTimeout = -1 * time.Second },
			wantErr: "proxy-timeout",
		},
		{
			name:    "zero response header timeout",
			mut:     func(c *Config) { c.ResponseHeaderTimeout = 0 },
			wantErr: "response-header-timeout",
		},
		{
			name:    "empty cluster domain",
			mut:     func(c *Config) { c.ClusterDomain = "" },
			wantErr: "cluster-domain",
		},
		{
			name:    "negative body limit",
			mut:     func(c *Config) { c.MaxRequestBodyBytes = -1 },
			wantErr: "max-request-body-bytes",
		},
		{
			name:    "negative upstream max retries",
			mut:     func(c *Config) { c.UpstreamMaxRetries = -1 },
			wantErr: "upstream-max-retries",
		},
		{
			name:    "negative upstream retry initial delay",
			mut:     func(c *Config) { c.UpstreamRetryInitialDelay = -1 * time.Second },
			wantErr: "upstream-retry-initial-delay",
		},
		{
			name:    "zero retries is valid (disables retries)",
			mut:     func(c *Config) { c.UpstreamMaxRetries = 0 },
			wantErr: "",
		},
		{
			name: "valid mtls configuration",
			mut: func(c *Config) {
				c.HTTPSAddr = ":8443"
				c.TLSCertFile = "/c"
				c.TLSKeyFile = "/k"
				c.TLSClientCAFile = "/ca"
				c.MTLSMode = MTLSRequired
			},
			wantErr: "",
		},
		{
			name:    "invalid authz mode",
			mut:     func(c *Config) { c.AuthzMode = "bogus" },
			wantErr: "invalid --authz-mode",
		},
		{
			name:    "zero tokenreview ttl",
			mut:     func(c *Config) { c.AuthzTokenReviewTTL = 0 },
			wantErr: "authz-tokenreview-ttl",
		},
		{
			name:    "negative tokenreview ttl",
			mut:     func(c *Config) { c.AuthzTokenReviewTTL = -1 * time.Second },
			wantErr: "authz-tokenreview-ttl",
		},
		{
			name:    "zero tokenreview cache size",
			mut:     func(c *Config) { c.AuthzTokenReviewCacheSize = 0 },
			wantErr: "authz-tokenreview-cache-size",
		},
		{
			name:    "negative tokenreview cache size",
			mut:     func(c *Config) { c.AuthzTokenReviewCacheSize = -1 },
			wantErr: "authz-tokenreview-cache-size",
		},
		{
			name: "valid tokenreview configuration",
			mut: func(c *Config) {
				c.AuthzMode = AuthzTokenReview
				c.AuthzTokenReviewRequireToken = true
				c.AuthzTokenReviewAudiences = []string{"sandbox-router"}
			},
			wantErr: "",
		},
		{
			name:    "scoped-token without secret file",
			mut:     func(c *Config) { c.AuthzMode = AuthzScopedToken },
			wantErr: "authz-scoped-token-secret-file",
		},
		{
			name: "valid scoped-token configuration",
			mut: func(c *Config) {
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
			},
			wantErr: "",
		},
		{
			name: "scoped-token v2 requires cache",
			mut: func(c *Config) {
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenVerificationKeysFile = "/etc/scoped-token/keys.json"
			},
			wantErr: "requires --cache-enabled",
		},
		{
			name: "valid scoped-token v2 configuration",
			mut: func(c *Config) {
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenVerificationKeysFile = "/etc/scoped-token/keys.json"
				c.CacheEnabled = true
			},
			wantErr: "",
		},
		{
			name: "scoped-token v1 and v2 overlap requires cutoff",
			mut: func(c *Config) {
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzScopedTokenVerificationKeysFile = "/etc/scoped-token/keys.json"
				c.CacheEnabled = true
			},
			wantErr: "authz-scoped-token-v1-accept-until is required",
		},
		{
			name: "valid scoped-token v1 and v2 overlap",
			mut: func(c *Config) {
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzScopedTokenVerificationKeysFile = "/etc/scoped-token/keys.json"
				c.AuthzScopedTokenV1AcceptUntil = "2026-09-01T00:00:00Z"
				c.CacheEnabled = true
			},
			wantErr: "",
		},
		{
			name: "scoped-token v1 cutoff must be RFC3339",
			mut: func(c *Config) {
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzScopedTokenV1AcceptUntil = "tomorrow"
			},
			wantErr: "must be RFC3339",
		},
		{
			name:    "empty path routing prefix is valid (disabled)",
			mut:     func(c *Config) { c.PathRoutingPrefix = "" },
			wantErr: "",
		},
		{
			name:    "path routing prefix without leading slash rejected",
			mut:     func(c *Config) { c.PathRoutingPrefix = "router" },
			wantErr: "path-routing-prefix must start with",
		},
		{
			name:    "path routing prefix with trailing slash rejected",
			mut:     func(c *Config) { c.PathRoutingPrefix = "/router/" },
			wantErr: "path-routing-prefix must not end with",
		},
		{
			name:    "valid path routing prefix accepted",
			mut:     func(c *Config) { c.PathRoutingPrefix = "/router" },
			wantErr: "",
		},
		{
			name:    "path routing prefix with an embedded space rejected",
			mut:     func(c *Config) { c.PathRoutingPrefix = "/my router" },
			wantErr: "path-routing-prefix must not contain whitespace or control characters",
		},
		{
			name:    "path routing prefix with a leading tab rejected",
			mut:     func(c *Config) { c.PathRoutingPrefix = "\t/router" },
			wantErr: "path-routing-prefix must start with",
		},
		{
			name:    "path routing prefix with an embedded tab rejected",
			mut:     func(c *Config) { c.PathRoutingPrefix = "/rou\tter" },
			wantErr: "path-routing-prefix must not contain whitespace or control characters",
		},
		{
			name:    "preserve prefix without a path routing prefix rejected",
			mut:     func(c *Config) { c.PathRoutingPrefix = ""; c.PathRoutingPreservePrefix = true },
			wantErr: "path-routing-preserve-prefix requires --path-routing-prefix",
		},
		{
			name:    "preserve prefix with a path routing prefix accepted",
			mut:     func(c *Config) { c.PathRoutingPrefix = "/router"; c.PathRoutingPreservePrefix = true },
			wantErr: "",
		},
		{
			name:    "path routing prefix with a trailing newline rejected",
			mut:     func(c *Config) { c.PathRoutingPrefix = "/router\n" },
			wantErr: "path-routing-prefix must not contain whitespace or control characters",
		},
		{
			name:    "path routing prefix with a control character rejected",
			mut:     func(c *Config) { c.PathRoutingPrefix = "/rou\x00ter" },
			wantErr: "path-routing-prefix must not contain whitespace or control characters",
		},
		{
			name:    "path routing prefix with hyphens and multiple segments accepted",
			mut:     func(c *Config) { c.PathRoutingPrefix = "/sandbox-router/browser" },
			wantErr: "",
		},
		{
			name:    "invalid cookie samesite",
			mut:     func(c *Config) { c.AuthzCookieSameSite = "bogus" },
			wantErr: "invalid --authz-cookie-samesite",
		},
		{
			name:    "cookie query param without cookie name",
			mut:     func(c *Config) { c.AuthzCookieQueryParam = "token" },
			wantErr: "authz-cookie-query-param requires --authz-cookie-name",
		},
		{
			name: "cookie name without path routing prefix",
			mut: func(c *Config) {
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzCookieName = "sid"
			},
			wantErr: "authz-cookie-name requires --path-routing-prefix",
		},
		{
			name: "cookie name with allow-all authz mode",
			mut: func(c *Config) {
				c.PathRoutingPrefix = "/router"
				c.AuthzCookieName = "sid"
			},
			wantErr: "authz-cookie-name has no effect with --authz-mode=allow-all",
		},
		{
			name: "cookie name with invalid characters",
			mut: func(c *Config) {
				c.PathRoutingPrefix = "/router"
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzCookieName = "s;id"
			},
			wantErr: "authz-cookie-name",
		},
		{
			name: "cookie query param with invalid characters",
			mut: func(c *Config) {
				c.PathRoutingPrefix = "/router"
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzCookieName = "sid"
				c.AuthzCookieQueryParam = "tok en"
			},
			wantErr: "authz-cookie-query-param",
		},
		{
			name: "samesite none incompatible with insecure",
			mut: func(c *Config) {
				c.PathRoutingPrefix = "/router"
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzCookieName = "sid"
				c.AuthzCookieSameSite = CookieSameSiteNone
				c.AuthzCookieInsecure = true
			},
			wantErr: "authz-cookie-samesite=none requires the cookie to be Secure",
		},
		{
			name: "malformed allowed origin",
			mut: func(c *Config) {
				c.AuthzCookieAllowedOrigins = []string{"not-a-valid-origin"}
			},
			wantErr: "authz-cookie-allowed-origins",
		},
		{
			name: "allowed origin with a path is rejected",
			mut: func(c *Config) {
				c.AuthzCookieAllowedOrigins = []string{"https://example.com/some/path"}
			},
			wantErr: "authz-cookie-allowed-origins",
		},
		{
			name: "valid browser-session cookie configuration",
			mut: func(c *Config) {
				c.PathRoutingPrefix = "/router"
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzCookieName = "sid"
				c.AuthzCookieQueryParam = "token"
				c.AuthzCookieAllowedOrigins = []string{"https://atenea.example.com", "https://atenea.example.com:8443"}
			},
			wantErr: "",
		},
		{
			name: "valid cross-site cookie configuration with samesite=none",
			mut: func(c *Config) {
				c.PathRoutingPrefix = "/router"
				c.AuthzMode = AuthzTokenReview
				c.AuthzCookieName = "sid"
				c.AuthzCookieQueryParam = "token"
				c.AuthzCookieSameSite = CookieSameSiteNone
			},
			wantErr: "",
		},
		{
			name: "allowed origins without cookie name has no effect",
			mut: func(c *Config) {
				c.AuthzCookieAllowedOrigins = []string{"https://atenea.example.com"}
			},
			wantErr: "authz-cookie-allowed-origins has no effect without --authz-cookie-name",
		},
		{
			name: "trust forwarded proto without cookie name has no effect",
			mut: func(c *Config) {
				c.AuthzTrustForwardedProto = true
			},
			wantErr: "authz-trust-forwarded-proto has no effect without --authz-cookie-name",
		},
		{
			name: "malformed grpc-web allowed origin",
			mut: func(c *Config) {
				c.GRPCWebAllowedOrigins = []string{"not-a-valid-origin"}
			},
			wantErr: "grpc-web-allowed-origins",
		},
		{
			name: "grpc-web allowed origin with a path is rejected",
			mut: func(c *Config) {
				c.GRPCWebAllowedOrigins = []string{"https://example.com/some/path"}
			},
			wantErr: "grpc-web-allowed-origins",
		},
		{
			name: "valid grpc-web allowed origins",
			mut: func(c *Config) {
				c.GRPCWebAllowedOrigins = []string{"https://app.example.com", "https://app.example.com:8443"}
			},
			wantErr: "",
		},
		{
			name: "valid browser-session configuration behind a TLS-terminating proxy",
			mut: func(c *Config) {
				c.PathRoutingPrefix = "/router"
				c.AuthzMode = AuthzScopedToken
				c.AuthzScopedTokenSecretFile = "/etc/scoped-token/secret"
				c.AuthzCookieName = "sid"
				c.AuthzCookieQueryParam = "token"
				c.AuthzTrustForwardedProto = true
			},
			wantErr: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Defaults()
			tc.mut(&c)
			err := c.Validate()
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("expected ok, got: %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			case tc.wantErr != "" && err != nil && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestPreviewConfig(t *testing.T) {
	valid := func() Config {
		c := Defaults()
		fs := flag.NewFlagSet("preview", flag.ContinueOnError)
		RegisterFlags(fs, &c, fakeEnv(nil))
		if err := fs.Parse([]string{
			"--preview-domain=preview.example.test", "--preview-port=8080", "--preview-upstream-ca-file=ca.pem",
			"--authz-mode=scoped-token", "--authz-scoped-token-verification-keys-file=keys.json",
			"--cache-enabled", "--authz-trust-forwarded-proto",
		}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	for _, tc := range []struct {
		name   string
		modify func(*Config)
		want   string
	}{
		{"valid", func(*Config) {}, ""},
		{"wildcard syntax", func(c *Config) { c.PreviewDomain = "*.preview.example.test" }, "lowercase DNS suffix"},
		{"port alone", func(c *Config) { c.PreviewDomain = "" }, "--preview-port requires"},
		{"missing upstream CA", func(c *Config) { c.PreviewUpstreamCAFile = "" }, "requires --preview-upstream-ca-file"},
		{"missing port", func(c *Config) { c.PreviewPort = 0 }, "between 1 and 65535"},
		{"plaintext", func(c *Config) { c.AuthzTrustForwardedProto = false }, "requires router TLS"},
		{"no cache", func(c *Config) { c.CacheEnabled = false }, "verification keys and --cache-enabled"},
		{"legacy token only", func(c *Config) { c.AuthzScopedTokenVerificationKeysFile = "" }, "scoped-token v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid()
			tc.modify(&cfg)
			err := cfg.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("wanted error containing %q, got %v", tc.want, err)
			}
		})
	}
}
