---
title: WorkloadRun
description: CRD reference for the WorkloadRun resource.
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
---


`WorkloadRun` is a user-facing simplified API for running ad-hoc distributed workloads without going through the full Certification pipeline.

## Example

```yaml
apiVersion: nvcre.nvidia.com/v1alpha1
kind: WorkloadRun
metadata:
  name: nccl-all-reduce
spec:
  image: nvcr.io/nvidia/pytorch:26.01-py3
  framework:
    mpi:
      binary: /usr/local/bin/all_reduce_perf_mpi
      args: ["-b", "8", "-e", "32G", "-f", "2", "-n", "100"]
      mpirunPath: /usr/local/mpi/bin/mpirun
  numNodes: 4   # nodes per job group; all eligible nodes are partitioned into 4-node
                # jobs. For a single 4-node job, add orchestration.placement: Unpinned
  gangScheduler:
    schedulerName: kai-scheduler
    queue: high-priority
    # On a Run:ai cluster instead:
    #   schedulerName: runai-scheduler
    #   queueLabelKey: runai/queue
    #   queue: team-a   # must name an existing Run:ai queue
  target:
    nodeSelector:
      nvidia.com/gpu.present: "true"
  bandwidthMeasurement:
    logProfileRef: nccl-bandwidth
    testType: all_reduce
  goodputMeasurement:
    logProfileRef: megatron-training
```

## Spec fields

<Warning>
The entire `spec` is **immutable** after the WorkloadRun is created (a `self == oldSelf` transition rule on the CRD rejects every update with `spec is immutable after creation`). Once `status.workflowRef` is set the controller only mirrors the existing Workflow and never rebuilds it, so mutable fields would be silently ignored. To run with different inputs, delete the WorkloadRun and create a new one.
</Warning>

_Fields documented so far:_

| Field | Type | Description |
|-------|------|-------------|
| `env` | []EnvVar | Optional. Additional environment variables for the workload containers, merged with the auto-detected NCCL/platform defaults; a user-specified value overrides a default with the same name. Set as container-level env on the workload container (for MPI, on both the launcher and worker containers). For MPI, `mpirun` launches ranks on workers through `sshd`, which gives each session a fresh environment, so the merged env (defaults and `spec.env`) is also forwarded to the ranks with `mpirun -x NAME=value`; a `valueFrom` variable is forwarded as `-x NAME`, which `mpirun` reads from the launcher container's env. At the ranks a `spec.env` value overrides both the defaults and any value a platform override forwards with `-x`, and a `-x NAME` you pass in `spec.framework.mpi.mpiArgs` overrides `spec.env` |
| `gangScheduler` | GangSchedulerSpec | Optional. Opts workload pods into a gang-aware scheduler such as KAI Scheduler. When set, the scheduler name is injected as `schedulerName` into every workload pod template (for MPI, both launcher and worker pods) and the queue is applied as a label (`gangScheduler.queueLabelKey`, `kai.scheduler/queue` when unset) on both the Job template metadata and the pod template metadata, so the scheduler holds all pods until the entire gang can be placed. On a Run:ai cluster set `schedulerName: runai-scheduler` and `queueLabelKey: runai/queue`, and make `queue` name an existing Run:ai queue |
| `gangScheduler.schedulerName` | string | Required; minimum length 1. Name of the gang-aware scheduler to use (e.g., `kai-scheduler`, or `runai-scheduler` on a Run:ai cluster). Injected as `schedulerName` in each workload pod spec |
| `gangScheduler.queue` | string | Optional. Scheduler queue to submit the workload to; defaults to `default-queue` when unset. On a Run:ai cluster it must name an existing Run:ai queue. When non-empty, must be a valid Kubernetes label value: at most 63 characters, beginning and ending with an alphanumeric character, and containing only alphanumerics, hyphens, underscores, or dots (pattern `^$\|^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`) |
| `gangScheduler.queueLabelKey` | string | Optional. Label key the queue value is written under; defaults to `kai.scheduler/queue` when unset. Set it to `runai/queue` on a Run:ai cluster, which reads that label and ignores `kai.scheduler/queue`. When non-empty, must be a valid Kubernetes label key (qualified name): an optional DNS-subdomain prefix of at most 253 characters followed by `/`, then a name of at most 63 characters; at most 317 characters in total. `app.kubernetes.io/managed-by` and any key under `nvcre.nvidia.com/` are rejected because the resolved queue label is inserted into workload metadata |
| `workloadMetadata` | WorkloadMetadata | Optional. Labels applied to the generated workload object (the `TrainJob`), copied into the generated Workflow's `spec.jobTemplate.spec.workloadMetadata`. Use it for Kueue (`kueue.x-k8s.io/queue-name`) or any other integration keyed on the submitted object's labels. See [Workload object labels](#workload-object-labels) |
| `workloadMetadata.labels` | map[string]string | Optional. At most 32 entries after merging and after any `gangScheduler` queue label is inserted — exceeding the cap fails rather than dropping labels. When `gangScheduler` is set, the queue label consumes one entry, leaving room for at most 31 user-supplied labels. Keys must be valid Kubernetes label keys and values valid Kubernetes label values; `app.kubernetes.io/managed-by` and any key under `nvcre.nvidia.com/` are rejected |
| `fabric` | string | Optional. One of `efa`, `ib`, `roce`, `tcpxo`: the inter-node network fabric the platform overrides render for ([ADR-110](https://github.com/NVIDIA/cluster-readiness-engine/blob/main/docs/designs/110-fabric-selection.md)). Validated and resolved exactly as the Certification field of the same name, on the target nodes the job runs on (those of the primary GPU architecture with `gpusPerNode` GPUs): an explicit value those nodes cannot carry fails the WorkloadRun with `FabricValidationFailed`; when unset, AWS GB300 is detected from `vpc.amazonaws.com/efa` allocatable and RoCE devices from the `dra.networking.k8s.aws` DRA driver, and every other target uses its platform default. On AWS GB300 `efa` renders one EFA request per worker at the allocatable count, `IPC_LOCK`, and the EFA transport env (through `mpirun -x` for `mpi`, `trainer.env` otherwise) in place of the RoCE claim, NCCL plugin cleanup, and RoCE transport pins. A `when.fabric` matcher in `spec.overrides` is settled against the resolved fabric before the Workflow is created |
| `gpuResourceName` | string | Optional. Kubernetes extended resource name requested for GPU devices on workload containers (for example, a custom device plugin resource or a MIG profile such as `nvidia.com/mig-1g.10gb`, [ADR-112](https://github.com/NVIDIA/cluster-readiness-engine/blob/main/docs/designs/112-workloadrun-gpu-resource-name.md)). Defaults to `nvidia.com/gpu` when unset. Must be a fully qualified extended resource name (domain, slash, and a name segment of at most 63 characters); the reserved `kubernetes.io` and `k8s.io` domains are rejected. When `spec.resources` is omitted, this resource is requested at `gpusPerNode`. When `spec.resources` is set, this resource is filled in at `gpusPerNode` only if it is not already named in `requests` or `limits` (including an explicit `0`), and `nvidia.com/gpu` is not injected when another name is selected. `nvcrectl` enforces the same validation rules offline |
| `nicResourceName` | string | Optional. Kubernetes extended resource name of the RDMA NIC devices to request on workload containers for on-prem NVL72 (GB200, GB300, Vera Rubin NVL72) and x86 HGX B200/B300 targets, for example `rdma/ib` or `nvidia.com/mlnxnics`. On Azure and TogetherAI, whose platform overrides request a NIC resource, the field replaces the default `nvidia.com/mlnxnics` name, for example `rdma/hca_shared_devices_a` for the NVIDIA Network Operator's shared RDMA device plugin; those platforms do not auto-detect the name. Forge requests no NIC resource for a WorkloadRun, so the field has no effect there. Must be a fully qualified extended resource name (domain, slash, and a name segment of at most 63 characters); the reserved `kubernetes.io` and `k8s.io` domains are rejected. When unset, the controller detects the name automatically: if exactly one candidate resource (`rdma/*` or `nvidia.com/mlnxnics`) is allocatable at the resolved `mlnxPerNode` count on every target node, it is requested; otherwise nothing is requested and a Normal `NICResourceDetection` event on the WorkloadRun explains what was found: no candidate on any node, candidates below the requested count (naming the count), or multiple qualifying candidates. Set the field to override detection or when detection is ambiguous; requesting a resource the nodes do not advertise at the requested count leaves pods permanently Pending. Offline `nvcrectl workloadrun render` (without `--dry-run`) has no cluster to inspect and requires the field. The per-container count always comes from `mlnxPerNode` (GB200, GB300, B200, and B300 default to 8, Vera Rubin NVL72 to none; sites running a shared-device plugin should set `mlnxPerNode: 1`, or detection will refuse a pooled resource advertised as 1) |
| `networkAttachments` | []NetworkAttachment | Optional. The WorkloadRun form of the Certification field of the same name ([issue #400](https://github.com/NVIDIA/cluster-readiness-engine/issues/400), [ADR-104](https://github.com/NVIDIA/cluster-readiness-engine/blob/main/docs/designs/104-network-attachments.md)): each entry's `network` goes into the node pods' `k8s.v1.cni.cncf.io/networks` annotation in list order and its `resourceName` is requested once on the node container (entries sharing a `resourceName` add up). Set `resourceName` to the resource the network's NetworkAttachmentDefinition declares; Multus finds the device through it. The MPI launcher gets neither. Mutually exclusive with `nicResourceName` and skips NIC auto-detection. A platform NIC request rendered without Multus (Azure `nvidia.com/mlnxnics`, for example) stays alongside the attachments, and an entry on that same resource adds to it (8 plus one entry requests 9); set `mlnxPerNode: 0` to drop it. A site whose Multus networks are those same NICs sets `mlnxPerNode: 0` so that only the listed entries are requested. Your own `spec.overrides` are applied after the list, as they are after every other field, so an override that sets the networks annotation or one of the listed resources on the runtime replaces it. At most 16 entries |
| `mlnxPerNode` | int32 | Optional. Overrides the auto-detected Mellanox NIC count per node used by InfiniBand/RoCE platforms and as the `nicResourceName` request count. When unset, derived from GPU architecture and platform via the catalog's `gpu-defaults.yaml`: eight for H100, H200, A100, L40S, B200, B300, GB200, and GB300, four for L40, none for Vera Rubin NVL72 or RTX PRO 6000, before platform overrides such as OCI's. Setting it to `0` is a supported opt-out rather than a request for zero devices: the Azure and TogetherAI overrides stop requesting their NIC resource (`nvidia.com/mlnxnics`, or `nicResourceName` when set) altogether instead of emitting a count of zero. See [Architecture-specific resources](../concepts/platform-detection.md#architecture-specific-resources) |
| `orchestration.placement` | string | Optional, `Pinned` or `Unpinned`. Empty means `Pinned`. Under `Unpinned` the run is a single job of exactly `numNodes` nodes, with no `kubernetes.io/hostname` affinity. Rejected together with `testScale: intra-node` or `intra-rack`, which are explicit requests for a grouping strategy. See [Placement](#placement) |
| `volumes` | []Volume | Optional. Additional volumes for the workload pods. The rendered order is the built-in `dshm` memory-backed emptyDir (always created and mounted at `/dev/shm`), then these, then the `config-volume` ConfigMap volume when `config` is set. The names `dshm` and `config-volume`, on `mpi` `mpi-ssh-auth` (the SSH key volume Kubeflow Trainer upserts by name on every worker and launcher pod), and on `torch` and `exec` `kubeflow-trainer-token` (the status token Trainer's TrainJobStatus plugin upserts by name on the node pod when that feature gate is on), are reserved: the controller fails the WorkloadRun (`Failed`, reason `BuildFailed`) naming the entry and `nvcrectl workloadrun render` refuses it. On `torch` and `exec` the volumes land on the node pod; on `mpi` they land on the worker pods, where `mpirun` starts the ranks, and not on the launcher pod, which only runs `mpirun` |
| `volumeMounts` | []VolumeMount | Optional. Additional mounts for the workload container, placed after the built-in mounts (`/dev/shm`, and on `mpi` the `mpi-ssh-auth` mount) and before the `/config` mount that `config` adds. The paths `/dev/shm`, `/config` when `config` is set, on `mpi` `/tmp/mpi-ssh-raw` and `/root/.ssh`, and on `torch` and `exec` `/var/run/secrets/kubeflow/trainer` are reserved and refused the same way as a reserved volume name; the two SSH directories and the token directory are reserved together with every path below them, `/dev/shm` and `/config` exactly. A mount that names `config-volume` when `config` is not set is refused too. On `torch` and `exec` they are set on the node container; on `mpi` they are set on the worker pods' `node` container, where the ranks run, and not on the launcher pod, which only runs `mpirun` |
| `config` | WorkloadConfig | Optional. Configuration files for the workload. Set one of `inline` or `configMapRef`; the CRD rejects a `config` that sets both, and with neither set the pods mount a ConfigMap named `<workloadrun-name>-config` that nothing creates. Either way the ConfigMap is mounted at `/config` with `defaultMode` 0755, so scripts in it are executable, as a volume named `config-volume`. On `torch` and `exec` the mount is on the node container; on `mpi` it is on the worker pods, where the ranks run, and read-only on the launcher pod, where `mpirun` runs, so a binary, rankfile, or MCA parameter file under `/config` is visible to `mpirun` as well as to the ranks |
| `config.inline` | map[string]string | Optional. Filename to content. The controller creates a ConfigMap named `<workloadrun-name>-config` from the map, renders it as a dependency of the generated Workflow, and mounts it at `/config` |
| `config.configMapRef` | LocalObjectReference | Optional. Name of an existing ConfigMap in the same namespace to mount at `/config`. Nothing is created; the ConfigMap must exist before the workload pods start |
| `initContainers` | []Container | Optional. Init containers run before the workload container, as given. The name `node` is reserved for the workload container and refused the same way as a reserved volume name. On `torch` and `exec` they run in the node pod; on `mpi` they run in the worker pods, where `mpirun` starts the ranks, and not in the launcher pod, which only runs `mpirun` and keeps its own built-in init containers. A long worker init container delays the launcher's 20-minute wall-clock `sshd` reachability probe of the workers on every MPI path; see [Worker start-up and launcher reachability](../how-to-guides/run-workloadrun.md#worker-start-up-and-launcher-reachability) |
| `imagePullSecrets` | []LocalObjectReference | Optional. Pull secrets for every pod the run creates: the node pods on every framework and, on `mpi`, the launcher pod as well. They are applied through the generated TrainJob rather than the runtime |

`numNodes` (shown in the example above) is the number of nodes **per job group** under the default `Pinned` placement, not a total: the orchestrator partitions all eligible nodes into groups of that size. Under `placement: Unpinned` it is the total size of the one job that runs.

### `target` vs `numNodes` vs `gpusPerNode`

These three fields are often mistaken for one another. They answer different questions, and the separation is deliberate:

- **`target` says which nodes are eligible.** It is a set predicate, a label selector both the API server and the scheduler can evaluate. The default is every node labelled `nvidia.com/gpu.present: "true"`.
- **`numNodes` says how many of them to use.** It is a count. A count cannot narrow a set, because it does not say *which* members to drop, so `numNodes` never rewrites `target`. To run against a narrower set, narrow `target` itself with a tighter `nodeSelector`, `matchExpressions`, or an explicit `nodeNames` list.
- **`gpusPerNode` is a per-node resource request.** It narrows eligibility only indirectly: nodes that cannot supply the requested GPU count are dropped at discovery, and the scheduler enforces the same request again at bind time.

Which nodes the job actually lands on is the scheduler's decision under `Unpinned`, constrained to `target` by the node affinity carried onto every pod.

## Placement

`spec.orchestration.placement` decides how many jobs a WorkloadRun runs and who picks the nodes.

**`Pinned`** is the default. Every eligible node is partitioned into groups of `numNodes`, and each job carries a required `kubernetes.io/hostname` affinity naming its group's machines. A 12-node fleet with `numNodes: 2` runs six jobs.

**`Unpinned`** runs exactly one job of exactly `numNodes` nodes, whatever the target matches, with no hostname affinity. The same fleet runs one two-node job and leaves the other ten untouched.

```yaml
spec:
  numNodes: 4
  orchestration:
    testScale: full-scale
    placement: Unpinned
```

The requested size is honored exactly, or the run fails saying why. It is never clamped to fit the fleet.

`testScale: full-scale` has always been documented as "all nodes in a single group" and has never been implemented as anything but the default chunking. Pairing it with `placement: Unpinned` is what makes a single job actually happen. `intra-node` and `intra-rack` are rejected under `Unpinned`: both name a grouping strategy, which contradicts running one job.

On a contended cluster a multi-node `Unpinned` job hands placement to the scheduler, so some pods can bind while the rest stay Pending. Set `spec.gangScheduler` (KAI or Run:ai) when `numNodes > 1` so the gang schedules whole or not at all.

See [Workflow: Placement](workflow.md#placement) for the full contract, including how `target` reaches the pods in both modes.

## Workload object labels

`spec.workloadMetadata.labels` sets labels on the workload object the generated Job creates — today a Kubeflow `TrainJob`. That object's own `metadata.labels` is where Kueue selects a local queue and where Kubeflow's KAI Scheduler guide documents the queue label, both read before any workload pod exists.

```yaml
spec:
  workloadMetadata:
    labels:
      kueue.x-k8s.io/queue-name: gpu-team-a
```

Kueue is never inferred from `gangScheduler`, so an explicit label is the only route to its queue. These labels are not pod labels; see [Job workload object labels](job.md#workload-object-labels) for the full contract, reserved keys, limits, and immutability rules.

### Interaction with `gangScheduler`

When `gangScheduler` is set, its resolved queue is placed on the workload object too, under `gangScheduler.queueLabelKey` (`kai.scheduler/queue` when unset). This is **in addition to** the existing Job-template and pod-template placement in the generated `TrainingRuntime`, and it aligns the submitted object with Kubeflow's documented KAI placement.

<Note>
This is a behavior change for existing configurations. A WorkloadRun that sets `gangScheduler` and no `workloadMetadata` now emits the resolved queue label — the explicit `queue`, or `default-queue` when omitted — on the `TrainJob` as well as on the runtime templates.
</Note>

Setting that same key in `workloadMetadata.labels` is accepted when the value matches and rejected when it differs, naming the key, both values, and the field path. Because `kueue.x-k8s.io/queue-name` is a different key, a Kueue queue and a KAI or Run:ai queue coexist without interfering.

### Persisted scheduling contract

When `gangScheduler` is configured, the generated Workflow records the resolved intent — scheduler name, queue, and queue label key, with defaults already filled in — on `Workflow.spec.gangScheduler`. That field sits outside `jobTemplate`, `dependencies`, and `orchestration`, so no override can reach it, and it is immutable in both presence and value.

After every override resolves, and before any dependency or Job is created, NVCRE checks the effective manifests against that intent:

- The workload object's queue label is NVCRE's to write, so an override that **removed** it gets it restored, and an override that **changed** it fails.
- Runtime queue labels and pod scheduler names are assertions over the `TrainingRuntime` dependency, which an operator may legitimately own. A missing or conflicting value **fails and is never silently repaired** — rewriting someone's runtime override would hide the disagreement rather than surface it. `TrainJob` `runtimePatches` are folded in when computing the effective values, for launcher and worker templates alike.
- An override that repoints `runtimeRef` at a runtime NVCRE was not given also fails: it cannot vouch for a runtime it cannot see.

To run against a different queue, create a new WorkloadRun with a different `gangScheduler`. Offline `nvcrectl workloadrun render` without `--platform` leaves overrides unresolved, so its output keeps `spec.gangScheduler` as a template and defers the check to the point where the overrides resolve.

For example, with `gangScheduler.queue: team-a`, an override that only adds an unrelated label is accepted:

```yaml
spec:
  overrides:
    - when:
        platform:
          equals: aws
      jobTemplate:
        spec:
          workloadMetadata:
            labels:
              cost-center: hpc
```

An override that moves the workload object to another queue is rejected, and `nvcrectl workloadrun render --platform aws` reports the conflict instead of writing a Workflow:

```yaml
spec:
  overrides:
    - when:
        platform:
          equals: aws
      jobTemplate:
        spec:
          workloadMetadata:
            labels:
              kai.scheduler/queue: team-b
```

```text
spec.jobTemplate.spec.workloadMetadata.labels["kai.scheduler/queue"]: conflicting label value "team-b", expected "team-a"
```

See [Workflow: accepted and conflicting overrides](workflow.md#accepted-and-conflicting-overrides) for the runtime-side cases.

## Status fields

| Field | Type | Description |
|-------|------|-------------|
| `conditions` | []Condition | Exclusive set: `InProgress`, `Succeeded`, `Failed`. Independent (additive): `ValidationFailed` — mirrored from the Workflow whenever any Job violated a performance threshold. When the threshold miss is the failure cause, `Failed` carries reason `WorkflowValidationFailed` so a threshold miss is distinguishable from an execution failure |
| `workflowRef` | WorkflowReference | Reference to the underlying `Workflow` resource |
| `detectedGPUArchitecture` | string | Auto-detected GPU type (e.g., `h100`, `gb200`) |
| `detectedPlatform` | string | Auto-detected CSP platform (e.g., `aws`, `gcp`, `azure`) |
| `resolvedGpusPerNode` | int32 | Final GPU count per node used for the workload |
| `resolvedFabric` | string | The network fabric the Workflow was rendered for, recorded only when `spec.fabric` is set or the target is AWS GB300 |
| `succeededNodesRef` | TypedLocalObjectReference | ConfigMap reference for the succeeded-nodes list |
| `failedNodesRef` | TypedLocalObjectReference | ConfigMap reference for the failed-nodes list |

Bandwidth and goodput measurement results are on the `BandwidthMeasurement` and `GoodputMeasurement` child resources, which reference this WorkloadRun's underlying Job via `spec.jobRef`.
