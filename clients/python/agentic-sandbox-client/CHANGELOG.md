# Python SDK changelog

## Unreleased

### Changed

If `status.selector` has no snapshot discovery hash, the SDK now calculates the same hash from the Sandbox name instead of returning `None`. This also works before the controller publishes status. Having a hash does not mean the Sandbox is ready; check its conditions for readiness.
