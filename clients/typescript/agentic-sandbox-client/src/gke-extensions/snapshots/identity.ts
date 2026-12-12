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

import type * as k8s from "@kubernetes/client-node";
import {
  POD_NAME_ANNOTATION,
  SANDBOX_API_GROUP,
  SANDBOX_API_VERSION,
  SANDBOX_NAME_HASH_LABEL,
  SANDBOX_PLURAL_NAME,
} from "../../constants.js";
import { SandboxError } from "../../exceptions.js";

async function readSandbox(
  api: k8s.CustomObjectsApi,
  namespace: string,
  sandboxName: string,
): Promise<Record<string, unknown>> {
  try {
    return (await api.getNamespacedCustomObject({
      group: SANDBOX_API_GROUP,
      version: SANDBOX_API_VERSION,
      namespace,
      plural: SANDBOX_PLURAL_NAME,
      name: sandboxName,
    })) as Record<string, unknown>;
  } catch (err) {
    throw new SandboxError(`Failed to read Sandbox '${sandboxName}'.`, {
      cause: err,
    });
  }
}

/**
 * Reads the Sandbox CR for the pod name the controller will recreate. The
 * handle's cached pod name is cleared while suspended, so snapshot operations
 * resolve it live.
 */
export async function resolvePodName(
  api: k8s.CustomObjectsApi,
  namespace: string,
  sandboxName: string,
): Promise<string> {
  const sb = await readSandbox(api, namespace, sandboxName);
  const metadata = (sb.metadata as Record<string, unknown>) ?? {};
  const annotations = (metadata.annotations as Record<string, string>) ?? {};
  return annotations[POD_NAME_ANNOTATION] || sandboxName;
}

/**
 * Parses the controller-written status.selector for the sandbox name hash,
 * which groups a sandbox's snapshots across pod recreations.
 */
export async function resolveNameHash(
  api: k8s.CustomObjectsApi,
  namespace: string,
  sandboxName: string,
): Promise<string> {
  const sb = await readSandbox(api, namespace, sandboxName);
  const status = (sb.status as Record<string, unknown>) ?? {};
  const selector = typeof status.selector === "string" ? status.selector : "";
  for (const req of selector.split(",")) {
    const eq = req.indexOf("=");
    if (eq < 0) continue;
    if (req.slice(0, eq).trim() === SANDBOX_NAME_HASH_LABEL) {
      const value = req.slice(eq + 1).trim();
      if (value) return value;
    }
  }
  throw new SandboxError(
    `Sandbox '${sandboxName}' has no ${SANDBOX_NAME_HASH_LABEL} in status.selector.`,
  );
}
