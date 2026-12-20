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

"""Verify the dependencies installed by each Python SDK extra."""

import asyncio
import os
from importlib.util import find_spec

import pytest


def test_installed_http_backends():
    expected = os.environ["EXPECTED_HTTP_BACKEND"]

    for backend in ("httpx", "httpx2"):
        installed = find_spec(backend) is not None
        assert installed == (backend == expected)


def test_sync_client_imports():
    from k8s_agent_sandbox import SandboxClient

    assert SandboxClient is not None


def test_async_backend_selection(monkeypatch):
    expected = os.environ["EXPECTED_HTTP_BACKEND"]
    monkeypatch.delenv("K8S_AGENT_SANDBOX_HTTP_BACKEND", raising=False)

    from k8s_agent_sandbox._async_http import load_http_backend

    if expected == "none":
        with pytest.raises(ImportError):
            load_http_backend()
    else:
        assert load_http_backend().__name__ == expected


def test_async_client_construction(monkeypatch):
    from k8s_agent_sandbox import AsyncSandboxClient

    expected = os.environ["EXPECTED_HTTP_BACKEND"]
    monkeypatch.delenv("K8S_AGENT_SANDBOX_HTTP_BACKEND", raising=False)

    if expected == "none":
        with pytest.raises(ImportError):
            AsyncSandboxClient()
        return

    from k8s_agent_sandbox.async_sandbox_client import (
        AsyncSandboxClient as RealAsyncSandboxClient,
    )
    from k8s_agent_sandbox.models import SandboxDirectConnectionConfig

    client = AsyncSandboxClient(
        SandboxDirectConnectionConfig(api_url="http://router.invalid"),
        cleanup=False,
    )
    assert isinstance(client, RealAsyncSandboxClient)

    try:
        assert client._http_backend.__name__ == expected
    finally:
        asyncio.run(client.close())
