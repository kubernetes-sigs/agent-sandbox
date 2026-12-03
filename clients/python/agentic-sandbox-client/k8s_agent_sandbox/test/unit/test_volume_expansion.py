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

"""Exercise the same volume expansion contract through both public clients."""

import asyncio
import importlib
import inspect
import json
from contextlib import suppress
from decimal import localcontext
from threading import Event
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock, call

import aiohttp
import pytest
import pytest_asyncio
from kubernetes import client as sync_k8s
from kubernetes.client.rest import RESTResponse
from kubernetes_asyncio import client as async_k8s
from urllib3.exceptions import MaxRetryError, ProtocolError, ReadTimeoutError
from urllib3.response import HTTPResponse

from k8s_agent_sandbox import AsyncSandboxClient, SandboxClient, SandboxError, SandboxNotFoundError, VolumeExpansionResult
from k8s_agent_sandbox.exceptions import SandboxMetadataError
from k8s_agent_sandbox.k8s_helper import K8sHelper
from k8s_agent_sandbox.models import SandboxdPodTunnelConnectionConfig, _parse_storage_quantity


NS = "sandboxes"
SANDBOX = "different-from-claim"
CLAIM = "claim"
PVC = f"workspace-{SANDBOX}"


def sandbox_resource(uid="sandbox-uid", claim_uid="claim-uid", templates=("workspace",), deletion_timestamp=None):
    return {
        "metadata": {
            "uid": uid,
            "deletionTimestamp": deletion_timestamp,
            "ownerReferences": [{
                "controller": True,
                "kind": "SandboxClaim",
                "apiVersion": "extensions.agents.x-k8s.io/v1beta1",
                "uid": claim_uid,
            }],
        },
        "spec": {"volumeClaimTemplates": [{"metadata": {"name": name}} for name in templates]},
    }


def pvc_resource(request="1Gi", capacity="1Gi", *, uid="pvc-uid", rv="5", owner_uid="sandbox-uid",
                 owner_kind="Sandbox", owner_api_version="agents.x-k8s.io/v1beta1",
                 deletion_timestamp=None, resize_status="", conditions=None):
    return SimpleNamespace(
        metadata=SimpleNamespace(
            uid=uid,
            resource_version=rv,
            deletion_timestamp=deletion_timestamp,
            owner_references=[SimpleNamespace(
                controller=True,
                uid=owner_uid,
                kind=owner_kind,
                api_version=owner_api_version,
            )],
        ),
        spec=SimpleNamespace(resources=SimpleNamespace(requests={"storage": request})),
        status=SimpleNamespace(
            capacity={} if capacity is None else {"storage": capacity},
            conditions=conditions,
            allocated_resource_statuses={"storage": resize_status},
        ),
    )


async def invoke(method, *args):
    result = method(*args)
    return await result if inspect.isawaitable(result) else result


@pytest_asyncio.fixture(params=[False, True], ids=["sync", "async"])
async def sdk(request):
    config = SandboxdPodTunnelConnectionConfig()
    if request.param:
        api = async_k8s.ApiClient(async_k8s.Configuration())
        client = AsyncSandboxClient(connection_config=config, api_client=api, cleanup=False)
        await client.k8s_helper._ensure_initialized()
        mock, api_exception = AsyncMock, async_k8s.ApiException
    else:
        api = sync_k8s.ApiClient(sync_k8s.Configuration())
        client = SandboxClient(connection_config=config, api_client=api)
        mock, api_exception = Mock, sync_k8s.ApiException
    k8s = client.k8s_helper
    claim = {"metadata": {"uid": "claim-uid", "resourceVersion": "4"}}
    k8s.create_sandbox_claim = mock(return_value=claim)
    k8s.delete_sandbox_claim = mock()
    k8s.get_sandbox_claim = mock(return_value=claim)
    k8s.wait_for_claim_ready = mock(return_value=SANDBOX)
    k8s.resolve_sandbox_name = mock(return_value=SANDBOX)
    k8s.get_sandbox = mock(return_value=sandbox_resource())
    k8s.core_v1_api = SimpleNamespace(
        read_namespaced_persistent_volume_claim=mock(return_value=pvc_resource()),
        patch_namespaced_persistent_volume_claim=mock(),
    )
    yield client, k8s, api_exception
    await invoke(api.close)


@pytest.mark.asyncio
async def test_create_and_expand_volume_returns_the_patch_response(sdk):
    client, k8s, _ = sdk
    sandbox = await invoke(client.create_sandbox, "pool", NS)
    k8s.wait_for_claim_ready.assert_called_once()
    assert k8s.wait_for_claim_ready.call_args.kwargs["expected_uid"] == "claim-uid"
    expected_timeout = 2.0 if isinstance(client, AsyncSandboxClient) else (2.0, 2.0)
    k8s.get_sandbox.assert_called_once_with(SANDBOX, NS, _request_timeout=expected_timeout)

    core = k8s.core_v1_api
    core.patch_namespaced_persistent_volume_claim.return_value = pvc_resource(
        "2048Mi", "1Gi", resize_status="NodeResizePending",
        conditions=[SimpleNamespace(type="FileSystemResizePending", status="True", reason="WaitingForKubelet")],
    )
    result = await invoke(sandbox.expand_volume, "workspace", "2Gi")
    core.patch_namespaced_persistent_volume_claim.assert_called_once_with(
        PVC, NS,
        {"metadata": {"uid": "pvc-uid", "resourceVersion": "5"},
         "spec": {"resources": {"requests": {"storage": "2Gi"}}}},
        _content_type="application/merge-patch+json",
    )
    assert result.requested_capacity == "2048Mi"
    assert result.observed_capacity == "1Gi"
    assert result.resize_status == "NodeResizePending"
    assert result.conditions[0].reason == "WaitingForKubelet"
    assert not result.is_complete()


def test_sync_kubernetes_transport_sends_an_authenticated_merge_patch(monkeypatch):
    config = sync_k8s.Configuration()
    config.host = "https://kubernetes.example"
    config.api_key["authorization"] = "fixture"
    config.api_key_prefix["authorization"] = "Bearer"
    with sync_k8s.ApiClient(config) as api:
        helper = K8sHelper(api_client=api)
        patch = {"metadata": {"uid": "pvc-uid", "resourceVersion": "5"},
                 "spec": {"resources": {"requests": {"storage": "2Gi"}}}}
        response = {
            "metadata": {"uid": "pvc-uid", "resourceVersion": "6"},
            "spec": {"resources": {"requests": {"storage": "2048Mi"}}},
        }
        request = Mock(return_value=RESTResponse(HTTPResponse(
            body=json.dumps(response).encode(), headers={"Content-Type": "application/json"}, status=200,
        )))
        monkeypatch.setattr(api.rest_client, "request", request)
        updated = helper._patch_volume_request(PVC, NS, patch)
        assert isinstance(updated, sync_k8s.V1PersistentVolumeClaim)
        assert updated.spec.resources.requests["storage"] == "2048Mi"
        request.assert_called_once()
        assert request.call_args.args[:2] == (
            "PATCH", f"https://kubernetes.example/api/v1/namespaces/{NS}/persistentvolumeclaims/{PVC}",
        )
        assert request.call_args.kwargs["headers"]["Content-Type"] == "application/merge-patch+json"
        assert request.call_args.kwargs["headers"]["authorization"] == "Bearer fixture"
        assert request.call_args.kwargs["body"] == patch


@pytest.mark.asyncio
@pytest.mark.parametrize("target", ["1024Mi", ".5Gi", "1G"])
async def test_equal_or_smaller_target_reports_progress_without_patching(sdk, target):
    client, k8s, _ = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    result = await invoke(sandbox.expand_volume, "workspace", target)
    k8s.core_v1_api.read_namespaced_persistent_volume_claim.assert_called_once_with(PVC, NS)
    k8s.core_v1_api.patch_namespaced_persistent_volume_claim.assert_not_called()
    assert result.is_complete()
    assert result.requested_capacity == "1Gi"


@pytest.mark.asyncio
async def test_conflict_rereads_and_keeps_a_larger_concurrent_request(sdk):
    client, k8s, api_exception = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    core = k8s.core_v1_api
    core.read_namespaced_persistent_volume_claim.side_effect = [
        pvc_resource(), pvc_resource("3Gi", "1Gi", rv="6"),
    ]
    core.patch_namespaced_persistent_volume_claim.side_effect = api_exception(status=409)
    result = await invoke(sandbox.expand_volume, "workspace", "2Gi")
    assert result.requested_capacity == "3Gi"
    assert k8s.get_sandbox.call_args_list == [call(SANDBOX, NS)] * 3
    assert core.read_namespaced_persistent_volume_claim.call_args_list == [call(PVC, NS)] * 2
    core.patch_namespaced_persistent_volume_claim.assert_called_once()


@pytest.mark.asyncio
async def test_conflict_submits_the_new_resource_version(sdk):
    client, k8s, api_exception = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    core = k8s.core_v1_api
    core.read_namespaced_persistent_volume_claim.side_effect = [pvc_resource(), pvc_resource(rv="6")]
    core.patch_namespaced_persistent_volume_claim.side_effect = [
        api_exception(status=409), pvc_resource("2Gi", None, rv="7"),
    ]
    result = await invoke(sandbox.expand_volume, "workspace", "2Gi")
    assert result.observed_capacity is None
    assert not result.is_complete()
    assert [args.args[2]["metadata"]["resourceVersion"]
            for args in core.patch_namespaced_persistent_volume_claim.call_args_list] == ["5", "6"]


@pytest.mark.asyncio
@pytest.mark.parametrize(("status", "attempts"), [(403, 1), (409, 5), (422, 1)])
async def test_only_patch_conflicts_retry_and_api_errors_propagate(sdk, status, attempts):
    client, k8s, api_exception = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    patch = k8s.core_v1_api.patch_namespaced_persistent_volume_claim
    error = api_exception(status=status)
    patch.side_effect = error
    with pytest.raises(api_exception) as raised:
        await invoke(sandbox.expand_volume, "workspace", "2Gi")
    assert raised.value is error
    assert patch.call_count == attempts


@pytest.mark.asyncio
async def test_conflict_refuses_same_name_pvc_replacement(sdk):
    client, k8s, api_exception = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    core = k8s.core_v1_api
    core.read_namespaced_persistent_volume_claim.side_effect = [pvc_resource(), pvc_resource(uid="other", rv="6")]
    core.patch_namespaced_persistent_volume_claim.side_effect = api_exception(status=409)
    with pytest.raises(SandboxMetadataError, match="was replaced"):
        await invoke(sandbox.expand_volume, "workspace", "2Gi")
    core.patch_namespaced_persistent_volume_claim.assert_called_once()


@pytest.mark.asyncio
async def test_close_during_pvc_read_prevents_patch(sdk):
    client, k8s, _ = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    core = k8s.core_v1_api
    read_started = asyncio.Event()
    if isinstance(core.read_namespaced_persistent_volume_claim, AsyncMock):
        allow_read = asyncio.Event()

        async def read_async(*_):
            read_started.set()
            await allow_read.wait()
            return pvc_resource()

        core.read_namespaced_persistent_volume_claim.side_effect = read_async
        resume_read = allow_read.set
        expand = sandbox.expand_volume("workspace", "2Gi")
    else:
        allow_thread_read = Event()
        loop = asyncio.get_running_loop()

        def read_sync(*_):
            loop.call_soon_threadsafe(read_started.set)
            assert allow_thread_read.wait(5)
            return pvc_resource()

        core.read_namespaced_persistent_volume_claim.side_effect = read_sync
        resume_read = allow_thread_read.set
        expand = asyncio.to_thread(sandbox.expand_volume, "workspace", "2Gi")

    task = asyncio.create_task(expand)
    try:
        await asyncio.wait_for(read_started.wait(), timeout=5)
        await invoke(sandbox.close_connection)
    finally:
        resume_read()
    with pytest.raises(RuntimeError, match="connection is closed"):
        await task
    core.patch_namespaced_persistent_volume_claim.assert_not_called()


@pytest.mark.asyncio
@pytest.mark.parametrize("changes", [
    {"uid": "other"}, {"claim_uid": "other"}, {"deletion_timestamp": "2026-12-01T00:00:00Z"},
])
async def test_pinned_sandbox_and_claim_identity_reject_stale_handles(sdk, changes):
    client, k8s, _ = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    k8s.get_sandbox.return_value = sandbox_resource(**changes)
    with pytest.raises(SandboxNotFoundError):
        await invoke(sandbox.expand_volume, "workspace", "2Gi")
    k8s.core_v1_api.read_namespaced_persistent_volume_claim.assert_not_called()


@pytest.mark.asyncio
async def test_missing_template_and_unbound_handle_do_not_touch_pvc(sdk):
    client, k8s, _ = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    with pytest.raises(ValueError, match="no volume claim template"):
        await invoke(sandbox.expand_volume, "unlisted", "2Gi")
    manual = type(sandbox)(CLAIM, SANDBOX, NS, sandbox.connection_config, k8s_helper=k8s)
    with pytest.raises(SandboxError, match="verify the Sandbox UID"):
        await invoke(manual.expand_volume, "workspace", "2Gi")
    k8s.core_v1_api.read_namespaced_persistent_volume_claim.assert_not_called()


@pytest.mark.asyncio
@pytest.mark.parametrize("elapsed", [0.75, 1.0], ids=["budget-remaining", "budget-spent"])
async def test_creation_identity_lookup_uses_remaining_ready_budget(sdk, monkeypatch, elapsed):
    client, k8s, _ = sdk
    module = importlib.import_module(type(client).__module__)
    monkeypatch.setattr(module, "monotonic", Mock(side_effect=[10.0, 10.0 + elapsed]), raising=False)
    if isinstance(client, AsyncSandboxClient):
        read = AsyncMock(side_effect=TimeoutError())
    else:
        read = Mock(side_effect=ReadTimeoutError(None, "/", "sandbox lookup stalled"))
    monkeypatch.setattr(k8s.custom_objects_api, "get_namespaced_custom_object", read)
    k8s.get_sandbox = type(k8s).get_sandbox.__get__(k8s)

    sandbox = await invoke(client.create_sandbox, "pool", NS, 1)
    if elapsed == 1.0:
        read.assert_not_called()
    else:
        read.assert_called_once()
        expected_timeout = 0.25 if isinstance(client, AsyncSandboxClient) else (0.25, 0.25)
        assert read.call_args.kwargs["_request_timeout"] == expected_timeout
    assert sandbox.is_active
    k8s.delete_sandbox_claim.assert_not_called()
    with pytest.raises(SandboxError, match="verify the Sandbox UID"):
        await invoke(sandbox.expand_volume, "workspace", "2Gi")


@pytest.mark.asyncio
@pytest.mark.parametrize("sdk", [True], indirect=True, ids=["async"])
@pytest.mark.parametrize(("outcome", "elapsed", "watch_timeouts"), [
    ("ready", 2.25, [3, 1]),
    ("expired", 3.0, [3]),
    ("pending", 2.95, [3, 1]),
])
async def test_async_adoption_revalidates_with_original_ready_deadline(
    sdk, monkeypatch, outcome, elapsed, watch_timeouts,
):
    client, k8s, api_exception = sdk
    now = 10.0
    attached = None
    watch_cancelled = asyncio.Event()
    module = importlib.import_module(type(client).__module__)
    monkeypatch.setattr(module, "monotonic", lambda: now)

    conflict = api_exception(status=409)
    conflict.body = json.dumps({"reason": "AlreadyExists"})
    k8s.create_sandbox_claim.side_effect = conflict
    k8s.get_sandbox_claim.return_value = {
        "metadata": {"uid": "claim-uid", "resourceVersion": "4"},
        "spec": {"warmPoolRef": {"name": "pool"}},
    }

    async def read_sandbox(*_args, **kwargs):
        nonlocal attached, now
        if kwargs.get("_request_timeout") and attached is None:
            attached = await client.get_sandbox(CLAIM, NS)
            now += elapsed
        return sandbox_resource()

    async def wait_for_ready(*_args, **kwargs):
        if outcome == "pending" and "initial_claim" not in kwargs:
            try:
                await asyncio.Future()
            finally:
                watch_cancelled.set()
        return SANDBOX

    k8s.get_sandbox.side_effect = read_sandbox
    k8s.wait_for_claim_ready.side_effect = wait_for_ready
    adoption = client.create_sandbox("pool", NS, 3, claim_name=CLAIM, adopt_existing=True)
    if outcome == "ready":
        assert await adoption is attached
    else:
        task = asyncio.create_task(adoption)
        try:
            completed, _ = await asyncio.wait({task}, timeout=1)
            assert task in completed, "Adoption kept waiting after its readiness deadline"
            with pytest.raises(TimeoutError):
                task.result()
        finally:
            if not task.done():
                task.cancel()
                with suppress(asyncio.CancelledError):
                    await task
    assert [entry.args[2] for entry in k8s.wait_for_claim_ready.await_args_list] == watch_timeouts
    if outcome == "pending":
        assert watch_cancelled.is_set()
    assert attached is not None
    assert client._active_connection_sandboxes[(NS, CLAIM)] is attached
    k8s.delete_sandbox_claim.assert_not_called()


@pytest.mark.asyncio
@pytest.mark.parametrize("sdk", [True], indirect=True, ids=["async"])
async def test_async_creation_returns_when_identity_lookup_stalls(sdk, monkeypatch):
    client, k8s, _ = sdk
    module = importlib.import_module(type(client).__module__)
    monkeypatch.setattr(module, "CREATION_IDENTITY_LOOKUP_TIMEOUT", 0.01, raising=False)
    completed = asyncio.Event()

    async def stall(*_args, **_kwargs):
        try:
            await asyncio.Future()
        finally:
            completed.set()

    k8s.get_sandbox.side_effect = stall
    sandbox = await asyncio.wait_for(client.create_sandbox("pool", NS), timeout=1)
    assert completed.is_set()
    assert sandbox.is_active
    k8s.delete_sandbox_claim.assert_not_called()
    with pytest.raises(SandboxError, match="verify the Sandbox UID"):
        await sandbox.expand_volume("workspace", "2Gi")


@pytest.mark.asyncio
@pytest.mark.parametrize("failure", [403, 429, 503, "disconnected", "connection-retries"])
async def test_unavailable_identity_lookup_can_still_create_a_runtime_handle(sdk, failure):
    client, k8s, api_exception = sdk
    if isinstance(failure, int):
        error = api_exception(status=failure)
    elif failure == "disconnected":
        error = (
            aiohttp.ServerDisconnectedError() if isinstance(client, AsyncSandboxClient)
            else ProtocolError("Connection was closed")
        )
    elif isinstance(client, AsyncSandboxClient):
        error = TimeoutError("Kubernetes read timed out")
    else:
        error = MaxRetryError(None, "/", ProtocolError("Connection was closed"))
    k8s.get_sandbox.side_effect = error
    sandbox = await invoke(client.create_sandbox, "pool", NS)
    assert sandbox.is_active
    k8s.delete_sandbox_claim.assert_not_called()
    # A later lifecycle read must not pin a replacement for volume expansion.
    k8s.get_sandbox.side_effect = None
    k8s.get_sandbox.return_value = sandbox_resource(uid="replacement")
    assert not await invoke(sandbox.is_suspended)
    with pytest.raises(SandboxError, match="verify the Sandbox UID"):
        await invoke(sandbox.expand_volume, "workspace", "2Gi")
    k8s.core_v1_api.read_namespaced_persistent_volume_claim.assert_not_called()


@pytest.mark.asyncio
@pytest.mark.parametrize("failure", ["not-found", "wrong-owner", "invalid-config", "cancelled"])
async def test_creation_identity_failures_roll_back_the_original_claim(sdk, failure):
    client, k8s, _ = sdk
    if failure == "not-found":
        k8s.get_sandbox.return_value = None
        error_type = SandboxNotFoundError
    elif failure == "wrong-owner":
        k8s.get_sandbox.return_value = sandbox_resource(claim_uid="other")
        error_type = SandboxNotFoundError
    elif failure == "invalid-config":
        k8s.get_sandbox.side_effect = ValueError("Invalid Kubernetes configuration")
        error_type = ValueError
    else:
        k8s.get_sandbox.side_effect = asyncio.CancelledError()
        error_type = asyncio.CancelledError

    with pytest.raises(error_type):
        await invoke(client.create_sandbox, "pool", NS)
    k8s.delete_sandbox_claim.assert_called_once()
    assert k8s.delete_sandbox_claim.call_args.kwargs["expected_uid"] == "claim-uid"
    assert not await invoke(client.list_active_sandboxes)


@pytest.mark.asyncio
@pytest.mark.parametrize("changes", [
    {"owner_uid": "other"}, {"owner_kind": "Deployment"},
    {"owner_api_version": "apps/v1"}, {"owner_api_version": "agents.x-k8s.io"},
    {"rv": None}, {"deletion_timestamp": "2026-12-01T00:00:00Z"},
])
async def test_wrong_pvc_identity_never_patches(sdk, changes):
    client, k8s, _ = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    core = k8s.core_v1_api
    core.read_namespaced_persistent_volume_claim.return_value = pvc_resource(**changes)
    with pytest.raises(SandboxMetadataError):
        await invoke(sandbox.expand_volume, "workspace", "2Gi")
    core.patch_namespaced_persistent_volume_claim.assert_not_called()


@pytest.mark.asyncio
@pytest.mark.parametrize("target", ["0", "-2Gi", "1K", "NaN", "1Gi ", "1.0.2", 2.0])
async def test_invalid_targets_do_not_read_kubernetes(sdk, target):
    client, k8s, _ = sdk
    sandbox = await invoke(client.get_sandbox, CLAIM, NS)
    k8s.get_sandbox.reset_mock()
    with pytest.raises(ValueError):
        await invoke(sandbox.expand_volume, "workspace", target)
    k8s.get_sandbox.assert_not_called()


@pytest.mark.parametrize(("left", "right"), [
    ("1Gi", "1024Mi"), (".5Gi", "512Mi"), ("0.1n", "1n"),
    ("1.01n", "2n"), ("8Ei", "9223372036854775807"),
    ("1e-10000000", "1n"), ("1e3", "1k"),
])
def test_quantity_comparison_is_exact_and_context_independent(left, right):
    with localcontext() as context:
        context.prec = 2
        assert _parse_storage_quantity(left) == _parse_storage_quantity(right)
        assert _parse_storage_quantity("9223372036854775808") > _parse_storage_quantity("8Ei")
        assert _parse_storage_quantity("1G") < _parse_storage_quantity("1Gi")


@pytest.mark.parametrize("condition", ["Resizing", "FileSystemResizePending", "ControllerResizeError", "NodeResizeError"])
def test_active_resize_conditions_prevent_completion(condition):
    result = VolumeExpansionResult(
        requested_capacity="2Gi", observed_capacity="2048Mi",
        conditions=[{"type": condition, "status": "True"}],
    )
    assert not result.is_complete()
    result.conditions[0].status = "False"
    assert result.is_complete()
