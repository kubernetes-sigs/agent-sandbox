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

	// Resolve symlinks. When the path or a symlink target does not exist yet,
	// walk component by component so dangling symlinks are still followed and
	// confined instead of treated as ordinary missing entries.
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		if os.IsNotExist(err) {
			resolved, err = evalSymlinksAllowMissing(joined)
			if err != nil {
				return "", fmt.Errorf("failed to evaluate symlinks: %w", err)
			}
		} else {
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

// maxSymlinkHops matches POSIX SYMLOOP_MAX / Linux MAXSYMLINKS to bound
// dangling symlink chains and break self-referencing cycles (e.g. a -> a/x).
const maxSymlinkHops = 40

// evalSymlinksAllowMissing resolves symlinks in absPath component by component,
// expanding symlinks even when their targets do not exist on disk.
func evalSymlinksAllowMissing(absPath string) (string, error) {
	vol := filepath.VolumeName(absPath)
	resolved := vol + string(os.PathSeparator)
	rest := strings.TrimPrefix(absPath[len(vol):], string(os.PathSeparator))

	var parts []string
	if rest != "" {
		parts = strings.Split(rest, string(os.PathSeparator))
	}

	hops := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]

		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, part)
		fi, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				resolved = next
				continue
			}
			return "", err
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", syscall.ELOOP
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			var targetParts []string
			if filepath.IsAbs(target) {
				tVol := filepath.VolumeName(target)
				resolved = tVol + string(os.PathSeparator)
				trimmed := strings.TrimPrefix(target[len(tVol):], string(os.PathSeparator))
				if trimmed != "" {
					targetParts = strings.Split(trimmed, string(os.PathSeparator))
				}
			} else {
				targetParts = strings.Split(target, string(os.PathSeparator))
			}
			parts = append(targetParts, parts...)
			continue
		}

		if !fi.IsDir() && len(parts) > 0 {
			return "", syscall.ENOTDIR
		}
		resolved = next
	}

	return resolved, nil
}
