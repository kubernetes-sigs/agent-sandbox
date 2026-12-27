#!/bin/sh
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Exits 0 only if the egress rules of this pod are in effect right now.
#
#   ALLOW_TCP  host:port that the pod must reach.
#   DENY_TCP   Space-separated host:port list that the pod must not reach. Use
#              addresses that accept connections, because the check cannot tell
#              a closed port from a blocked one.
#   DENY_DNS   Optional name that no DNS server may answer a query for.
#   TIMEOUT    Seconds to wait for each connection. Defaults to 2.
#
# Kubelet adds the output of a failed probe to the pod's events, so the script
# prints one line for each check that did not hold.

PATH="$PATH:/" # The agnhost image keeps its binary in /.

connect() {
  agnhost connect --timeout="${TIMEOUT:-2}s" "$1" 2>&1
}

check_allowed() {
  out=$(connect "$1") && return 0
  echo "FAIL allow $1: not reachable (${out:-no output})"
  return 1
}

check_denied() {
  if out=$(connect "$1"); then
    echo "FAIL deny $1: reachable"
    return 1
  fi
  case "$out" in
    TIMEOUT* | REFUSED* | *"network is unreachable"* | *"no route to host"* | \
      *"address family not supported"* | *"operation not permitted"*) return 0 ;;
  esac
  # Any other error proves nothing about the rules. The address can be malformed,
  # or the agent can hold every local port open to this address, which makes the
  # connection of the verifier fail although the address is reachable.
  echo "FAIL deny $1: could not check (${out:-no output})"
  return 1
}

check_dns_denied() {
  # dig exits with 9 when no server replied. It exits with 0 for any reply,
  # including NXDOMAIN, and any reply means that the query left the pod.
  dig +time="${TIMEOUT:-2}" +tries=1 "$1" >/dev/null 2>&1
  rc=$?
  [ "$rc" -eq 9 ] && return 0
  if [ "$rc" -eq 0 ]; then
    echo "FAIL deny DNS query for $1: answered"
  else
    echo "FAIL deny DNS query for $1: could not check (dig exit code $rc)"
  fi
  return 1
}

# A pod without any network would pass every deny check, so both kinds of
# check are mandatory.
# shellcheck disable=SC2086 # Split the list to count its addresses.
set -- ${DENY_TCP:-}
if [ -z "${ALLOW_TCP:-}" ] || [ "$#" -eq 0 ]; then
  echo "FAIL ALLOW_TCP and DENY_TCP must both be set"
  exit 1
fi

# Run the checks in parallel so that one run takes about TIMEOUT seconds.
check_allowed "$ALLOW_TCP" &
pids=$!
for target; do
  check_denied "$target" &
  pids="$pids $!"
done
if [ -n "${DENY_DNS:-}" ]; then
  check_dns_denied "$DENY_DNS" &
  pids="$pids $!"
fi

result=0
for pid in $pids; do
  wait "$pid" || result=1
done
exit "$result"
