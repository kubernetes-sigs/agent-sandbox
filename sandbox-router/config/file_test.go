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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeYAML(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	return p
}

func TestGRPCProxyTimeoutConfig(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{{"0s", true}, {"1s", true}, {"-1s", false}} {
		t.Run(tc.value, func(t *testing.T) {
			cfg := Defaults()
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			RegisterFlags(fs, &cfg, nil)
			if _, err := LoadFromFile(writeYAML(t, "grpc-proxy-timeout: "+tc.value+"\n"), fs); err != nil {
				t.Fatal(err)
			}
			if err := fs.Parse(nil); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Validate(); (err == nil) != tc.valid {
				t.Fatalf("Validate = %v, valid=%v", err, tc.valid)
			}
		})
	}
	// CLI must override the file without changing the HTTP timeout.
	cfg := Defaults()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	RegisterFlags(fs, &cfg, nil)
	if _, err := LoadFromFile(writeYAML(t, "grpc-proxy-timeout: 1s\n"), fs); err != nil {
		t.Fatal(err)
	}
	if err := fs.Parse([]string{"--grpc-proxy-timeout=2s"}); err != nil {
		t.Fatal(err)
	}
	if got := fs.Lookup("grpc-proxy-timeout").Value.String(); got != "2s" {
		t.Fatalf("CLI value = %s", got)
	}
	if cfg.ProxyTimeout != 180*time.Second {
		t.Fatal("HTTP timeout changed")
	}
}

func TestFileFromArgsAndEnv(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"env only", nil, map[string]string{EnvConfigFile: "/etc/c.yaml"}, "/etc/c.yaml"},
		{"--config FILE", []string{"--config", "/a.yaml"}, nil, "/a.yaml"},
		{"--config=FILE", []string{"--config=/b.yaml"}, nil, "/b.yaml"},
		{"-config FILE", []string{"-config", "/c.yaml"}, nil, "/c.yaml"},
		{"-config=FILE", []string{"-config=/d.yaml"}, nil, "/d.yaml"},
		{"CLI flag wins over env", []string{"--config", "/cli.yaml"}, map[string]string{EnvConfigFile: "/env.yaml"}, "/cli.yaml"},
		{"CLI flag (--config=value form) wins over env", []string{"--config=/cli.yaml"}, map[string]string{EnvConfigFile: "/env.yaml"}, "/cli.yaml"},
		{"none", nil, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.env
			got := FileFromArgsAndEnv(tc.args, func(k string) string { return env[k] })
			if got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestLoadFromFile_AppliesValues(t *testing.T) {
	cfg := Defaults()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	RegisterFlags(fs, &cfg, func(string) (string, bool) { return "", false })

	path := writeYAML(t, `
http-bind-address: ":18080"
cluster-domain: "prod.local"
proxy-timeout: "45s"
upstream-max-retries: 7
mtls-mode: "optional"
access-log: false
enable-tracing: true
grpc-web-allowed-origins: "https://app.example.com,https://admin.example.com:8443"
`)
	if _, err := LoadFromFile(path, fs); err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}

	if cfg.HTTPAddr != ":18080" {
		t.Errorf("HTTPAddr: %q", cfg.HTTPAddr)
	}
	if cfg.ClusterDomain != "prod.local" {
		t.Errorf("ClusterDomain: %q", cfg.ClusterDomain)
	}
	if cfg.ProxyTimeout != 45*time.Second {
		t.Errorf("ProxyTimeout: %s", cfg.ProxyTimeout)
	}
	if cfg.UpstreamMaxRetries != 7 {
		t.Errorf("UpstreamMaxRetries: %d", cfg.UpstreamMaxRetries)
	}
	if cfg.MTLSMode != MTLSOptional {
		t.Errorf("MTLSMode: %q", cfg.MTLSMode)
	}
	if cfg.AccessLog {
		t.Errorf("AccessLog should be false")
	}
	if !cfg.EnableTracing {
		t.Errorf("EnableTracing should be true")
	}
	if want := []string{"https://app.example.com", "https://admin.example.com:8443"}; !reflect.DeepEqual(cfg.GRPCWebAllowedOrigins, want) {
		t.Errorf("GRPCWebAllowedOrigins: %v, want %v", cfg.GRPCWebAllowedOrigins, want)
	}
}

func TestLoadFromFile_CLIOverridesFile(t *testing.T) {
	cfg := Defaults()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	RegisterFlags(fs, &cfg, func(string) (string, bool) { return "", false })

	path := writeYAML(t, `cluster-domain: "file.local"`)
	if _, err := LoadFromFile(path, fs); err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}
	// Now simulate CLI flag parsing that overrides the file's value.
	if err := fs.Parse([]string{"--cluster-domain=cli.local"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.ClusterDomain != "cli.local" {
		t.Fatalf("CLI should win over file; got %q", cfg.ClusterDomain)
	}
}

func TestLoadFromFile_UnknownKeyRejected(t *testing.T) {
	cfg := Defaults()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	RegisterFlags(fs, &cfg, func(string) (string, bool) { return "", false })

	path := writeYAML(t, `bogus-key: "x"`)
	_, err := LoadFromFile(path, fs)
	if err == nil || !strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("expected unknown-key error, got: %v", err)
	}
}

func TestLoadFromFile_BadYAML(t *testing.T) {
	cfg := Defaults()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	RegisterFlags(fs, &cfg, func(string) (string, bool) { return "", false })

	path := writeYAML(t, `cluster-domain: [not, a, scalar]`)
	_, err := LoadFromFile(path, fs)
	if err == nil || !strings.Contains(err.Error(), "scalar") {
		t.Fatalf("expected composite-value error, got: %v", err)
	}
}

func TestLoadFromFile_MissingFile(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	cfg := Defaults()
	RegisterFlags(fs, &cfg, func(string) (string, bool) { return "", false })

	_, err := LoadFromFile("/no/such/file.yaml", fs)
	if err == nil {
		t.Fatalf("expected error for missing file")
	}
}

func TestLoadFromFile_ReportsChanges(t *testing.T) {
	cfg := Defaults()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	RegisterFlags(fs, &cfg, func(string) (string, bool) { return "", false })

	// cluster-domain differs from the default; proxy-timeout restates the
	// default (180s == 3m0s), so only cluster-domain is reported.
	path := writeYAML(t, `
cluster-domain: "prod.local"
proxy-timeout: "180s"
`)
	changes, err := LoadFromFile(path, fs)
	if err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}
	want := []Change{{Key: "cluster-domain", Old: "cluster.local", New: "prod.local"}}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %v, want %v", changes, want)
	}
}

// TestLoadFromFile_KubeconfigBaselineMatchesEnv pins that a file value matching
// KUBECONFIG is not reported as a change. controller-runtime pre-registers the
// kubeconfig flag against its own variable, so without reconciling the env
// value onto the flag, the reported baseline would be the parser's empty default.
func TestLoadFromFile_KubeconfigBaselineMatchesEnv(t *testing.T) {
	newFlagSet := func(t *testing.T, cfg *Config) *flag.FlagSet {
		t.Helper()
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(&strings.Builder{})
		// Mimic controller-runtime owning the flag before RegisterFlags runs.
		fs.StringVar(new(string), "kubeconfig", "", "pre-registered")
		RegisterFlags(fs, cfg, func(k string) (string, bool) {
			if k == EnvKubeconfig {
				return "/tmp/a", true
			}
			return "", false
		})
		return fs
	}

	// Restating the env value is not a change.
	cfg := Defaults()
	fs := newFlagSet(t, &cfg)
	changes, err := LoadFromFile(writeYAML(t, "kubeconfig: /tmp/a\n"), fs)
	if err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("restating KUBECONFIG should not be a change, got %v", changes)
	}

	// A different value reports the env value as Old.
	cfg = Defaults()
	fs = newFlagSet(t, &cfg)
	changes, err = LoadFromFile(writeYAML(t, "kubeconfig: /tmp/b\n"), fs)
	if err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}
	want := []Change{{Key: "kubeconfig", Old: "/tmp/a", New: "/tmp/b"}}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %v, want %v", changes, want)
	}
}

// TestLoadFromFile_UsesProvidedBaseline pins the fix for reporting when the
// command line already applied a value equal to the file's: the change is
// still reported against the pre-CLI baseline.
func TestLoadFromFile_UsesProvidedBaseline(t *testing.T) {
	cfg := Defaults()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	RegisterFlags(fs, &cfg, func(string) (string, bool) { return "", false })

	// Simulate the CLI having already applied the same value as the file.
	if err := fs.Set("cluster-domain", "prod.local"); err != nil {
		t.Fatalf("set cluster-domain: %v", err)
	}
	baseline := map[string]string{"cluster-domain": "cluster.local"}

	changes, err := LoadFromFileWithBaseline(writeYAML(t, "cluster-domain: prod.local\n"), fs, baseline)
	if err != nil {
		t.Fatalf("LoadFromFileWithBaseline: %v", err)
	}
	want := []Change{{Key: "cluster-domain", Old: "cluster.local", New: "prod.local"}}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %v, want %v", changes, want)
	}
}
