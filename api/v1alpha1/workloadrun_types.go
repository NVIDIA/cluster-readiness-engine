// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WorkloadRun condition types. Only one of InProgress, Succeeded, or Failed
// can be True at any given time.
const (
	// WorkloadRunInProgress indicates the WorkloadRun is currently running.
	WorkloadRunInProgress = "InProgress"

	// WorkloadRunSucceeded indicates the WorkloadRun has completed successfully.
	WorkloadRunSucceeded = "Succeeded"

	// WorkloadRunFailed indicates the WorkloadRun has failed.
	WorkloadRunFailed = "Failed"

	// WorkloadRunValidationFailed indicates that one or more performance thresholds
	// were not met. This condition is independent of the execution state conditions.
	WorkloadRunValidationFailed = "ValidationFailed"
)

// FrameworkSpec is a discriminated union of workload framework types.
// Exactly one field must be set.
//
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:MaxProperties=1
type FrameworkSpec struct {
	// torch runs distributed training via torchrun.
	// Auto-generates a PyTorch TrainingRuntime with torch mlPolicy,
	// numProcPerNode, GPU resources, and shared memory.
	// +optional
	Torch *TorchFramework `json:"torch,omitempty"`

	// mpi runs MPI-based workloads (e.g., NCCL tests).
	// Auto-generates an MPI TrainingRuntime with launcher+worker pattern,
	// SSH auth, IPC_LOCK capability, and readiness probes.
	// +optional
	MPI *MPIFramework `json:"mpi,omitempty"`

	// exec runs an arbitrary command directly.
	// Auto-generates a simple TrainingRuntime with a single replicatedJob.
	// +optional
	Exec *ExecFramework `json:"exec,omitempty"`
}

// TorchFramework configures distributed training via torchrun.
//
// +kubebuilder:validation:XValidation:rule="!(has(self.script) && has(self.module))",message="script and module are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="has(self.script) || has(self.module)",message="either script or module must be set"
type TorchFramework struct {
	// script is the path to run (torchrun <script>).
	// Mutually exclusive with module.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Script string `json:"script,omitempty"`

	// module is the Python module to run (torchrun -m <module>).
	// Mutually exclusive with script.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Module string `json:"module,omitempty"`

	// args are additional arguments passed to the script or module.
	// +optional
	Args []string `json:"args,omitempty"`
}

// MPIFramework configures MPI-based workloads.
type MPIFramework struct {
	// binary is the MPI binary to run (e.g., "/usr/local/bin/all_reduce_perf_mpi").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Binary string `json:"binary"`

	// args are arguments to the MPI binary (e.g., ["-b", "8", "-e", "32G"]).
	// +optional
	Args []string `json:"args,omitempty"`

	// mpiArgs are extra arguments to mpirun itself (e.g., ["--allow-run-as-root"]).
	// Standard args (--mca plm_rsh_args, -x NCCL vars) are auto-injected.
	// +optional
	MpiArgs []string `json:"mpiArgs,omitempty"`

	// mpiImplementation is the MPI implementation to use.
	// Default: "OpenMPI".
	// +optional
	// +kubebuilder:default="OpenMPI"
	MpiImplementation string `json:"mpiImplementation,omitempty"`

	// mpirunPath is the path to the mpirun binary in the container image.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	MpirunPath string `json:"mpirunPath"`
}

// ExecFramework configures arbitrary command execution.
type ExecFramework struct {
	// command is the entrypoint array (e.g., ["/bin/bash", "/config/train.sh"]).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	Command []string `json:"command"`

	// args are arguments to the command.
	// +optional
	Args []string `json:"args,omitempty"`
}

// WorkloadConfig provides model configuration data to the workload.
//
// +kubebuilder:validation:XValidation:rule="!(has(self.inline) && has(self.configMapRef))",message="inline and configMapRef are mutually exclusive"
type WorkloadConfig struct {
	// inline specifies config data as key-value pairs (filename -> content).
	// Creates a ConfigMap and mounts it at /config.
	// +optional
	Inline map[string]string `json:"inline,omitempty"`

	// configMapRef references an existing ConfigMap by name.
	// Mounted at /config.
	// +optional
	ConfigMapRef *corev1.LocalObjectReference `json:"configMapRef,omitempty"`
}

// WorkloadRunCheckpoint configures checkpoint storage for the workload.
type WorkloadRunCheckpoint struct {
	// storageSize is the PVC size (e.g., "10Ti", "500Gi").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?)(Ki|Mi|Gi|Ti|Pi|Ei)?$`
	StorageSize string `json:"storageSize"`

	// storageClassName is the StorageClass to use. Defaults to cluster default.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`

	// maxRestarts is how many times to restart from checkpoint on failure.
	// Default: 0.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxRestarts *int32 `json:"maxRestarts,omitempty"`
}

// WorkloadOrchestration controls how nodes are grouped and tested.
type WorkloadOrchestration struct {
	// testScale controls the node grouping strategy.
	//   - "intra-node": each node tested independently (numNodes=1 per job)
	//   - "intra-rack": one job per topology domain (nvidia.com/gpu.clique)
	//   - "full-scale" (default): every target node is covered by some job, in
	//     groups of numNodes. To run a single job of numNodes and leave the rest
	//     of the fleet untouched, set placement: Unpinned.
	// +optional
	// +kubebuilder:validation:Enum=intra-node;intra-rack;full-scale
	TestScale string `json:"testScale,omitempty"`

	// placement controls whether jobs are pinned to specific nodes.
	//   - "Pinned" (default): every target node is partitioned into groups of
	//     numNodes and each job is pinned to its group by hostname.
	//   - "Unpinned": exactly one job of exactly numNodes nodes runs, no matter
	//     how many nodes the target matches, with no hostname pinning. The
	//     scheduler places the pods, constrained to the target by node affinity.
	//
	// Incompatible with testScale: intra-node and intra-rack, which ask for a
	// different number of jobs. See ADR-089.
	// +optional
	// +kubebuilder:validation:Enum=Pinned;Unpinned
	Placement string `json:"placement,omitempty"`

	// repeatCount runs the entire orchestration N times. Default: 1.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RepeatCount *int32 `json:"repeatCount,omitempty"`

	// maxConcurrent limits the number of simultaneously running jobs.
	// 0 means unlimited. Default: 0.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxConcurrent *int32 `json:"maxConcurrent,omitempty"`

	// timeoutPerJob is the maximum time to wait for each job to complete.
	// Accepts Go duration strings (e.g., "30m", "1h"). Default: "1h".
	// +optional
	TimeoutPerJob string `json:"timeoutPerJob,omitempty"`
}

// WorkloadRunSpec defines the desired state of WorkloadRun.
// +kubebuilder:validation:XValidation:rule="!has(self.networkAttachments) || !has(self.nicResourceName)",message="networkAttachments and nicResourceName are mutually exclusive"
type WorkloadRunSpec struct {
	// target specifies which nodes to run the workload on.
	// When omitted, all GPU nodes (nvidia.com/gpu.present=true) are selected.
	// GPU architecture and CSP platform are auto-detected from target nodes.
	// +optional
	Target *TargetSpec `json:"target,omitempty"`

	// image is the container image for the workload.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// framework specifies how to run the workload.
	// Exactly one of torch, mpi, or exec must be set.
	// +kubebuilder:validation:Required
	Framework FrameworkSpec `json:"framework"`

	// numNodes is the number of nodes to use for the workload.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	NumNodes int32 `json:"numNodes"`

	// config provides model configuration data.
	// When inline is specified, a ConfigMap is created and mounted at /config.
	// When configMapRef is specified, the referenced ConfigMap is mounted at /config.
	// On the mpi framework the mount is on the worker pods, where the ranks run,
	// and read-only on the launcher pod, where mpirun runs.
	// +optional
	Config *WorkloadConfig `json:"config,omitempty"`

	// gpusPerNode overrides the auto-detected GPU count per node.
	// If not specified, derived from GPU architecture (8 for H100/A100, 4 for GB200/GB300).
	// +optional
	// +kubebuilder:validation:Minimum=1
	GpusPerNode *int32 `json:"gpusPerNode,omitempty"`

	// gpuResourceName sets the Kubernetes extended resource name requested for
	// GPU devices on workload containers (for example, a custom device plugin
	// resource or a MIG profile such as "nvidia.com/mig-1g.10gb"). When unset,
	// defaults to "nvidia.com/gpu".
	//
	// When spec.resources is omitted, this resource is requested at gpusPerNode.
	// When spec.resources is set, this resource is filled in at gpusPerNode only
	// if it is not already named in spec.resources.requests or limits (including
	// an explicit zero), and nvidia.com/gpu is not injected when another name is
	// selected.
	//
	// The value must be a fully qualified extended resource name: a
	// DNS-subdomain domain, a slash, and a name segment of at most 63
	// characters; the reserved kubernetes.io and k8s.io domains (including
	// their subdomains) are rejected, matching what Kubernetes accepts as an
	// extended resource.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/[a-zA-Z0-9]([-A-Za-z0-9_.]{0,61}[a-zA-Z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="!self.contains('kubernetes.io/') && !self.startsWith('k8s.io/') && !self.contains('.k8s.io/')",message="gpuResourceName must not use the reserved kubernetes.io or k8s.io domains"
	GpuResourceName *string `json:"gpuResourceName,omitempty"`

	// mlnxPerNode overrides the auto-detected Mellanox NIC count per node.
	// Used by platforms with InfiniBand or RoCE networking (Azure, OCI, TogetherAI).
	// If not specified, derived from GPU architecture and platform via the
	// catalog's gpu-defaults.yaml.
	// Setting it to 0 is an opt-out, not a request for zero devices: the Azure
	// and TogetherAI overrides stop requesting their NIC resource
	// (nvidia.com/mlnxnics, or nicResourceName when set) altogether rather than
	// emitting a count of zero.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MlnxPerNode *int32 `json:"mlnxPerNode,omitempty"`

	// nicResourceName sets the Kubernetes extended resource name of the RDMA
	// NIC devices requested on workload containers for on-prem GB200/GB300 and
	// x86 HGX B200/B300 targets (e.g., "rdma/ib", "nvidia.com/mlnxnics"); the
	// name depends on the RDMA device plugin the site runs, and the
	// per-container count comes from mlnxPerNode. When unset, the controller
	// auto-detects the name on those targets: a single candidate resource
	// (rdma/* or nvidia.com/mlnxnics) allocatable at the resolved
	// mlnxPerNode count on every target node is requested; zero or several
	// qualifying candidates inject nothing and emit a NICResourceDetection
	// event explaining what was found. On Azure and TogetherAI, whose platform
	// overrides request a NIC resource, the field replaces the default
	// nvidia.com/mlnxnics name (for example rdma/hca_shared_devices_a from
	// the Network Operator's shared RDMA device plugin); the name is not
	// auto-detected there. Offline nvcrectl render (without
	// --dry-run) has no cluster to inspect and uses only this field. The
	// value must be a fully qualified extended resource name: a
	// DNS-subdomain domain, a slash, and a name segment of at most 63
	// characters; the reserved kubernetes.io and k8s.io domains (including
	// their subdomains) are rejected, matching what Kubernetes accepts as an
	// extended resource.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/[a-zA-Z0-9]([-A-Za-z0-9_.]{0,61}[a-zA-Z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="!self.contains('kubernetes.io/') && !self.startsWith('k8s.io/') && !self.contains('.k8s.io/')",message="nicResourceName must not use the reserved kubernetes.io or k8s.io domains"
	NicResourceName *string `json:"nicResourceName,omitempty"`

	// networkAttachments attaches the workload's worker pods to Multus
	// secondary networks and requests the extended resource behind each one
	// (issue #400), for fabrics that expose one resource and one
	// NetworkAttachmentDefinition per rail, such as Spectrum-X RoCE. The
	// networks are written to the worker pod's k8s.v1.cni.cncf.io/networks
	// annotation in list order, which decides which network becomes net1, net2
	// and so on, and each entry requests one unit of its resourceName on the
	// worker container. Multus finds each network's device through the
	// resourceName its NetworkAttachmentDefinition declares, so an entry's
	// resourceName must be that resource. The list is mutually exclusive with
	// nicResourceName and disables NIC resource auto-detection. A platform NIC
	// request the WorkloadRun overrides render without Multus stays alongside
	// the attachments, and an entry on that same resource adds to it. Set
	// mlnxPerNode: 0 to drop the platform request, which a site whose Multus
	// networks are those same NICs needs so that only the listed entries are
	// requested. spec.overrides apply
	// after the list, as they do after every other field, so an override that
	// sets the networks annotation or one of these resources on the runtime
	// replaces it. At most 16 entries.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	NetworkAttachments []NetworkAttachment `json:"networkAttachments,omitempty"`

	// imagePullSecrets references secrets for pulling the container image.
	// They apply to every pod of the run: the node pods on every framework and,
	// on the mpi framework, the launcher pod as well.
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// env specifies additional environment variables for the workload container.
	// These are merged with auto-detected NCCL/platform env vars.
	// User-specified values take precedence over auto-detected values.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// volumes defines additional volumes for the workload pods: the node pods on
	// the torch and exec frameworks, and the worker pods on the mpi framework,
	// where the ranks run. The mpi launcher pod gets none of them.
	// A shared-memory volume (/dev/shm) is always auto-created. The names dshm and
	// config-volume, on mpi mpi-ssh-auth, and on torch and exec
	// kubeflow-trainer-token, are reserved for the built-in volumes and rejected.
	// +optional
	Volumes []corev1.Volume `json:"volumes,omitempty"`

	// volumeMounts defines additional volume mounts for the workload container:
	// the node container on the torch and exec frameworks, and the worker pods'
	// node container on the mpi framework, where the ranks run. The mpi launcher
	// container gets none of them. The paths /dev/shm, /config when config is
	// set, on mpi /tmp/mpi-ssh-raw and /root/.ssh, and on torch and exec
	// /var/run/secrets/kubeflow/trainer, are reserved for the built-in mounts
	// and rejected, the SSH and token directories together with every path
	// below them, as is a mount that names config-volume when config is not
	// set.
	// +optional
	VolumeMounts []corev1.VolumeMount `json:"volumeMounts,omitempty"`

	// enableMNNVL explicitly controls Multi-Node NVLink (NCCL_MNNVL_ENABLE).
	// If nil, auto-detected from GPU architecture (enabled for GB200/GB300).
	// +optional
	EnableMNNVL *bool `json:"enableMNNVL,omitempty"`

	// fabric selects the inter-node network fabric the platform overrides
	// render for: efa, ib, roce or tcpxo (ADR-110). When set, it is
	// validated against the target nodes, and a mismatch fails the WorkloadRun
	// with FabricValidationFailed: efa needs vpc.amazonaws.com/efa
	// allocatable on every target node, roce on AWS needs RoCE devices from
	// the dra.networking.k8s.aws DRA driver on every target node, and the
	// value must be one NVCRE renders on the detected platform and GPU
	// architecture. When unset, the fabric is detected on AWS GB300 and is
	// otherwise the platform default.
	// +optional
	Fabric Fabric `json:"fabric,omitempty"`

	// checkpoint configures checkpoint storage. When set, provisions a PVC
	// and enables checkpoint-based restart.
	// +optional
	Checkpoint *WorkloadRunCheckpoint `json:"checkpoint,omitempty"`

	// resources overrides GPU/memory/CPU resource requests and limits for the
	// workload container. If not specified, GPU resources (gpuResourceName, or
	// nvidia.com/gpu when unset) are auto-set from gpusPerNode.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// initContainers specifies init containers to run before the workload, in
	// the node pods on the torch and exec frameworks and in the worker pods on
	// the mpi framework. The mpi launcher pod keeps only its built-in init
	// container. The name node is reserved for the workload container and
	// rejected.
	// +optional
	InitContainers []corev1.Container `json:"initContainers,omitempty"`

	// orchestration controls how nodes are grouped and tested.
	// +optional
	Orchestration *WorkloadOrchestration `json:"orchestration,omitempty"`

	// thresholds defines performance pass/fail criteria as CEL expressions.
	// Keys are metric names (e.g., "busBandwidthGBps", "avgTFLOPsPerGPU").
	// Values are CEL expressions using a `value` variable (e.g., "value >= 900").
	// +optional
	Thresholds map[string]string `json:"thresholds,omitempty"`

	// goodputMeasurement enables training goodput tracking.
	// When set, a GoodputMeasurement resource is auto-created for each Job.
	// +optional
	GoodputMeasurement *GoodputMeasurementConfig `json:"goodputMeasurement,omitempty"`

	// bandwidthMeasurement enables NCCL bandwidth tracking.
	// When set, a BandwidthMeasurement resource is auto-created for each Job.
	// +optional
	BandwidthMeasurement *BandwidthMeasurementConfig `json:"bandwidthMeasurement,omitempty"`

	// overrides allows advanced users to inject additional CSP/GPU-specific patches.
	// These are appended to the auto-generated platform overrides on the Workflow.
	// +optional
	Overrides []OverrideSpec `json:"overrides,omitempty"`

	// gangScheduler opts workload pods into a gang-aware scheduler such as KAI Scheduler.
	// When set, schedulerName is injected into every pod template and the queue label
	// is applied so the scheduler holds all pods until the full gang can be placed.
	// The resolved queue also lands on the generated workload object's labels,
	// which is where KAI Scheduler and Kubeflow Trainer document it.
	// +optional
	GangScheduler *GangSchedulerSpec `json:"gangScheduler,omitempty"`

	// workloadMetadata sets labels on the workload object the generated Job
	// creates (today a Kubeflow TrainJob). Use it to place the workload in a
	// Kueue local queue with kueue.x-k8s.io/queue-name, or for any other
	// integration keyed on the submitted object's labels. It is copied into
	// the generated Workflow's spec.jobTemplate.spec.workloadMetadata.
	//
	// These labels are not pod labels. When gangScheduler is also set, its
	// resolved queue label is added here too; supplying the same key with a
	// different value is a conflict and fails.
	// +optional
	WorkloadMetadata *WorkloadMetadata `json:"workloadMetadata,omitempty"`
}

// GangSchedulerSpec configures gang scheduling for WorkloadRun pods.
type GangSchedulerSpec struct {
	// schedulerName is the name of the gang-aware scheduler to use (e.g. "kai-scheduler").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	SchedulerName string `json:"schedulerName"`

	// queue is the scheduler queue to submit the workload to.
	// Defaults to "default-queue" if not specified.
	// When non-empty, must be a valid Kubernetes label value: at most 63 characters,
	// beginning and ending with an alphanumeric character, and containing only
	// alphanumerics, hyphens, underscores, or dots.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^$|^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	Queue string `json:"queue,omitempty"`

	// queueLabelKey is the label key the queue name is written under, for
	// schedulers that read a different label than KAI Scheduler does.
	// Defaults to "kai.scheduler/queue" if not specified. Set it to
	// "runai/queue" (with schedulerName "runai-scheduler") on clusters running
	// the NVIDIA Run:ai platform.
	// When non-empty, must be a valid Kubernetes label key (qualified name): an
	// optional DNS-subdomain prefix of at most 253 characters followed by "/",
	// then a name of at most 63 characters beginning and ending with an
	// alphanumeric character and containing only alphanumerics, hyphens,
	// underscores, or dots.
	// +optional
	// +kubebuilder:validation:MaxLength=317
	// +kubebuilder:validation:Pattern=`^$|^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[a-zA-Z0-9]([-a-zA-Z0-9_.]{0,61}[a-zA-Z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self.contains('/') ? self.split('/')[0].size() <= 253 : true",message="queueLabelKey prefix must be at most 253 characters"
	// +kubebuilder:validation:XValidation:rule="self != 'app.kubernetes.io/managed-by' && !self.startsWith('nvcre.nvidia.com/')",message="queueLabelKey must not use the controller-owned key app.kubernetes.io/managed-by or any key under the nvcre.nvidia.com/ prefix"
	QueueLabelKey string `json:"queueLabelKey,omitempty"`
}

// WorkloadRunStatus defines the observed state of WorkloadRun.
type WorkloadRunStatus struct {
	// conditions represent the current state of the WorkloadRun.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// workflowRef references the Workflow created by this WorkloadRun.
	// +optional
	WorkflowRef *WorkflowReference `json:"workflowRef,omitempty"`

	// detectedPlatform is the auto-detected CSP platform (e.g., "aws", "gcp", "azure").
	// +optional
	DetectedPlatform string `json:"detectedPlatform,omitempty"`

	// detectedGPUArchitecture is the auto-detected GPU type (e.g., "h100", "gb200").
	// +optional
	DetectedGPUArchitecture string `json:"detectedGPUArchitecture,omitempty"`

	// resolvedGpusPerNode is the final GPU count per node used for the workload.
	// +optional
	ResolvedGpusPerNode int32 `json:"resolvedGpusPerNode,omitempty"`

	// resolvedFabric is the network fabric the Workflow was rendered for:
	// spec.fabric when set, otherwise the detected fabric or the platform
	// default (ADR-110). It is recorded only where the fabric chose the
	// render: when spec.fabric is set, or on AWS GB300.
	// +optional
	ResolvedFabric Fabric `json:"resolvedFabric,omitempty"`

	// succeededNodesRef references the ConfigMap holding the underlying Workflow's
	// succeeded-nodes list (comma-separated node names).
	// +optional
	SucceededNodesRef *corev1.TypedLocalObjectReference `json:"succeededNodesRef,omitempty"`

	// failedNodesRef references the ConfigMap holding the underlying Workflow's
	// failed-nodes list (name, reason, message).
	// +optional
	FailedNodesRef *corev1.TypedLocalObjectReference `json:"failedNodesRef,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// WorkloadRun is the Schema for the workloadruns API.
// It provides a simplified interface for running training, MPI, or arbitrary
// workloads on GPU clusters with automatic CSP and GPU architecture adaptation.
type WorkloadRun struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of WorkloadRun.
	// The entire spec is immutable after creation: once status.workflowRef is
	// set the controller only mirrors the existing Workflow and never rebuilds
	// it, so accepting edits would silently ignore them. To run with different
	// inputs, delete the WorkloadRun and create a new one.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable after creation"
	Spec WorkloadRunSpec `json:"spec"`

	// status defines the observed state of WorkloadRun
	// +optional
	Status WorkloadRunStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// WorkloadRunList contains a list of WorkloadRun
type WorkloadRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []WorkloadRun `json:"items"`
}

func init() {
	Register(&WorkloadRun{}, &WorkloadRunList{})
}
