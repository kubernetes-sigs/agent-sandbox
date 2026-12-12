---
title: "Coding Agents"
linkTitle: "Coding Agents"
weight: 2
description: >
  Autonomous agents that generate, execute, and self-correct code inside secure sandboxes with persistent storage and iterative workflows.
aliases:
  - /docs/use-cases/examples/langchain/
  - /docs/use-cases/examples/langchain
  - /docs/guides/langchain/
  - /docs/guides/langchain
---

## Overview

Coding agents autonomously generate code, execute it, detect errors, and self-correct — repeating until the task succeeds. Unlike one-shot code execution, these agents maintain state across multiple iterations: the sandbox keeps the agent's container, generated files, and installed dependencies alive throughout the workflow.

Agent Sandbox is well-suited for this because each sandbox is a stateful, singleton pod with a stable identity and optional persistent storage — the agent can write code, run it, inspect errors, and retry without losing state between turns.

## Why Use a Sandbox for Coding Agents?

- **Stateful across iterations** — The sandbox pod persists across multiple agent turns. Code, files, and installed packages are retained between executions.
- **Persistent storage** — Sandboxes can mount PersistentVolumeClaims so the workspace and the agent's session state survive pod restarts.
- **Safe execution of untrusted code** — Agents generate arbitrary code that may fail, loop, or behave unexpectedly. The sandbox isolates this from your infrastructure.
- **Fast start from a warm pool** — A `SandboxWarmPool` keeps a sandbox with the agent image ready, so a claim does not wait for an image pull.

## How It Works

The [Claude Code example](/docs/use-cases/examples/claude-code-sandbox/) runs a coding-agent CLI headlessly in a sandbox and drives it from the Python SDK.

1. **Build an image with the agent CLI** — the example image adds Node and the Claude Code CLI to the Python runtime image that the SDK drives.
2. **Deploy a template and a warm pool** — a `SandboxTemplate` injects the API key from a Kubernetes Secret and mounts PersistentVolumeClaims for `/workspace` and for the agent's session state in `~/.claude`. A `SandboxWarmPool` keeps one sandbox ready.
3. **Claim a sandbox** — the driver script claims a sandbox from the warm pool through the Python SDK.
4. **Run a turn** — the driver runs `claude -p "<prompt>" --output-format json` in the sandbox with `sandbox.commands.run()`. It reads the reply and the `session_id` from the JSON output.
5. **Suspend and resume** — the driver suspends the sandbox. The controller deletes the Pod and keeps its PersistentVolumeClaims. After the sandbox resumes on a replacement Pod, `claude -p ... --resume <session_id>` continues the same conversation.
6. **Terminate the sandbox** — the driver terminates the sandbox when the conversation ends.

## Agent Examples

- [Claude Code in Agent Sandbox](/docs/use-cases/examples/claude-code-sandbox/) — Headless Claude Code driven by the Python SDK, with JSON output parsing, session resume across a suspend, warm-pool claims, and Secret-injected credentials. The same page documents two variants. The OpenCode variant runs with `kubectl exec` or the Python SDK and needs no API key for its default model. The Pi variant runs a terminal coding agent in a plain `Sandbox` that you attach to with `kubectl attach`.
