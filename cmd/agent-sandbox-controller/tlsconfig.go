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
	"crypto/tls"
	"strings"

	inttls "sigs.k8s.io/agent-sandbox/internal/tlsutil"
)

// alpnOpt adds an "http/1.1" ALPN fallback to controller-runtime's default
// ["h2"] NextProtos so clients offering only HTTP/1.1 can negotiate.
func alpnOpt(c *tls.Config) {
	c.NextProtos = []string{"h2", "http/1.1"}
}

func buildMetricsTLSOpts(minVersion, cipherSuites, curvePreferences string) ([]func(*tls.Config), error) {
	var opts []func(*tls.Config)

	var minVer uint16
	if minVersion != "" {
		var err error
		minVer, err = inttls.ParseTLSVersion(minVersion)
		if err != nil {
			return nil, err
		}
		opts = append(opts, func(c *tls.Config) {
			c.MinVersion = minVer
		})
	}

	if cipherSuites != "" {
		names := strings.Split(cipherSuites, ",")
		ids, err := inttls.ParseCipherSuites(names)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 && minVer < tls.VersionTLS13 {
			opts = append(opts, func(c *tls.Config) {
				c.CipherSuites = ids
			})
		}
	}

	if curvePreferences != "" {
		curves, err := inttls.ParseCurvePreferences(strings.Split(curvePreferences, ","))
		if err != nil {
			return nil, err
		}
		if len(curves) > 0 {
			opts = append(opts, func(c *tls.Config) {
				c.CurvePreferences = curves
			})
		}
	}

	return opts, nil
}
