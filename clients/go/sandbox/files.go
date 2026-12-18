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

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	pathpkg "path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/trace"
)

const maxErrorBodySize = 512            // limits untrusted server content in error chains
const maxMetadataResponseSize = 8 << 20 // 8 MB; bounds small JSON decodes (List, Exists, Health, Metadata)

const upperHex = "0123456789ABCDEF"

// percentEncode encodes a string using percent-encoding for all bytes
// outside the RFC 3986 unreserved set (A-Za-z0-9 - _ . ~).
// All special characters including '/' are encoded.
func percentEncode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0f])
		}
	}
	return b.String()
}

func encodeFilePath(path string) string {
	encoded := percentEncode(path)
	switch encoded {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	default:
		return encoded
	}
}

// resolveCallOpts folds opts into one callOptions value.
func resolveCallOpts(opts []CallOption) callOptions {
	var co callOptions
	for _, o := range opts {
		o(&co)
	}
	return co
}

// applyCallOpts applies per-call options, returning a context with any
// WithTimeout deadline and the configured max retry count (0 = default).
func applyCallOpts(ctx context.Context, opts []CallOption) (context.Context, context.CancelFunc, int) {
	co := resolveCallOpts(opts)
	if co.timeout > 0 {
		ctx, cancel := context.WithTimeout(ctx, co.timeout)
		return ctx, cancel, co.maxAttempts
	}
	return ctx, func() {}, co.maxAttempts
}

// applyCallOptsNoRetry is applyCallOpts for operations that do not retry
// unless the caller opts in with WithMaxAttempts.
func applyCallOptsNoRetry(ctx context.Context, opts []CallOption) (context.Context, context.CancelFunc, int) {
	ctx, cancel, maxAttempts := applyCallOpts(ctx, opts)
	if maxAttempts == 0 {
		maxAttempts = 1
	}
	return ctx, cancel, maxAttempts
}

// Files provides file operations on a sandbox.
type Files struct {
	connector    *connector
	runtime      Runtime
	tracer       trace.Tracer
	svcName      string
	log          logr.Logger
	maxDownload  int64
	maxUpload    int64
	errPrefix    func() string
	trackOp      func() func()
	lifecycleCtx func() context.Context
}

// filesEndpoint returns the sandboxd REST path for path. It percent-encodes
// each segment and leaves "/" separators in place. A leading "/" is encoded
// as "%2F", so "/workspace/a.txt" stays absolute and sandboxd can strip its
// own root. Stripping the slash here would join that path under the root a
// second time. A ".." segment is rejected before cleaning, so "dir/../a.txt"
// is an error instead of a silent rewrite to "a.txt". Cleaning still drops
// "." and empty segments, including a trailing slash. The sandbox root
// ("/", ".", and "") is "v1/files/".
func filesEndpoint(path string) (string, error) {
	if slices.Contains(strings.Split(path, "/"), "..") {
		return "", fmt.Errorf("path %q escapes the sandbox root", path)
	}
	cleaned := pathpkg.Clean(path)
	if cleaned == "." || cleaned == "/" {
		return "v1/files/", nil
	}
	absolute := strings.HasPrefix(cleaned, "/")
	rel := strings.TrimPrefix(cleaned, "/")

	var b strings.Builder
	b.WriteString("v1/files/")
	if absolute {
		b.WriteString("%2F")
	}
	for i, part := range strings.Split(rel, "/") {
		if i > 0 {
			b.WriteByte('/')
		}
		b.WriteString(percentEncode(part))
	}
	return b.String(), nil
}

// nonRootFilesEndpoint is filesEndpoint for an operation that cannot name
// the sandbox root.
func nonRootFilesEndpoint(path string) (string, error) {
	ep, err := filesEndpoint(path)
	if err != nil || ep != "v1/files/" {
		return ep, err
	}
	return "", fmt.Errorf("path %q names the sandbox root", path)
}

// httpErrorFromResponse builds an HTTPError from a non-2xx response. For the
// sandboxd runtime the body is an APIError JSON document; its message is
// surfaced directly when it decodes cleanly.
func (f *Files) httpErrorFromResponse(resp *http.Response, op string) *HTTPError {
	return newHTTPError(resp, op, f.runtime)
}

// newHTTPError builds an HTTPError from a non-2xx response. It is shared by
// every call that talks to sandboxd's REST API.
func newHTTPError(resp *http.Response, op string, runtime Runtime) *HTTPError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodySize))
	if runtime == RuntimeSandboxd {
		var apiErr sandboxdAPIError
		if err := json.Unmarshal(body, &apiErr); err == nil && apiErr.Code != "" {
			return &HTTPError{StatusCode: resp.StatusCode, Body: apiErr.Code + ": " + apiErr.Message, Operation: op}
		}
	}
	return &HTTPError{StatusCode: resp.StatusCode, Body: string(body), Operation: op}
}

// Write uploads content to the sandbox.
//
// With the legacy runtime the path must be a plain filename without
// directory separators (e.g., "script.py", not "dir/script.py"). The
// sandboxd runtime supports relative paths and creates parent directories
// automatically. On sandboxd, WithAppend and WithCreateOnly add to the file or
// fail if it exists.
//
// The entire content is buffered in memory to support retries on transient
// failures. Content exceeding MaxUploadSize (default 256 MB) is rejected
// before any network I/O.
func (f *Files) Write(ctx context.Context, path string, content []byte, opts ...CallOption) error {
	defer f.trackOp()()
	co := resolveCallOpts(opts)
	apply := applyCallOpts
	if co.conditionalWrite() {
		apply = applyCallOptsNoRetry
	}
	ctx, callCancel, maxAttempts := apply(ctx, opts)
	defer callCancel()
	ctx, span := startSpan(withLifecycleSpan(ctx, f.lifecycleCtx()), f.tracer, f.svcName, "write", AttrFilePath.String(path), AttrFileSize.Int(len(content)))
	defer span.End()

	if int64(len(content)) > f.maxUpload {
		err := fmt.Errorf("%s: write(%q): content size %d exceeds MaxUploadSize %d", f.errPrefix(), path, len(content), f.maxUpload)
		recordError(span, err)
		return err
	}

	if err := f.checkWriteOptions(path, co); err != nil {
		recordError(span, err)
		return err
	}

	var method, endpoint, contentType string
	var body *bytes.Reader
	var err error
	if f.runtime == RuntimeSandboxd {
		method, endpoint, contentType, body, err = f.sandboxdWriteReq(path, content, co)
	} else {
		method, endpoint, contentType, body, err = f.legacyWriteReq(path, content)
	}
	if err != nil {
		recordError(span, err)
		return err
	}

	if err := f.sendWriteRequest(ctx, path, method, endpoint, body, contentType, co.writeHeaders(), maxAttempts, span); err != nil {
		return err
	}
	f.log.V(1).Info("write completed", "path", path, "size", len(content))
	return nil
}

// WriteReader uploads content read from content without buffering the entire
// payload in memory. Streaming uploads use a single request attempt because a
// generic io.Reader cannot be replayed safely after a partial request. Passing
// WithMaxAttempts with a value greater than 1 returns an error; it is not
// silently reduced to a single attempt.
//
// With the legacy runtime, path must be a plain filename. The sandboxd runtime
// accepts relative paths and creates parent directories automatically. For an
// unknown-length reader, MaxUploadSize is enforced while the request is being
// streamed; the server may therefore receive a prefix before an oversized
// upload is rejected. Legacy streaming uploads use HTTP chunked transfer
// encoding, so compatible runtimes and proxies must accept streaming request
// bodies without a Content-Length header.
func (f *Files) WriteReader(ctx context.Context, path string, content io.Reader, opts ...CallOption) error {
	defer f.trackOp()()
	co := resolveCallOpts(opts)
	ctx, callCancel, maxAttempts := applyCallOpts(ctx, opts)
	defer callCancel()
	ctx, span := startSpan(withLifecycleSpan(ctx, f.lifecycleCtx()), f.tracer, f.svcName, "write", AttrFilePath.String(path))
	defer span.End()

	if content == nil {
		err := fmt.Errorf("%s: write(%q): content reader must not be nil", f.errPrefix(), path)
		recordError(span, err)
		return err
	}
	if maxAttempts > 1 {
		err := fmt.Errorf("%s: write(%q): streaming uploads do not support retries", f.errPrefix(), path)
		recordError(span, err)
		return err
	}
	if err := f.checkWriteOptions(path, co); err != nil {
		recordError(span, err)
		return err
	}
	// A zero value means "use the operation default" to the connector. A
	// generic reader cannot be replayed safely, so streaming uploads always
	// normalize the default to one attempt.
	if maxAttempts == 0 {
		maxAttempts = 1
	}

	var method, endpoint, contentType string
	var body io.Reader
	var err error
	if f.runtime == RuntimeSandboxd {
		if err := f.validateSandboxdWritePath(path); err != nil {
			recordError(span, err)
			return err
		}
		ep, err := sandboxdWriteEndpoint(path, co)
		if err != nil {
			recordError(span, err)
			return fmt.Errorf("%s: write(%q): %w", f.errPrefix(), path, err)
		}
		method, endpoint, contentType = http.MethodPut, ep, "application/octet-stream"
		body = &uploadLimitReader{reader: content, remaining: f.maxUpload, maxUpload: f.maxUpload}
	} else {
		if err := f.validateLegacyWritePath(path); err != nil {
			recordError(span, err)
			return err
		}
		method, endpoint = http.MethodPost, "upload"
		body, contentType, err = f.legacyStreamingWriteReq(path, content)
		if err != nil {
			recordError(span, err)
			return err
		}
	}

	if err := f.sendWriteRequest(ctx, path, method, endpoint, body, contentType, co.writeHeaders(), maxAttempts, span); err != nil {
		return err
	}
	f.log.V(1).Info("streaming write completed", "path", path)
	return nil
}

func (f *Files) sendWriteRequest(
	ctx context.Context,
	path, method, endpoint string,
	body io.Reader,
	contentType string,
	headers http.Header,
	maxAttempts int,
	span trace.Span,
) error {
	resp, err := f.connector.SendRequestWithHeaders(ctx, method, endpoint, body, contentType, headers, maxAttempts)
	if err != nil {
		recordError(span, err)
		return fmt.Errorf("%s: write(%q) failed: %w", f.errPrefix(), path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retErr := fmt.Errorf("%s: write(%q): %w", f.errPrefix(), path, f.httpErrorFromResponse(resp, "write"))
		recordError(span, retErr)
		return retErr
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes)) }()
	return nil
}

type uploadLimitReader struct {
	reader    io.Reader
	remaining int64
	maxUpload int64
}

func (r *uploadLimitReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining > 0 {
		if int64(len(p)) > r.remaining {
			p = p[:r.remaining]
		}
		n, err := r.reader.Read(p)
		r.remaining -= int64(n)
		return n, err
	}

	var extra [1]byte
	n, err := r.reader.Read(extra[:])
	if n > 0 {
		return 0, fmt.Errorf("content size exceeds MaxUploadSize %d", r.maxUpload)
	}
	return 0, err
}

// sandboxdWriteReq builds the sandboxd PUT request: an idempotent write of the
// raw bytes to /v1/files/{path}. Parent directories are created server-side.
// Relative paths are allowed. A ".." segment is rejected before the path is
// cleaned, so the client does not rewrite it.
func (f *Files) sandboxdWriteReq(path string, content []byte, co callOptions) (method, endpoint, contentType string, body *bytes.Reader, err error) {
	if err := f.validateSandboxdWritePath(path); err != nil {
		return "", "", "", nil, err
	}
	endpoint, err = sandboxdWriteEndpoint(path, co)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("%s: write(%q): %w", f.errPrefix(), path, err)
	}
	return http.MethodPut, endpoint, "application/octet-stream", bytes.NewReader(content), nil
}

func sandboxdWriteEndpoint(path string, co callOptions) (string, error) {
	ep, err := nonRootFilesEndpoint(path)
	if err != nil || !co.appendWrite {
		return ep, err
	}
	return ep + "?append=true", nil
}

// conditionalWrite reports whether the call appends or creates only. Neither
// is safe to repeat after a lost response.
func (co callOptions) conditionalWrite() bool {
	return co.appendWrite || co.createOnly
}

func (co callOptions) writeHeaders() http.Header {
	if !co.createOnly {
		return nil
	}
	return http.Header{"If-None-Match": {"*"}}
}

// checkWriteOptions rejects write options the legacy python-runtime cannot
// honor, rather than silently overwriting the file. It also rejects
// WithAppend together with WithCreateOnly, which sandboxd resolves silently.
func (f *Files) checkWriteOptions(path string, co callOptions) error {
	if f.runtime != RuntimeSandboxd && co.conditionalWrite() {
		return fmt.Errorf("%s: write(%q): %w: the legacy python-runtime ignores WithAppend and WithCreateOnly", f.errPrefix(), path, ErrUnsupportedByRuntime)
	}
	if co.appendWrite && co.createOnly {
		return fmt.Errorf("%s: write(%q): WithAppend and WithCreateOnly cannot be combined", f.errPrefix(), path)
	}
	return nil
}

func (f *Files) validateSandboxdWritePath(path string) error {
	if strings.HasSuffix(path, "/") {
		return fmt.Errorf("%s: write: %q is not a valid file path", f.errPrefix(), path)
	}
	return nil
}

// legacyWriteReq builds the python-runtime multipart upload request. The path
// must be a plain filename (no directory separators); the whole body is
// buffered so the request can be retried.
func (f *Files) legacyWriteReq(path string, content []byte) (method, endpoint, contentType string, body *bytes.Reader, err error) {
	if err := f.validateLegacyWritePath(path); err != nil {
		return "", "", "", nil, err
	}
	base := pathpkg.Base(path)
	var buf bytes.Buffer
	buf.Grow(len(content) + 512)
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("file", base)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("%s: failed to create form file: %w", f.errPrefix(), err)
	}
	if _, err := part.Write(content); err != nil {
		return "", "", "", nil, fmt.Errorf("%s: failed to write content: %w", f.errPrefix(), err)
	}
	if err := writer.Close(); err != nil {
		return "", "", "", nil, fmt.Errorf("%s: failed to close multipart writer: %w", f.errPrefix(), err)
	}
	return http.MethodPost, "upload", writer.FormDataContentType(), bytes.NewReader(buf.Bytes()), nil
}

func (f *Files) legacyStreamingWriteReq(path string, content io.Reader) (body io.Reader, contentType string, err error) {
	var framing bytes.Buffer
	writer := multipart.NewWriter(&framing)
	if _, err := writer.CreateFormFile("file", path); err != nil {
		return nil, "", fmt.Errorf("%s: failed to create form file: %w", f.errPrefix(), err)
	}
	prefix := bytes.Clone(framing.Bytes())
	framing.Reset()
	if err := writer.Close(); err != nil {
		return nil, "", fmt.Errorf("%s: failed to close multipart writer: %w", f.errPrefix(), err)
	}
	suffix := bytes.Clone(framing.Bytes())
	limited := &uploadLimitReader{reader: content, remaining: f.maxUpload, maxUpload: f.maxUpload}
	return io.MultiReader(bytes.NewReader(prefix), limited, bytes.NewReader(suffix)), writer.FormDataContentType(), nil
}

func (f *Files) validateLegacyWritePath(path string) error {
	base := pathpkg.Base(path)
	if base == "." || base == ".." || base == "/" || base != path {
		return fmt.Errorf("%s: write: %q is not a plain filename (resolved to %q); pass only the filename, not a path with directories", f.errPrefix(), path, base)
	}
	return nil
}

// Read downloads a file from the sandbox and returns its complete contents.
// With the sandboxd runtime, reading a directory fails with a 409 HTTPError.
// Reading the sandbox root ("/" or ".") is the exception: it fails locally
// before any request, so the error is not an HTTPError.
func (f *Files) Read(ctx context.Context, path string, opts ...CallOption) ([]byte, error) {
	var destination bytes.Buffer
	if _, err := f.readTo(ctx, path, &destination, opts...); err != nil {
		return nil, err
	}
	if destination.Len() == 0 {
		// Preserve io.ReadAll's existing non-nil result for an empty response.
		return []byte{}, nil
	}
	return destination.Bytes(), nil
}

// ReadTo downloads a file into a caller-owned destination without buffering
// the complete response. It returns the number of bytes written. The destination
// is never closed. If the response exceeds MaxDownloadSize, ReadTo writes at most
// MaxDownloadSize bytes and returns an error. Data written before an error or
// context cancellation remains in the destination.
func (f *Files) ReadTo(ctx context.Context, path string, destination io.Writer, opts ...CallOption) (int64, error) {
	return f.readTo(ctx, path, destination, opts...)
}

func (f *Files) readTo(ctx context.Context, path string, destination io.Writer, opts ...CallOption) (int64, error) {
	defer f.trackOp()()
	ctx, callCancel, maxAttempts := applyCallOpts(ctx, opts)
	defer callCancel()
	ctx, span := startSpan(withLifecycleSpan(ctx, f.lifecycleCtx()), f.tracer, f.svcName, "read", AttrFilePath.String(path))
	defer span.End()

	if path == "" {
		err := fmt.Errorf("%s: read: path must not be empty", f.errPrefix())
		recordError(span, err)
		return 0, err
	}
	if isNilWriter(destination) {
		err := fmt.Errorf("%s: read(%q): destination writer must not be nil", f.errPrefix(), path)
		recordError(span, err)
		return 0, err
	}

	endpoint := "download/" + encodeFilePath(path)
	if f.runtime == RuntimeSandboxd {
		ep, err := nonRootFilesEndpoint(path)
		if err != nil {
			recordError(span, err)
			return 0, fmt.Errorf("%s: read(%q): %w", f.errPrefix(), path, err)
		}
		// Without type=file, sandboxd answers a directory with its JSON listing.
		endpoint = ep + "?type=file"
	}
	resp, err := f.connector.SendRequest(ctx, http.MethodGet, endpoint, nil, "", maxAttempts)
	if err != nil {
		recordError(span, err)
		return 0, fmt.Errorf("%s: read(%q) failed: %w", f.errPrefix(), path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retErr := fmt.Errorf("%s: read(%q): %w", f.errPrefix(), path, f.httpErrorFromResponse(resp, "read"))
		recordError(span, retErr)
		return 0, retErr
	}
	if resp.ContentLength > f.maxDownload {
		err := fmt.Errorf("%s: file size exceeds limit of %d bytes", f.errPrefix(), f.maxDownload)
		recordError(span, err)
		return 0, err
	}

	written, err := io.Copy(destination, io.LimitReader(resp.Body, f.maxDownload))
	if err != nil {
		recordError(span, err)
		return written, fmt.Errorf("%s: failed to read file content: %w", f.errPrefix(), err)
	}
	var extra [1]byte
	extraBytes, extraErr := io.ReadFull(resp.Body, extra[:])
	if extraBytes > 0 {
		err := fmt.Errorf("%s: file size exceeds limit of %d bytes", f.errPrefix(), f.maxDownload)
		recordError(span, err)
		return written, err
	}
	if extraErr != nil && !errors.Is(extraErr, io.EOF) {
		recordError(span, extraErr)
		return written, fmt.Errorf("%s: failed to read file content: %w", f.errPrefix(), extraErr)
	}
	span.SetAttributes(AttrFileSize.Int64(written))
	f.log.V(1).Info("read completed", "path", path, "size", written)
	return written, nil
}

func isNilWriter(writer io.Writer) bool {
	if writer == nil {
		return true
	}

	value := reflect.ValueOf(writer)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

// List returns the contents of a directory in the sandbox. WithRecursive
// includes nested entries, WithMaxDepth limits how deep it goes, and
// WithExclude leaves out entries by name. All three need the sandboxd runtime.
func (f *Files) List(ctx context.Context, path string, opts ...CallOption) ([]FileEntry, error) {
	defer f.trackOp()()
	co := resolveCallOpts(opts)
	ctx, callCancel, maxAttempts := applyCallOpts(ctx, opts)
	defer callCancel()
	ctx, span := startSpan(withLifecycleSpan(ctx, f.lifecycleCtx()), f.tracer, f.svcName, "list", AttrFilePath.String(path))
	defer span.End()

	if path == "" {
		err := fmt.Errorf("%s: list: path must not be empty", f.errPrefix())
		recordError(span, err)
		return nil, err
	}

	endpoint := "list/" + encodeFilePath(path)
	if f.runtime == RuntimeSandboxd {
		ep, err := filesEndpoint(path)
		if err != nil {
			recordError(span, err)
			return nil, fmt.Errorf("%s: list(%q): %w", f.errPrefix(), path, err)
		}
		endpoint = ep
		query := url.Values{}
		if co.recursive {
			query.Set("recursive", "true")
			if co.maxDepth > 0 {
				query.Set("max_depth", strconv.Itoa(co.maxDepth))
			}
		}
		for _, pattern := range co.exclude {
			query.Add("exclude", pattern)
		}
		if len(query) > 0 {
			endpoint += "?" + query.Encode()
		}
	} else if co.recursive {
		err := fmt.Errorf("%s: list(%q): %w: the legacy python-runtime cannot list recursively", f.errPrefix(), path, ErrUnsupportedByRuntime)
		recordError(span, err)
		return nil, err
	} else if len(co.exclude) > 0 {
		err := fmt.Errorf("%s: list(%q): %w: the legacy python-runtime cannot exclude entries", f.errPrefix(), path, ErrUnsupportedByRuntime)
		recordError(span, err)
		return nil, err
	}
	resp, err := f.connector.SendRequest(ctx, http.MethodGet, endpoint, nil, "", maxAttempts)
	if err != nil {
		recordError(span, err)
		return nil, fmt.Errorf("%s: list(%q) failed: %w", f.errPrefix(), path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retErr := fmt.Errorf("%s: list(%q): %w", f.errPrefix(), path, f.httpErrorFromResponse(resp, "list"))
		recordError(span, retErr)
		return nil, retErr
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes)) }()

	var entries []FileEntry
	limited := io.LimitReader(resp.Body, maxMetadataResponseSize)
	if f.runtime == RuntimeSandboxd {
		var listing sandboxdDirectoryListing
		if err := json.NewDecoder(limited).Decode(&listing); err != nil {
			recordError(span, err)
			return nil, fmt.Errorf("%s: failed to decode file listing: %w", f.errPrefix(), err)
		}
		entries = make([]FileEntry, 0, len(listing.Entries))
		for _, e := range listing.Entries {
			if e.Type != FileTypeFile && e.Type != FileTypeDirectory {
				f.log.V(1).Info("skipping entry with unsupported file type", "path", path, "entry", e.Name, "type", e.Type)
				continue
			}
			entries = append(entries, f.fileEntry(path, e))
		}
	} else {
		var legacy []legacyFileEntry
		if err := json.NewDecoder(limited).Decode(&legacy); err != nil {
			recordError(span, err)
			return nil, fmt.Errorf("%s: failed to decode file listing: %w", f.errPrefix(), err)
		}
		entries = make([]FileEntry, 0, len(legacy))
		for _, e := range legacy {
			if e.Type != FileTypeFile && e.Type != FileTypeDirectory {
				f.log.V(1).Info("skipping entry with unsupported file type", "path", path, "entry", e.Name, "type", e.Type)
				continue
			}
			sec, frac := math.Modf(e.ModTime)
			entries = append(entries, FileEntry{Name: e.Name, Size: e.Size, Type: e.Type, ModTime: time.Unix(int64(sec), int64(frac*1e9)).UTC()})
		}
	}
	span.SetAttributes(AttrFileCount.Int(len(entries)))
	f.log.V(1).Info("list completed", "path", path, "entries", len(entries))
	return entries, nil
}

// Exists checks if a file or directory exists at the given path in the sandbox.
func (f *Files) Exists(ctx context.Context, path string, opts ...CallOption) (bool, error) {
	defer f.trackOp()()
	ctx, callCancel, maxAttempts := applyCallOpts(ctx, opts)
	defer callCancel()
	ctx, span := startSpan(withLifecycleSpan(ctx, f.lifecycleCtx()), f.tracer, f.svcName, "exists", AttrFilePath.String(path))
	defer span.End()

	if path == "" {
		err := fmt.Errorf("%s: exists: path must not be empty", f.errPrefix())
		recordError(span, err)
		return false, err
	}

	if f.runtime == RuntimeSandboxd {
		// sandboxd has no dedicated exists endpoint: HEAD on the file path
		// answers existence without transferring the body (200 vs 404).
		endpoint, err := filesEndpoint(path)
		if err != nil {
			recordError(span, err)
			return false, fmt.Errorf("%s: exists(%q): %w", f.errPrefix(), path, err)
		}
		resp, err := f.connector.SendRequest(ctx, http.MethodHead, endpoint, nil, "", maxAttempts)
		if err != nil {
			recordError(span, err)
			return false, fmt.Errorf("%s: exists(%q) failed: %w", f.errPrefix(), path, err)
		}
		defer resp.Body.Close()
		defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes)) }()

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			span.SetAttributes(AttrFileExists.Bool(true))
			f.log.V(1).Info("exists completed", "path", path, "exists", true)
			return true, nil
		case resp.StatusCode == http.StatusNotFound:
			span.SetAttributes(AttrFileExists.Bool(false))
			f.log.V(1).Info("exists completed", "path", path, "exists", false)
			return false, nil
		default:
			retErr := fmt.Errorf("%s: exists(%q): %w", f.errPrefix(), path, f.httpErrorFromResponse(resp, "exists"))
			recordError(span, retErr)
			return false, retErr
		}
	}

	encoded := encodeFilePath(path)
	resp, err := f.connector.SendRequest(ctx, http.MethodGet, "exists/"+encoded, nil, "", maxAttempts)
	if err != nil {
		recordError(span, err)
		return false, fmt.Errorf("%s: exists(%q) failed: %w", f.errPrefix(), path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodySize))
		retErr := fmt.Errorf("%s: exists(%q): %w", f.errPrefix(), path, &HTTPError{StatusCode: resp.StatusCode, Body: string(body), Operation: "exists"})
		recordError(span, retErr)
		return false, retErr
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes)) }()

	var result struct {
		Exists bool `json:"exists"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetadataResponseSize)).Decode(&result); err != nil {
		recordError(span, err)
		return false, fmt.Errorf("%s: failed to decode exists response: %w", f.errPrefix(), err)
	}
	span.SetAttributes(AttrFileExists.Bool(result.Exists))
	f.log.V(1).Info("exists completed", "path", path, "exists", result.Exists)
	return result.Exists, nil
}

// Stat returns the type, size, mode, and modification time of the file or
// directory at path. "/" names the sandbox root. A missing path fails with a
// 404 HTTPError.
//
// Only supported by the sandboxd runtime.
func (f *Files) Stat(ctx context.Context, path string, opts ...CallOption) (*FileEntry, error) {
	var entry *FileEntry
	err := f.sandboxdFileOp(ctx, sandboxdOp{
		name: "stat", method: http.MethodGet, path: path,
		query: url.Values{"stat": {"true"}}, retry: true, allowRoot: true,
		decode: func(r io.Reader) error {
			var e sandboxdFileEntry
			if err := json.NewDecoder(r).Decode(&e); err != nil {
				return err
			}
			if e.Type != FileTypeFile && e.Type != FileTypeDirectory {
				return fmt.Errorf("unsupported file type %q", e.Type)
			}
			fe := f.fileEntry(path, e)
			entry = &fe
			return nil
		},
	}, opts)
	if err != nil {
		return nil, err
	}
	return entry, nil
}

// fileEntry converts a sandboxd entry. It uses the zero time when
// modified_at does not parse.
func (f *Files) fileEntry(path string, e sandboxdFileEntry) FileEntry {
	// RFC3339Nano so fractional-second timestamps are preserved
	// (it also parses whole-second RFC3339 values).
	modTime, err := time.Parse(time.RFC3339Nano, e.ModifiedAt)
	if err != nil {
		f.log.V(1).Info("entry has unparseable modified_at; using zero time", "path", path, "entry", e.Name, "modified_at", e.ModifiedAt)
	}
	return FileEntry{Name: e.Name, Size: e.Size, Type: e.Type, ModTime: modTime, Mode: e.Mode}
}

// Delete removes a file or directory in the sandbox. When recursive is
// true, directories are removed with their contents (rm -rf semantics);
// otherwise deleting a non-empty directory fails with a 409 HTTPError.
//
// Only supported by the sandboxd runtime: the legacy python-runtime has no
// delete endpoint, and calls return ErrUnsupportedByRuntime.
func (f *Files) Delete(ctx context.Context, path string, recursive bool, opts ...CallOption) error {
	query := url.Values{}
	if recursive {
		query.Set("recursive", "true")
	}
	return f.sandboxdFileOp(ctx, sandboxdOp{name: "delete", method: http.MethodDelete, path: path, query: query, retry: true}, opts)
}

// Mkdir creates a directory in the sandbox. It succeeds when the directory
// already exists, so it retries like Delete. When parents is false, a missing
// parent directory fails with a 404 HTTPError.
//
// Only supported by the sandboxd runtime.
func (f *Files) Mkdir(ctx context.Context, path string, parents bool, opts ...CallOption) error {
	query := url.Values{"type": {"directory"}}
	if parents {
		query.Set("parents", "true")
	}
	return f.sandboxdFileOp(ctx, sandboxdOp{name: "mkdir", method: http.MethodPut, path: path, query: query, retry: true}, opts)
}

// Move renames the file or directory at source to destination, creating
// missing parent directories of destination. An existing destination fails
// with a 409 HTTPError unless overwrite is true, which replaces a file but
// never a directory.
//
// Move does not retry unless WithMaxAttempts is set, because a repeat after a
// lost response fails with 404. Only supported by the sandboxd runtime.
func (f *Files) Move(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption) error {
	return f.transfer(ctx, "move", source, destination, overwrite, opts)
}

// Copy copies the file or directory at source to destination, with the same
// destination rules, retry behavior, and runtime support as Move.
func (f *Files) Copy(ctx context.Context, source, destination string, overwrite bool, opts ...CallOption) error {
	return f.transfer(ctx, "copy", source, destination, overwrite, opts)
}

func (f *Files) transfer(ctx context.Context, action, source, destination string, overwrite bool, opts []CallOption) error {
	if destination == "" {
		return fmt.Errorf("%s: %s: destination must not be empty", f.errPrefix(), action)
	}
	query := url.Values{"destination": {destination}}
	if overwrite {
		query.Set("overwrite", "true")
	}
	// The encoded path never contains a literal colon, so sandboxd can split
	// the action off at the last one.
	return f.sandboxdFileOp(ctx, sandboxdOp{name: action, method: http.MethodPost, path: source, suffix: ":" + action, query: query}, opts)
}

// Extract unpacks a tar archive, optionally gzipped, into the directory at
// path, creating it when missing. "/" names the sandbox root. The archive is
// streamed once. Extract does not retry, and WithMaxAttempts above 1 is an
// error, because a reader cannot be replayed. The unpack is not atomic, so a
// failure leaves the entries written so far. The archive size is capped by
// MaxUploadSize.
//
// Only supported by the sandboxd runtime.
func (f *Files) Extract(ctx context.Context, path string, archive io.Reader, opts ...CallOption) error {
	if archive == nil {
		return fmt.Errorf("%s: extract(%q): archive reader must not be nil", f.errPrefix(), path)
	}
	if resolveCallOpts(opts).maxAttempts > 1 {
		return fmt.Errorf("%s: extract(%q): streaming uploads do not support retries", f.errPrefix(), path)
	}
	body := &uploadLimitReader{reader: archive, remaining: f.maxUpload, maxUpload: f.maxUpload}
	return f.sandboxdFileOp(ctx, sandboxdOp{
		name: "extract", method: http.MethodPut, path: path,
		query: url.Values{"extract": {"tar"}}, body: body, allowRoot: true,
	}, opts)
}

// sandboxdOp describes a request to sandboxd. The response body is ignored
// unless decode is set.
type sandboxdOp struct {
	name, method, path string
	// suffix is appended to the path's endpoint, before the query.
	suffix string
	query  url.Values
	body   io.Reader
	// retry lets the call retry by default. Otherwise it sends the request
	// once unless the caller sets WithMaxAttempts.
	retry bool
	// allowRoot permits a path that names the sandbox root.
	allowRoot bool
	// decode reads a 2xx response body, capped at maxMetadataResponseSize.
	decode func(io.Reader) error
}

// sandboxdFileOp sends op and fails with ErrUnsupportedByRuntime on the
// legacy python-runtime.
func (f *Files) sandboxdFileOp(ctx context.Context, op sandboxdOp, opts []CallOption) error {
	defer f.trackOp()()
	name, path := op.name, op.path
	apply := applyCallOptsNoRetry
	if op.retry {
		apply = applyCallOpts
	}
	ctx, callCancel, maxAttempts := apply(ctx, opts)
	defer callCancel()
	ctx, span := startSpan(withLifecycleSpan(ctx, f.lifecycleCtx()), f.tracer, f.svcName, name, AttrFilePath.String(path))
	defer span.End()

	if f.runtime != RuntimeSandboxd {
		err := fmt.Errorf("%s: %s(%q): %w: the legacy python-runtime has no %s endpoint", f.errPrefix(), name, path, ErrUnsupportedByRuntime, name)
		recordError(span, err)
		return err
	}
	if path == "" {
		err := fmt.Errorf("%s: %s: path must not be empty", f.errPrefix(), name)
		recordError(span, err)
		return err
	}

	endpointFor := nonRootFilesEndpoint
	if op.allowRoot {
		endpointFor = filesEndpoint
	}
	endpoint, err := endpointFor(path)
	if err != nil {
		recordError(span, err)
		return fmt.Errorf("%s: %s(%q): %w", f.errPrefix(), name, path, err)
	}
	endpoint += op.suffix
	if len(op.query) > 0 {
		endpoint += "?" + op.query.Encode()
	}
	contentType := ""
	if op.body != nil {
		contentType = "application/octet-stream"
	}
	resp, err := f.connector.SendRequest(ctx, op.method, endpoint, op.body, contentType, maxAttempts)
	if err != nil {
		recordError(span, err)
		return fmt.Errorf("%s: %s(%q) failed: %w", f.errPrefix(), name, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retErr := fmt.Errorf("%s: %s(%q): %w", f.errPrefix(), name, path, f.httpErrorFromResponse(resp, name))
		recordError(span, retErr)
		return retErr
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes)) }()
	if op.decode != nil {
		if err := op.decode(io.LimitReader(resp.Body, maxMetadataResponseSize)); err != nil {
			recordError(span, err)
			return fmt.Errorf("%s: %s(%q): failed to decode response: %w", f.errPrefix(), name, path, err)
		}
	}
	f.log.V(1).Info(name+" completed", "path", path)
	return nil
}
