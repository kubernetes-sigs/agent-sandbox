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

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/cert"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/sandbox-router/authz"
	"sigs.k8s.io/agent-sandbox/sandbox-router/cache"
	"sigs.k8s.io/agent-sandbox/sandbox-router/config"
)

func TestRunServesPreviewAndRejectsReplacedSandbox(t *testing.T) {
	const podUID = "pod-uid"
	certPEM, keyPEM, err := cert.GenerateSelfSignedCertKey(podUID+".sandbox-preview.internal", nil, nil)
	require.NoError(t, err)
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	// The helper returns the serving leaf first, followed by its issuer.
	// Trust the issuer so the test exercises verification of the serving leaf.
	leaf, rootPEM := pem.Decode(certPEM)
	require.NotNil(t, leaf)
	roots, err := cert.ParseCertsPEM(rootPEM)
	require.NoError(t, err)
	require.Len(t, roots, 1)
	require.True(t, roots[0].IsCA)
	caFile := filepath.Join(t.TempDir(), "preview-ca.pem")
	require.NoError(t, os.WriteFile(caFile, rootPEM, 0o600))
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "app "+r.URL.Path)
	}))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	backend.StartTLS()
	defer backend.Close()
	ip, portText, err := net.SplitHostPort(backend.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)

	const domain = "preview.example.test"
	const name = "workspace"
	const namespace = "team"
	const uid = "sandbox-uid"
	const keyID = "preview"
	owner := true
	pod := corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, UID: podUID, ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
				Name: name, UID: uid, Controller: &owner,
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: ip,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	original := sandboxv1beta1.Sandbox{
		TypeMeta:   metav1.TypeMeta{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: uid, ResourceVersion: "1"},
		Status:     sandboxv1beta1.SandboxStatus{PodUID: podUID, PodIPs: []string{ip}},
	}
	replacement := original.DeepCopy()
	replacement.UID, replacement.ResourceVersion = "same-name-replacement", "3"
	replacement.Status = sandboxv1beta1.SandboxStatus{}
	replaced := make(chan struct{})
	sandboxWatchReady := make(chan struct{})
	var liveGETs atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		encoder := json.NewEncoder(w)
		switch r.URL.Path {
		case "/api/v1/namespaces/team/pods":
			if r.URL.Query().Get("watch") != "true" {
				_ = encoder.Encode(corev1.PodList{
					TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
					ListMeta: metav1.ListMeta{ResourceVersion: "1"},
					Items:    []corev1.Pod{pod},
				})
				return
			}
			if r.URL.Query().Get("sendInitialEvents") == "true" {
				_ = encoder.Encode(map[string]any{"type": "ADDED", "object": pod})
				bookmark := pod.DeepCopy()
				bookmark.Annotations = map[string]string{"k8s.io/initial-events-end": "true"}
				_ = encoder.Encode(map[string]any{"type": "BOOKMARK", "object": bookmark})
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/apis/agents.x-k8s.io/v1beta1/namespaces/team/sandboxes":
			select {
			case <-sandboxWatchReady:
			case <-r.Context().Done():
				return
			}
			current := original
			select {
			case <-replaced:
				current = *replacement
			default:
			}
			if r.URL.Query().Get("watch") != "true" {
				_ = encoder.Encode(sandboxv1beta1.SandboxList{
					TypeMeta: metav1.TypeMeta{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "SandboxList"},
					ListMeta: metav1.ListMeta{ResourceVersion: current.ResourceVersion},
					Items:    []sandboxv1beta1.Sandbox{current},
				})
				return
			}
			if r.URL.Query().Get("sendInitialEvents") == "true" {
				_ = encoder.Encode(map[string]any{"type": "ADDED", "object": current})
				bookmark := current.DeepCopy()
				bookmark.Annotations = map[string]string{"k8s.io/initial-events-end": "true"}
				_ = encoder.Encode(map[string]any{"type": "BOOKMARK", "object": bookmark})
			}
			w.(http.Flusher).Flush()
			if current.UID == original.UID {
				select {
				case <-r.Context().Done():
					return
				case <-replaced:
					deleted := original.DeepCopy()
					deleted.ResourceVersion = "2"
					_ = encoder.Encode(map[string]any{"type": "DELETED", "object": deleted})
					_ = encoder.Encode(map[string]any{"type": "ADDED", "object": replacement})
					w.(http.Flusher).Flush()
				}
			}
			<-r.Context().Done()
		case "/api/v1/namespaces/team":
			liveGETs.Add(1)
			_ = encoder.Encode(corev1.Namespace{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
				ObjectMeta: metav1.ObjectMeta{Name: namespace, Labels: map[string]string{cache.PreviewNamespaceLabel: "enforced"}},
			})
		case "/api/v1/namespaces/team/pods/workspace":
			liveGETs.Add(1)
			_ = encoder.Encode(pod)
		case "/apis/agents.x-k8s.io/v1beta1/namespaces/team/sandboxes/workspace":
			liveGETs.Add(1)
			_ = encoder.Encode(original)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	keyFile := filepath.Join(t.TempDir(), "verification.json")
	keyJSON := fmt.Sprintf(`{"keys":[{"kid":%q,"publicKey":%q}]}`, keyID, base64.RawURLEncoding.EncodeToString(publicKey))
	require.NoError(t, os.WriteFile(keyFile, []byte(keyJSON), 0o600))
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	kube := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: local-test
  cluster:
    server: %s
contexts:
- name: local-test
  context:
    cluster: local-test
    user: test
current-context: local-test
users:
- name: test
  user:
    token: local-test
`, api.URL)
	require.NoError(t, os.WriteFile(kubeconfig, []byte(kube), 0o600))

	cfg := config.Defaults()
	cfg.HTTPAddr = freeAddr(t)
	cfg.MetricsAddr = ""
	cfg.ProbeAddr = ""
	cfg.Kubeconfig = kubeconfig
	cfg.CacheEnabled = true
	cfg.CacheNamespace = namespace
	cfg.PreviewDomain, cfg.PreviewPort = domain, port
	cfg.PreviewUpstreamCAFile = caFile
	cfg.AuthzMode = config.AuthzScopedToken
	cfg.AuthzScopedTokenVerificationKeysFile = keyFile
	cfg.AuthzTrustForwardedProto = true
	require.NoError(t, cfg.Validate())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, &cfg, logr.Discard()) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("router did not stop")
		}
	}()

	token, err := authz.MintScopedTokenV2Preview(privateKey, keyID, namespace, name, uid, port, time.Minute)
	require.NoError(t, err)
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	defer client.CloseIdleConnections()
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cfg.HTTPAddr+"/healthz", nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 8*time.Second, 25*time.Millisecond, "ordinary routing starts while the Sandbox watch is blocked")
	require.Zero(t, liveGETs.Load())
	close(sandboxWatchReady)
	get := func() (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cfg.HTTPAddr+"/healthz", nil)
		if err != nil {
			return 0, "", err
		}
		req.Host = uid + "." + domain
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), err
	}
	require.Eventually(t, func() bool {
		status, body, err := get()
		return err == nil && status == http.StatusOK && body == "app /healthz"
	}, 8*time.Second, 25*time.Millisecond)

	// Leave the old ready Pod in the informer while replacing its Sandbox.
	// A name-based or Pod-cache-only route would keep returning the old app.
	for range 12 {
		status, _, err := get()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
	}
	require.EqualValues(t, 3, liveGETs.Load())

	close(replaced)
	require.Eventually(t, func() bool {
		status, _, err := get()
		return err == nil && status == http.StatusNotFound
	}, 3*time.Second, 25*time.Millisecond)
	require.EqualValues(t, 3, liveGETs.Load())
}
