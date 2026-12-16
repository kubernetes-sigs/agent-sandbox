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

import time
from collections.abc import Iterator
from contextlib import contextmanager

from prometheus_client import Histogram

_LATENCY_BUCKETS_MS = (100, 250, 500, 750, 1000, 1250, 1500, 2000, 2500, 5000, 10000, 30000, 60000, 120000, 240000)
_LATENCY_BUCKETS_SECONDS = tuple(b / 1000 for b in _LATENCY_BUCKETS_MS)


class _LatencyObserver:
    """Records one latency, given in milliseconds, into both histograms."""

    def __init__(self, ms: Histogram, seconds: Histogram) -> None:
        self._ms = ms
        self._seconds = seconds

    def observe(self, milliseconds: float) -> None:
        self._ms.observe(milliseconds)
        self._seconds.observe(milliseconds / 1000)


class _LatencyMetric:
    """A latency exported as the deprecated ``<name>_ms`` and as ``<name>_seconds``.

    Dual-emitting lets dashboards move to ``_seconds``, which the TypeScript
    SDK already uses, before the ``_ms`` histogram is removed.
    """

    def __init__(self, name: str, documentation: str, labelnames: list[str]) -> None:
        self._ms = Histogram(
            f'{name}_ms',
            f'{documentation} in milliseconds. Deprecated: use {name}_seconds; this metric will be removed in v1.0.18.',
            labelnames,
            buckets=_LATENCY_BUCKETS_MS,
        )
        self._seconds = Histogram(
            f'{name}_seconds',
            f'{documentation} in seconds',
            labelnames,
            buckets=_LATENCY_BUCKETS_SECONDS,
        )

    @property
    def ms(self) -> Histogram:
        return self._ms

    def labels(self, **labels: str) -> _LatencyObserver:
        return _LatencyObserver(self._ms.labels(**labels), self._seconds.labels(**labels))


sandbox_client_discovery_latency = _LatencyMetric(
    'sandbox_client_discovery_latency',
    'Latency of establishing connection to the sandbox',
    ['mode', 'status'],
)

sandbox_client_suspend_latency = _LatencyMetric(
    'sandbox_client_suspend_latency',
    'Latency of suspending the sandbox',
    ['status'],
)

sandbox_client_resume_latency = _LatencyMetric(
    'sandbox_client_resume_latency',
    'Latency of resuming the sandbox',
    ['status'],
)

sandbox_client_restore_latency = _LatencyMetric(
    'sandbox_client_restore_latency',
    'Latency of restoring the sandbox from a snapshot',
    ['status'],
)

# Deprecated aliases for the _ms histograms; observing these records milliseconds only.
# TODO(#2340): remove with the _ms histograms in v1.0.18.
sandbox_client_discovery_latency_ms = sandbox_client_discovery_latency.ms
sandbox_client_suspend_latency_ms = sandbox_client_suspend_latency.ms
sandbox_client_resume_latency_ms = sandbox_client_resume_latency.ms
sandbox_client_restore_latency_ms = sandbox_client_restore_latency.ms


@contextmanager
def record_discovery_latency(mode: str) -> Iterator[None]:
    """Record the time spent in the block as a discovery latency for ``mode``.

    Cancellation counts as a failure, so an abandoned connection attempt is not
    reported as a success.
    """
    start_time = time.monotonic()
    status = "success"
    try:
        yield
    except BaseException:
        status = "failure"
        raise
    finally:
        latency = (time.monotonic() - start_time) * 1000
        sandbox_client_discovery_latency.labels(mode=mode, status=status).observe(latency)
