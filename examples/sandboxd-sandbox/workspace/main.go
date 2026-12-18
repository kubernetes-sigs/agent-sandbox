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

// Command workspace initializes a warm sandboxd workspace and verifies that
// the files survive replacement of the Pod without another upload.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

func main() {
	namespace := flag.String("namespace", "workspace-demo", "Namespace containing the pool.")
	pool := flag.String("warmpool", "sandboxd-workspace", "Pool created by workspace.yaml.")
	profile := flag.String("profile", "", "Non-secret AGENT_PROFILE value for the process.")
	config := flag.String("config", "", "Local JSON object (up to 64 KiB).")
	asset := flag.String("asset", "", "Local asset (up to 1 MiB).")
	recreate := flag.Bool("verify-recreation", false, "Suspend and resume the Sandbox, then verify the original files.")
	flag.Parse()

	data, err := loadInputs(*profile, *config, *asset)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *namespace, *pool, data, *recreate); err != nil {
		log.Fatal(err)
	}
}

type inputs struct {
	profile       string
	config, asset []byte
}

var validProfile = regexp.MustCompile("^[a-zA-Z0-9_-]{1,64}$")

func loadInputs(profile, configPath, assetPath string) (inputs, error) {
	if !validProfile.MatchString(profile) || profile == "unassigned" {
		return inputs{}, errors.New("profile must use 1 to 64 ASCII letters, digits, underscores or hyphens and cannot be unassigned")
	}
	config, err := readFile(configPath, 64<<10)
	if err != nil {
		return inputs{}, fmt.Errorf("read config: %w", err)
	}
	if !json.Valid(config) || bytes.TrimSpace(config)[0] != '{' {
		return inputs{}, errors.New("config must contain a JSON object")
	}
	asset, err := readFile(assetPath, 1<<20)
	if err != nil {
		return inputs{}, fmt.Errorf("read asset: %w", err)
	}
	return inputs{profile: profile, config: config, asset: asset}, nil
}

func readFile(path string, limit int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return b, nil
}

func run(parent context.Context, namespace, pool string, data inputs, recreate bool) (retErr error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	k, err := sandbox.NewK8sHelper(nil, logr.Discard())
	if err != nil {
		return fmt.Errorf("load Kubernetes clients: %w", err)
	}
	client, err := sandbox.NewClient(ctx, sandbox.Options{
		Runtime:            sandbox.RuntimeSandboxd,
		K8sHelper:          k,
		Quiet:              true,
		ShutdownAfter:      10 * time.Minute,
		WaitForTermination: true,
		CleanupTimeout:     time.Minute,
	})
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}

	start := time.Now()
	sb, err := client.CreateSandbox(ctx, pool, namespace)
	if err != nil {
		return fmt.Errorf("claim sandbox: %w", err)
	}
	connected := time.Since(start)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if err := sb.Close(cleanup); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("clean up claim: %w", err))
		}
	}()

	before, err := inspect(ctx, k, namespace, sb)
	if err != nil {
		return err
	}
	if err := data.seed(ctx, sb); err != nil {
		return err
	}
	if err := data.verify(ctx, sb); err != nil {
		return err
	}
	fmt.Printf("warm workspace verified: claim=%s sandbox=%s podUID=%s pvcUID=%s connected=%s usable=%s\n",
		sb.ClaimName(), sb.SandboxName(), before.pod, before.pvc, connected, time.Since(start))
	if !recreate {
		return nil
	}

	start = time.Now()
	if err := sb.Suspend(ctx); err != nil {
		return fmt.Errorf("suspend: %w", err)
	}
	if err := sb.Resume(ctx); err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	after, err := inspect(ctx, k, namespace, sb)
	if err != nil {
		return err
	}
	if !before.recreatedAs(after) {
		return errors.New("expected a new Pod with the original Sandbox and volume")
	}
	if err := data.verify(ctx, sb); err != nil {
		return fmt.Errorf("verify restored workspace: %w", err)
	}
	fmt.Printf("restored workspace verified: podUID=%s pvcUID=%s elapsed=%s\n", after.pod, after.pvc, time.Since(start))
	return nil
}

type runtimeClient interface {
	Write(context.Context, string, []byte, ...sandbox.CallOption) error
	Run(context.Context, string, ...sandbox.CallOption) (*sandbox.ExecutionResult, error)
}

func (in inputs) seed(ctx context.Context, sb runtimeClient) error {
	// Never retry a partial upload into a workspace with unknown contents.
	for _, file := range []struct {
		name string
		data []byte
	}{{"config.json", in.config}, {"asset.bin", in.asset}} {
		if err := sb.Write(ctx, file.name, file.data, sandbox.WithCreateOnly()); err != nil {
			// The server response can contain workspace data.
			if response, ok := errors.AsType[*sandbox.HTTPError](err); ok {
				if response.StatusCode == http.StatusPreconditionFailed {
					return fmt.Errorf("refusing to overwrite %s", file.name)
				}
				return fmt.Errorf("create %s: HTTP %d", file.name, response.StatusCode)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("failed to create %s through sandboxd", file.name)
		}
	}
	return nil
}

func (in inputs) verify(ctx context.Context, sb runtimeClient) error {
	// The profile applies only to this process. Keep user input out of the shell program.
	const command = "printf '%s\\n' \"$AGENT_PROFILE\" && sha256sum config.json asset.bin"
	result, err := sb.Run(ctx, command, sandbox.WithEnv(map[string]string{"AGENT_PROFILE": in.profile}))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("could not run workspace verification")
	}
	want := fmt.Sprintf("%s\n%x  config.json\n%x  asset.bin\n", in.profile, sha256.Sum256(in.config), sha256.Sum256(in.asset))
	if result.ExitCode != 0 || result.Stdout != want {
		return errors.New("workspace files or process profile did not match")
	}
	return nil
}

type identity struct {
	claim, sandbox, pod, pvc types.UID
	volume                   string
}

func (before identity) recreatedAs(after identity) bool {
	return before.claim == after.claim && before.sandbox == after.sandbox && before.pod != after.pod &&
		before.pvc == after.pvc && before.volume == after.volume
}

// Claim creation can fall back to a cold start. Check the actual binding
// before sending either file to the runtime.
func inspect(ctx context.Context, k *sandbox.K8sHelper, ns string, sb *sandbox.Sandbox) (identity, error) {
	claim, err := k.ExtensionsClient.SandboxClaims(ns).Get(ctx, sb.ClaimName(), metav1.GetOptions{})
	if err != nil {
		return identity{}, fmt.Errorf("get claim: %w", err)
	}
	box, err := k.AgentsClient.Sandboxes(ns).Get(ctx, sb.SandboxName(), metav1.GetOptions{})
	if err != nil {
		return identity{}, fmt.Errorf("get sandbox: %w", err)
	}
	if box.Labels[api.SandboxLaunchTypeLabel] != api.SandboxLaunchTypeWarm {
		return identity{}, errors.New("cold start detected, wait for a ready pool member before retrying")
	}
	if !ownedBy(box, claim) {
		return identity{}, errors.New("sandbox is not owned by a live claim")
	}
	pod, err := k.CoreClient.Pods(ns).Get(ctx, sb.PodName(), metav1.GetOptions{})
	if err != nil {
		return identity{}, fmt.Errorf("get pod: %w", err)
	}
	if !ownedBy(pod, box) {
		return identity{}, errors.New("expected a live Pod owned by the Sandbox")
	}
	name, err := workspaceClaim(pod)
	if err != nil {
		return identity{}, err
	}
	pvc, err := k.CoreClient.PersistentVolumeClaims(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return identity{}, fmt.Errorf("get workspace PVC: %w", err)
	}
	if !ownedBy(pvc, box) || pvc.Status.Phase != corev1.ClaimBound || pvc.Spec.VolumeName == "" {
		return identity{}, errors.New("expected a bound workspace PVC owned by the Sandbox")
	}
	return identity{claim: claim.UID, sandbox: box.UID, pod: pod.UID, pvc: pvc.UID, volume: pvc.Spec.VolumeName}, nil
}

func ownedBy(child, owner metav1.Object) bool {
	return child.GetDeletionTimestamp() == nil && owner.GetDeletionTimestamp() == nil &&
		child.GetUID() != "" && owner.GetUID() != "" && metav1.IsControlledBy(child, owner)
}

func workspaceClaim(pod *corev1.Pod) (string, error) {
	for _, c := range pod.Spec.Containers {
		if c.Name != "sandboxd" {
			continue
		}
		for _, m := range c.VolumeMounts {
			if m.Name == "workspace" && m.MountPath == "/workspace" && !m.ReadOnly && m.SubPath == "" && m.SubPathExpr == "" {
				return writablePVC(pod.Spec.Volumes, m.Name)
			}
		}
	}
	return "", errors.New("sandboxd requires a writable volume mounted at /workspace")
}

func writablePVC(volumes []corev1.Volume, name string) (string, error) {
	for _, v := range volumes {
		pvc := v.PersistentVolumeClaim
		if v.Name == name && pvc != nil && !pvc.ReadOnly && pvc.ClaimName != "" {
			return pvc.ClaimName, nil
		}
	}
	return "", errors.New("workspace must use a writable PVC")
}
