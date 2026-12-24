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

"""Compatibility shim for optional veRL tool base classes and OpenAI schemas.

Importing ``verl`` pulls in Ray, PyTorch, and TensorDict at package import
time. This module imports ``verl.tools.base_tool`` and ``verl.tools.schemas``
when ``verl`` is installed and provides drop-in Pydantic stand-ins with the
same signatures for CPU-only unit-test and standalone environments.
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any
from uuid import uuid4

from pydantic import BaseModel, Field, model_validator


class _FallbackFunctionPropertySchema(BaseModel):
    """Schema of a single function parameter in OpenAI tool format."""

    type: str | list[str]
    description: str | None = None
    enum: list[Any] | None = None


class _FallbackFunctionParametersSchema(BaseModel):
    """Schema of function parameters in OpenAI tool format."""

    type: str
    properties: dict[str, _FallbackFunctionPropertySchema]
    required: list[str] = Field(default_factory=list)


class _FallbackFunctionSchema(BaseModel):
    """Schema of a function definition in OpenAI tool format."""

    name: str
    description: str
    parameters: _FallbackFunctionParametersSchema = Field(
        default_factory=lambda: _FallbackFunctionParametersSchema(
            type="object", properties={}, required=[]
        )
    )
    strict: bool = False


class _FallbackFunctionToolSchema(BaseModel):
    """Top-level OpenAI function tool schema expected by veRL."""

    type: str
    function: _FallbackFunctionSchema


class _FallbackToolResponse(BaseModel):
    """Structured tool response matching ``verl.tools.schemas.ToolResponse``."""

    text: str | None = None
    image: list[Any] | None = None
    video: list[Any] | None = None

    @model_validator(mode="before")
    @classmethod
    def _validate_media_lists(cls, values: Any) -> Any:
        if isinstance(values, dict):
            if "image" in values and not isinstance(values["image"], list):
                raise ValueError("image must be a list when provided")
            if "video" in values and not isinstance(values["video"], list):
                raise ValueError("video must be a list when provided")
        return values

    def is_empty(self) -> bool:
        return not self.text and not self.image and not self.video

    def is_text_only(self) -> bool:
        return bool(self.text) and not self.image and not self.video


class _FallbackBaseTool:
    """Minimal ``verl.tools.base_tool.BaseTool`` contract for environments without veRL."""

    def __init__(
        self,
        config: dict[str, Any],
        tool_schema: _FallbackFunctionToolSchema | None = None,
    ) -> None:
        self.config = config
        resolved_schema = tool_schema or self.get_openai_tool_schema()
        if resolved_schema is None:
            raise ValueError("Tool schema must be provided or returned by get_openai_tool_schema().")
        self.tool_schema = resolved_schema
        self.name: str = self.tool_schema.function.name

    def get_openai_tool_schema(self) -> _FallbackFunctionToolSchema:
        return self.tool_schema

    async def create(
        self, instance_id: str | None = None, **kwargs: Any
    ) -> tuple[str, _FallbackToolResponse]:
        resolved = instance_id if instance_id is not None else str(uuid4())
        return resolved, _FallbackToolResponse()

    async def execute(
        self, instance_id: str, parameters: Mapping[str, Any], **kwargs: Any
    ) -> tuple[_FallbackToolResponse, float, dict[str, Any]]:
        return _FallbackToolResponse(text=""), 0.0, {}

    async def calc_reward(self, instance_id: str, **kwargs: Any) -> float:
        return 0.0

    async def release(self, instance_id: str, **kwargs: Any) -> None:
        return None


if TYPE_CHECKING:
    OpenAIFunctionPropertySchema = _FallbackFunctionPropertySchema
    OpenAIFunctionParametersSchema = _FallbackFunctionParametersSchema
    OpenAIFunctionSchema = _FallbackFunctionSchema
    OpenAIFunctionToolSchema = _FallbackFunctionToolSchema
    ToolResponse = _FallbackToolResponse
    BaseTool = _FallbackBaseTool
    HAS_VERL: bool = False
else:
    try:
        from verl.tools.base_tool import BaseTool
        from verl.tools.schemas import (
            OpenAIFunctionParametersSchema,
            OpenAIFunctionPropertySchema,
            OpenAIFunctionSchema,
            OpenAIFunctionToolSchema,
            ToolResponse,
        )

        HAS_VERL = True
    except ImportError:
        OpenAIFunctionPropertySchema = _FallbackFunctionPropertySchema
        OpenAIFunctionParametersSchema = _FallbackFunctionParametersSchema
        OpenAIFunctionSchema = _FallbackFunctionSchema
        OpenAIFunctionToolSchema = _FallbackFunctionToolSchema
        ToolResponse = _FallbackToolResponse
        BaseTool = _FallbackBaseTool
        HAS_VERL = False
