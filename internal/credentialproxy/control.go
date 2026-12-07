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
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

const maxControlPayloadBytes = 1 << 20 // 1 MiB cap on control-plane binding updates.

// ApplyRevisionRequest is the JSON wire payload sent by the control plane to install a binding snapshot.
type ApplyRevisionRequest struct {
	Revision int64     `json:"revision"`
	Bindings []Binding `json:"bindings"`
}

// RevisionResponse reports the currently acknowledged active binding revision without secret material.
type RevisionResponse struct {
	ActiveRevision int64 `json:"activeRevision"`
}

// NewControlHandler returns an authenticated HTTP handler for control-plane binding synchronization:
//   - GET    /healthz      -> unauthenticated liveness check
//   - GET    /v1/bindings  -> returns current RevisionResponse (Bearer token required)
//   - PUT    /v1/bindings  -> atomically validates and installs ApplyRevisionRequest (Bearer token required)
//   - DELETE /v1/bindings  -> atomically revokes all active bindings (Bearer token required)
func NewControlHandler(store *Store, adminToken string) (http.Handler, error) {
	if store == nil {
		return nil, errors.New("store must not be nil")
	}
	trimmedToken := strings.TrimSpace(adminToken)
	if len(trimmedToken) < 16 {
		return nil, errors.New("adminToken must be at least 16 characters")
	}
	expectedAuth := []byte("Bearer " + trimmedToken)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})

	mux.HandleFunc("/v1/bindings", func(w http.ResponseWriter, r *http.Request) {
		gotAuth := []byte(strings.TrimSpace(r.Header.Get(authorizationHeaderKey)))
		if subtle.ConstantTimeCompare(gotAuth, expectedAuth) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch r.Method {
		case http.MethodGet:
			writeRevisionJSON(w, http.StatusOK, store.ActiveRevision())
		case http.MethodPut:
			var req ApplyRevisionRequest
			dec := json.NewDecoder(io.LimitReader(r.Body, maxControlPayloadBytes))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				http.Error(w, "invalid JSON payload", http.StatusBadRequest)
				return
			}
			if err := store.ApplyRevision(req.Revision, req.Bindings); err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, ErrStaleRevision) {
					status = http.StatusConflict
				}
				// Do not echo raw binding payload or secrets in error responses.
				http.Error(w, sanitizeControlError(err), status)
				return
			}
			writeRevisionJSON(w, http.StatusOK, store.ActiveRevision())
		case http.MethodDelete:
			store.RevokeAll()
			writeRevisionJSON(w, http.StatusOK, store.ActiveRevision())
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	return mux, nil
}

func sanitizeControlError(err error) string {
	switch {
	case errors.Is(err, ErrStaleRevision):
		return ErrStaleRevision.Error()
	case errors.Is(err, ErrAmbiguousBinding):
		return ErrAmbiguousBinding.Error()
	case errors.Is(err, ErrInvalidBinding):
		return ErrInvalidBinding.Error()
	default:
		return "binding revision rejected"
	}
}

func writeRevisionJSON(w http.ResponseWriter, status int, rev int64) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(RevisionResponse{ActiveRevision: rev})
}
