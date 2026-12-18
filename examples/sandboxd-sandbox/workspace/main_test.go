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
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

func TestLoadInputs(t *testing.T) {
	dir := t.TempDir()
	config, asset := filepath.Join(dir, "settings"), filepath.Join(dir, "data")
	write := func(name string, data []byte) { t.Helper(); require.NoError(t, os.WriteFile(name, data, 0600)) }
	write(config, []byte("  {}\n"))
	write(asset, bytes.Repeat([]byte{0xff}, 1<<20))
	in, err := loadInputs("test_1", config, asset)
	require.NoError(t, err)
	require.Len(t, in.asset, 1<<20)
	for _, bad := range []string{"", "unassigned", "a/b", "$HOME", strings.Repeat("a", 65)} {
		_, err := loadInputs(bad, config, asset)
		require.Error(t, err)
	}
	for _, bad := range []string{"", "null", "[]", "{", strings.Repeat(" ", 64<<10) + "{}"} {
		write(config, []byte(bad))
		_, err := loadInputs("ok", config, asset)
		require.Error(t, err)
	}
	write(config, []byte("{}"))
	write(asset, make([]byte, (1<<20)+1))
	_, err = loadInputs("ok", config, asset)
	require.Error(t, err)
	_, err = loadInputs("ok", config, dir)
	require.Error(t, err)
}

type fakeRuntime struct {
	writes   []string
	conflict string
	result   sandbox.ExecutionResult
}

func (f *fakeRuntime) Write(_ context.Context, name string, _ []byte, _ ...sandbox.CallOption) error {
	f.writes = append(f.writes, name)
	if name == f.conflict {
		return &sandbox.HTTPError{StatusCode: http.StatusPreconditionFailed, Body: "private"}
	}
	return nil
}
func (f *fakeRuntime) Run(context.Context, string, ...sandbox.CallOption) (*sandbox.ExecutionResult, error) {
	return &f.result, nil
}

func TestSeedStopsAtConflict(t *testing.T) {
	for _, name := range []string{"config.json", "asset.bin"} {
		f := &fakeRuntime{conflict: name}
		err := (inputs{}).seed(t.Context(), f)
		require.EqualError(t, err, "refusing to overwrite "+name)
		require.Equal(t, name, f.writes[len(f.writes)-1])
	}
}

func TestVerifyDoesNotReseed(t *testing.T) {
	in := inputs{profile: "example", config: []byte("{}"), asset: []byte{0, 1}}
	f := &fakeRuntime{}
	require.NoError(t, in.seed(t.Context(), f))
	f.result.Stdout = fmt.Sprintf("example\n%x  config.json\n%x  asset.bin\n", sha256.Sum256(in.config), sha256.Sum256(in.asset))
	require.NoError(t, in.verify(t.Context(), f))
	f.result.ExitCode = 1
	require.Error(t, in.verify(t.Context(), f))
	f.result.ExitCode = 0
	f.result.Stdout = strings.Replace(f.result.Stdout, "example", "private", 1)
	err := in.verify(t.Context(), f)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private")
	f.result.Stdout = strings.Replace(f.result.Stdout, "private", "example", 1)
	in.asset[0] = 3
	require.Error(t, in.verify(t.Context(), f))
	require.Equal(t, []string{"config.json", "asset.bin"}, f.writes)
}

func TestWorkspaceClaim(t *testing.T) {
	mount := corev1.VolumeMount{Name: "workspace", MountPath: "/workspace"}
	source := &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "private"}
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "sandboxd", VolumeMounts: []corev1.VolumeMount{mount}}},
		Volumes:    []corev1.Volume{{Name: "workspace", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: source}}},
	}}
	name, err := workspaceClaim(pod)
	require.NoError(t, err)
	require.Equal(t, "private", name)
	for _, change := range []func(*corev1.Pod){
		func(p *corev1.Pod) { p.Spec.Containers[0].VolumeMounts[0].SubPath = "user" },
		func(p *corev1.Pod) { p.Spec.Containers[0].VolumeMounts[0].ReadOnly = true },
		func(p *corev1.Pod) { p.Spec.Containers[0].VolumeMounts[0].MountPath = "/other" },
		func(p *corev1.Pod) { p.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly = true },
		func(p *corev1.Pod) {
			p.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
		},
	} {
		changed := pod.DeepCopy()
		change(changed)
		_, err := workspaceClaim(changed)
		require.Error(t, err)
	}
}

func TestRecreatedAs(t *testing.T) {
	before := identity{claim: "claim", sandbox: "box", pod: "pod", pvc: "pvc", volume: "vol"}
	require.False(t, before.recreatedAs(before))
	after := before
	after.pod = "new"
	require.True(t, before.recreatedAs(after))
	changed := after
	changed.pvc = "another"
	require.False(t, before.recreatedAs(changed))
	changed = after
	changed.volume = "another"
	require.False(t, before.recreatedAs(changed))
	changed = after
	changed.sandbox = "another"
	require.False(t, before.recreatedAs(changed))
	changed = after
	changed.claim = "another"
	require.False(t, before.recreatedAs(changed))
}

func TestOwnedBy(t *testing.T) {
	owner := &metav1.ObjectMeta{UID: "box"}
	child := &metav1.ObjectMeta{UID: "pod", OwnerReferences: []metav1.OwnerReference{{UID: "box", Controller: new(true)}}}
	require.True(t, ownedBy(child, owner))
	owner.UID = "replacement"
	require.False(t, ownedBy(child, owner))
	owner.UID = "box"
	now := metav1.Now()
	child.DeletionTimestamp = &now
	require.False(t, ownedBy(child, owner))
	child.DeletionTimestamp = nil
	owner.DeletionTimestamp = &now
	require.False(t, ownedBy(child, owner))
}
