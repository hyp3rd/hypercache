---
title: Kubernetes (Helm)
---

# Kubernetes via Helm

The repo ships a Helm chart at
[`chart/hypercache/`](https://github.com/hyp3rd/hypercache/tree/main/chart/hypercache)
that produces a production-shaped k8s deployment: StatefulSet for stable
per-pod identity, headless Service for peer DNS, separate client and
management Services, a PodDisruptionBudget that holds quorum during
voluntary disruptions, and a hardened pod-security context.

## Why StatefulSet, not Deployment

Each peer's seed list pre-binds the others by
`<podname>.<headless-svc>.<ns>.svc.cluster.local`. A Deployment's pod
names are random suffixes, which would force a runtime peer-discovery
loop the dist HTTP transport doesn't have. StatefulSets give the
deterministic hostnames the seed format needs.

## Install

From a checkout:

```sh
helm install hyc chart/hypercache \
  --namespace hyc-prod --create-namespace
```

Default values produce 5 pods, replication factor 3, no auth, and a
ClusterIP-only client API. See [`values.yaml`][values] for the full
surface.

[values]: https://github.com/hyp3rd/hypercache/blob/main/chart/hypercache/values.yaml

## Common configuration

```sh
# Enable bearer-token auth via a chart-managed Secret.
helm install hyc chart/hypercache \
  --namespace hyc-prod --create-namespace \
  --set auth.token.value=$(openssl rand -base64 32)

# Use an operator-managed Secret (recommended for rotation).
helm install hyc chart/hypercache \
  --namespace hyc-prod --create-namespace \
  --set auth.token.existingSecret=hyc-token \
  --set auth.token.existingSecretKey=token

# Smaller cluster (3 pods, replication 2).
helm install hyc chart/hypercache \
  --namespace hyc-prod --create-namespace \
  --set replicaCount=3 --set cluster.replicationFactor=2 \
  --set podDisruptionBudget.maxUnavailable=1

# Favor consistency under a network partition: a pod that sees fewer
# than 3 of the 5 members stops serving (see operations.md, split-brain).
helm install hyc chart/hypercache \
  --namespace hyc-prod --create-namespace \
  --set cluster.minClusterSize=3

# Expose the client API via LoadBalancer.
helm install hyc chart/hypercache \
  --namespace hyc-prod --create-namespace \
  --set service.client.type=LoadBalancer
```

## What gets created

Helm renders six resources by default (seven when auth is set inline):

| Resource | Name | Purpose |
|---|---|---|
| StatefulSet | `<release>-hypercache` | The pods themselves |
| Service (headless) | `<release>-hypercache-headless` | Per-pod DNS for peer discovery |
| Service | `<release>-hypercache` | Client API entry |
| Service | `<release>-hypercache-mgmt` | Management/observability |
| PodDisruptionBudget | `<release>-hypercache` | Holds quorum during drains |
| ServiceAccount | `<release>-hypercache` | Pod identity |
| Secret | `<release>-hypercache-auth` | (only when `auth.token.value` is set inline) |

## Probes

- **Liveness** hits the binary's `/healthz` on the client API port. If
  this fails, k8s restarts the pod — the Go runtime is dead.
- **Readiness** hits `/readyz` on the client API port. It answers 503
  while a pod that just started is still pulling the data it shares with
  its peers, and again once the pod drains. A rolling update waits for
  readiness, so the next pod is not restarted until this one has its
  data back. With `cluster.minClusterSize` set, it also answers 503
  while the pod sees fewer members than that, so the client Service
  sends traffic only to pods that serve. Pods start in parallel and find
  each other through the headless Service, which lists pods that are
  not ready, so a new cluster comes up without help.

Both routes are public: the probes need no credentials, whatever auth
the cluster uses.

On SIGTERM the binary drains, keeps serving for `cluster.shutdownGrace`
(5 s by default) while the endpoint removal propagates, closes the
client API and stops the cache, all within a 30 s internal deadline;
`terminationGracePeriodSeconds: 45` in the chart gives it slack.

## Scaling down

Scaling the StatefulSet down stops the pods with the highest ordinals. A pod that is only stopped is treated
as a failure: the others wait out the dead timeout and rebuild its copies from the replicas that remain. To
keep everything, including what only that pod held, decommission each pod that is about to go, highest
ordinal first, and only then lower the replica count:

```sh
# The pod that a scale-down from 5 to 4 removes.
kubectl -n hyc-prod port-forward pod/hyc-hypercache-4 8081:8081 &
curl -X POST 'http://127.0.0.1:8081/cluster/decommission?timeout=5m'
# {"decommissioned":true,"members":4,"informed":4,"handed_over":18231}

helm upgrade hyc chart/hypercache --namespace hyc-prod --reuse-values --set replicaCount=4
```

The upgrade also shortens every pod's seed list, through a rolling restart that waits for readiness between
pods. Keep `replicaCount` at or above `cluster.replicationFactor`, and above `cluster.minClusterSize` when
that is set.

## Operations

The [runbook](operations.md) has split-brain, hint-queue overflow,
rebalance-under-load, and replica-loss procedures. Every failure mode
is mapped to a metric exposed by the management HTTP server (or the
OpenTelemetry pipeline you wire via `WithDistMeterProvider`).
