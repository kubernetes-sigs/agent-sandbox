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

// pvcCreateError reports that a new PVC could not be created, for example
// because of a quota.
type pvcCreateError struct {
	err error
}

func (e *pvcCreateError) Error() string { return e.err.Error() }
func (e *pvcCreateError) Unwrap() error { return e.err }

// pvcGoingAwayError reports that the Sandbox refused a PVC that will soon be
// gone, so the controller can create a new one shortly.
type pvcGoingAwayError struct {
	err error
}

func (e *pvcGoingAwayError) Error() string { return e.err.Error() }
func (e *pvcGoingAwayError) Unwrap() error { return e.err }

// isOnlyPVCGoingAwayError reports whether err contains nothing but
// pvcGoingAwayErrors.
func isOnlyPVCGoingAwayError(err error) bool {
	if joined, ok := err.(joinedError); ok {
		return !slices.ContainsFunc(joined.Unwrap(), func(e error) bool { return !isOnlyPVCGoingAwayError(e) })
	}
	_, ok := errors.AsType[*pvcGoingAwayError](err)
	return ok
}
