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

package credentialproxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxCachedCerts = 256
	caValidity            = 365 * 24 * time.Hour
	leafValidity          = 24 * time.Hour
	clockSkewLeeway       = 5 * time.Minute
)

// ErrInvalidCertHost indicates a requested hostname cannot be issued a leaf certificate.
var ErrInvalidCertHost = errors.New("invalid certificate hostname")

// CA mints short-lived TLS leaf certificates signed by an ephemeral in-memory root CA.
// Workload containers trust CertPEM() while the private key never enters the workload.
type CA struct {
	rootCert *x509.Certificate
	rootKey  *ecdsa.PrivateKey
	certPEM  []byte
	now      func() time.Time

	mu       sync.Mutex
	maxCache int
	cache    map[string]*cachedLeaf
	order    []string
}

type cachedLeaf struct {
	cert      *tls.Certificate
	expiresAt time.Time
}

// NewEphemeralCA generates a fresh ECDSA P-256 certificate authority in memory.
func NewEphemeralCA() (*CA, error) {
	return newCAWithClock(time.Now, defaultMaxCachedCerts)
}

func newCAWithClock(nowFn func() time.Time, maxCache int) (*CA, error) {
	if maxCache <= 0 {
		maxCache = defaultMaxCachedCerts
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate CA private key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := nowFn()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "agent-sandbox-egress-credential-proxy-ca",
			Organization: []string{"Kubernetes SIG Apps Agent Sandbox"},
		},
		NotBefore:             now.Add(-clockSkewLeeway),
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, fmt.Errorf("create CA certificate: %w", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse CA certificate: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return &CA{
		rootCert: parsed,
		rootKey:  priv,
		certPEM:  pemBytes,
		now:      nowFn,
		maxCache: maxCache,
		cache:    make(map[string]*cachedLeaf),
	}, nil
}

// CertPEM returns the PEM-encoded root CA certificate for mounting into a sandbox trust bundle.
func (c *CA) CertPEM() []byte {
	out := make([]byte, len(c.certPEM))
	copy(out, c.certPEM)
	return out
}

// CertPool returns an x509.CertPool containing the ephemeral root CA.
func (c *CA) CertPool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(c.rootCert)
	return pool
}

// CertificateForHost returns a cached or newly minted leaf certificate for host.
func (c *CA) CertificateForHost(host string) (*tls.Certificate, error) {
	normalized := normalizeHost(host)
	if normalized == "" || net.ParseIP(normalized) != nil || strings.Contains(normalized, "*") {
		return nil, fmt.Errorf("%w: %q", ErrInvalidCertHost, host)
	}

	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()

	if entry, ok := c.cache[normalized]; ok && now.Add(clockSkewLeeway).Before(entry.expiresAt) {
		return entry.cert, nil
	}

	leaf, expiresAt, err := c.mintLeaf(normalized, now)
	if err != nil {
		return nil, err
	}

	if _, exists := c.cache[normalized]; !exists && len(c.order) >= c.maxCache {
		evict := c.order[0]
		c.order = c.order[1:]
		delete(c.cache, evict)
	}
	if _, exists := c.cache[normalized]; !exists {
		c.order = append(c.order, normalized)
	}
	c.cache[normalized] = &cachedLeaf{cert: leaf, expiresAt: expiresAt}
	return leaf, nil
}

func (c *CA) mintLeaf(host string, now time.Time) (*tls.Certificate, time.Time, error) {
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("generate leaf key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, time.Time{}, err
	}
	expiresAt := now.Add(leafValidity)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: host,
		},
		DNSNames:              []string{host},
		NotBefore:             now.Add(-clockSkewLeeway),
		NotAfter:              expiresAt,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.rootCert, &leafKey.PublicKey, c.rootKey)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("sign leaf certificate for %s: %w", host, err)
	}
	parsedLeaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("parse leaf certificate: %w", err)
	}
	tlsCert := &tls.Certificate{
		Certificate: [][]byte{der, c.rootCert.Raw},
		PrivateKey:  leafKey,
		Leaf:        parsedLeaf,
	}
	return tlsCert, expiresAt, nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generate certificate serial: %w", err)
	}
	if serial.Sign() <= 0 {
		serial.SetInt64(1)
	}
	return serial, nil
}
