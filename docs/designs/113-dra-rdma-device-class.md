# ADR-113: Request RDMA NICs Through a DRA DeviceClass the User Names

> **Status:** Proposed
> Run on hardware on B200 nodes with InfiniBand NICs from DraNet (see Notes). The other GPU architectures are render-verified only.

## Context

NVCRE gives the workers their RDMA NICs in four ways today:

- **An extended resource:** `nicResourceName` with `mlnxPerNode` devices per worker on the on-prem NVL72 and x86 HGX B200/B300 entries, detected when unset (ADR-075, ADR-094), and on Azure, Forge and TogetherAI in place of `nvidia.com/mlnxnics`.
- **Multus networks**, each paired with an extended resource: `networkAttachments` (ADR-104).
- **Host device nodes:** `rdmaDeviceAccess: hostPath` (ADR-088).
- **A DRA claim on a fixed DeviceClass:** `rdma.nscale.com` on Nscale (ADR-085), itself backed by DraNet (driver `dra.net`), and `roce.networking.k8s.aws` on AWS GB300 RoCE racks (ADR-110).

A cluster that hands out its NICs through DraNet under a DeviceClass of its own matches none of them. The communication entries render with GPUs only, NCCL finds no RDMA device (`NET/IB : No device found`) and runs over sockets, and the run passes unless a bandwidth threshold is set: the certification reports as a pass the failure it is meant to catch.

Issue #630 describes such a cluster: KubeVirt VM workers, which platform detection maps to on-prem, with GPUs from DRA through a DeviceClass with `extendedResourceName` and InfiniBand rails from DraNet under the DeviceClass `dranet-rdma`. Such nodes can also carry RoCE storage NICs that are `dra.net` RDMA devices too, and DraNet moves a claimed Ethernet NIC's netdev into the pod, so a claim on every RDMA device would cut the node's storage while the test runs. A hand-rendered Workflow with a ResourceClaimTemplate on the class ran NCCL on InfiniBand, but it must be re-rendered on every NVCRE upgrade and cannot use `nodesPerJob`, `testScale`, `repeatCount` or `diagnose`.

## Decision

1. **Two optional fields in `CategoryOptions`**, settable at the spec level and per category like `nicResourceName`:
   - `rdmaDeviceClassName`: the DeviceClass to claim the NICs from, a DNS subdomain.
   - `rdmaDeviceSelector`: a CEL expression placed verbatim in the claim's `selectors[].cel.expression`, such as `device.attributes["dra.net"].rdmaDevice == "mlx5_0"` to pick one port. NVCRE does not compile it. The API server accepts at most 10240 bytes (`CELSelectorExpressionMaxLength`) and a CRD `maxLength` counts characters, so the controller and `nvcrectl` also check the byte length.

2. **What renders.** The six entries that cross a NIC, as on Nscale (`communication/nccl-all-reduce`, `nccl-all-gather`, `nccl-alltoall` and `nccl-loopback`, and `training/nemotron5-8b` and `nemotron5-56b`), render a ResourceClaimTemplate `<entry>-rdma` with one request `rdma` for `mlnxPerNode` devices of the class, with the selector when set, and attach it as the claim `rdma` to the pod and worker container of the `node` replicated job. The MPI launcher gets no claim, the GPU request stays, and no NCCL environment or toleration is added; the architecture's own on-prem block, if any, decides those. `diagnostics/dcgm-level4` runs on the host network and `nccl-loopback-nvswitch` exercises NVLink only, so neither claims anything (ADR-085 decision 9).

3. **The count is `mlnxPerNode`, and it must be above 0.** It already means "NICs per node" and sizes Nscale's claim. ADR-087 makes `mlnxPerNode: 0` the opt-out from a NIC request NVCRE adds on its own, but a class is the user asking for NICs. A category whose merged options set a class and whose count resolves to 0, explicitly or by default (Vera Rubin NVL72 and RTX PRO 6000), fails the Certification with `RDMADeviceClassValidationFailed`. With no known GPU architecture the check stands aside, so the missing architecture is what gets reported.

4. **On-prem only, on every GPU architecture.** The block matches `platform: onprem` with no `gpuArchitecture`: how a cluster hands out its NICs is a property of the cluster, the reasoning ADR-088 applies to `rdmaDeviceAccess`. On any other platform the Certification fails with `RDMADeviceClassValidationFailed`. These checks, the selector's byte length and the conflict of Decision 5 run before the first category starts, for every category whose options resolve a class, including those whose entries render no claim.

5. **Exclusions and the merge across levels**, following the other NIC wirings:
   - In one options block the class is mutually exclusive with `nicResourceName`, `networkAttachments` and `rdmaDeviceAccess: hostPath`, and the selector requires the class: four CRD rules on `CategoryOptions`.
   - A per-category class replaces a spec-level `nicResourceName` or `networkAttachments`, and the reverse. The class and the selector are replaced as a pair.
   - A `hostPath` and a class on different levels meet only in the merged options, which, as for `networkAttachments` (ADR-104), fails the Certification with `WorkflowValidationFailed`.
   - NIC resource detection (ADR-075) is skipped when the merged options set a class.

6. **One block, last in each entry's override list.** The six entries call `_lib/overrides/dra-rdma.yaml` after their last override. The block renders nothing unless the class is set and the count is positive, so every other render and its `applied-overrides` record stay byte-identical, and appended last, as ADR-110 did for the AWS GB300 EFA arm, it moves no existing block's index. The claim lands beside the ComputeDomain claim on GB200, GB300 and Vera Rubin NVL72.

7. **`spec.fabric` does not change the claim.** On-prem has no fabric default, and no on-prem override matches on `when.fabric`.

8. **Per-job copies keep the class and the selector.** The Workflow renames strings in job-scoped dependencies when it copies them per job, and a class such as `rdma` can equal one of those strings. The rename leaves DeviceClass names and selector expressions as written (ADR-034, 2026-12-22 amendment); the integration case `certification-onprem-b200-dra-rdma-class-named-rdma` pins it.

9. **Workflow names.** `categoryOptionsSuffix` gains a `dra<hash8>` token over the class and the selector, length-prefixed as `envToken` is, so two categories that differ only there do not share a Workflow.

10. **`nvcrectl` applies the same rules offline.** `readCertification` mirrors the CRD rules, and `certification render` runs the checks of Decision 4 for the platform it renders for. `--dry-run` also submits the ResourceClaimTemplate as a server-side dry run, the one place a selector the API server rejects shows up before a run.

## Implementation

- **`api/v1alpha1/certification_types.go`:** the two fields and four type-level CEL rules that read only `has()` or the `rdmaDeviceAccess` enum, so the cost stays flat under the 64-category list (ADR-105).
- **`pkg/catalog`:** `BuildConfig` and `TemplateData` gain the two values. `_lib/deps/dra-rdma.yaml` holds the ResourceClaimTemplate and the TrainingRuntime patch, modelled on `nscale-gpu-rdma.yaml`, and `_lib/overrides/dra-rdma.yaml` is the gated block. The class and the selector are rendered with `printf "%q"`, so a class such as `yes` or `1234` stays a string and the selector's quotes and newlines survive.
- **`pkg/controller/rdma_device_class.go`:** `CheckRDMADeviceClass` (Decisions 3 and 4), `CheckResolvedRDMADeviceClass` (Decision 5), `OptionsOwnNICWiring` and the name token. `ResolveOptions` applies the replacement rules, and `prepareCategoryBuild` runs the checks once the platform and GPU architecture are known, through `specValidationFailure`, which `FabricValidationFailed` now shares.
- **`pkg/certification`:** the offline checks of Decision 10.
- **No new RBAC.** `resourceclaimtemplates` is already in `run-role.yaml` for the Nscale and AWS GB300 claims, and NVCRE reads no DeviceClass or ResourceSlice.

## Rationale

- **It generalises a shape NVCRE already ships:** the RDMA half of ADR-085's Nscale fragment with the class made configurable, with the same template and claim names, merge path and count.
- **The selector is passed through, not modelled.** DraNet's attributes are the driver's vocabulary, and other DRA NIC drivers publish others. A verbatim CEL expression lets a site say "these rails, not my storage NICs" without NVCRE learning any driver.
- **On-prem only keeps the rule simple.** A second wiring beside another platform's own would raise questions with no measured answer: which request wins, whether NCCL's environment still names the right HCAs, and on Nscale a collision on the claim name.
- **Every architecture, because the class is a cluster property.** Limiting it to the ADR-075 and ADR-094 architectures would shut out the Hopper fleets the same DraNet clusters run.

## Consequences

- **Every existing render is unchanged**, override indices included.
- **On-prem H100, H200, A100, L40, L40S and RTX PRO 6000 get an on-prem patch for the first time**, only the claim and only when the field is set.
- **A missing DeviceClass is not caught up front.** A class the cluster does not define, or fewer matching devices on a node than `mlnxPerNode`, leaves the worker pods Pending; the Job reports `WorkloadSchedulingBlocked` (ADR-083) and `timeoutPerJob` fails it.
- **A selector that does not compile is retried without bound.** The API server refuses the per-job ResourceClaimTemplate, and the Workflow controller retries the creation as for any job-scoped dependency refused as invalid, so the Workflow stays `InProgress`. `nvcrectl certification render --dry-run` reports the refusal before a run. Failing the Workflow on such a refusal is a follow-up.
- **GPUs and NICs are not aligned.** The NICs are a claim of their own, so the scheduler picks them without regard to PCIe locality; aligning them needs one claim with a `matchAttribute` constraint.
- **Keeping Ethernet NICs out is the site's job**, with a selector.
- **Transport fallback and down ports are still not detected.** As ADR-104 notes, a run whose claimed devices are unusable can fall back to `NET/Socket` and pass without a bandwidth threshold, and a port down on the fabric side is still allocated.
- **WorkloadRun is not covered**; the same fields there are a follow-up. `nvcrectl certification run` gains no flag, as it has none for `nicResourceName`.

## Alternatives Considered

- **Reuse `nicResourceName`**, reading a value without a slash as a DeviceClass. One field would carry two pod-spec shapes, detection would apply to one meaning only, and the resource name pattern would have to be loosened.
- **Express it through `spec.fabric` (ADR-110).** The fabric says what NCCL runs over, not how the pod gets the device, and one DraNet class can hand out InfiniBand and RoCE rails alike. A class name would still be needed, and `spec.fabric` is spec level only.
- **Detect the class from `dra.net` ResourceSlices.** It would change renders on clusters that run DraNet today, would have to choose or synthesise a DeviceClass, and would claim storage NICs that are RDMA devices too; offline render has no slices to read. It can follow as an opt-in.
- **A third `rdmaDeviceAccess` value, `dra`.** The class still needs a field for its name, so the enum value would only repeat what that field's presence says.
- **NVCRE compiles the selector** with `k8s.io/dynamic-resource-allocation/cel`. The CEL environment depends on the Kubernetes version, so NVCRE's verdict could disagree with the cluster's; `render --dry-run` asks the cluster itself.

## Notes

- **Hardware.** `nccl-all-reduce` on Kubernetes v1.36.5, two KubeVirt VM nodes on one GPU host, DraNet v1.5.0 (`dranet-rdma`), NCCL 2.29.2, `nodesPerJob: 2`:
  - Fields unset (2 B200s per node): `Socket` transport, 0.63 GB/s bus bandwidth, and the Certification Succeeded.
  - Class, `mlnxPerNode: 2` (2 NDR ports per node): `IBext_v11` with GPUDirect RDMA over both ports, 144.2 GB/s bus bandwidth (96.1 GB/s algorithm bandwidth, about 96% of two NDR ports). An earlier run with one port down on the fabric side was still allocated that port and passed at 72.5 GB/s.
  - Plus `rdmaDevice == "mlx5_0"`, `mlnxPerNode: 1`: 73.5 GB/s bus bandwidth; the 49.0 GB/s algorithm bandwidth is about 98% of one NDR port (50 GB/s).
  - No node had RoCE storage NICs, so the `ifName` selector in the docs was not exercised.
- The Nscale claim and this one share the template name `<entry>-rdma` and the claim name `rdma` on purpose; the platform check means they never render together.
- This ADR follows the flat fields issue #630 proposed; the shape is open to change in review.

## References

- [Issue #630](https://github.com/NVIDIA/cluster-readiness-engine/issues/630): Request RDMA NICs through a configurable DRA DeviceClass (DraNet)
- ADR-034 (per-job dependency renaming), ADR-075 (on-prem NIC resource and detection), ADR-083 (scheduling stalls), ADR-085 (Nscale NKS on the DRA stack), ADR-087 (`mlnxPerNode: 0`), ADR-088 (`rdmaDeviceAccess`), ADR-094 (HGX B300), ADR-104 (network attachments), ADR-105 (CRD CEL cost budget), ADR-110 (fabric selection)
- Kubernetes Dynamic Resource Allocation: device selectors and `CELSelectorExpressionMaxLength` in `k8s.io/api/resource/v1`
- DraNet, the `dra.net` DRA driver for network devices
