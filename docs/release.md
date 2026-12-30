# Release Guide

This guide covers the release process for `agent-sandbox`, including image promotion and the automated release workflow.

## Image Registries and Promotion

The project uses Google Artifact Registry (GAR) for container image storage and distribution.

### Registries

-   **Staging Registry**: `us-central1-docker.pkg.dev/k8s-staging-images/agent-sandbox`.
    The postsubmit pushes the published images here on every merge: the images promoted on release, plus the staging-only images listed in `dev/tools/push-images`. It does not push the other example images. See [post-agent-sandbox-push-images job history](https://prow.k8s.io/job-history/gs/kubernetes-ci-logs/logs/post-agent-sandbox-push-images). For stable `vX.Y.Z` release tags, the same postsubmit also pushes the Helm charts as OCI artifacts under `charts/agent-sandbox` and `charts/sandbox-router`.
-   **Production Registry**: `registry.k8s.io/agent-sandbox`.
    Official releases are served from this registry.

### Promotion Process

To move an image from staging to the production registry, a **promotion process** is required:

1.  **Staging**: Images are built and pushed to the staging registry.
2.  **Promotion PR**: A PR is submitted to the [kubernetes/k8s.io](https://github.com/kubernetes/k8s.io) repository. This PR updates the registry configuration (e.g., [`registry.k8s.io/images/k8s-staging-agent-sandbox/images.yaml`](https://github.com/kubernetes/k8s.io/blob/main/registry.k8s.io/images/k8s-staging-agent-sandbox/images.yaml)) with the image digest and its associated tag. See [example PR](https://github.com/kubernetes/k8s.io/pull/9230).
3.  **Promotion**: Once the PR is merged, the image is automatically promoted to `registry.k8s.io`.

This step can be automated by running `make release-promote TAG=vX.Y.Z`. This calls [`dev/tools/tag-promote-images`](../dev/tools/tag-promote-images) script which handles the promotion process.

> [!IMPORTANT]
> `make release-promote` by default also creates and pushes the git tag. You can use `SKIP_TAGGING=true` to skip tagging, or `ONLY_TAGGING=true` to only perform tagging. It requires `gh` authentication (`gh auth login`). Unless `ONLY_TAGGING=true` is set, it also requires the [`crane`](https://github.com/google/go-containerregistry/blob/main/cmd/crane/README.md) CLI on your `PATH` (`go install github.com/google/go-containerregistry/cmd/crane@v0.22.1`, the version that the release workflow uses). `crane` reads the image tags and digests from the staging registry. The staging registry is public, so no `gcloud` authentication is required.

## Helm Chart Staging and Promotion

The controller chart (`helm/`) and the router chart (`sandbox-router/helm/`) follow the same staging-then-promotion flow as the container images and run in the same postsubmit build and promotion PR — no separate release step is required.

-   **Staging**: [`cloudbuild.yaml`](../cloudbuild.yaml) runs [`dev/tools/push-helm-chart`](../dev/tools/push-helm-chart) with `--tag=${_PULL_BASE_REF}`. Non-stable refs (`main` commits, `rc`/`post`/`dev` pre-release tags) exit immediately without downloading Helm or pushing. For an exact stable `vX.Y.Z` tag, the script verifies that the tag points at `HEAD` and that both chart directories are clean, packages each chart with `helm package --version X.Y.Z --app-version vX.Y.Z` (leaving the committed `Chart.yaml` unchanged), and pushes the OCI artifacts to `oci://us-central1-docker.pkg.dev/k8s-staging-images/agent-sandbox/charts/agent-sandbox` and `oci://us-central1-docker.pkg.dev/k8s-staging-images/agent-sandbox/charts/sandbox-router`.
-   **Promotion**: [`dev/tools/tag-promote-images`](../dev/tools/tag-promote-images) polls the staging repository of each chart with `crane digest` (for stable `vX.Y.Z` tags only) and adds a block for each chart to the same `images.yaml` promotion PR, tagged with both `vX.Y.Z` and `X.Y.Z`. Once merged, the charts are promoted to `oci://registry.k8s.io/agent-sandbox/charts/agent-sandbox` and `oci://registry.k8s.io/agent-sandbox/charts/sandbox-router`.

The committed `helm/Chart.yaml` and `sandbox-router/helm/Chart.yaml` continue to follow the source-chart versioning policy in [`helm/README.md`](../helm/README.md#development) and [`sandbox-router/helm/README.md`](../sandbox-router/helm/README.md#development). To validate chart packaging locally without pushing, run:

```bash
python3 dev/tools/push-helm-chart --tag vX.Y.Z
```

## Automated Release Workflow

The project uses a GitHub Actions workflow to automate the release process: [`.github/workflows/release.yml`](../.github/workflows/release.yml).

### Overview

The workflow performs the following steps:

1.  **Tag Release**: Tags the release. If a tag is not provided in the workflow input, it uses [`./dev/tools/auto-tag`](../dev/tools/auto-tag) to determine the next patch version based on commits since the last tag.
2.  **Promote Images**: Creates a PR to [kubernetes/k8s.io](https://github.com/kubernetes/k8s.io) to promote the image from staging to production.
3.  **Poll PR Status**: Waits for the promotion PR to be merged. This step requires human reviewers to approve the PR.
4.  **Publish Draft Release**: Once the PR is merged, it generates a draft release on GitHub with generated manifests by running `make release-publish`.

### Triggering the Workflow

The workflow is triggered manually via `workflow_dispatch` (requires write access to the repository).

> [!NOTE]
> While the workflow is currently triggered manually, the plan is to automate this to run periodically for patch releases (e.g., every Friday).

**Inputs:**

-   `tag`: The tag for the release (e.g., `v0.2.0`). Leave blank for auto-patch.
-   `poll_timeout_mins`: Maximum minutes to poll for PR merge (default: `360`).

**To trigger the workflow:**

1.  Go to the **Actions** tab in the GitHub repository.
2.  Select **Scheduled Release Automation**.
3.  Click **Run workflow**.
4.  Fill in the optional tag or leave blank for auto-patch.

## Release Notes Generation

The script [`dev/tools/generate-release-notes`](../dev/tools/generate-release-notes) writes the release notes for the draft release. When Google Cloud credentials are available, it gathers information and sends it to Gemini (through Vertex AI) to create a curated summary.

### Release Notes in the Automated Workflow

The automated [`release.yml`](../.github/workflows/release.yml) workflow intentionally has no Google Cloud credentials, so that the repository does not have to store a long-lived service account key. `GCP_PROJECT` is not set in the workflow, so the script skips Gemini. The draft release then falls back to the standard GitHub-generated release notes (`What's Changed`, `New Contributors`, and the `Full Changelog` link), together with the announcement header and the installation instructions.

### Adding Gemini-Curated Highlights

Maintainers can still generate the Gemini-curated highlights locally and paste them into the draft release before they publish it:

```bash
gcloud auth application-default login
pip install google-genai==1.51.0
GCP_PROJECT=<your-gcp-project> ./dev/tools/generate-release-notes --tag vX.Y.Z
```

This requires `gh` authentication and a Google Cloud project with access to Gemini on Vertex AI. The script prints the notes and saves them to `release_notes_preview.md`. `GCP_LOCATION` (default: `global`) and `--model` are optional.

### Curating Release Notes with a Coding Agent

Maintainers can also curate and fact-check draft release notes locally with any coding agent using [`.agents/skills/release-notes/SKILL.md`](../.agents/skills/release-notes/SKILL.md), without configuring Google Cloud credentials. The skill delegates deterministic steps to `dev/tools/generate-release-notes`: `--check-draft` inspects draft status, manifest assets, and PyPI availability; `--dump-prompt` assembles the diff-grounded prompt, release signals, and GitHub footer; and `--update-draft` verifies `isDraft == true` before updating the GitHub Draft Release body (`gh release edit --draft`) for final review before publishing.

### Information Used by Gemini

When the script calls Gemini, Gemini uses the following information to generate release notes:

-   **Commits and Filtered Code Diffs**: Commit titles, messages, `git show --stat` changed-file lists, and filtered non-test/non-generated diffs between the previous release and the target release so the summary reflects the merged code even when a PR description is stale.
-   **PR Metadata**: Pull Request descriptions, labels, and human author handles (fetched via `gh pr view`).
-   **Deterministic Release Signals**: CRD schema changes (`k8s/crds/`, `helm/crds/`), `helm/Chart.yaml` version bumps, and per-commit scope tags (`docs-only`, `tests-only`, `ci-or-tooling-only`, `bot-dependency-update`).
-   **Breaking Changes**: PRs labeled with `release-note-action-required`, plus any breaking or default changes detected directly in the diffs.
-   **Release Footer**: The script fetches `New Contributors` and the `Full Changelog` link from GitHub's `generate-notes` API while omitting the raw `What's Changed` PR list.

### Guidance for PR Authors

To ensure high-quality automated release notes, PR authors should follow these best practices:

-   **Write Clear PR Titles and Descriptions**: Since Gemini synthesizes PR descriptions, providing a clear and comprehensive summary of the changes in the PR body helps generate accurate highlights.
-   **Document Breaking Changes Clearly**: If a PR introduces breaking changes or requires user action, add the `release-note-action-required` label and clearly describe the impact and necessary actions in the PR body.
