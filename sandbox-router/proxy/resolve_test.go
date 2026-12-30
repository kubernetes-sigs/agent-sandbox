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

package proxy

import (
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/agent-sandbox/sandbox-router/cache"
)

// fakeLookup is a minimal Lookup implementation for tests. It records
// Invalidate calls so the proxy ErrorHandler tests can assert on them.
// GetByName scans entries so tests only have to populate one map.
type fakeLookup struct {
	entries     map[types.UID]cache.Entry
	invalidated []types.UID
}

func (f *fakeLookup) Resolve(namespace, name string, requestedUID types.UID) (cache.Entry, cache.ResolutionSource, bool) {
	for uid, e := range f.entries {
		if e.Namespace == namespace && e.SandboxName == name {
			e.SandboxUID = uid
			if requestedUID != "" && requestedUID == uid {
				return e, cache.ResolutionByUID, true
			}
			return e, cache.ResolutionByName, true
		}
	}
	if requestedUID != "" {
		if e, ok := f.entries[requestedUID]; ok {
			if e.Namespace == "" && e.SandboxName == "" {
				e.Namespace = namespace
				e.SandboxName = name
			}
			if e.Namespace != namespace || e.SandboxName != name {
				return cache.Entry{}, 0, false
			}
			e.SandboxUID = requestedUID
			return e, cache.ResolutionByUID, true
		}
	}
	return cache.Entry{}, 0, false
}

func (f *fakeLookup) Get(uid types.UID) (cache.Entry, bool) {
	e, ok := f.entries[uid]
	return e, ok
}

func (f *fakeLookup) GetByName(namespace, name string) (cache.Entry, bool) {
	for _, e := range f.entries {
		if e.Namespace == namespace && e.SandboxName == name {
			return e, true
		}
	}
	return cache.Entry{}, false
}

func (f *fakeLookup) Invalidate(dialed cache.Entry) bool {
	f.invalidated = append(f.invalidated, dialed.SandboxUID)
	e, ok := f.entries[dialed.SandboxUID]
	if !ok || e.PodUID != dialed.PodUID || e.PodIP != dialed.PodIP {
		return false
	}
	delete(f.entries, dialed.SandboxUID)
	return true
}

func TestResolve(t *testing.T) {
	const cd = "cluster.local"
	cases := []struct {
		name       string
		target     Target
		lookup     Lookup
		wantURL    string
		wantSource Source
		wantUID    types.UID
	}{
		{
			name:   "loopback pod ip override beats cache",
			target: Target{ID: "id", UID: "u1", Namespace: "ns", Port: 9999, PodIP: "127.0.0.1"},
			lookup: &fakeLookup{entries: map[types.UID]cache.Entry{
				"u1": {PodIP: "10.0.0.42", SandboxName: "id", Namespace: "ns"},
			}},
			wantURL:    "http://127.0.0.1:9999",
			wantSource: SourcePodIP,
		},
		{
			name:       "IPv4-mapped loopback pod ip is dialed",
			target:     Target{ID: "id", Namespace: "ns", Port: 9999, PodIP: "::ffff:127.0.0.1"},
			lookup:     nil,
			wantURL:    "http://[::ffff:127.0.0.1]:9999",
			wantSource: SourcePodIP,
		},
		{
			name:       "non-loopback pod ip without cache falls back to DNS",
			target:     Target{ID: "id", Namespace: "ns", Port: 9999, PodIP: "100.100.100.200"},
			lookup:     nil,
			wantURL:    "http://id.ns.svc.cluster.local:9999",
			wantSource: SourceDNS,
		},
		{
			name:       "non-loopback IPv6 pod ip without cache falls back to DNS",
			target:     Target{ID: "id", Namespace: "ns", Port: 9999, PodIP: "fd00::1"},
			lookup:     nil,
			wantURL:    "http://id.ns.svc.cluster.local:9999",
			wantSource: SourceDNS,
		},
		{
			name:   "non-loopback pod ip with cache uses the cache entry",
			target: Target{ID: "id", Namespace: "ns", Port: 9999, PodIP: "10.0.0.1"},
			lookup: &fakeLookup{entries: map[types.UID]cache.Entry{
				"u1": {PodIP: "10.0.0.42", SandboxName: "id", Namespace: "ns"},
			}},
			wantURL:    "http://10.0.0.42:9999",
			wantSource: SourceCacheName,
			wantUID:    "u1",
		},
		{
			name:       "cache hit by UID",
			target:     Target{ID: "id", UID: "u1", Namespace: "ns", Port: 9999},
			lookup:     &fakeLookup{entries: map[types.UID]cache.Entry{"u1": {PodIP: "10.0.0.42"}}},
			wantURL:    "http://10.0.0.42:9999",
			wantSource: SourceCache,
			wantUID:    "u1",
		},
		{
			name:       "cache miss falls back to DNS",
			target:     Target{ID: "id", UID: "u1", Namespace: "ns", Port: 9999},
			lookup:     &fakeLookup{entries: map[types.UID]cache.Entry{}},
			wantURL:    "http://id.ns.svc.cluster.local:9999",
			wantSource: SourceDNS,
		},
		{
			// Regression for issue #883: SDKs send only X-Sandbox-Id +
			// X-Sandbox-Namespace, and warm-pool sandboxes have no
			// per-sandbox Service, so DNS fallback here means NXDOMAIN.
			// The name index must route these to the live Pod IP.
			name:   "no UID, name index hit",
			target: Target{ID: "id", Namespace: "ns", Port: 9999},
			lookup: &fakeLookup{entries: map[types.UID]cache.Entry{
				"u1": {PodIP: "10.0.0.42", SandboxName: "id", Namespace: "ns"},
			}},
			wantURL:    "http://10.0.0.42:9999",
			wantSource: SourceCacheName,
			wantUID:    "u1",
		},
		{
			name:   "canonical name owner takes precedence over mismatched UID",
			target: Target{ID: "id", UID: "u1", Namespace: "ns", Port: 9999},
			lookup: &fakeLookup{entries: map[types.UID]cache.Entry{
				"u1": {PodIP: "10.0.0.42", SandboxName: "other", Namespace: "ns"},
				"u2": {PodIP: "10.0.0.66", SandboxName: "id", Namespace: "ns"},
			}},
			wantURL:    "http://10.0.0.66:9999",
			wantSource: SourceCacheName,
			wantUID:    "u2",
		},
		{
			name:   "UID miss, name index hit",
			target: Target{ID: "id", UID: "gone", Namespace: "ns", Port: 9999},
			lookup: &fakeLookup{entries: map[types.UID]cache.Entry{
				"u1": {PodIP: "10.0.0.42", SandboxName: "id", Namespace: "ns"},
			}},
			wantURL:    "http://10.0.0.42:9999",
			wantSource: SourceCacheName,
			wantUID:    "u1",
		},
		{
			name:   "no UID, name index miss falls back to DNS",
			target: Target{ID: "id", Namespace: "ns", Port: 9999},
			lookup: &fakeLookup{entries: map[types.UID]cache.Entry{
				"u1": {PodIP: "10.0.0.42", SandboxName: "id", Namespace: "other-ns"},
			}},
			wantURL:    "http://id.ns.svc.cluster.local:9999",
			wantSource: SourceDNS,
		},
		{
			name:       "nil lookup falls through to DNS",
			target:     Target{ID: "id", UID: "u1", Namespace: "ns", Port: 9999},
			lookup:     nil,
			wantURL:    "http://id.ns.svc.cluster.local:9999",
			wantSource: SourceDNS,
		},
		{
			name:       "scheme defaults to http",
			target:     Target{ID: "id", Namespace: "ns", Port: 9999},
			wantURL:    "http://id.ns.svc.cluster.local:9999",
			wantSource: SourceDNS,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotURL, gotSrc, gotEntry := tc.target.Resolve("", cd, "", "", tc.lookup)
			if gotURL.String() != tc.wantURL {
				t.Fatalf("url: got %q want %q", gotURL.String(), tc.wantURL)
			}
			if gotSrc != tc.wantSource {
				t.Fatalf("source: got %q want %q", gotSrc, tc.wantSource)
			}
			if gotEntry.SandboxUID != tc.wantUID {
				t.Fatalf("uid: got %q want %q", gotEntry.SandboxUID, tc.wantUID)
			}
		})
	}
}

func TestResolvePreservesPathAndQuery(t *testing.T) {
	tgt := Target{ID: "id", Namespace: "ns", Port: 8888}
	got, _, _ := tgt.Resolve("https", "cluster.local", "/api/v1/things", "a=1&b=2", nil)
	want := "https://id.ns.svc.cluster.local:8888/api/v1/things?a=1&b=2"
	if got.String() != want {
		t.Fatalf("got %q want %q", got.String(), want)
	}
}

func TestResolveBracketsIPv6PodIP(t *testing.T) {
	// Cache returns a bare IPv6 string (matches what Pod.Status.PodIP
	// looks like on dual-stack / IPv6-only clusters). The resolved URL
	// must bracket the literal so net/http can parse it.
	lookup := &fakeLookup{entries: map[types.UID]cache.Entry{
		"v6": {PodIP: "2001:db8::42"},
	}}
	tgt := Target{ID: "id", UID: "v6", Namespace: "ns", Port: 8888}
	got, src, resolved := tgt.Resolve("http", "cluster.local", "/api", "", lookup)
	if got.String() != "http://[2001:db8::42]:8888/api" {
		t.Fatalf("ipv6 cache hit: got %q want http://[2001:db8::42]:8888/api", got.String())
	}
	if src != SourceCache {
		t.Fatalf("source: got %q want cache", src)
	}
	if resolved.SandboxUID != "v6" {
		t.Fatalf("uid: got %q want v6", resolved.SandboxUID)
	}

	// Same expectation for an explicit X-Sandbox-Pod-IP override.
	tgt = Target{ID: "id", Namespace: "ns", Port: 8888, PodIP: "::1"}
	got, src, resolved = tgt.Resolve("http", "cluster.local", "/", "", nil)
	if got.String() != "http://[::1]:8888/" {
		t.Fatalf("ipv6 override: got %q want http://[::1]:8888/", got.String())
	}
	if src != SourcePodIP {
		t.Fatalf("source: got %q want pod-ip", src)
	}
	if resolved.SandboxUID != "" {
		t.Fatalf("pod-IP override must not report a canonical UID, got %q", resolved.SandboxUID)
	}
}
