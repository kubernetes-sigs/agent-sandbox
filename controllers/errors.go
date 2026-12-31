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

package controllers

import (
	"errors"
	"slices"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
)

// joinedError is implemented by errors.Join.
type joinedError interface {
	Unwrap() []error
}

// isNamespaceTerminatingError reports whether err or any error in its chain
// indicates that the namespace is terminating (e.g. 403 Forbidden with
// NamespaceTerminating cause, or wrapping ErrNamespaceTerminating).
func isNamespaceTerminatingError(err error) bool {
	if err == nil {
		return false
	}

	if joined, ok := err.(joinedError); ok {
		return slices.ContainsFunc(joined.Unwrap(), isNamespaceTerminatingError)
	}

	if k8serrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
		return true
	}

	return false
}

// unwrapJoined returns the errors that errors.Join combined into err, including
// nested ones. It returns err itself if err is not a joined error, and nothing
// if err is nil.
func unwrapJoined(err error) []error {
	if err == nil {
		return nil
	}
	joined, ok := err.(joinedError)
	if !ok {
		return []error{err}
	}
	var errs []error
	for _, e := range joined.Unwrap() {
		errs = append(errs, unwrapJoined(e)...)
	}
	return errs
}

// pvcRejectedError reports that the API server rejected a new PVC, for example
// because of a quota. The lookup before it found no PVC with that name.
type pvcRejectedError struct {
	err error
}

func (e *pvcRejectedError) Error() string { return e.err.Error() }
func (e *pvcRejectedError) Unwrap() error { return e.err }

// pvcGoingAwayError reports that the Sandbox refused a PVC that will soon be
// gone, so the controller can create a new one shortly.
type pvcGoingAwayError struct {
	err error
}

func (e *pvcGoingAwayError) Error() string { return e.err.Error() }
func (e *pvcGoingAwayError) Unwrap() error { return e.err }

// pvcErrorAllowsPod reports whether the Pod may be created although
// reconcilePVCs returned err. The Pod mounts its PVCs by name, so every PVC must
// be either usable or rejected by the API server.
//
// A Pod whose PVC was rejected stays Unschedulable, which tells a
// SandboxWarmPool to keep the Sandbox instead of replacing it. If another
// Sandbox creates a PVC with that name first, the waiting Pod mounts it.
func pvcErrorAllowsPod(err error) bool {
	return !slices.ContainsFunc(unwrapJoined(err), func(e error) bool {
		_, rejected := errors.AsType[*pvcRejectedError](e)
		return !rejected
	})
}

// isOnlyPVCGoingAwayError reports whether err is not nil and contains only
// pvcGoingAwayErrors.
func isOnlyPVCGoingAwayError(err error) bool {
	return err != nil && !slices.ContainsFunc(unwrapJoined(err), func(e error) bool {
		_, goingAway := errors.AsType[*pvcGoingAwayError](e)
		return !goingAway
	})
}
