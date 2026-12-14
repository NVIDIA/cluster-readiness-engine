# ADR-112: Custom GPU Extended Resource Name on WorkloadRun (`spec.gpuResourceName`)

> **Status:** Accepted

## Context

`WorkloadRun` builds a `TrainingRuntime` for its worker pods in `pkg/platform/runtime.go`. Both `defaultWorkerResources` (when `spec.resources` is omitted) and `withGPURequest` (when `spec.resources` is set) currently hardcode `nvidia.com/gpu`.

When a cluster's device plugin advertises GPUs under a custom extended resource name, or uses MIG mixed mode (for example `nvidia.com/mig-1g.10gb`), a `WorkloadRun` that requests that resource in `spec.resources` still receives an injected `nvidia.com/gpu: <gpusPerNode>` request and limit. The worker pod then requests both resources and stays `Pending` on nodes that only advertise the custom resource. The only workaround today is setting `nvidia.com/gpu: 0` in `spec.resources`.

Separately, `WorkloadRunReconciler` passes discovered nodes through `fabricNodes` -> `filterNodesByGPUCapacity`, which checks `node.Status.Allocatable["nvidia.com/gpu"]`. On a MIG mixed-mode node that advertises fewer whole `nvidia.com/gpu` than the requested MIG slice count, checking `nvidia.com/gpu` would falsely drop the node during fabric resolution.

## Decision

Add an optional `spec.gpuResourceName` field (`*string`) to `WorkloadRunSpec`, defaulting to `nvidia.com/gpu` when unset.

- Use the same Kubernetes extended-resource validation as `spec.nicResourceName` (max length 253, `<domain>/<name>` pattern, and a CEL rule rejecting the reserved `kubernetes.io` and `k8s.io` domains). Mirror the same check offline in `nvcrectl workloadrun` (`readWorkloadRun`).
- Thread `GpuResourceName` into `platform.RuntimeConfig` on both the controller reconcile path and the `nvcrectl workloadrun render` path.
- Parameterize `defaultWorkerResources` and `withGPURequest` on the resolved GPU resource name so `nvidia.com/gpu` is never injected when another resource name is selected.
- Check node capacity against the resolved GPU resource name in `WorkloadRun`'s `fabricNodes` helper.
- Keep `Workflow` CRD unchanged and keep `Certification` out of scope for this change.

## Implementation

- **API (`api/v1alpha1/workloadrun_types.go`)**: Add optional `GpuResourceName *string` to `WorkloadRunSpec` with the same `MaxLength=253`, extended-resource `Pattern`, and reserved-domain `XValidation` rule used by `NicResourceName`. No CEL rule touches a `resource.Quantity`, preserving the ADR-105 CRD cost budget. Regenerate CRDs (both chart copies) and deepcopy via `make manifests generate`.
- **Runtime builder (`pkg/platform/runtime.go`)**: Add `GpuResourceName string` to `RuntimeConfig` and resolve empty to `nvidia.com/gpu`.
  - When `spec.resources` is nil, `defaultWorkerResources` sets `requests` and `limits` for the resolved GPU resource to `gpusPerNode`.
  - When `spec.resources` is non-nil, `withGPURequest` leaves the block untouched if the resolved GPU resource is already present in `requests` or `limits` (including an explicit `0`); otherwise it deep-copies the block and sets the resolved GPU resource to `gpusPerNode` in both `requests` and `limits`.
  - Applies uniformly to `BuildTorchRuntime`, `BuildMPIRuntime`, and `BuildExecRuntime`.
- **Shared validation (`pkg/platform/network_attachments.go`)**: Extract `ValidateExtendedResourceName(field, name string) error` and reuse it for `networkAttachments[].resourceName` and offline `WorkloadRun` `gpuResourceName` validation in `pkg/workloadrun/workloadrun.go`.
- **Platform overrides (`pkg/platform/overrides.go`, `pkg/catalog/entries/_lib/deps/aws-rtxpro6000-efa-resources.yaml`)**: Add `GpuResourceName string` to `OverrideConfig` (and `catalog.templateData` so catalog entries continue to render `nvidia.com/gpu`) and render the resolved GPU resource name in `aws-rtxpro6000-efa-resources.yaml` instead of hardcoding `nvidia.com/gpu`.
- **Controller and CLI wiring**: Pass `spec.GpuResourceName` into `platform.RuntimeConfig` and `platform.OverrideConfig` in both `pkg/controller/workloadrun_controller.go` and `pkg/workloadrun/workloadrun.go`. Derive the effective per-node GPU count from `platform.EffectiveGPURequest(spec.Resources, gpusPerNode, gpuRes)` so rank counts (`numProcPerNode`, `mpirun -N`), platform overrides, and `fabricNodesForResource` all agree with an explicit `spec.resources` override (falling back to `gpusPerNode` for rank count when the explicit GPU request is `0`). For custom GPU resources, `WorkloadRunReconciler` also runs `filterNodesByResourceCapacity` before creating the `Workflow`, failing with a clear message if no node satisfies the request or excluding under-capacity nodes from the generated `Workflow` target (with an `InsufficientGPUCapacity` Warning event) so `Pinned` placement never assigns a job to an under-capacity host.
- **Docs**: Document `gpuResourceName` in `docs/api-reference/workloadrun.md`.

## Rationale

`withGPURequest` exists so a `WorkloadRun` that sets `spec.resources` only for CPU, memory, or NIC/hugepage resources does not accidentally lose its GPU request and fail inside CUDA. An explicit `spec.gpuResourceName` preserves that safety net while giving custom device plugins and MIG mixed-mode deployments a direct way to name their GPU resource.

This also lets users omit `spec.resources` completely when they only need `<gpuResourceName>: <gpusPerNode>`, matching how `spec.nicResourceName` pairs with `spec.mlnxPerNode`.

## Consequences

- Existing `WorkloadRun` manifests that omit `spec.gpuResourceName` and do not override `nvidia.com/gpu` in `spec.resources` render identically to before. When `spec.resources` explicitly sets `nvidia.com/gpu` to a count different from `gpusPerNode`, fabric capacity filtering and rank counts now follow that effective request rather than the higher `gpusPerNode`.
- `WorkloadRun` workloads targeting custom GPU extended resources or MIG profiles schedule cleanly without setting `nvidia.com/gpu: 0`, including on AWS RTX PRO 6000.
- Under-capacity nodes for a custom `gpuResourceName` are filtered out in `WorkloadRunReconciler` before `Workflow` creation so default `Pinned` placement never strands a group on a host with too few devices.
- `Certification` catalog entries are unaffected; custom GPU resource support for `Certification` remains a separate concern.

## Alternatives Considered

- **Suppress `nvidia.com/gpu` whenever `spec.resources` contains any extended resource**: Rejected. Extended resources in `spec.resources` commonly include non-GPU devices (`rdma/ib`, `vpc.amazonaws.com/efa`, `nvidia.com/mlnxnics`, hugepages). Suppressing `nvidia.com/gpu` for those would silently break GPU allocation.
- **Match only `nvidia.com/mig-*` prefixes**: Rejected. Covers MIG mixed mode but does not address arbitrary custom GPU extended resource names advertised by third-party or custom device plugins.
- **Add `gpuResourceName` to `Workflow` and `Certification` in the same change**: Rejected to keep the change minimal and scoped to issue #627; `Certification` hardcodes `nvidia.com/gpu` across 31 catalog templates and does not auto-inject it in Go code.

## Notes

- Offline `nvcrectl workloadrun render` validates `spec.gpuResourceName` with the same regex and reserved-domain rules as the CRD so invalid manifests fail offline as well as against an API server.
- Because `WorkloadRun.spec` is immutable after creation, `gpuResourceName` is immutable along with the rest of `spec`.

## References

- `api/v1alpha1/workloadrun_types.go`
- `pkg/platform/runtime.go`
- `pkg/controller/workloadrun_controller.go`
- `pkg/workloadrun/workloadrun.go`
- `docs/api-reference/workloadrun.md`
- https://github.com/NVIDIA/cluster-readiness-engine/issues/627
