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

"""veRL ToolAgentLoop integration backed by Kubernetes Agent Sandbox warm pools."""

from ._compat import HAS_VERL, BaseTool, OpenAIFunctionToolSchema, ToolResponse
from .config import ConnectionMode, VerlSandboxToolConfig
from .session import (
    AGENT_DATA_SESSION_KEY,
    MANAGED_BY_LABEL_KEY,
    MANAGED_BY_LABEL_VALUE,
    SESSION_HASH_LABEL_KEY,
    SandboxSessionManager,
    SessionRecord,
    resolve_trajectory_session_id,
    session_label_hash,
)
from .tools import (
    AgentSandboxBaseTool,
    AgentSandboxBashTool,
    AgentSandboxFileTool,
    AgentSandboxPythonTool,
)

__all__ = [
    "AGENT_DATA_SESSION_KEY",
    "AgentSandboxBaseTool",
    "AgentSandboxBashTool",
    "AgentSandboxFileTool",
    "AgentSandboxPythonTool",
    "BaseTool",
    "ConnectionMode",
    "HAS_VERL",
    "MANAGED_BY_LABEL_KEY",
    "MANAGED_BY_LABEL_VALUE",
    "OpenAIFunctionToolSchema",
    "SESSION_HASH_LABEL_KEY",
    "SandboxSessionManager",
    "SessionRecord",
    "ToolResponse",
    "VerlSandboxToolConfig",
    "resolve_trajectory_session_id",
    "session_label_hash",
]
