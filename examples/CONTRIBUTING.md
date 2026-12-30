# Contributing an example

This page says what belongs in `examples/`, who looks after an example, and when
the project removes one. It applies to new examples and to changes that grow an
existing one. For the general contribution process, see the repository
[CONTRIBUTING.md](../CONTRIBUTING.md).

## What belongs here

An example is a walkthrough that a reader can follow from start to finish. It
shows one Agent Sandbox feature or one integration.

The project does not support anything in `examples/`. An example has no
compatibility guarantee. Its reviewers keep the walkthrough working, as
[Ownership](#ownership) describes.

- **Show something new.** Add a directory only when no existing example shows
  the feature or integration. Search the [index](README.md) first.
- **Add a variant when the pattern already exists.** A new runtime, agent, or
  vendor product that follows the pattern of an existing example goes into
  that example as a variant section and, if needed, a subdirectory. It does
  not get a new top-level directory.
- **Don't host standalone products here.** A package, a controller, or a
  service that has its own release cycle is not an example. SDK adapters
  live in [`clients/integrations/`](../clients/integrations/). Developer and
  benchmark tooling lives under [`dev/`](../dev/) or [`test/`](../test/). An
  example can still use a released external tool. It installs the release and
  does not carry the tool's source.
- **Code the project does not support yet can live here.** The reference
  implementation of a KEP is one case. Such code follows the requirements on
  this page like any other example.
- **Stay vendor-neutral.** When a feature works on any cluster, write the
  example so that it runs on any cluster. Put a vendor-specific setup in a
  variant, unless the Agent Sandbox feature needs that vendor's product. Keep
  promotional language out of the README.

## What every example needs

- **A `README.md` with the full walkthrough.** List the prerequisites, the
  commands in the order a reader runs them, the expected output, and the
  cleanup steps.
- **A verification line.** State the Agent Sandbox release and the kind of
  cluster on which the walkthrough last ran, for example
  `Last verified: v1.0.14 on GKE 1.33`. Update the line when you rerun it.
- **Pinned versions.** Reference released images and manifests by tag. Do not
  use `latest`, and do not build the controller, router, or `sandboxd` from
  source unless the example is about building them.
- **An entry in the [index](README.md).** Keep the list in alphabetical order.
- **A test, if the example has logic.** Cover protocol logic, security checks,
  and parsing with unit tests that run under `make test-unit`. A new Go
  example belongs to the root Go module, and the runner already runs that
  module's tests. Add a `go.mod` only when the example needs a dependency
  that the root module must not carry, such as a vendor SDK. A nested module
  must require a released agent-sandbox version and must not `replace` the
  root module, so that root dependency bumps do not break it; the runner
  tests it too. Register a Python test directory in
  [`dev/tools/test-unit`](../dev/tools/test-unit). If the example ships a
  test script that CI does not run, say so in the README.

## Ownership

Each new example adds an `OWNERS` file that lists at least one person under
`reviewers`. The reviewers answer issues about the example and keep its
walkthrough working. Approval stays with the approvers in
[`examples/OWNERS`](OWNERS), so a per-example file does not add approvers.

Prow labels a pull request `do-not-merge/invalid-owners-file` when it adds an
`OWNERS` entry for someone who is not a member of the `kubernetes-sigs` GitHub
organization. If you are not a member, ask a member who agrees to look after
the example to be its reviewer, and list that member.

Examples added before this page have no `OWNERS` file. The approvers in
[`examples/OWNERS`](OWNERS) stand in as their reviewers until someone adds
one.

## Images

The project publishes only the images in `IMAGES_TO_PROMOTE`
([`dev/tools/shared/utils.py`](../dev/tools/shared/utils.py)) and
`STAGING_ONLY_IMAGES` ([`dev/tools/push-images`](../dev/tools/push-images)).
It does not publish an image that an example adds. An example with its own
image must show the reader how to build it. An example can also use a
released image from an upstream project.

## Removal

The project removes an example when both of these are true:

- Its walkthrough fails on the latest release, or it duplicates another
  example.
- An issue that reports the problem and mentions the example's reviewers gets
  no fix or response within 30 days.

Anyone can restore a removed example with a pull request that fixes the
walkthrough and meets the requirements on this page.
