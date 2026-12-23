---
title: "SandboxWarmPool Scale-to-Zero with KEDA on GKE"
linkTitle: "KEDA Scale-to-Zero"
weight: 2
description: >
  Uses KEDA to scale a SandboxWarmPool down to zero (and back up) based on the rate of sandbox claims, using the KEDA Prometheus scaler against GKE Managed Service for Prometheus. Also covers a native HPA for clusters without KEDA.
aliases:
  - /docs/use-cases/examples/hpa-swp-scaling/
  - /docs/use-cases/examples/hpa-swp-scaling
---
{{% include-file file="additional/examples/keda-scale-to-zero/README.md" %}}
