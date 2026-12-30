---
name: release-notes
description: Generate, fact-check, and update curated GitHub Draft Release notes for kubernetes-sigs/agent-sandbox using code diffs and deterministic release signals without requiring GCP credentials. Use when curating notes for a newly tagged draft release, verifying release readiness before publishing, or running on a schedule after the release workflow finishes.
---

# Curate and Update Draft Release Notes

Generate diff-grounded, fact-checked release notes for a `kubernetes-sigs/agent-sandbox` draft release and update the GitHub Draft Release body so a maintainer can review the rendered output in the GitHub UI and click **Publish**.

Rely on `dev/tools/generate-release-notes` for all deterministic operations (readiness checks, prompt/diff/footer assembly, and draft-guarded updates). Focus your judgment on reading diffs, fact-checking API names against the tag, and identifying breaking changes.

Never publish a release, never edit a published (non-draft) release, and never guess API names or defaults without checking the tagged code.

## Step 1: Discover and Check the Draft Release

If the caller did not specify a tag, find the active draft release:

```bash
gh release list --repo kubernetes-sigs/agent-sandbox --json tagName,isDraft,isLatest,isPrerelease
```

If there is no draft release, report that and stop.

Run the deterministic readiness check against the target tag:

```bash
./dev/tools/generate-release-notes --tag "<tag>" --check-draft
```

Inspect the JSON output before doing any work:

1. **Draft-only guard:** If `is_draft` is `false`, stop immediately and do not edit the release.
2. **Idempotency in scheduled/automated mode:** If `already_curated` is `true`, stop without overwriting unless the caller explicitly asked to regenerate the notes.
3. **Record pre-publish status:** Save `url`, `missing_assets`, and `pypi_live` / `pypi_status` to include in your final report. If `pypi_live` is `false`, inspect `pypi_status` and the matching `pypi-publish.yml` tag push run (`gh run list --repo kubernetes-sigs/agent-sandbox --workflow pypi-publish.yml --branch "<tag>" --event push --limit 5 --json databaseId,status,conclusion,headBranch,url`, then `gh run view <id> --repo kubernetes-sigs/agent-sandbox --json jobs`) to distinguish a network check error or failed build/test from a publish job waiting for `pypi` environment approval.

## Step 2: Sync Tags and Dump Grounded Context

Fetch tags from the upstream remote (`git fetch <upstream-remote> --tags`) and confirm the tag exists locally (`git rev-parse --verify "refs/tags/<tag>"`). Do not rely on a stale local branch.

Dump the release-notes prompt into a fresh temporary directory and print the expanded directory path so later shell calls reuse that exact literal path (do not rely on shell variables surviving across separate command invocations):

```bash
set -e
WORK_DIR=$(mktemp -d)
PROMPT_FILE="$WORK_DIR/prompt.md"
echo "WORK_DIR=$WORK_DIR"
./dev/tools/generate-release-notes \
  --tag "<tag>" \
  --dump-prompt \
  --output "$PROMPT_FILE"
test -s "$PROMPT_FILE"
```

Pass `--prev-tag "<prev-tag>"` if comparing against a specific earlier tag instead of the latest stable GitHub release.

Verify that `--dump-prompt` exited with status `0` and that `<work_dir>/prompt.md` exists and is non-empty (`test -s`). If the command fails or produces no file (for example, when `<tag>` and `<prev-tag>` point to the same commit so `--dump-prompt` skips writing), stop immediately and report the reason rather than continuing. If the command output contains `Warning: Failed to fetch GitHub generated notes`, retry once before continuing so `### New Contributors` is not omitted due to a transient GitHub API error.

## Step 3: Read, Fact-Check, and Draft

Read `<work_dir>/prompt.md` in full (using the literal `WORK_DIR` printed in Step 2). If any commit diff was truncated (`[diff truncated` or `file diff(s) omitted`) or has no `Filtered code diff:` block (which happens when the 450,000-character total diff budget is exhausted) and its `git show --stat` touches user-facing APIs, flags, controllers, `sandboxd`, `sandbox-router`, or SDKs, inspect the full change directly against the tag before summarizing it:

```bash
git show -m --first-parent "<sha>" -- "<path>"
```

Verify every claim against the tagged tree (`<tag>`), not just PR descriptions:

1. **Exact exported names:** Check every mentioned CRD field, CLI flag, gRPC/HTTP path, environment variable, and SDK symbol against the tagged code (`git grep "<symbol>" "<tag>"`).
   - Go SDK: `PascalCase` exported identifiers only.
   - Python SDK: `snake_case`, noting sync and async parity only when both exist.
   - TypeScript SDK: `camelCase`, async-only.
   - Never present unexported internal helpers, unpublished examples, or test-harness variables as public API.
2. **Is it new?** A diff shows moved or refactored code as added lines. Before describing a behavior, error mapping, flag, or field as new, added, or fixed, check that the previous release did not already have it (`git grep "<symbol>" "<prev-tag>"`, where `<prev-tag>` is the tag that `--dump-prompt` printed as `Found previous tag`, or `git show "<prev-tag>:<path>"`). Skip this check if `--dump-prompt` printed `Found previous tag: None`. If it already existed, describe only what this release changes.
3. **Action Required audit:** Inspect both PRs labeled `release-note-action-required` and all other code/manifest diffs for breaking changes, changed defaults, removed exported symbols, NetworkPolicy/port changes, controller-required CRD changes, or minimum runtime version requirements (`sandboxd`, `sandbox-router`). Include `### ⚠️ Action Required` only when users must take action on upgrade. For CRD diffs:
   - Put breaking or controller-required CRD changes in `### ⚠️ Action Required` (for example, a new `status` field or enum value the controller writes, stricter validation, or a storage-version or conversion change that must be applied before `helm upgrade`).
   - Put other additive optional fields and `additionalPrinterColumns` changes inline in the matching Highlight bullet instead of `### ⚠️ Action Required`. If the upgraded controller depends on a new optional field before `helm upgrade`, put it in `### ⚠️ Action Required` under the bullet above. Name the affected CRDs so Helm users know to run `kubectl apply -f helm/crds/` from the release tag before using the new field or column, and call out if an older CRD drops an optional field with safety or data-retention impact under non-strict validation.
   - Never tell Helm users to run `kubectl apply -f` on `sandbox-with-extensions.yaml`, `sandbox.yaml`, or `extensions.yaml` to update CRDs. Those release assets also deploy the controller `Deployment` and RBAC and collide with a Helm-managed installation. Point Helm users to `helm/crds/` (or `k8s/crds/`) at the release tag instead.
4. **Scope discipline:** Keep `docs-only`, `tests-only`, `ci-or-tooling-only`, and `bot-dependency-update` commits out of runtime feature highlights. Name the exact example directory changed instead of generalizing.

Follow the exact required section order, style rules, installation block, verified contributors list, top-level title (`# 🚀 Announcing Agent Sandbox <tag>!`), and trailing footer (`### New Contributors` when present and `**Full Changelog**`) from `<work_dir>/prompt.md`. Omit the raw `## What's Changed` PR list.

Write the final curated markdown to `<work_dir>/notes.md` (using the expanded literal `WORK_DIR` path from Step 2).

## Step 4: Update the Draft Release Safely

Use `--update-draft`, which enforces in code that the file is non-empty UTF-8, that `isDraft` is still `true`, that existing curated notes (`### Highlights`) are not overwritten unless `--force` is passed, and that `gh release edit` uploads the validated content via stdin with `--draft` (never publishing):

```bash
./dev/tools/generate-release-notes \
  --tag "<tag>" \
  --update-draft "<work_dir>/notes.md"
```

Add `--force` only when the caller explicitly requested regenerating an already-curated draft.

## Step 5: Report Back

Summarize concisely for the maintainer:

- **Draft Release URL** ready for final review and manual Publish.
- **Pre-publish checks** (from `--check-draft` and `pypi-publish.yml`): manifest assets present/missing and PyPI `k8s-agent-sandbox==<version>` status.
- **Content highlights:** any `Action Required` items and any PR-description-vs-diff discrepancies caught during fact-checking.
