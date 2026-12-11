// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	trainerv1alpha1 "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
)

// Job condition types. Only one of these conditions can be True at any given time.
const (
	// JobInProgress indicates the Job is currently running.
	// This is the initial state after the workload is created.
	JobInProgress string = "InProgress"

	// JobSucceeded indicates the Job has completed successfully.
	JobSucceeded string = "Succeeded"

	// JobFailed indicates the Job has failed.
	JobFailed string = "Failed"

	// JobHardwareFailed indicates a hardware failure was detected on one or more
	// nodes running the job's workload. This condition takes precedence over
	// InProgress and is not automatically cleared.
	JobHardwareFailed string = "HardwareFailed"

	// JobValidationFailed indicates that one or more performance thresholds
	// were not met after the workload completed successfully. This condition
	// is independent of the job execution state — the job may be Succeeded
	// (workload completed) while also having ValidationFailed=True (performance
	// below threshold). Status=False means thresholds were evaluated and passed.
	// Like HardwareFailed, it is set independently and
	// aggregated up by the Workflow and Certification controllers.
	JobValidationFailed string = "ValidationFailed"
)

// NodeHealthMonitor configures how the controller monitors nodes for hardware failures.
type NodeHealthMonitor struct {
	// cel defines a CEL expression evaluated against Node objects.
	// The expression must return a boolean. When it evaluates to true,
	// the node is considered to have a hardware failure.
	//
	// The full corev1.Node object is available via the 'node' variable:
	// - node.metadata: ObjectMeta (name, labels, annotations, etc.)
	// - node.spec: NodeSpec (taints, unschedulable, podCIDR, etc.)
	// - node.status: NodeStatus (conditions, addresses, capacity, allocatable, nodeInfo, etc.)
	//
	// Examples:
	// - "node.spec.taints.exists(t, t.key == 'nvidia.com/gpu-unhealthy')"
	// - "'gpud.nvidia.com/unhealthy' in node.metadata.labels"
	// - "node.status.conditions.exists(c, c.type == 'GPUHealthy' && c.status == 'False')"
	// - "node.spec.unschedulable == true"
	//
	// +optional
	CEL *CELNodeHealthCheck `json:"cel,omitempty"`
}

// CELNodeHealthCheck defines CEL-based node health checking.
type CELNodeHealthCheck struct {
	// expression is the CEL expression to evaluate against Node objects.
	// Must return a boolean value. When true, the node is considered unhealthy.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Expression string `json:"expression"`
}

// FailedNode identifies a node that failed during execution along with the
// reason it was marked as failed. Failed nodes originate at the Job tier and
// propagate up through Workflow to Certification, preserving the per-node reason.
// NodeFailureReason enumerates why a node was attributed a failure in a FailedNode
// entry. It matches the originating Job condition reason.
// +kubebuilder:validation:Enum=HardwareFailureDetected;ThresholdViolation;WorkloadFailed
type NodeFailureReason string

const (
	// NodeFailureHardwareDetected indicates a node health check (CEL) flagged the node.
	NodeFailureHardwareDetected NodeFailureReason = "HardwareFailureDetected"
	// NodeFailureThresholdViolation indicates a performance threshold (bandwidth/goodput) was not met.
	NodeFailureThresholdViolation NodeFailureReason = "ThresholdViolation"
	// NodeFailureWorkloadFailed indicates the workload exited non-zero, stalled, or otherwise failed.
	NodeFailureWorkloadFailed NodeFailureReason = "WorkloadFailed"
)

type FailedNode struct {
	// name is the Kubernetes node name.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// reason is the failure type for this node, matching the originating Job
	// condition reason.
	//   - HardwareFailureDetected: a node health check (CEL) flagged the node.
	//   - ThresholdViolation: a performance threshold (bandwidth/goodput) was not met.
	//   - WorkloadFailed: the workload exited non-zero, stalled, or otherwise failed.
	// +kubebuilder:validation:Required
	Reason NodeFailureReason `json:"reason"`

	// message is the detailed failure message for this node, matching the originating Job condition message.
	// +optional
	Message string `json:"message,omitempty"`
}

// WorkloadReference references a workload resource.
type WorkloadReference struct {
	// apiVersion is the API version of the workload resource.
	// +kubebuilder:validation:Required
	APIVersion string `json:"apiVersion"`

	// kind is the kind of the workload resource.
	// +kubebuilder:validation:Required
	Kind string `json:"kind"`

	// name is the name of the workload resource.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// namespace is the namespace of the workload resource.
	// If not specified, defaults to the Job's namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// WorkloadSpec is a discriminated union of typed workload specs.
// Exactly one field must be set.
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:MaxProperties=1
type WorkloadSpec struct {
	// trainJob configures a Kubeflow TrainJob workload.
	// +optional
	TrainJob *trainerv1alpha1.TrainJobSpec `json:"trainJob,omitempty"`
}

// WorkloadLabelValue is a Kubernetes label value in a WorkloadMetadata labels
// map. It exists as a named type only so controller-gen emits the length and
// pattern constraints under the map's additionalProperties: there is no marker
// that attaches value constraints to a map[string]string.
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^$|^[a-zA-Z0-9]([-a-zA-Z0-9_.]{0,61}[a-zA-Z0-9])?$`
type WorkloadLabelValue string

// WorkloadMetadata describes metadata for the workload object a Job creates
// from spec.workload — today a Kubeflow TrainJob. It carries labels only. It
// deliberately does not expose metav1.ObjectMeta: the generated object's name,
// namespace, owner references and finalizers are controller-owned.
//
// These labels are executable policy in most clusters, not decoration. They
// are how a workload reaches a Kueue local queue
// (kueue.x-k8s.io/queue-name), a KAI Scheduler queue (kai.scheduler/queue),
// or any other integration keyed on the submitted object's labels — all of
// which are read before workload pods exist. They are not pod-label
// injection: they label the workload object and nothing below it.
type WorkloadMetadata struct {
	// labels are merged onto the generated workload object's metadata.labels.
	//
	// Keys must be valid Kubernetes label keys: an optional DNS-subdomain
	// prefix of at most 253 characters followed by "/", then a name of at most
	// 63 characters. Values follow Kubernetes label-value syntax and may be
	// empty; an empty value is a real label, not a deletion.
	//
	// The controller-owned keys "app.kubernetes.io/managed-by" and anything
	// under the "nvcre.nvidia.com/" prefix are rejected rather than silently
	// overwritten — they identify controller ownership and Job association.
	//
	// At most 32 entries. That bound is an enforced API limit, chosen as the
	// product decision for how many workload labels one object may carry.
	// (A finite maxProperties is separately required to bound the static cost
	// of the CEL rules below, but the cost estimator accepts far larger
	// values, so it does not pick this number.)
	// +optional
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, k != 'app.kubernetes.io/managed-by' && !k.startsWith('nvcre.nvidia.com/'))",message="labels must not set the controller-owned keys app.kubernetes.io/managed-by or any key under the nvcre.nvidia.com/ prefix"
	// The key grammar uses [.] rather than \. because the marker parser
	// collapses the escape and CEL then rejects \. as an invalid escape in a
	// string literal. The two are equivalent to the regex engine.
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[a-zA-Z0-9]([-a-zA-Z0-9_.]{0,61}[a-zA-Z0-9])?$'))",message="each label key must be a valid Kubernetes label key: an optional DNS-subdomain prefix followed by '/', then a name of at most 63 characters beginning and ending with an alphanumeric character"
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.contains('/') ? k.split('/')[0].size() <= 253 : true)",message="each label key prefix must be at most 253 characters"
	Labels map[string]WorkloadLabelValue `json:"labels,omitempty"`
}

// CheckpointConfig configures checkpoint-based restart for the workload.
// The user is responsible for defining the PVC volume and mounts in their
// workload spec. The controller uses this config to validate the PVC
// exists in Workflow dependencies and to determine restart behavior.
type CheckpointConfig struct {
	// pvcName is the name of the PersistentVolumeClaim used for checkpoint storage.
	// Must match a PVC in the Workflow's dependencies.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	PVCName string `json:"pvcName"`

	// maxRestarts is the maximum number of times the Job will restart on failure
	// when a checkpoint exists. Default: 0 (no restarts).
	// +optional
	MaxRestarts *int32 `json:"maxRestarts,omitempty"`
}

// GoodputMeasurementConfig configures automatic creation of a GoodputMeasurement
// child resource for the Job. When set, the controller creates a GoodputMeasurement
// that tracks training goodput metrics by parsing pod logs.
type GoodputMeasurementConfig struct {
	// logProfileRef is the name of the cluster-scoped LogProfile to use for log parsing.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	LogProfileRef string `json:"logProfileRef"`

	// sampleInterval is how often to sample pod logs while the Job is running.
	// Default: 60s.
	// +optional
	SampleInterval *metav1.Duration `json:"sampleInterval,omitempty"`
}

// JobSpec defines the desired state of Job
//
// The workloadMetadata presence rule lives here rather than on the field
// because a transition rule scoped to an optional field does not run when that
// field is added or removed. Pairing it with the field's own self == oldSelf
// forbids all three transitions, so a Job cannot drop workloadMetadata and
// re-add it under a different queue.
// The measurement-field presence rules live here for the same reason: an
// object created without one of these optional fields cannot add it later,
// and an object created with it cannot remove it later.
// +kubebuilder:validation:XValidation:rule="has(self.workloadMetadata) == has(oldSelf.workloadMetadata)",message="workloadMetadata cannot be added or removed after creation"
// +kubebuilder:validation:XValidation:rule="has(self.nodeHealthMonitor) == has(oldSelf.nodeHealthMonitor)",message="nodeHealthMonitor cannot be added or removed after creation"
// +kubebuilder:validation:XValidation:rule="has(self.goodputMeasurement) == has(oldSelf.goodputMeasurement)",message="goodputMeasurement cannot be added or removed after creation"
// +kubebuilder:validation:XValidation:rule="has(self.bandwidthMeasurement) == has(oldSelf.bandwidthMeasurement)",message="bandwidthMeasurement cannot be added or removed after creation"
type JobSpec struct {
	// workload defines the workload to run.
	// The workload is created as a child resource of the Job.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="workload is immutable"
	Workload WorkloadSpec `json:"workload"`

	// workloadMetadata sets labels on the workload object created from
	// spec.workload. This is the canonical boundary for workload-object
	// labels: WorkloadRun and Certification both resolve their own
	// workloadMetadata into this field, and a hand-authored Workflow writes
	// spec.jobTemplate.spec.workloadMetadata directly.
	//
	// Ordinary Job labels (Workflow spec.jobTemplate.metadata.labels) are not
	// copied here. Labels are executable policy, so opting a workload into an
	// admission controller or a queue has to be written down explicitly.
	//
	// Immutable in both presence and value, so a checkpoint restart recreates
	// the workload with the labels it was admitted with.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="workloadMetadata is immutable"
	WorkloadMetadata *WorkloadMetadata `json:"workloadMetadata,omitempty"`

	// nodeHealthMonitor configures hardware failure detection for nodes
	// running this job's pods. When a failure is detected, the job will
	// be marked with the HardwareFailed condition.
	// This field is immutable, including its presence: an object created without
	// it cannot add it later.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodeHealthMonitor is immutable"
	NodeHealthMonitor *NodeHealthMonitor `json:"nodeHealthMonitor,omitempty"`

	// checkpoint configures checkpoint-based restart for the workload.
	// When set, the Job controller restarts the workload on failure if a
	// checkpoint was logged by an associated GoodputMeasurement. The user
	// must define the PVC volume and mounts in the workload spec directly.
	// +optional
	Checkpoint *CheckpointConfig `json:"checkpoint,omitempty"`

	// stallMultiplier configures stall detection for the workload. When set,
	// the Job controller compares the time since the last training step against
	// stallMultiplier * avgStepTime (from the associated GoodputMeasurement).
	// If the elapsed time exceeds this product, the workload is marked as Failed
	// with reason "WorkloadStalled", unless every worker pod of the current
	// workload has already exited successfully. The workload has then finished
	// and has yet to report it, so the Job waits for the workload's own verdict
	// instead, still bounded by timeoutPerJob.
	// Requires a GoodputMeasurement for this Job; if none exists, stall
	// detection is skipped.
	// Example: a value of 10 means the job is stalled if no step has been
	// logged for 10x the average step duration.
	// +optional
	// +kubebuilder:validation:Minimum=1
	StallMultiplier *int32 `json:"stallMultiplier,omitempty"`

	// startupStallTimeoutSeconds is the maximum time (in seconds) to wait after
	// the application framework starts for the first training step. If no step
	// is observed within this timeout, the workload is marked Failed with reason
	// "WorkloadStalled", with the same exception as stallMultiplier for workers
	// that have all exited successfully. Only active when stallMultiplier is set.
	// Default: 1200 (20 minutes).
	// +optional
	// +kubebuilder:validation:Minimum=1
	StartupStallTimeoutSeconds *int32 `json:"startupStallTimeoutSeconds,omitempty"`

	// schedulingStallGraceSeconds is how long the workload's pods may remain
	// unschedulable (PodScheduled=False/Unschedulable) before the Job surfaces
	// an InProgress condition with reason "WorkloadSchedulingBlocked". The
	// grace window only delays the condition: blocked time is excluded from
	// timeoutPerJob and stall detection from the first blocked observation.
	// Default: 300 (5 minutes). See ADR-083.
	// +optional
	// +kubebuilder:validation:Minimum=1
	SchedulingStallGraceSeconds *int32 `json:"schedulingStallGraceSeconds,omitempty"`

	// goodputMeasurement configures automatic creation of a GoodputMeasurement
	// child resource that tracks training goodput metrics by parsing pod logs.
	// When absent, no measurement is created (suitable for non-training jobs).
	// Manually-created GoodputMeasurements continue to work via the existing
	// List-based lookup.
	// This field is immutable, including its presence: an object created without
	// it cannot add it later.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="goodputMeasurement is immutable"
	GoodputMeasurement *GoodputMeasurementConfig `json:"goodputMeasurement,omitempty"`

	// bandwidthMeasurement configures automatic creation of a BandwidthMeasurement
	// child resource that tracks NCCL bandwidth metrics by parsing pod logs.
	// When absent, no measurement is created (suitable for non-NCCL jobs).
	// This field is immutable, including its presence: an object created without
	// it cannot add it later.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="bandwidthMeasurement is immutable"
	BandwidthMeasurement *BandwidthMeasurementConfig `json:"bandwidthMeasurement,omitempty"`

	// thresholds maps metric names to CEL expressions for performance validation.
	// Propagated from WorkflowSpec.Validation.Performance.Thresholds by the
	// Workflow controller during Job creation. The Job controller evaluates them
	// after workload success and sets ValidationFailed if any threshold is violated.
	// Keys: "busBandwidthGBps", "goodputRatio", "avgTFLOPsPerGPU", "avgStepTimeSec", etc.
	// Values: CEL expressions using `value` variable, e.g. "value >= 900"
	// +optional
	Thresholds map[string]string `json:"thresholds,omitempty"`

	// measurementTimeout is the maximum time to wait after the Job succeeds for
	// measurement data before failing threshold validation. Propagated from the
	// Workflow's ValidationSpec by the Workflow controller during Job creation.
	// When nil, the Job controller uses its default (5m).
	// +optional
	MeasurementTimeout *metav1.Duration `json:"measurementTimeout,omitempty"`

	// componentResults declares that this Job's workload produces per-component
	// result rows, and names the producer that turns its output into them.
	//
	// Absent means it does not, and the Job seals a phase of None as soon as it
	// reaches a terminal state. That positive "nothing owed" is load bearing:
	// the Workflow waits for a terminal seal before finalizing a group, so an
	// absent declaration has to resolve to an answer rather than to silence.
	//
	// The declaration vocabulary proper, which lets a spec describe what a
	// workload emits rather than naming a built-in producer, is the ADR-090
	// follow-on. This is the minimum the storage path needs to exist.
	// +optional
	ComponentResults *ComponentResultSpec `json:"componentResults,omitempty"`
}

// ComponentResultSpec names the producer that turns a workload's output into
// per-component result rows.
type ComponentResultSpec struct {
	// producer selects a registered row producer by name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Producer string `json:"producer"`

	// containerName is the container whose logs the producer reads. When
	// empty the workload's primary container is used.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	ContainerName string `json:"containerName,omitempty"`

	// replicatedJobName selects which replicated job's pod to read on a
	// multi-pod workload. When empty the workload's default is used.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	ReplicatedJobName string `json:"replicatedJobName,omitempty"`
}

// BandwidthMeasurementConfig configures automatic creation of a BandwidthMeasurement
// child resource for the Job. When set, the controller creates a BandwidthMeasurement
// that tracks NCCL bandwidth metrics by parsing pod logs.
type BandwidthMeasurementConfig struct {
	// logProfileRef is the name of the cluster-scoped LogProfile to use for log parsing.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	LogProfileRef string `json:"logProfileRef"`

	// sampleInterval is how often to sample pod logs while the Job is running.
	// Default: 60s.
	// +optional
	SampleInterval *metav1.Duration `json:"sampleInterval,omitempty"`

	// testType identifies the NCCL collective operation (e.g., "all_reduce", "alltoall").
	// Propagated to the BandwidthMeasurement spec for Prometheus metric labeling.
	// +optional
	TestType string `json:"testType,omitempty"`
}

// JobStatus defines the observed state of Job.
type JobStatus struct {
	// conditions represent the current state of the Job.
	// Only one of the following conditions can be True at any given time:
	// - "InProgress": the Job is currently running
	// - "Succeeded": the Job has completed successfully
	// - "Failed": the Job has failed
	// - "HardwareFailed": a hardware failure was detected on a node
	//
	// The condition message contains details about the current state for debugging.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// failedNodes lists nodes that failed during this Job, each with the reason
	// for failure. Populated when the Job fails, a hardware failure is detected,
	// or a performance threshold is violated. A node may appear multiple times
	// with different reasons; entries are keyed by the (name, reason) pair.
	// +listType=map
	// +listMapKey=name
	// +listMapKey=reason
	// +optional
	FailedNodes []FailedNode `json:"failedNodes,omitempty"`

	// workloadRef references the workload resource created by this Job.
	// Populated after the workload is created. Used to track workload status.
	// +optional
	WorkloadRef *WorkloadReference `json:"workloadRef,omitempty"`

	// workloadStartTime is when the workload was first observed running rather
	// than pending. A workload held by an admission controller (for example a
	// TrainJob suspended by Kueue until quota is available) is pending, and its
	// queued time does not count against timeoutPerJob or stall detection:
	// timeoutPerJob is measured from this timestamp, and the stall clock never
	// starts before it. Cleared on checkpoint restart so the replacement
	// workload gets a fresh budget. When a scheduling-blocked episode ends,
	// it is advanced by the paused interval, so the workload keeps only the
	// budget it had left before the block (ADR-083).
	// +optional
	WorkloadStartTime *metav1.Time `json:"workloadStartTime,omitempty"`

	// schedulingBlockedSince records when the workload's pods were first
	// observed unschedulable in the current blocked episode. Set by the
	// controller when the blocked state is first detected, cleared when no
	// pod is blocked. While set, the timeoutPerJob clock is paused at this
	// instant; an episode longer than timeoutPerJob times the Job out.
	// Persisted so controller restarts do not reset the grace window.
	// See ADR-083.
	// +optional
	SchedulingBlockedSince *metav1.Time `json:"schedulingBlockedSince,omitempty"`

	// schedulingResumedTime records when the most recent blocked episode
	// ended. Startup- and training-stall detection measure from this instant
	// when it is later than their own anchor, so time spent unschedulable is
	// not charged to the stall budget. See ADR-083.
	// +optional
	SchedulingResumedTime *metav1.Time `json:"schedulingResumedTime,omitempty"`

	// workloadCreationRejectedSince records when the API server first
	// rejected this Job's workload create (admission webhook, admission
	// policy, ResourceQuota). Set on the first rejected create and cleared
	// once the create succeeds. While set, the Job stays InProgress with
	// reason "WorkloadCreationRejected"; a rejection that outlasts the
	// controller's workload creation deadline fails the Job. Persisted so
	// controller restarts do not reset the deadline. See issue #488.
	// +optional
	WorkloadCreationRejectedSince *metav1.Time `json:"workloadCreationRejectedSince,omitempty"`

	// restartCount tracks the number of times the workload has been restarted from checkpoint.
	// +optional
	RestartCount int32 `json:"restartCount,omitempty"`

	// failureLog records the selected workload failure and its log tail.
	// The controller can capture it while the workload is still running.
	// A successful workload or a checkpoint restart clears an early observation.
	// Always set on failure: when no pod was available to read, reason and tail
	// record why rather than leaving the field unset.
	// +optional
	FailureLog *FailureLog `json:"failureLog,omitempty"`

	// componentResults seals the per-component result rows this Job attempt
	// produced. It is written before the first shard ConfigMap is created, so
	// a reader can always tell a Job that owed rows and failed to write them
	// from a Job that owed none: the first is a seal with a count and no
	// shards, the second is a seal of zero (ADR-090).
	// +optional
	ComponentResults *ComponentResultSeal `json:"componentResults,omitempty"`
}

// DegradedComponent names one component whose results fell below the floor at
// some point during a run, with what it reached and what it fell to.
//
// This exists because the verdict is DCGM's and DCGM's comparison is on the
// maximum achieved value (ADR-091). A GPU that peaks above the floor and
// decays through the soak therefore passes, and without this the report of a
// passing run says nothing about it: the evidence would live only in the
// result bundle, for whoever thought to ask for one, and in pod logs that do
// not outlive the pod.
//
// Derived from the rows alone. A producer marks a sample below the floor with
// outcome "below", so the Job tier needs no knowledge of the floor to build
// this, and a producer that enforces no floor simply yields none.
type DegradedComponent struct {
	// node is the Kubernetes node the component is attached to.
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node"`

	// componentID is the component's stable identity, such as a GPU UUID.
	// +kubebuilder:validation:MaxLength=128
	ComponentID string `json:"componentID"`

	// index is the component's device index within its node.
	// +kubebuilder:validation:Minimum=0
	Index int32 `json:"index"`

	// maxValue is the highest value the component reached, as the producer
	// rendered it. This is what the verdict compared, which is why a component
	// listed here can still have passed.
	// +kubebuilder:validation:MaxLength=32
	MaxValue string `json:"maxValue,omitempty"`

	// minValue is the lowest value the component reached. The gap between this
	// and maxValue is the decay the verdict did not act on.
	// +kubebuilder:validation:MaxLength=32
	MinValue string `json:"minValue,omitempty"`

	// belowSamples is how many of the component's samples were under the
	// floor.
	// +kubebuilder:validation:Minimum=0
	BelowSamples int64 `json:"belowSamples"`

	// erroredSamples is how many of the component's samples could not be taken
	// at all: the kernel would not run, the device returned an error, the tool
	// exited non-zero.
	//
	// Separate from belowSamples because it is a different finding and, for a
	// burn-in, the stronger one. A component returning a low number is slow; a
	// component that intermittently cannot run the work is faulty. Summing
	// them into one count would let an operator read a device fault as a
	// performance shortfall.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ErroredSamples int64 `json:"erroredSamples,omitempty"`
}

// ComponentResultPhase is how far a Job attempt got in storing its rows.
//
// None, Complete and Partial are terminal; the Workflow waits while a Job sits
// in Writing, because a Workflow total summed over an unfinished Job would
// under-count and the bundle would then be refused as short.
// +kubebuilder:validation:Enum=None;Writing;Complete;Partial
type ComponentResultPhase string

const (
	// ComponentResultsNone means the Job declared no component results.
	//
	// Not written by the controller: a Job that declares none leaves the whole
	// field absent rather than spending a status write per Job to say so, and
	// an absent field carries the same meaning because a Job that owed rows
	// always has a seal. The phase stays in the enum so a None found in status
	// reads as terminal rather than as an unfinished write, which is what keeps
	// the group wait from hanging on one.
	ComponentResultsNone ComponentResultPhase = "None"
	// ComponentResultsWriting means the seal is written and shards are not
	// all created yet. A Job left here by a crash is re-driven.
	ComponentResultsWriting ComponentResultPhase = "Writing"
	// ComponentResultsComplete means every row the Job produced was stored.
	ComponentResultsComplete ComponentResultPhase = "Complete"
	// ComponentResultsPartial means some evidence could not be stored, and
	// truncations says what.
	ComponentResultsPartial ComponentResultPhase = "Partial"
)

// ComponentTruncation records evidence a Job could not store.
//
// A run that lost rows says so rather than reporting a smaller result as if it
// were whole. The reason values mirror the constants in pkg/shard; changing
// one means changing both.
type ComponentTruncation struct {
	// reason names what could not be stored.
	//
	// The MaxItems bound on every Truncations field must equal the number of
	// values in this enum — there are eight of each, and the list is a
	// listType=map keyed on reason, so eight distinct reasons is the most that
	// can ever appear. Adding a ninth value here without raising those bounds
	// makes a Job that legitimately hits nine loss reasons unable to write its
	// seal at all: the API server refuses with "truncations: Too many: 9", and
	// because the seal is written before the first shard, the whole status
	// write fails rather than just the truncation list. Verified against a
	// real API server: eight accepted, nine refused.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=LogUnpageable;RowTooLarge;RowBudgetExceeded;RowUnencodable;ShardLimitExceeded;ShardWritePartial;ProducerUnavailable;SealTimedOut
	Reason string `json:"reason"`

	// count is how many rows were lost for this reason.
	// +kubebuilder:validation:Minimum=0
	Count int64 `json:"count"`

	// message explains the loss for a reader who cannot see the shards.
	//
	// Bounded at 256 rather than 512 because this field is the dominant term
	// in the status cost of a seal: eight truncations at 512 made one seal
	// 4.5 KB, and seals are per group. It is an explanatory sentence, not a
	// log excerpt — the per-component detail lives in the truncation
	// ConfigMap, which has no such constraint.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`
}

// ComponentResultSeal is one Job attempt's accounting of the rows it produced.
//
// The counts are written before the first shard exists. That ordering is the
// whole point: if they were written afterwards, a Job whose every shard write
// failed would leave nothing behind saying it owed anything, and a partial
// shard set would be indistinguishable from a complete one.
type ComponentResultSeal struct {
	// phase is how far this attempt got.
	// +kubebuilder:validation:Required
	Phase ComponentResultPhase `json:"phase"`

	// shardCount is how many shard ConfigMaps this attempt owes.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9999
	ShardCount int32 `json:"shardCount"`

	// shardIndexBound is one past the highest shard index this attempt has
	// ever written, which is the range a delete has to enumerate.
	//
	// Separate from shardCount because the two are different facts and only
	// coincide while nothing has gone wrong. Shards are named from their index
	// and the controller has no list on ConfigMaps, so the only way to reach
	// one is to derive its name; a count is therefore a usable bound only when
	// the set is exactly {0..count-1}. It is not after a re-drive that produces
	// fewer shards, nor after a delete that fails partway, and conflating them
	// put a live shard above the bound where no retirement and no teardown
	// could name it while nvcrectl's selector walk still resolved it, which
	// refuses the category for the life of the Workflow.
	//
	// Monotonic within an attempt: it only ever rises, because its job is to
	// remember how far the set once reached. shardCount is free to fall to
	// whatever is actually there.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9999
	// +optional
	ShardIndexBound int32 `json:"shardIndexBound,omitempty"`

	// rowCount is how many rows those shards hold in total.
	// +kubebuilder:validation:Minimum=0
	RowCount int64 `json:"rowCount"`

	// sealedAt is when the counts were written.
	// +optional
	SealedAt *metav1.Time `json:"sealedAt,omitempty"`

	// truncations records evidence that could not be stored.
	// +optional
	// +listType=map
	// +listMapKey=reason
	// +kubebuilder:validation:MaxItems=8
	Truncations []ComponentTruncation `json:"truncations,omitempty"`

	// degradedComponentCount is how many of this Job's components had at least
	// one sample below the floor. Exact, and kept beside the bounded list
	// below so a reader can tell a truncated list from a short one.
	// +kubebuilder:validation:Minimum=0
	// +optional
	DegradedComponentCount int32 `json:"degradedComponentCount,omitempty"`

	// degradedComponents is the worst of those, by lowest value reached.
	//
	// Bounded, and the bound is the point. One Job is one node here, so eight
	// GPUs is the realistic ceiling and the cap is never reached in practice;
	// it exists because a Job that partitions many nodes would otherwise put
	// one entry per GPU on its status, and the Workflow above it aggregates
	// these across every group. An earlier unbounded per-group field measured
	// 25.9 MB of Workflow status against a 1 MiB object limit (ADR-090
	// amendments), which is the mistake this cap avoids repeating. The
	// complete set is always in the result bundle.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	DegradedComponents []DegradedComponent `json:"degradedComponents,omitempty"`
}

// FailureLog captures diagnostic information from a failed workload pod.
type FailureLog struct {
	// podName is the name of the pod that failed.
	PodName string `json:"podName"`
	// nodeName is the node the failed pod was running on.
	NodeName string `json:"nodeName"`
	// exitCode is the container's exit code.
	ExitCode int32 `json:"exitCode"`
	// reason is the termination reason (e.g., "OOMKilled", "Error").
	// +optional
	Reason string `json:"reason,omitempty"`
	// containerID identifies the terminated container instance. Log recovery
	// can only complete an existing record if this ID still matches.
	// +optional
	ContainerID string `json:"containerID,omitempty"`
	// tail is the end of the failed container's logs, up to 32 KB.
	// When no pod was available to read, this explains why instead.
	// +optional
	Tail string `json:"tail,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// Job is the Schema for the jobs API
type Job struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of Job
	// +required
	Spec JobSpec `json:"spec"`

	// status defines the observed state of Job
	// +optional
	Status JobStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// JobList contains a list of Job
type JobList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Job `json:"items"`
}

func init() {
	Register(&Job{}, &JobList{})
}
