# Architecture Decision Records

Each record states one decision: the context that forced it, what was decided, and what
the decision costs. They are written before the code, not after it, and they are the
fastest way to learn why this repository is shaped the way it is.

Read the relevant record before you change the behaviour it describes. `CLAUDE.md` and
`AGENTS.md` both point here for that reason.

## Conventions

- The file name carries the number, and each record's heading matches it.
- ADR-000 is the full architecture record. ADR-001 is an abridged version of the same
  decision, kept for readers who want the short form.
- New records follow the structure in `CLAUDE.md`: Context, Decision, Implementation,
  Rationale, Consequences, Alternatives Considered, Notes, References.
- ADRs are not published on the docs site and are not in `docs/index.yml`. A page under
  `docs/` that cites one links it by GitHub URL,
  `https://github.com/NVIDIA/cluster-readiness-engine/blob/main/docs/designs/NNN-name.md`,
  because a relative `../designs/` link renders as "Page Not Found" on the site.
  `TestPublishedPagesLinkOnlyToPublishedPages` in `test/docspolicy/` enforces this.

## Index

| ADR | Title |
|---|---|
| 000 | [NVCRE Architecture for GPU Cluster Certification](000-adr.md) |
| 001 | [Architecture — NVCRE for GPU Cluster Certification](001-adr-abridged.md) |
| 002 | [Architecture — Layered CRD Hierarchy](002-layered-crd-hierarchy.md) |
| 003 | [Architecture — Strongly-Typed Workload Adapter Pattern](003-workload-adapter-pattern.md) |
| 004 | [Feature — CEL-Based Node Health Monitoring](004-cel-node-health-monitoring.md) |
| 005 | [Feature — LogProfile-Driven Goodput Measurement](005-logprofile-goodput-measurement.md) |
| 007 | [Feature — Topology-Aware Multi-Group Orchestration](007-topology-aware-orchestration.md) |
| 008 | [Feature — Checkpoint-Based Restart and State Recovery](008-checkpoint-restart.md) |
| 009 | [Feature — Adaptive Stall Detection](009-adaptive-stall-detection.md) |
| 010 | [Architecture — Certification Catalog with init() Registration](010-certification-catalog.md) |
| 012 | [Feature — Platform and GPU Architecture Overrides](012-platform-gpu-overrides.md) |
| 013 | [Architecture — Prometheus Metrics and Observability](013-prometheus-observability.md) |
| 014 | [Testing — envtest Integration Tests with Golden Files](014-integration-test-strategy.md) |
| 015 | [Feature — Auto-Created GoodputMeasurement from Job Spec](015-auto-created-goodput-measurement.md) |
| 016 | [NCCL All-Reduce Certification Catalog Entry](016-nccl-all-reduce-catalog.md) |
| 017 | [NCCL Bandwidth Measurement](017-nccl-bandwidth-measurement.md) |
| 018 | [NCCL Test Suite Catalog Entries](018-nccl-test-suite-catalog.md) |
| 019 | [Sequential Workflow Execution in Certification Controller](019-sequential-workflow-execution.md) |
| 021 | [Performance Threshold Enforcement (Pass/Fail Criteria)](021-performance-threshold-enforcement.md) |
| 023 | [Catalog Configurability — Remove Hardcoded Values, Add Certification-Level Config](023-catalog-configurability.md) |
| 024 | [YAML-Embedded Catalog — Replace Go Struct Literals with Embedded YAML Files](024-yaml-embedded-catalog.md) |
| 025 | [YAML Template Catalog — Replace Post-Parse Injection with Go Templates + Sprig](025-yaml-template-catalog.md) |
| 027 | [Kustomize-like Override UX](027-kustomize-override-ux.md) |
| 031 | [Platform-Aware NCCL Communication Benchmark Configuration](031-platform-aware-nccl-config.md) |
| 032 | [Orchestration Overrides](032-orchestration-overrides.md) |
| 034 | [Eliminate LifecycleSpec — Infer Dependency Scope and Ordering from References](034-inferred-dependency-lifecycle.md) |
| 035 | [Optional Legacy Kubeflow Training Operator Support](035-optional-legacy-kubeflow.md) |
| 038 | [Shell Installer Script for nvcrectl](038-installer-script.md) |
| 039 | [CLI Self-Upgrade Command](039-cli-self-upgrade.md) |
| 041 | [kubeadm-Style Init/Reset with Phases](041-kubeadm-style-init-reset.md) |
| 042 | [CLI Command for Running Certifications](042-certification-run.md) |
| 043 | [Per-Category nodesPerJob with Auto-Selection and Early Overlay Resolution](043-per-category-nodes-per-job.md) |
| 044 | [Full Certification Lifecycle in nvcrectl](044-nvcrectl-certification-lifecycle.md) |
| 045 | [Embedded Config and Go Client Apply in nvcrectl](045-nvcrectl-embedded-config.md) |
| 046 | [Shared Template Library for Catalog Entries](046-shared-template-library.md) |
| 047 | [Standardize NCCL Communication Entries on AWS EFA Configuration](047-standardize-nccl-aws.md) |
| 048 | [Embedded Trainer Manifests](048-embedded-trainer-manifests.md) |
| 049 | [Kind + KWOK End-to-End UAT Tests with e2e-framework](049-kind-kwok-uat-tests.md) |
| 050 | [Unified nvcrectl certification run Pipeline](050-nvcrectl-unified-run-pipeline.md) |
| 051 | [Tolerate All Taints and Avoid GPU Nodes for Controllers](051-tolerate-all-taints.md) |
| 052 | [Forced CLI Upgrade Check for Release Builds](052-forced-cli-upgrade.md) |
| 053 | [Ordered Dependency Deletion via Reverse Topological Sort](053-ordered-dependency-deletion.md) |
| 054 | [Multi-Scale NCCL Cluster Validation](054-multi-scale-nccl-validation.md) |
| 055 | [Adaptive Fault Isolation for NCCL Diagnostics](055-adaptive-fault-isolation.md) |
| 056 | [Cross-Boundary Probing for Infrastructure Fault Detection](056-cross-boundary-probing.md) |
| 057 | [DCGM Level-3 Diagnostics — A100 Configuration](057-dcgm-level3-a100.md) |
| 058 | [Mistral GB300 SKU Support (InfiniBand)](058-mistral-gb300-ib-support.md) |
| 059 | [WorkloadRun — Simplified Workload Execution API](059-workloadrun-simplified-api.md) |
| 060 | [Azure H100 Multi-Node NCCL Support](060-azure-h100-nccl-support.md) |
| 061 | [Remove Remediation Controller — Failed Node Attribution via Certification CR](061-nvcre-nvsentinel-remediation-decoupling.md) |
| 062 | [Succeeded Node Attribution via a Compressed ConfigMap](062-node-detail-propagation.md) |
| 063 | [Auto-Inject Tolerations from `target.taintSelectors`](063-taint-selector-tolerations.md) |
| 064 | [Helm Chart Distribution](064-helm-chart-distribution.md) |
| 065 | [nvcrectl Helm Install](065-nvcrectl-helm-install.md) |
| 066 | [Remove the `kubeJob` Workload Type](066-remove-kubejob-workload-type.md) |
| 067 | [`kubectl nvcrectl` Plugin Support and Full kubectl Flag Parity](067-kubectl-plugin-support.md) |
| 068 | [Offloading Inline Node Lists from the Workflow CR via Compressed ConfigMaps](068-group-nodes-compressed-configmap.md) |
| 069 | [cmd/ layout — kubernetes/kubernetes convention](069-cmd-layout.md) |
| 070 | [WorkloadRun MPI Transport-Layer Overrides for AWS GB300 (RoCE)](070-workloadrun-gb300-mpi-transport.md) |
| 071 | [Threshold Violation Reason Propagation into Report Surfaces](071-threshold-reason-propagation.md) |
| 072 | [Freeze GoodputMeasurement Status at Job Terminal State](072-goodput-terminal-freeze.md) |
| 073 | [Convergent `setup init` Retry After a Partial Kubeflow Trainer Install](073-setup-retry-convergence.md) |
| 074 | [Supply Chain Artifact and Verification Contract](074-supply-chain-attestation.md) |
| 075 | [On-Prem GB200/GB300 Override (Generic NVL72 Bare Metal)](075-onprem-gb200-gb300-override.md) |
| 076 | [Configurable Gang Scheduler Queue Label Key (Run:ai Support)](076-gang-scheduler-queue-label-key.md) |
| 077 | [Certification Workload Image Override](077-workload-image-override.md) |
| 078 | [Preserve Externally Managed JobSet Across setup init and reset](078-jobset-ownership.md) |
| 079 | [Declarative Labels for Generated Workload Objects](079-workload-object-labels.md) |
| 080 | [Phase Transition Events Across the Lifecycle Tiers](080-phase-transition-events.md) |
| 081 | [Support for Cordoned Node Selection](081-cordoned-node-selection.md) |
| 082 | [GPU Architecture Fallback from DRA ResourceSlices](082-gpu-architecture-resourceslice-fallback.md) |
| 083 | [Surface Runtime Scheduling Stalls as a First-Class Job Condition](083-scheduling-stall-visibility.md) |
| 084 | [A Read-Only MCP Server for Certification State](084-mcp-server.md) |
| 085 | [Nscale NKS Support on the DRA Stack](085-nscale-nks-dra-support.md) |
| 086 | [Lifecycle Status Metrics Read from the Cache, and the Timeout Write Is Exclusive](086-lifecycle-status-metrics-and-timeout-exclusivity.md) |
| 087 | [`mlnxPerNode: 0` As a Real Opt-Out, and OCI GB200 NIC Defaults](087-mlnx-per-node-zero-opt-out.md) |
| 088 | [OCI GB200 RoCE Overrides, and `rdmaDeviceAccess` for hostPath RDMA](088-oci-gb200-roce-and-rdma-device-access.md) |
| 089 | [Unpinned Single-Job Placement](089-unpinned-single-job-placement.md) |
| 090 | [Sharded Component Results and the Report Bundle](090-component-result-sharding.md) |
| 091 | [CUTLASS GEMM Per-GPU Burn-In as a `compute` Catalog Entry](091-compute-gemm-catalog-entry.md) |
| 092 | [Per-Namespace Write Access for the Controller](092-per-namespace-controller-rbac.md) |
| 093 | [MPI Workers Request `SYS_CHROOT`, and Readiness Means a Working SSH Session](093-mpi-worker-sshd-capability-and-session-probe.md) |
| 094 | [HGX B300 Architecture Defaults, an On-Prem x86 HGX NIC Override, and a Fallback Event for Unknown Architectures](094-hgx-b300-architecture-and-onprem-nic-override.md) |
| 095 | [Preserve Category Identity in Certification Watch Output](095-certification-watch-category-identity.md) |
| 096 | [Mokka GPU Simulation for Local Development and a UAT Runtime Lane](096-mokka-local-environment-and-uat-runtime-lane.md) |
| 097 | [Environment Variables on CategoryOptions](097-certification-category-env.md) |
| 098 | [`nvcrectl setup init` Takes Chart Values and Keeps Them Across Runs](098-setup-init-chart-values.md) |
| 099 | [Relay the Failure Attribution NVCRE Already Has, and Do Not Classify Causes from Log Text](099-failed-node-attribution-relay.md) |
| 100 | [One Fragment Owns Each Variable in a Composed NCCL Profile](100-catalog-env-fragment-ownership.md) |
| 101 | [Akamai LKE RTX PRO 6000 TCP Overrides](101-akamai-rtxpro6000-tcp.md) |
| 102 | [Cache Only NVCRE's Own Pods](102-scoped-pod-cache.md) |
| 103 | [Detect the OCI RDMA NetworkAttachmentDefinition Instead of Assuming `network-operator/sriov-net`](103-oci-rdma-network-detection.md) |
| 104 | [Multus Network Attachments Paired With Extended Resources](104-network-attachments.md) |
| 105 | [Every CRD Installs on Every Supported Kubernetes Minor, and No CEL Reads a Quantity](105-kubernetes-floor-and-crd-cel-cost-budget.md) |
| 106 | [Surface Workload Pods That Are Placed but Never Become Ready](106-workload-pods-not-ready.md) |
| 107 | [Publish the CRDs as a Separate `cluster-readiness-engine-crds` Chart](107-crds-chart.md) |
| 108 | [JUnit Certification Reports](108-junit-certification-reports.md) |
| 109 | [AWS RTX PRO 6000 Workload Overlays](109-aws-rtxpro6000-overlays.md) |
| 110 | [Select the Network Fabric with `spec.fabric`, Detection, and Today's Mapping as the Fallback](110-fabric-selection.md) |
| 111 | [Publish Final NCCL Bandwidth Metrics](111-final-measurement-metrics.md) |
| 112 | [Custom GPU Extended Resource Name on WorkloadRun (`spec.gpuResourceName`)](112-workloadrun-gpu-resource-name.md) |
| 113 | [Request RDMA NICs Through a DRA DeviceClass the User Names](113-dra-rdma-device-class.md) |
