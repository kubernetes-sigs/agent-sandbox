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

"""Exercise Gateway and Direct REST connections through the public file API."""

import asyncio
import socket
import ssl
import subprocess
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import AsyncMock

import pytest
from pydantic import ValidationError
from urllib3.util.retry import Retry

from k8s_agent_sandbox import AsyncSandboxClient, SandboxClient
from k8s_agent_sandbox.exceptions import SandboxRequestError
from k8s_agent_sandbox.models import (
    SandboxDirectConnectionConfig,
    SandboxGatewayConnectionConfig,
)


@pytest.fixture(scope="module")
def certificates(tmp_path_factory):
    tmp_path = tmp_path_factory.mktemp("gateway-tls-certs")
    pairs = []
    for name in ("server", "client"):
        cert, key = tmp_path / f"{name}.pem", tmp_path / f"{name}.key"
        try:
            subprocess.run(
                ["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                 "-days", "1", "-subj", f"/CN={name}.example.test", "-addext",
                 f"subjectAltName=DNS:{name}.example.test", "-addext",
                 "basicConstraints=critical,CA:TRUE", "-keyout", str(key),
                 "-out", str(cert)], check=True, capture_output=True,
            )
        except FileNotFoundError:
            pytest.skip("openssl is required for loopback TLS certificates")
        pairs.append((cert, key))
    return pairs


@pytest.fixture
def gateway_server(monkeypatch):
    """Resolve test hostnames/default Gateway ports to an ephemeral loopback listener."""
    requests = []

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.server.requests.append((self.path, self.headers["X-Sandbox-Port"]))
            self.send_response(200)
            self.send_header("Content-Length", "2")
            self.end_headers()
            self.wfile.write(b"ok")

        def log_message(self, *args):
            pass

    def resolve(host, port, *args, **kwargs):
        if isinstance(host, bytes):
            host = host.decode("ascii")
        assert host in {"server.example.test", "wrong.example.test"}
        assert int(port) == expected_port
        return initial_resolve("127.0.0.1", server.server_port, *args, **kwargs)

    initial_resolve = socket.getaddrinfo
    for name in ("REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "SSL_CERT_FILE", "SSL_CERT_DIR"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setenv("NO_PROXY", "*")
    monkeypatch.setattr(Retry, "sleep", lambda *args, **kwargs: None)
    monkeypatch.setattr("k8s_agent_sandbox.async_connector.MAX_RETRIES", 0)
    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    server.requests = requests
    worker = None
    expected_port = None

    def start(context):
        nonlocal worker, expected_port
        expected_port = 80 if context is None else 443
        if context is not None:
            server.socket = context.wrap_socket(server.socket, server_side=True)
        worker = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01})
        worker.start()
        monkeypatch.setattr(socket, "getaddrinfo", resolve)

        # AnyIO resolves the hostname but then connects using the original port.
        loop = asyncio.get_running_loop()
        connect = loop.create_connection

        async def connect_loopback(factory, host=None, port=None, **kwargs):
            if host == "127.0.0.1":
                assert port == expected_port
                port = server.server_port
            return await connect(factory, host, port, **kwargs)

        monkeypatch.setattr(loop, "create_connection", connect_loopback)
        return requests

    try:
        yield start
    finally:
        if worker is not None:
            server.shutdown()
            worker.join()
        server.server_close()


@pytest.mark.asyncio
@pytest.mark.parametrize("asynchronous", [False, True], ids=["sync", "async"])
@pytest.mark.parametrize(
    "case",
    ["custom-ca", "mtls", "untrusted", "wrong-host", "default-trust",
     "explicit-ca-only", "default-http", "direct-https"],
)
async def test_gateway_connection(asynchronous, case, request, gateway_server, monkeypatch):
    is_http = case == "default-http"
    ca_cert, client_cert = None, None
    context = None
    if not is_http:
        (cert, key), (peer_cert, peer_key) = request.getfixturevalue("certificates")
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(cert, key)
        if case not in {"untrusted", "default-trust"}:
            ca_cert = str(peer_cert if case == "explicit-ca-only" else cert)
        if case == "mtls":
            context.verify_mode = ssl.CERT_REQUIRED
            context.load_verify_locations(cafile=peer_cert)
            client_cert = (str(peer_cert), str(peer_key))
    host = "wrong.example.test" if case == "wrong-host" else "server.example.test"
    if case == "direct-https":
        config = SandboxDirectConnectionConfig(api_url=f"https://{host}", ca_cert=ca_cert, server_port=9000)
    elif is_http:
        config = SandboxGatewayConnectionConfig(gateway_name="gateway", server_port=9000)
    else:
        config = SandboxGatewayConnectionConfig(
            gateway_name="gateway", scheme="https", ca_cert=ca_cert,
            client_cert=client_cert, server_port=9000,
        )
    requests = gateway_server(context)
    if case in {"default-trust", "explicit-ca-only"}:
        monkeypatch.setenv("SSL_CERT_FILE", str(cert))
        monkeypatch.setenv("REQUESTS_CA_BUNDLE", str(cert))
    rejected = case in {"untrusted", "wrong-host", "explicit-ca-only"}

    if asynchronous:
        client = AsyncSandboxClient(connection_config=config, cleanup=False)
        for method, result in (
            ("get_sandbox_claim", {"metadata": {"uid": "claim-uid"}}),
            ("resolve_sandbox_name", "sandbox"),
            ("get_sandbox", {"metadata": {"name": "sandbox"}}),
            ("wait_for_gateway_ip", host),
        ):
            monkeypatch.setattr(client.k8s_helper, method, AsyncMock(return_value=result))
        try:
            sandbox = await client.get_sandbox("claim")
            if rejected:
                with pytest.raises(SandboxRequestError) as error:
                    await sandbox.files.read("example.txt")
                assert "certificate" in str(error.value.__cause__).lower()
            else:
                assert await sandbox.files.read("example.txt") == b"ok"
        finally:
            await client.close()
    else:
        with pytest.MonkeyPatch.context() as patch:
            # Replace Kubernetes API operations only; transport and TLS are real.
            from k8s_agent_sandbox.k8s_helper import K8sHelper
            patch.setattr(K8sHelper, "__init__", lambda self, **kwargs: None)
            client = SandboxClient(connection_config=config)
            patch.setattr(client.k8s_helper, "get_sandbox_claim", lambda *a, **kw: {"metadata": {"uid": "claim-uid"}})
            patch.setattr(client.k8s_helper, "resolve_sandbox_name", lambda *a, **kw: "sandbox")
            patch.setattr(client.k8s_helper, "get_sandbox", lambda *a, **kw: {"metadata": {"name": "sandbox"}})
            patch.setattr(client.k8s_helper, "wait_for_gateway_ip", lambda *a, **kw: host)
            sandbox = client.get_sandbox("claim")
            try:
                if rejected:
                    with pytest.raises(SandboxRequestError) as error:
                        sandbox.files.read("example.txt")
                    assert "certificate" in str(error.value.__cause__).lower()
                else:
                    assert sandbox.files.read("example.txt") == b"ok"
            finally:
                sandbox.close_connection()

    if rejected:
        assert not requests
    else:
        assert requests == [("/download/example.txt", "9000")]


@pytest.mark.parametrize("tls", [{"ca_cert": "ca.pem"}, {"client_cert": ("client.pem", "client.key")}])
def test_gateway_rejects_tls_options_with_http(tls):
    with pytest.raises(ValidationError, match="require scheme='https'"):
        SandboxGatewayConnectionConfig(gateway_name="gateway", **tls)
