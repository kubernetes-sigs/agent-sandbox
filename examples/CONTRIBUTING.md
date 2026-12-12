# Contributing an example

This page says what belongs in `examples/`, who looks after an example, and when
the project removes one. It applies to new examples and to changes that grow an
existing one. For the general contribution process, see the repository
[CONTRIBUTING.md](../CONTRIBUTING.md).

## What belongs here

An example is a walkthrough that a reader can follow from start to finish. It
shows one Agent Sandbox feature or one integration.

- **Show something new.** Add a directory only when no existing example shows
  the feature or integration. Search the [index](README.md) first.
- **Add a variant when the pattern already exists.** A new runtime, agent, or
  vendor product that follows the pattern of an existing example goes into
  that example as a variant section and, if needed, a subdirectory. It does
  not get a new top-level directory.
- **Keep products out.** An installable package, a controller, or a service
  with its own tests and release cycle is not an example. SDK adapters live in
  [`clients/integrations/`](../clients/integrations/). Developer and benchmark
  tooling lives under [`dev/`](../dev/) or [`test/`](../test/).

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
  and parsing with unit tests that run under `make test-unit`. The runner
  discovers a Go module by its `go.mod`. Register a Python test directory in
  [`dev/tools/test-unit`](../dev/tools/test-unit). If the example ships a test
  script that CI does not run, say so in the README.

## Ownership

Each new example adds an `OWNERS` file that lists at least one person under
`reviewers`. The reviewers answer issues about the example and keep its
walkthrough working. Approval stays with the approvers in
[`examples/OWNERS`](OWNERS), so a per-example file does not add approvers.

Examples added before this page have no `OWNERS` file. The approvers in
[`examples/OWNERS`](OWNERS) stand in as their reviewers until someone adds
one.

## Images

Do not depend on the postsubmit job to publish an example image. An example
either uses an image that the project releases or tells the reader how to
build its own image.

## Removal

The project removes an example when both of these are true:

- Its walkthrough fails on a supported release, or it duplicates another
  example.
- An issue that reports the problem and mentions the example's reviewers gets
  no fix or response within 30 days.

Anyone can restore a removed example with a pull request that fixes the
walkthrough and meets the requirements on this page.
