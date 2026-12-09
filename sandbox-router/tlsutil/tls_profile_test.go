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

package tlsutil

import (
	"crypto/tls"
	"testing"

	"sigs.k8s.io/agent-sandbox/sandbox-router/config"
)

func TestBuildServerTLS_TLSProfile(t *testing.T) {
	reloader := newReloaderForTest(t)

	t.Run("default MinVersion is TLS 1.2", func(t *testing.T) {
		cfg := &config.Config{MTLSMode: config.MTLSOff}
		tc, err := BuildServerTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildServerTLS: %v", err)
		}
		if tc.MinVersion != tls.VersionTLS12 {
			t.Errorf("MinVersion: got %d, want %d", tc.MinVersion, tls.VersionTLS12)
		}
	})

	t.Run("custom MinVersion", func(t *testing.T) {
		cfg := &config.Config{
			MTLSMode:      config.MTLSOff,
			TLSMinVersion: "VersionTLS13",
		}
		tc, err := BuildServerTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildServerTLS: %v", err)
		}
		if tc.MinVersion != tls.VersionTLS13 {
			t.Errorf("MinVersion: got %d, want %d", tc.MinVersion, tls.VersionTLS13)
		}
	})

	t.Run("invalid MinVersion", func(t *testing.T) {
		cfg := &config.Config{
			MTLSMode:      config.MTLSOff,
			TLSMinVersion: "bogus",
		}
		_, err := BuildServerTLS(cfg, reloader)
		if err == nil {
			t.Fatalf("expected error for invalid min version")
		}
	})

	t.Run("cipher suites applied", func(t *testing.T) {
		cfg := &config.Config{
			MTLSMode: config.MTLSOff,
			TLSCipherSuites: []string{
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
				"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
			},
		}
		tc, err := BuildServerTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildServerTLS: %v", err)
		}
		if len(tc.CipherSuites) != 2 {
			t.Fatalf("CipherSuites: got %d entries, want 2", len(tc.CipherSuites))
		}
	})

	t.Run("curve preferences applied", func(t *testing.T) {
		cfg := &config.Config{
			MTLSMode:            config.MTLSOff,
			TLSMinVersion:       "VersionTLS13",
			TLSCurvePreferences: []string{"X25519MLKEM768"},
		}
		tc, err := BuildServerTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildServerTLS: %v", err)
		}
		if len(tc.CurvePreferences) != 1 || tc.CurvePreferences[0] != tls.X25519MLKEM768 {
			t.Errorf("CurvePreferences = %v, want [X25519MLKEM768]", tc.CurvePreferences)
		}
	})

	t.Run("invalid curve preference", func(t *testing.T) {
		cfg := &config.Config{
			MTLSMode:            config.MTLSOff,
			TLSCurvePreferences: []string{"bogus"},
		}
		if _, err := BuildServerTLS(cfg, reloader); err == nil {
			t.Fatalf("expected error for invalid curve preference")
		}
	})

	t.Run("cipher suites ignored for TLS 1.3", func(t *testing.T) {
		cfg := &config.Config{
			MTLSMode:      config.MTLSOff,
			TLSMinVersion: "VersionTLS13",
			TLSCipherSuites: []string{
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			},
		}
		tc, err := BuildServerTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildServerTLS: %v", err)
		}
		if len(tc.CipherSuites) != 0 {
			t.Errorf("CipherSuites should be empty for TLS 1.3, got %d", len(tc.CipherSuites))
		}
	})

	t.Run("invalid cipher suite", func(t *testing.T) {
		cfg := &config.Config{
			MTLSMode:        config.MTLSOff,
			TLSCipherSuites: []string{"TLS_BOGUS"},
		}
		_, err := BuildServerTLS(cfg, reloader)
		if err == nil {
			t.Fatalf("expected error for invalid cipher suite")
		}
	})

	t.Run("invalid cipher suite rejected even with TLS 1.3", func(t *testing.T) {
		cfg := &config.Config{
			MTLSMode:        config.MTLSOff,
			TLSMinVersion:   "VersionTLS13",
			TLSCipherSuites: []string{"TLS_BOGUS"},
		}
		_, err := BuildServerTLS(cfg, reloader)
		if err == nil {
			t.Fatalf("expected error for invalid cipher suite even with TLS 1.3")
		}
	})
}

func TestBuildMetricsTLS(t *testing.T) {
	reloader := newReloaderForTest(t)

	t.Run("curve preferences applied", func(t *testing.T) {
		cfg := &config.Config{TLSCurvePreferences: []string{"CurveP384"}}
		tc, err := BuildMetricsTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildMetricsTLS: %v", err)
		}
		if len(tc.CurvePreferences) != 1 || tc.CurvePreferences[0] != tls.CurveP384 {
			t.Errorf("CurvePreferences = %v, want [CurveP384]", tc.CurvePreferences)
		}
	})

	t.Run("default MinVersion is TLS 1.2", func(t *testing.T) {
		cfg := &config.Config{}
		tc, err := BuildMetricsTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildMetricsTLS: %v", err)
		}
		if tc.MinVersion != tls.VersionTLS12 {
			t.Errorf("MinVersion: got %d, want %d", tc.MinVersion, tls.VersionTLS12)
		}
	})

	t.Run("no mTLS fields set", func(t *testing.T) {
		cfg := &config.Config{MTLSMode: config.MTLSRequired}
		tc, err := BuildMetricsTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildMetricsTLS: %v", err)
		}
		if tc.ClientAuth != tls.NoClientCert {
			t.Errorf("ClientAuth: got %d, want NoClientCert (%d)", tc.ClientAuth, tls.NoClientCert)
		}
		if tc.ClientCAs != nil {
			t.Errorf("ClientCAs should be nil for metrics TLS")
		}
	})

	t.Run("cipher suites applied", func(t *testing.T) {
		cfg := &config.Config{
			TLSCipherSuites: []string{
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
				"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
			},
		}
		tc, err := BuildMetricsTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildMetricsTLS: %v", err)
		}
		if len(tc.CipherSuites) != 2 {
			t.Fatalf("CipherSuites: got %d entries, want 2", len(tc.CipherSuites))
		}
	})

	t.Run("cipher suites ignored for TLS 1.3", func(t *testing.T) {
		cfg := &config.Config{
			TLSMinVersion: "VersionTLS13",
			TLSCipherSuites: []string{
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			},
		}
		tc, err := BuildMetricsTLS(cfg, reloader)
		if err != nil {
			t.Fatalf("BuildMetricsTLS: %v", err)
		}
		if len(tc.CipherSuites) != 0 {
			t.Errorf("CipherSuites should be empty for TLS 1.3, got %d", len(tc.CipherSuites))
		}
	})

	t.Run("nil reloader rejected", func(t *testing.T) {
		cfg := &config.Config{}
		_, err := BuildMetricsTLS(cfg, nil)
		if err == nil {
			t.Fatalf("expected error for nil reloader")
		}
	})
}
