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

// Package pathutil confines user-supplied paths to the sandbox root
// directory, protecting against path traversal and symlink escapes as
// required by KEP-539.2.
package pathutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrPathEscapes is returned when a user-supplied path resolves outside the
// sandbox root. Callers map it to protocol-specific errors (HTTP 403,
// gRPC PERMISSION_DENIED).
var ErrPathEscapes = errors.New("path escapes sandbox root")

// SanitizePath takes a sandbox root directory and a user-provided relative or
// absolute path, cleans it, evaluates symlinks, and enforces that the
// resolved target path lies within the sandbox root directory.
//
// For paths that do not exist yet (e.g. the target of a write), symlinks are
// evaluated on the nearest existing ancestor directory instead, so new files
// cannot be smuggled outside the root through a symlinked parent.
func SanitizePath(rootDir, userPath string) (string, error) {
	cleanRoot, joined, err := joinUnderRoot(rootDir, userPath)
	if err != nil {
		return "", err
	}

	// Resolve symlinks. If the joined path doesn't exist yet (e.g. Write or
	// MkdirAll targets), walk up to the nearest existing ancestor to resolve
	// symlinks, re-attaching the not-yet-existing suffix lexically.
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		if os.IsNotExist(err) {
			ancestor := joined
			var suffix []string
			for {
				suffix = append([]string{filepath.Base(ancestor)}, suffix...)
				ancestor = filepath.Dir(ancestor)
				resolvedAncestor, aErr := filepath.EvalSymlinks(ancestor)
				if aErr == nil {
					resolved = filepath.Join(append([]string{resolvedAncestor}, suffix...)...)
					break
				}
				if !os.IsNotExist(aErr) {
					return "", fmt.Errorf("failed to evaluate symlinks: %w", aErr)
				}
				if ancestor == filepath.Dir(ancestor) {
					return "", fmt.Errorf("access denied: path %q: %w", userPath, ErrPathEscapes)
				}
			}
		} else {
			// EvalSymlinks reports a symlink loop without an errno.
			if _, statErr := os.Stat(joined); errors.Is(statErr, syscall.ELOOP) {
				err = statErr
			}
			return "", fmt.Errorf("failed to evaluate symlinks: %w", err)
		}
	}

	// Ensure the resolved path matches cleanRoot exactly or starts with
	// cleanRoot + separator. This prevents prefix matching bugs
	// (e.g. /workspace-evil vs /workspace).
	if resolved != cleanRoot && !strings.HasPrefix(resolved, dirPrefix(cleanRoot)) {
		return "", fmt.Errorf("access denied: path %q: %w", userPath, ErrPathEscapes)
	}

	return resolved, nil
}

// SanitizeEntryPath is SanitizePath, except that a symlink in the final path
// component is not resolved, so the caller can act on the link itself. Every
// parent directory is still resolved and confined to the sandbox root.
func SanitizeEntryPath(rootDir, userPath string) (string, error) {
	cleanRoot, joined, err := joinUnderRoot(rootDir, userPath)
	if err != nil {
		return "", err
	}
	if joined == cleanRoot {
		return cleanRoot, nil
	}
	if !strings.HasPrefix(joined, dirPrefix(cleanRoot)) {
		return "", fmt.Errorf("access denied: path %q: %w", userPath, ErrPathEscapes)
	}
	parent, err := SanitizePath(rootDir, filepath.Dir(joined))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(joined)), nil
}

// joinUnderRoot returns the symlink-resolved sandbox root and userPath cleaned
// and joined onto it, without evaluating symlinks in userPath.
func joinUnderRoot(rootDir, userPath string) (cleanRoot, joined string, err error) {
	if rootDir == "" {
		return "", "", errors.New("sandbox rootDir is required and cannot be empty")
	}
	cleanRoot, err = filepath.Abs(filepath.Clean(rootDir))
	if err != nil {
		return "", "", fmt.Errorf("invalid sandbox root dir: %w", err)
	}
	lexicalRoot := cleanRoot

	cleanRootSymlink, err := filepath.EvalSymlinks(cleanRoot)
	if err == nil {
		cleanRoot = cleanRootSymlink
	}

	// Join root with user path directly to preserve relative ".." components
	// so they are neutralized by Clean before symlink evaluation. Trim
	// either root prefix with a separator boundary if the user supplied a
	// full absolute path through the lexical or resolved root.
	userPathClean := filepath.Clean(userPath)
	if userPathClean == cleanRoot || userPathClean == lexicalRoot {
		userPathClean = "."
	} else if after, found := strings.CutPrefix(userPathClean, dirPrefix(cleanRoot)); found {
		userPathClean = after
	} else if after, found := strings.CutPrefix(userPathClean, dirPrefix(lexicalRoot)); found {
		userPathClean = after
	}
	return cleanRoot, filepath.Clean(filepath.Join(cleanRoot, userPathClean)), nil
}

// dirPrefix returns dir with exactly one trailing separator, the prefix every
// path strictly inside dir starts with. The filesystem root already ends in
// one, so appending another would yield "//", which no cleaned path starts
// with.
func dirPrefix(dir string) string {
	if strings.HasSuffix(dir, string(os.PathSeparator)) {
		return dir
	}
	return dir + string(os.PathSeparator)
}
