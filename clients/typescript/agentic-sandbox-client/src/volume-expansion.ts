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

import type { V1PersistentVolumeClaim } from "@kubernetes/client-node";
import { SANDBOX_API_GROUP } from "./constants.js";
import { SandboxError, SandboxMetadataError } from "./exceptions.js";
import type { VolumeExpansionResult } from "./types.js";

const DECIMAL_EXPONENTS = new Map([
  ["", 0n],
  ["n", -9n],
  ["u", -6n],
  ["m", -3n],
  ["k", 3n],
  ["M", 6n],
  ["G", 9n],
  ["T", 12n],
  ["P", 15n],
  ["E", 18n],
]);
const BINARY_EXPONENTS = new Map([
  ["Ki", 10n],
  ["Mi", 20n],
  ["Gi", 30n],
  ["Ti", 40n],
  ["Pi", 50n],
  ["Ei", 60n],
]);
const STORAGE_QUANTITY =
  /^\+?(\d+(?:\.\d*)?|\.\d+)([eE][+-]?\d+|[KMGTPE]i|[numkMGTPE])?$/;

/** Nanounits represented as coefficient * 10^scale without expanding large exponents. */
interface StorageQuantity {
  coefficient: bigint;
  scale: bigint;
}

const MAX_BINARY: StorageQuantity = {
  coefficient: (1n << 63n) - 1n,
  scale: 9n,
};

/** Kubernetes quantities round away from zero to the nearest nanounit. */
export function parseStorageQuantity(value: string): StorageQuantity {
  const match = typeof value === "string" ? STORAGE_QUANTITY.exec(value) : null;
  if (!match || match[0] !== value) {
    throw new SandboxError(`Invalid Kubernetes storage quantity '${value}'.`);
  }
  const [, number, suffix = ""] = match;
  const [whole, fraction = ""] = number.split(".");
  let coefficient = BigInt(whole + fraction);
  let scale = 9n - BigInt(fraction.length);
  const binaryExponent = BINARY_EXPONENTS.get(suffix);
  if (binaryExponent !== undefined) {
    coefficient <<= binaryExponent;
  } else {
    const exponent = DECIMAL_EXPONENTS.get(suffix) ?? BigInt(suffix.slice(1));
    if (exponent < -2147483648n || exponent > 2147483647n) {
      throw new SandboxError(
        `Kubernetes storage quantity exponent is out of range in '${value}'.`,
      );
    }
    scale += exponent;
  }
  if (coefficient === 0n) return { coefficient, scale: 0n };
  if (scale < 0n) {
    if (-scale >= BigInt(coefficient.toString().length)) {
      coefficient = 1n;
    } else {
      const divisor = 10n ** -scale;
      coefficient = (coefficient + divisor - 1n) / divisor;
    }
    scale = 0n;
  }
  const quantity = { coefficient, scale };
  return binaryExponent !== undefined &&
    compareStorageQuantities(quantity, MAX_BINARY) > 0
    ? MAX_BINARY
    : quantity;
}

export function compareStorageQuantities(
  left: StorageQuantity,
  right: StorageQuantity,
): number {
  if (left.coefficient === 0n || right.coefficient === 0n) {
    return compareIntegers(left.coefficient, right.coefficient);
  }
  const leftDigits = BigInt(left.coefficient.toString().length) + left.scale;
  const rightDigits = BigInt(right.coefficient.toString().length) + right.scale;
  if (leftDigits !== rightDigits)
    return compareIntegers(leftDigits, rightDigits);

  // With equal magnitudes, the scale difference is at most the difference
  // between the input significand lengths, even for a large exponent.
  const common = left.scale < right.scale ? left.scale : right.scale;
  return compareIntegers(
    left.coefficient * 10n ** (left.scale - common),
    right.coefficient * 10n ** (right.scale - common),
  );
}

function compareIntegers(left: bigint, right: bigint): number {
  return left === right ? 0 : left < right ? -1 : 1;
}

export function validateExpansionClaim(
  pvc: V1PersistentVolumeClaim,
  name: string,
  sandboxUid: string,
  previousPvcUid: string | undefined,
): string {
  const owner = pvc.metadata?.ownerReferences?.find((ref) => ref.controller);
  const [ownerGroup, ownerVersion] = owner?.apiVersion?.split("/") ?? [];
  if (
    !owner ||
    owner.uid !== sandboxUid ||
    owner.kind !== "Sandbox" ||
    ownerGroup !== SANDBOX_API_GROUP ||
    !ownerVersion
  ) {
    throw new SandboxError(`PVC '${name}' is not controlled by the Sandbox.`);
  }
  if (pvc.metadata?.deletionTimestamp) {
    throw new SandboxError(`PVC '${name}' is terminating.`);
  }
  const uid = pvc.metadata?.uid;
  if (!uid || (previousPvcUid && uid !== previousPvcUid)) {
    throw new SandboxMetadataError(
      `PVC '${name}' identity changed or could not be verified.`,
    );
  }
  return uid;
}

const RESIZE_CONDITIONS = new Set([
  "Resizing",
  "FileSystemResizePending",
  "ControllerResizeError",
  "NodeResizeError",
]);

export function volumeExpansionResult(
  pvc: V1PersistentVolumeClaim,
): VolumeExpansionResult {
  const requestedCapacity = pvc.spec?.resources?.requests?.storage ?? "0";
  const observedCapacity = pvc.status?.capacity?.storage ?? undefined;
  const resizeStatus =
    pvc.status?.allocatedResourceStatuses?.storage || undefined;
  const conditions = pvc.status?.conditions ?? [];
  return {
    requestedCapacity,
    observedCapacity,
    resizeStatus,
    conditions,
    isComplete:
      observedCapacity !== undefined &&
      compareStorageQuantities(
        parseStorageQuantity(observedCapacity),
        parseStorageQuantity(requestedCapacity),
      ) >= 0 &&
      resizeStatus === undefined &&
      !conditions.some(
        (condition) =>
          condition.status === "True" && RESIZE_CONDITIONS.has(condition.type),
      ),
  };
}
