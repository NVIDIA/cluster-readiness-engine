// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controlleropts "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/naming"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/nodemonitor"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/noderesults"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/orchestration"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/platform"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/podlogs"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/rbac"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/threshold"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/workload"
)

const (
	workflowFinalizer              = "nvcre.nvidia.com/workflow-finalizer"
	defaultWorkflowRequeueInterval = 15 * time.Second

	// mnnvlEnableEnvVar is the env var name used to toggle multi-node NVLink.
	mnnvlEnableEnvVar = "NCCL_MNNVL_ENABLE"

	// Workflow tier reason constants are in helpers.go.
)

// WorkflowReconciler reconciles a Workflow object
type WorkflowReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Clientset *kubernetes.Clientset
	Recorder  events.EventRecorder
	// APIReader reads straight from the API server, bypassing the informer
	// cache, so a Job missing from the cache can be checked against the live
	// cluster before it is treated as deleted (issue #385).
	APIReader          client.Reader
	JobRequeueInterval time.Duration
	// NodeDiscoverer answers where a Job's pods were actually placed. Under
	// Unpinned the controller does not choose the nodes, so this is the only way
	// to learn which ones ran and to record them on the group.
	NodeDiscoverer *nodemonitor.NodeDiscoverer
	// MaxConcurrentReconciles bounds the number of Workflow objects reconciled concurrently.
	MaxConcurrentReconciles int
	// AccessReviewer checks the controller's write access in a Workflow's
	// namespace before anything is written there (ADR-092). SetupWithManager
	// defaults it to SelfSubjectAccessReviews; nil skips the check, which only
	// unit tests that build the reconciler directly rely on.
	AccessReviewer AccessReviewer
	// NamespaceAccessTimeout bounds a Workflow's wait for that access. Zero
	// means DefaultNamespaceAccessTimeout.
	NamespaceAccessTimeout time.Duration
	// ServiceAccount is the controller's own ServiceAccount, named in the
	// RoleBinding a waiting Workflow asks for. Empty fields default to the one
	// `nvcrectl setup init` installs.
	ServiceAccount rbac.ServiceAccount

	// now is the clock for the namespace access wait; nil means time.Now.
	now func() time.Time
}

// RBAC. controller-gen runs with output:rbac:none, so these markers document
// the grants; the chart's templates are maintained by hand and test/helm checks
// them. The grants are split between two ClusterRoles (ADR-092):
// nvcre-manager-role, bound cluster-wide, and nvcre-run-role, bound per run
// namespace under rbac.scope: namespaced and cluster-wide under
// rbac.scope: cluster.
//
// nvcre-manager-role: reads, cluster-scoped writes, NVCRE's own CRDs, events.
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workflows,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workflows/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workflows/finalizers,verbs=update
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=jobs/status,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
//
// Pods are read for the timeout failure-log capture and for the pod-drain
// barrier (shouldWaitForPodDrain) that gates scoped-dependency cleanup.
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;patch;watch
//
// The run namespace is read live in handleDeletion to tell whether it is
// terminating, and the access check reviews the controller's own permissions.
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=selfsubjectaccessreviews,verbs=create
//
// Event emission. controller-runtime's recorder writes through both the legacy
// core/v1 Event API and events.k8s.io/v1, so both are granted. These were
// previously covered only by a wildcard grant; without them the recorder fails
// silently and Workflow/Job events never appear in `kubectl describe`. They
// stay cluster-wide so a Workflow can report a missing binding in the
// namespace that lacks it.
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
//
// GPU architecture fallback for platforms with no nvidia.com/gpu.product
// label (DRA-only GPU stacks): augmentGPUProductLabels reads productName from
// gpu.nvidia.com ResourceSlices.
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceslices,verbs=get;list;watch
//
// nvcre-run-role: every write to a namespaced resource outside NVCRE's API
// group. Node-result ConfigMaps, then the dependency resources.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create;update;patch;delete
//
// Dependency resources. The Workflow controller materialises DependencySpec
// entries as unstructured objects, so these grants define the complete set of
// kinds a Workflow may create. They are enumerated rather than wildcarded: a
// wildcard here is cluster-admin, which is not an acceptable posture for an
// operator running on a shared GPU cluster. None is listed: dependencies are
// read one at a time by name.
//
// Adding a new dependency kind to pkg/catalog/entries/_lib/deps/ or
// pkg/platform/overrides/ requires a matching grant in nvcre-run-role,
// otherwise dependency creation is forbidden and the Workflow waits with
// NamespacePermissionsMissing until --namespace-access-timeout.
//
// Each dependency kind (PVCs, TrainingRuntimes, ResourceClaimTemplates and
// ComputeDomains below, ConfigMaps above) needs update as well as create, get
// and delete: a dependency becomes job-scoped when the Job template references
// its name (for example a checkpoint PVC named by spec.checkpoint.pvcName), and
// setDependencyOwners stamps the Job owner reference on job-scoped dependencies
// with Update. test/helm's run-namespace-access case checks the chart.
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;create;update;delete
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainingruntimes,verbs=get;create;update;patch;delete
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainjobs,verbs=delete
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaimtemplates,verbs=get;create;update;patch;delete
// +kubebuilder:rbac:groups=resource.nvidia.com,resources=computedomains,verbs=get;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *WorkflowReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	workflow := &nvcrev1alpha1.Workflow{}
	if err := r.Get(ctx, req.NamespacedName, workflow); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Workflow resource not found, likely deleted")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get Workflow: %w", err)
	}

	// Handle deletion
	if !workflow.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, workflow)
	}

	// Add finalizer if not present. A successful add ends this reconcile; the
	// resulting watch event drives the next one.
	if added, err := ensureFinalizer(ctx, r.Client, workflow, workflowFinalizer); err != nil || added {
		return ctrl.Result{}, err
	}

	// Reconcile the Job
	return r.reconcileJob(ctx, workflow)
}

// reconcileJob manages the multi-group iteration state machine.
func (r *WorkflowReconciler) reconcileJob(ctx context.Context, workflow *nvcrev1alpha1.Workflow) (ctrl.Result, error) {
	// Guard: if already terminal, do nothing
	if r.isTerminal(workflow) {
		return ctrl.Result{}, nil
	}

	// Initialize orchestration status if needed
	orch := r.ensureOrchestrationStatus(workflow)

	// Apply overrides so that override-added dependencies are visible for
	// validation checks. On the first reconcile DetectedPlatform is empty
	// so platform/GPU overrides won't match yet; discoverAndPartition
	// applies them authoritatively once detection completes.
	// The fabric is not resolved yet either, so a when.fabric override waits
	// for the authoritative call too. After that call the fabric is read back
	// from status like the platform is: this pass builds the spec every Job is
	// created from, so passing "" here would leave the Jobs without the
	// when.fabric changes the dependencies were created with.
	fabric := string(orch.ResolvedFabric)
	if err := applyOverrides(&workflow.Spec, buildOverrideContext(&workflow.Spec, orch, nil, fabric)); err != nil {
		message := fmt.Sprintf("Failed to apply overrides: %v", err)
		if statusErr := r.setWorkflowFailed(ctx, workflow, "OverrideError", message); statusErr != nil {
			logf.FromContext(ctx).Error(statusErr, "Failed to update Workflow status after override failure")
			r.eventf(workflow, corev1.EventTypeWarning, ReasonOverrideErrorStatusUpdateFailed,
				"Override failed: %v; recording the Workflow Failed condition also failed: %v", err, statusErr)
		}
		return ctrl.Result{}, err
	}

	// Validate checkpoint PVC is declared in dependencies before creating any Job.
	// This is a spec validation that should fail fast, independent of node discovery.
	if workflow.Spec.JobTemplate.Spec.Checkpoint != nil {
		pvcName := workflow.Spec.JobTemplate.Spec.Checkpoint.PVCName
		if !r.hasPVCDependency(workflow, pvcName) {
			if err := r.setWorkflowFailed(ctx, workflow, "CheckpointPVCMissing",
				fmt.Sprintf("Checkpoint requires PVC %q in dependencies", pvcName)); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
	}

	// Discover nodes, detect platform/GPU, apply overrides, create dependencies,
	// and partition groups. Dependencies are created inside discoverAndPartition
	// AFTER overrides are applied so that override dependency merges (e.g. EFA
	// resources merged into TrainingRuntime) take effect before the resource is
	// created. This is required because some dependencies (e.g. TrainingRuntime)
	// are immutable after creation.
	//
	// The namespace access check runs first (ADR-092): a Workflow without the
	// write access it needs waits here, before discovery, so a wait does not
	// re-run discovery and re-emit its events on every requeue.
	if orch.TotalGroups == 0 {
		if r.isDeadlineExceeded(workflow) {
			return ctrl.Result{}, r.setWorkflowFailed(ctx, workflow, ReasonRunDeadlineExceeded,
				workflowDeadlineExceededMessage(workflow))
		}
		if result, stop, err := r.gateNamespaceAccess(ctx, workflow); stop || err != nil {
			return r.clampRequeueToDeadline(workflow, result), err
		}
		return r.discoverAndPartition(ctx, workflow, orch)
	}

	// Past the run deadline, terminate running Jobs before any namespace-access
	// wait. A denied node-result write must not leave a Job running past expiry;
	// Job status updates and workload deletion still proceed while access is
	// denied for other writes (issue #521).
	if r.isDeadlineExceeded(workflow) && r.hasRunningGroups(orch) {
		return r.requeueAfterForbiddenWrite(ctx, workflow)(r.updateStatusFromJobs(ctx, workflow))
	}

	// A Workflow already waiting for access stays waiting until the check
	// passes, whichever write sent it there.
	if namespaceAccessWaiting(workflow) {
		if r.isDeadlineExceeded(workflow) {
			return r.requeueAfterForbiddenWrite(ctx, workflow)(r.failWorkflowForDeadline(ctx, workflow, orch))
		}
		if result, stop, err := r.gateNamespaceAccess(ctx, workflow); stop || err != nil {
			return r.clampRequeueToDeadline(workflow, result), err
		}
	}

	// Re-apply overrides on subsequent reconciles using cached detection results.
	// ensureWorkflowDependencies is called here for idempotency (already created
	// inside discoverAndPartition, but guards against partial failures).
	if result, stop, err := r.reconcileWorkflowDependencies(ctx, workflow); stop || err != nil {
		return result, err
	}

	// Observing groups and completing an iteration write node results. A
	// forbidden write holds back its unfinished transition; earlier completed
	// groups are persisted before requeueAfterForbiddenWrite records the wait
	// (ADR-092). This check catches a denial already cached, before the
	// writes are attempted. It consults cached denials only, so a running
	// Workflow pays nothing for it.
	//
	// The exception is a running group whose Job has not created its TrainJob
	// yet. The Job controller retries a forbidden TrainJob create without
	// writing status, so a binding removed between the Job and its TrainJob
	// would otherwise go unnoticed, bounded only by timeoutPerJob, which is
	// optional. While a group is in that state the full check runs, live
	// reviews cached for 30 seconds, so the wait and its timeout start.
	if r.hasRunningGroups(orch) || r.allGroupsTerminal(orch) {
		gate := r.gateKnownDenial
		if r.hasRunningGroups(orch) && r.groupAwaitingWorkload(ctx, orch) {
			gate = r.gateNamespaceAccess
		}
		if result, stop, err := gate(ctx, workflow); stop || err != nil {
			return result, err
		}
	}

	// Check for running groups — update their status from Jobs
	if r.hasRunningGroups(orch) {
		return r.requeueAfterForbiddenWrite(ctx, workflow)(r.updateStatusFromJobs(ctx, workflow))
	}

	// Check if current iteration is complete (all groups terminal)
	if r.allGroupsTerminal(orch) {
		return r.requeueAfterForbiddenWrite(ctx, workflow)(r.handleIterationComplete(ctx, workflow, orch))
	}

	// Past the run deadline, start no new groups. Recover any Job that was
	// created before its group status write landed, then fail remaining
	// Pending groups without launching them.
	if r.isDeadlineExceeded(workflow) {
		return r.requeueAfterForbiddenWrite(ctx, workflow)(r.failWorkflowForDeadline(ctx, workflow, orch))
	}

	// Launching creates job-scoped dependencies and the Job's TrainJob, so the
	// access check runs again first. It covers retries and iteration rollover,
	// long after discovery ran, and answers from its cache in between.
	if result, stop, err := r.gateNamespaceAccess(ctx, workflow); stop || err != nil {
		return r.clampRequeueToDeadline(workflow, result), err
	}

	// Launch pending groups respecting maxConcurrent and overflow constraints
	return r.launchPendingGroups(ctx, workflow, orch)
}

// reconcileWorkflowDependencies ensures Workflow-scoped dependencies exist,
// translating forbidden writes into a namespace-access wait and terminal name
// collisions into a Failed Workflow condition.
func (r *WorkflowReconciler) reconcileWorkflowDependencies(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
) (ctrl.Result, bool, error) {
	err := r.ensureWorkflowDependencies(ctx, workflow)
	if err == nil {
		return ctrl.Result{}, false, nil
	}
	log := logf.FromContext(ctx)
	if result, stop, waitErr := r.awaitAccessOnForbidden(ctx, workflow, err,
		applyDependencyRefs(workflow.Status.DependencyRefs)); stop {
		return result, true, waitErr
	}
	log.Error(err, "Failed to create dependencies")
	reason := ReasonDependencyCreationError
	message := fmt.Sprintf("Failed to create dependency: %v", err)
	var collision *nameCollisionError
	terminal := errors.As(err, &collision)
	if terminal {
		// A foreign object holds the dependency's name: terminal, no retry.
		reason = collision.Reason
		message = err.Error()
	}
	// Persist refs for dependencies created before the failure so the
	// finalizer can clean them up (conflict-safe via the extra func).
	if statusErr := r.setWorkflowFailed(ctx, workflow, reason, message,
		applyDependencyRefs(workflow.Status.DependencyRefs)); statusErr != nil {
		log.Error(statusErr, "Failed to update Workflow status after dependency failure")
		// setWorkflowFailed already retries conflicts, so a surviving error
		// is a real write failure. On the terminal path nothing else would
		// requeue: return the error so the Failed status (and the refs it
		// persists) is retried rather than silently dropped.
		if terminal {
			return ctrl.Result{}, true, statusErr
		}
	}
	if terminal {
		return ctrl.Result{}, true, nil
	}
	return ctrl.Result{}, true, err
}

// groupAwaitingWorkload reports whether a running group's Job has not created
// its workload yet. It reads the Jobs from the cache: a Job that is missing
// there, or already terminal, is left to updateStatusFromJobs.
func (r *WorkflowReconciler) groupAwaitingWorkload(ctx context.Context, orch *nvcrev1alpha1.OrchestrationStatus) bool {
	for i := range orch.Groups {
		g := &orch.Groups[i]
		if g.Phase != nvcrev1alpha1.GroupRunning || g.JobRef == nil {
			continue
		}
		job := &nvcrev1alpha1.Job{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: g.JobRef.Namespace, Name: g.JobRef.Name}, job); err != nil {
			continue
		}
		if job.Status.WorkloadRef == nil && !getJobTerminalState(job).terminal {
			return true
		}
	}
	return false
}

// namespaceAccessWaiting reports whether the Workflow is waiting for the
// controller's write access in its namespace.
func namespaceAccessWaiting(workflow *nvcrev1alpha1.Workflow) bool {
	cond := meta.FindStatusCondition(workflow.Status.Conditions, nvcrev1alpha1.WorkflowNamespaceAccess)
	return cond != nil && cond.Status == metav1.ConditionFalse
}

// exclusionSummary lists every node that was targeted but left uncertified, and
// says why. The report turns a non-empty list into an INCOMPLETE verdict, so
// this is what stops a partly-certified fleet reporting a clean PASSED.
//
// All three causes can apply to one run, which is why they are merged rather
// than assigned in turn: on a fleet that is part cordoned and part
// mixed-architecture, writing each cause as it is found lets the second
// silently drop the first.
func exclusionSummary(cordoned, archExcluded []string, gpuArch string, capacityExcluded []gpuCapacityExclusion, gpusPerNode int32) ([]string, string) {
	var nodes, reasons []string

	if len(cordoned) > 0 {
		nodes = append(nodes, cordoned...)
		reasons = append(reasons, fmt.Sprintf(
			"%d node(s) matched the target but were unschedulable (cordoned): %s",
			len(cordoned), strings.Join(cordoned, ", ")))
	}

	if len(archExcluded) > 0 {
		nodes = append(nodes, archExcluded...)
		reasons = append(reasons, fmt.Sprintf(
			"target set has more than one GPU architecture; certified %s only",
			gpuArch))
	}

	if len(capacityExcluded) > 0 {
		for _, e := range capacityExcluded {
			nodes = append(nodes, e.Node)
		}
		reasons = append(reasons, fmt.Sprintf(
			"%d node(s) matched the target but have insufficient GPU capacity, the workload requests %d nvidia.com/gpu per node: %s",
			len(capacityExcluded), gpusPerNode, gpuShortfallDetail(capacityExcluded)))
	}

	if len(nodes) == 0 {
		return nil, ""
	}
	// ". " rather than "; ", because the architecture reason already contains a
	// semicolon and joining on one leaves a reader unable to tell the separator
	// from the punctuation. notEnoughNodesMessage chains its clauses the same way.
	return nodes, strings.Join(reasons, ". ")
}

// gpuShortfallDetail formats capacity exclusions as "node002 has 1, node003
// has 1", so every message about them says what each node actually reports
// next to what was needed rather than only naming the node.
func gpuShortfallDetail(excluded []gpuCapacityExclusion) string {
	parts := make([]string, 0, len(excluded))
	for _, e := range excluded {
		parts = append(parts, fmt.Sprintf("%s has %d", e.Node, e.AllocatableGPUs))
	}
	return strings.Join(parts, ", ")
}

// notEnoughNodesMessage explains a node shortfall. "Schedulable" is Kubernetes
// vocabulary for cordons, taints and capacity, so the bare form sends an operator
// looking at the wrong thing when the real cause is that a heterogeneous target
// was filtered to one GPU architecture or that under-capacity nodes were
// dropped. When that is what happened, say so and name the nodes that were
// dropped. Causes and remedies are collected separately so that when both
// filters contributed, the "Set nodesPerJob to N" advice appears once with
// every applicable remedy after it, not once per cause.
//
// The remedy differs by placement. Under Pinned, nodesPerJob is a group size and
// shrinking it to fit the fleet is a reasonable suggestion. Under Unpinned it is
// the job size the operator deliberately asked for, so telling them to run a
// smaller job answers a question they did not ask; widen the target instead.
func notEnoughNodesMessage(placement string, needed, found int, gpuArch string, archExcluded []string, capacityExcluded []gpuCapacityExclusion, gpusPerNode int32) string {
	msg := fmt.Sprintf("Not enough schedulable nodes: need %d, found %d", needed, found)
	var causes, remedies []string
	if len(archExcluded) > 0 {
		causes = append(causes, fmt.Sprintf(
			"%d node(s) matched the target but were excluded for not being GPU architecture %s: %s",
			len(archExcluded), gpuArch, strings.Join(archExcluded, ", ")))
		remedies = append(remedies, "narrow the target to one architecture")
	}
	if len(capacityExcluded) > 0 {
		causes = append(causes, fmt.Sprintf(
			"%d node(s) matched the target but were excluded for having fewer than the %d allocatable "+
				"nvidia.com/gpu the workload requests per node: %s",
			len(capacityExcluded), gpusPerNode, gpuShortfallDetail(capacityExcluded)))
		remedies = append(remedies, "lower gpusPerNode")
	}
	sizeRemedy := fmt.Sprintf("Set nodesPerJob to %d", found)
	if nvcrev1alpha1.IsUnpinned(placement) {
		sizeRemedy = fmt.Sprintf(
			"Unpinned runs the requested job size exactly, so make %d qualifying nodes available "+
				"rather than lowering nodesPerJob", needed)
	}
	if len(causes) == 0 {
		// Under Pinned the bare count is the whole story and has always been the
		// message, so it stays byte-identical. Under Unpinned the operator asked
		// for this size deliberately and the interesting part is that the run
		// refused to shrink to fit, which the count alone does not say.
		if nvcrev1alpha1.IsUnpinned(placement) {
			return fmt.Sprintf("%s. %s", msg, sizeRemedy)
		}
		return msg
	}
	return fmt.Sprintf("%s. %s. %s, or %s",
		msg, strings.Join(causes, ". "), sizeRemedy, strings.Join(remedies, ", or "))
}

// failWorkflowForDependencyError marks the Workflow Failed after
// ensureWorkflowDependencies returns err. A dependency name collision (a
// foreign object holds the name) is terminal: the collision reason is
// surfaced and the reconcile ends without requeueing. Any other error is
// returned so the reconcile retries with backoff. Either way the exclusion
// coverage record and the refs of dependencies created before the failure are
// persisted with the Failed status (conflict-safe via the extra funcs), so
// copies created before the collision do not leak untracked.
func (r *WorkflowReconciler) failWorkflowForDependencyError(ctx context.Context, workflow *nvcrev1alpha1.Workflow, orch *nvcrev1alpha1.OrchestrationStatus, err error) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	reason := ReasonDependencyCreationError
	message := fmt.Sprintf("Failed to create dependency: %v", err)
	var collision *nameCollisionError
	terminal := errors.As(err, &collision)
	if terminal {
		// A foreign object holds the dependency's name: terminal, no retry.
		reason = collision.Reason
		message = err.Error()
	}
	if statusErr := r.setWorkflowFailed(ctx, workflow, reason, message,
		applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason),
		applyDependencyRefs(workflow.Status.DependencyRefs)); statusErr != nil {
		log.Error(statusErr, "Failed to update status")
		// setWorkflowFailed already retries conflicts, so a surviving error is
		// a real write failure. On the terminal path nothing else would
		// requeue: return the error so the Failed status (and the refs it
		// persists) is retried rather than silently dropped.
		if terminal {
			return ctrl.Result{}, statusErr
		}
	}
	if terminal {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, err
}

// enforceGangSchedulingIntent checks the resolved spec against the
// gang-scheduling intent the owning WorkloadRun or Certification persisted.
//
// It runs once overrides have been applied authoritatively and before the
// immutable TrainingRuntime is created from them, so an override that
// redirected the queue or the scheduler fails the Workflow here rather than
// producing a gang the scheduler will never hold. The helper's restore half
// writes to the in-memory job template, which is what createJobForGroup
// copies; the stored Workflow's immutable spec is untouched.
func (r *WorkflowReconciler) enforceGangSchedulingIntent(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
) error {
	err := platform.ValidateResolvedJobTemplate(
		&workflow.Spec.JobTemplate.Spec, workflow.Spec.Dependencies,
		workflow.Spec.GangScheduler, platform.JobTemplateWorkloadLabelsPath)
	if err == nil {
		return nil
	}

	log := logf.FromContext(ctx)
	log.Error(err, "Resolved Workflow conflicts with its gang scheduling intent")
	if statusErr := r.setWorkflowFailed(ctx, workflow, ReasonGangSchedulingConflict, err.Error(),
		applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason)); statusErr != nil {
		log.Error(statusErr, "Failed to update Workflow status after gang scheduling conflict")
	}
	return err
}

// shortfallContext carries the filter results discoverAndPartition already
// computed, so a node shortfall can name what was dropped and why instead of
// blaming schedulability.
type shortfallContext struct {
	gpuArch          string
	archExcluded     []string
	capacityExcluded []gpuCapacityExclusion
	gpusPerNode      int32
}

// resolveWorkflowJobSize reads the job size the workload declares and checks it
// against the surviving fleet, recording a Failed condition before returning any
// error so the caller only has to propagate it.
func (r *WorkflowReconciler) resolveWorkflowJobSize(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
	nodes []corev1.Node,
	sc shortfallContext,
) (int, error) {
	log := logf.FromContext(ctx)
	fail := func(msg string) {
		if statusErr := r.setWorkflowFailed(ctx, workflow, ReasonPartitionError, msg,
			applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason)); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
	}

	adapter, err := workload.ForSpec(&workflow.Spec.JobTemplate.Spec.Workload)
	if err != nil {
		fail(fmt.Sprintf("Failed to determine workload adapter: %v", err))
		return 0, err
	}

	nodesPerJob, err := adapter.NodesRequired(&workflow.Spec.JobTemplate.Spec.Workload)
	if err != nil {
		fail(fmt.Sprintf("Failed to detect nodesPerJob: %v", err))
		return 0, err
	}

	if nodesPerJob < 1 {
		// "Use every node" is exactly the fleet-wide sweep Unpinned exists to
		// escape, so it cannot be the fallback here. A WorkloadRun always carries
		// a numNodes, so in practice this is the backstop for a hand-written
		// Workflow whose workload declares no size.
		if nvcrev1alpha1.IsUnpinned(workflow.Spec.Orchestration.Placement) {
			msg := "orchestration.placement: Unpinned requires an explicit job size, but the workload " +
				"declares none; set numNodes on the WorkloadRun, or the workload's numNodes on a Workflow. " +
				"Unpinned will not fall back to running one job across all discovered nodes"
			fail(msg)
			return 0, fmt.Errorf("%s", msg)
		}
		nodesPerJob = len(nodes)
	}

	if nodesPerJob > len(nodes) {
		msg := notEnoughNodesMessage(workflow.Spec.Orchestration.Placement,
			nodesPerJob, len(nodes), sc.gpuArch, sc.archExcluded, sc.capacityExcluded, sc.gpusPerNode)
		fail(msg)
		return 0, fmt.Errorf("%s", msg)
	}
	return nodesPerJob, nil
}

// discoverAndPartition discovers target nodes, auto-detects nodesPerJob, and partitions nodes into groups.
func (r *WorkflowReconciler) discoverAndPartition(ctx context.Context, workflow *nvcrev1alpha1.Workflow, orch *nvcrev1alpha1.OrchestrationStatus) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	target := workflow.Spec.Orchestration.Target

	nodes, cordoned, synthesizedProducts, err := discoverTargetNodes(ctx, r.Client, r.APIReader, target)
	if err != nil {
		log.Error(err, "Failed to discover target nodes")
		if statusErr := r.setWorkflowFailed(ctx, workflow, ReasonNodeDiscoveryError,
			fmt.Sprintf("Node discovery failed: %v", err)); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{}, err
	}

	if len(nodes) == 0 {
		if err := r.setWorkflowFailed(ctx, workflow, ReasonNodeDiscoveryError,
			"No target nodes found matching orchestration target"); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Detect platform and GPU architecture from target nodes.
	// Fail if nodes report different platforms (likely misconfiguration).
	// For heterogeneous GPU architectures, warn and filter to the primary.
	detectedPlatform, err := detectPlatformConsistent(nodes)
	if err != nil {
		if statusErr := r.setWorkflowFailed(ctx, workflow, "HeterogeneousPlatform",
			err.Error()); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
			r.eventf(workflow, corev1.EventTypeWarning, ReasonHeterogeneousPlatformStatusUpdateFailed,
				"Platform detection failed: %v; recording the Workflow Failed condition also failed: %v",
				err, statusErr)
		}
		return ctrl.Result{}, err
	}
	orch.DetectedPlatform = detectedPlatform

	// A cordoned node matched the target and was never tested. discoverTargetNodes
	// dropped it before anything here saw it, which is why the run is otherwise
	// unaware of it.
	if len(cordoned) > 0 {
		log.Info("Cordoned nodes excluded from certification", "cordoned", cordoned)
		r.eventf(workflow, corev1.EventTypeWarning, "CordonedNodesExcluded",
			"Excluded %d cordoned node(s) from certification: %s",
			len(cordoned), strings.Join(cordoned, ", "))
	}

	// archExcluded records nodes dropped for having a different GPU architecture,
	// so a later shortfall can say that is why rather than blaming schedulability.
	var archExcluded []string
	gpuArch, filteredNodes := detectGPUArchConsistent(nodes)
	if len(filteredNodes) < len(nodes) {
		archExcluded = excludedNodeNames(nodes, filteredNodes)
		log.Info("Heterogeneous GPU architectures detected, filtering to primary",
			"primary", gpuArch, "total", len(nodes), "filtered", len(filteredNodes),
			"excluded", archExcluded)
		r.eventf(workflow, corev1.EventTypeWarning, "HeterogeneousGPU",
			"Filtered %d/%d nodes to primary GPU architecture %s; excluded: %s",
			len(filteredNodes), len(nodes), gpuArch, strings.Join(archExcluded, ", "))
		nodes = filteredNodes
	}
	orch.DetectedGPUArchitecture = gpuArch

	// Record the cordon and architecture exclusions before anything that can fail,
	// so a failure below still leaves the coverage record behind. The GPU capacity
	// check further down has to read the post-override spec, so the summary is
	// recomputed with the full set once that filter has run.
	//
	// This has to precede the synthesized-product check rather than follow it:
	// that check fails with applyExclusionRecord(orch.ExcludedNodes, ...), and
	// reaching it with the fields still unassigned would hand it an empty record
	// and write nothing.
	orch.ExcludedNodes, orch.ExclusionReason = exclusionSummary(cordoned, archExcluded, gpuArch, nil, 0)

	// A Certification or WorkloadRun settles every when.fabric matcher before
	// it creates the Workflow (ADR-110), so only a hand-written Workflow still
	// carries one. Resolve the fabric for it the way a parent with no
	// spec.fabric would: detect on AWS GB300, otherwise the platform default.
	// Skipped entirely otherwise, so no other Workflow lists ResourceSlices.
	fabric := ""
	if overridesUseFabric(workflow.Spec.Overrides) {
		fr, ferr := resolveFabric(ctx, r.jobReader(), "", orch.DetectedPlatform, gpuArch, nodes)
		if ferr != nil {
			return ctrl.Result{}, ferr
		}
		fabric = fr.Fabric
		// Recorded for the later reconciles, which re-apply the overrides
		// without re-resolving: a second resolution could disagree with the
		// one the dependencies were already created for.
		orch.ResolvedFabric = nvcrev1alpha1.Fabric(fabric)
	}

	// Apply overrides now that platform/gpuArch are known, before computing nodesPerJob.
	// This is the authoritative call — emit events, log details, and populate status.
	octx := buildOverrideContext(&workflow.Spec, orch, nodes, fabric)
	applied, err := applyOverridesWithTracking(&workflow.Spec, octx)
	if err != nil {
		if statusErr := r.setWorkflowFailed(ctx, workflow, "OverrideError",
			fmt.Sprintf("Failed to apply overrides: %v", err),
			applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason)); statusErr != nil {
			log.Error(statusErr, "Failed to update Workflow status after override failure")
			r.eventf(workflow, corev1.EventTypeWarning, ReasonOverrideErrorStatusUpdateFailed,
				"Override failed: %v; recording the Workflow Failed condition also failed: %v", err, statusErr)
		}
		return ctrl.Result{}, err
	}
	orch.AppliedOverrides = applied
	r.logOverrideResults(ctx, workflow, applied, octx)

	// Resolve placement only now. Overrides can introduce orchestration fields
	// the user never wrote, and the GB200/GB300 catalog override injects a
	// topology key, so any placement check has to see the post-override spec.
	unpinned := nvcrev1alpha1.IsUnpinned(workflow.Spec.Orchestration.Placement)
	orch.Placement = workflow.Spec.Orchestration.Placement

	// Record the raw gpu.product values before any later filter narrows the set.
	// gpuArch above is normalized and lossy, so it cannot be turned back into the
	// label match the job's node affinity needs.
	//
	// Resolved here rather than in createJobForGroup because this is the only
	// place that knows which labels were synthesized: discovery runs once, on the
	// first reconcile, and createJobForGroup runs later with nothing but status to
	// read. Recording only the values that are safe to match on keeps the status
	// field self-describing and leaves createJobForGroup a plain read.
	//
	// It has to sit after override application, for the same reason the placement
	// resolution above does: mergeOrchestration has a Placement arm, so an
	// override can turn a run Unpinned. Reading the pre-override value would take
	// the Pinned branch and silently drop the architecture term on a run that has
	// nothing else holding it to one architecture.
	//
	// The assignment sits before the placement validation below, not after, so
	// that a run rejected for strictDomain or diagnose still records what
	// discovery found. Those failures are terminal and nothing recomputes the
	// field afterwards, so reaching them with gpuProducts unassigned would leave
	// an operator unable to see which architecture the fleet reported.
	if err := r.recordGPUProductsAndValidatePlacement(ctx, workflow, orch, nodes, synthesizedProducts, archExcluded); err != nil {
		return ctrl.Result{}, err
	}

	// Drop nodes that cannot supply the workload's per-node GPU request. A node
	// with fewer allocatable GPUs than the pods ask for is partitioned into a
	// group whose pods stay Pending forever, and the run hangs at
	// InProgress/JobRunning with nothing naming the cause (issue #82). The
	// check runs after override application because overrides can rewrite the
	// resources block, and workloadGPUsPerNode must see the request the pods
	// will actually make; it cannot run inside discoverTargetNodes because the
	// request is only known once the spec is fully resolved.
	gpusPerNode := workloadGPUsPerNode(&workflow.Spec)
	capableNodes, capacityExcluded := filterNodesByGPUCapacity(nodes, gpusPerNode)
	if len(capacityExcluded) > 0 {
		log.Info("Nodes with insufficient GPU capacity excluded from certification",
			"gpusPerNode", gpusPerNode, "excluded", gpuShortfallDetail(capacityExcluded))
		r.eventf(workflow, corev1.EventTypeWarning, "InsufficientGPUCapacity",
			"Excluded %d node(s) with fewer than %d allocatable nvidia.com/gpu: %s",
			len(capacityExcluded), gpusPerNode, gpuShortfallDetail(capacityExcluded))
		nodes = capableNodes
	}

	// Record the dropped nodes on the status, not just in an event. A run that
	// excludes nodes still reports Succeeded, so without this the report says
	// PASSED and never mentions what went untested.
	orch.ExcludedNodes, orch.ExclusionReason = exclusionSummary(cordoned, archExcluded, gpuArch, capacityExcluded, gpusPerNode)

	// Every surviving node was dropped for capacity. Fail with the requirement
	// and the best the fleet offers instead of partitioning into groups that
	// can never schedule.
	if len(nodes) == 0 {
		msg := fmt.Sprintf(
			"No node can supply the %d nvidia.com/gpu the workload requests per node; best available is %d",
			gpusPerNode, maxAllocatableGPUs(capacityExcluded))
		if statusErr := r.setWorkflowFailed(ctx, workflow, ReasonPartitionError, msg,
			applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason)); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{}, fmt.Errorf("%s", msg)
	}

	if err := r.enforceGangSchedulingIntent(ctx, workflow, orch); err != nil {
		return ctrl.Result{}, err
	}

	// Create workflow-scoped dependencies AFTER overrides are applied.
	// Override dependency merges (e.g. EFA resources into TrainingRuntime) have
	// already modified spec.Dependencies in memory. Creating dependencies here
	// ensures immutable resources like TrainingRuntime include override changes.
	// Dependency refs are accumulated in memory; setWorkflowInProgress below
	// writes them with the orchestration status in a single update.
	if err := r.ensureWorkflowDependencies(ctx, workflow); err != nil {
		// A dependency kind an override added was not part of the check
		// before discovery, so its create can be the first sign the binding
		// does not cover it.
		if result, stop, waitErr := r.awaitAccessOnForbidden(ctx, workflow, err,
			applyDependencyRefs(workflow.Status.DependencyRefs),
			applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason)); stop {
			return result, waitErr
		}
		log.Error(err, "Failed to create dependencies")
		return r.failWorkflowForDependencyError(ctx, workflow, orch, err)
	}

	nodesPerJob, err := r.resolveWorkflowJobSize(ctx, workflow, orch, nodes, shortfallContext{
		gpuArch:          gpuArch,
		archExcluded:     archExcluded,
		capacityExcluded: capacityExcluded,
		gpusPerNode:      gpusPerNode,
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	// Build NodeInfo list for partitioning
	nodeInfos := make([]orchestration.NodeInfo, len(nodes))
	for i, n := range nodes {
		nodeInfos[i] = orchestration.NodeInfo{
			Name:   n.Name,
			Labels: n.Labels,
		}
	}

	groups, nodesPerJob, err := buildGroups(workflow, orch, nodeInfos, nodesPerJob, unpinned)
	if err != nil {
		if statusErr := r.setWorkflowFailed(ctx, workflow, ReasonPartitionError,
			fmt.Sprintf("Failed to partition nodes: %v", err),
			applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason)); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{}, err
	}

	// Populate orchestration status
	orch.TotalNodes = len(nodes)
	orch.NodesPerJob = nodesPerJob
	orch.TotalGroups = len(groups)
	orch.CurrentIteration = 1
	orch.Groups = buildGroupStatuses(groups, nodeInfos, workflow.Spec.Orchestration.Topology)

	log.Info("Grouped nodes for execution",
		"placement", placementOrDefault(orch.Placement),
		"totalNodes", orch.TotalNodes,
		"nodesPerJob", orch.NodesPerJob,
		"totalGroups", orch.TotalGroups)

	// Say "1 of 18 nodes" rather than "partitioned into 1 groups": under Unpinned
	// the untested nodes are deliberate scope, and a message that reads like a
	// partition invites the reader to look for the missing groups.
	msg := fmt.Sprintf("Discovered %d nodes, partitioned into %d groups (%d nodes/job)",
		orch.TotalNodes, orch.TotalGroups, orch.NodesPerJob)
	if unpinned {
		msg = fmt.Sprintf("Discovered %d nodes, running 1 unpinned job of %d nodes "+
			"(%d target nodes not exercised)",
			orch.TotalNodes, orch.NodesPerJob, orch.TotalNodes-orch.NodesPerJob)
	}
	// Everything discovery computed lives only on the in-memory object, so it
	// is re-applied inside the write. A 409 re-fetches the Workflow in place
	// and would otherwise persist the condition alone; the next reconcile
	// would re-run discovery, find the condition unchanged, skip the write as
	// a no-op, and never reach the Jobs.
	if err := r.setWorkflowInProgress(ctx, workflow, ReasonGroupsPartitioned, msg,
		applyOrchestration(orch),
		applyDependencyRefs(workflow.Status.DependencyRefs)); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: requeueImmediate}, nil
}

// recordGPUProductsAndValidatePlacement records the gpu.product values that are
// safe to match on and validates the resolved placement. It writes the Failed
// condition itself and returns an error when the run cannot proceed.
func (r *WorkflowReconciler) recordGPUProductsAndValidatePlacement(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow, orch *nvcrev1alpha1.OrchestrationStatus,
	nodes []corev1.Node, synthesizedProducts, archExcluded []string,
) error {
	log := logf.FromContext(ctx)
	products, safeToMatch := GPUProductsForAffinity(
		workflow.Spec.Orchestration.Placement, DistinctGPUProducts(nodes), synthesizedProducts, archExcluded)
	orch.GPUProducts = products
	if len(synthesizedProducts) > 0 && safeToMatch {
		log.Info("GPU product labels synthesized from ResourceSlices, omitting the architecture "+
			"affinity term because the value exists only in memory",
			"synthesized", synthesizedProducts, "placement", placementOrDefault(orch.Placement))
	}

	if err := ValidatePlacement(&workflow.Spec.Orchestration); err != nil {
		if statusErr := r.setWorkflowFailed(ctx, workflow, ReasonPartitionError, err.Error(),
			applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason)); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return err
	}
	if key := IgnoredTopologyKey(&workflow.Spec.Orchestration); key != "" {
		log.Info("Topology key ignored under Unpinned placement; it only affects partitioning, "+
			"and Unpinned creates a single job. To confine the job to one domain, "+
			"name the domain label in target.matchExpressions.", "topologyKey", key)
	}

	// The refusal itself is reported after ValidatePlacement, so a spec that is
	// both internally contradictory and unschedulable names the contradiction
	// first. strictDomain and diagnose are fields the user wrote; a synthesized
	// product label is a property of the cluster they are running against.
	if !safeToMatch {
		msg := SynthesizedProductsMessage(synthesizedProducts, archExcluded)
		if statusErr := r.setWorkflowFailed(ctx, workflow, ReasonPartitionError, msg,
			applyExclusionRecord(orch.ExcludedNodes, orch.ExclusionReason)); statusErr != nil {
			log.Error(statusErr, "Failed to update status")
		}
		return fmt.Errorf("%s", msg)
	}

	return nil
}

// buildGroups generates the groups for the resolved strategy: unpinned,
// diagnose, or partition. nodesPerJob is returned because diagnose may resize it.
func buildGroups(
	workflow *nvcrev1alpha1.Workflow, orch *nvcrev1alpha1.OrchestrationStatus,
	nodeInfos []orchestration.NodeInfo, nodesPerJob int, unpinned bool,
) ([]orchestration.Group, int, error) {
	var groups []orchestration.Group
	var err error
	switch {
	case unpinned:
		// One job, no node list. PartitionNodes is not called at all: its contract
		// is that every input node lands in some group, and opting out of that
		// coverage guarantee is the whole point of this mode. The scheduler picks
		// the nodes, so there is nothing to record here; updateStatusFromJobs
		// backfills the group's nodes once pods are actually placed.
		groups = []orchestration.Group{{Name: "group-0"}}
	case workflow.Spec.Orchestration.Diagnose != nil:
		groups, nodesPerJob, err = initDiagnose(nodeInfos, workflow.Spec.Orchestration.Diagnose, orch)
	default:
		// Partition mode: simple chunking or topology-aware.
		var topologyKey string
		if workflow.Spec.Orchestration.Topology != nil {
			topologyKey = workflow.Spec.Orchestration.Topology.TopologyKey
		}

		strictDomain := false
		if workflow.Spec.Orchestration.Topology != nil {
			strictDomain = workflow.Spec.Orchestration.Topology.StrictDomain
		}

		groups, err = orchestration.PartitionNodes(orchestration.PartitionInput{
			Nodes:        nodeInfos,
			NodesPerJob:  nodesPerJob,
			TopologyKey:  topologyKey,
			StrictDomain: strictDomain,
		})
	}
	return groups, nodesPerJob, err
}

func (r *WorkflowReconciler) logOverrideResults(ctx context.Context, workflow *nvcrev1alpha1.Workflow, applied []nvcrev1alpha1.AppliedOverride, octx OverrideContext) {
	log := logf.FromContext(ctx)
	for _, a := range applied {
		if a.NoOp {
			log.Info("Override matched but produced no changes", "index", a.Index, "when", a.When)
			r.eventf(workflow, corev1.EventTypeWarning, "OverrideNoOp",
				"Override[%d] matched (%s) but produced no changes — check field paths", a.Index, a.When)
		} else {
			log.Info("Override applied", "index", a.Index, "when", a.When, "patches", a.Patches)
			r.eventf(workflow, corev1.EventTypeNormal, "OverrideApplied",
				"Override[%d] matched (%s), patching %s", a.Index, a.When, a.Patches)
		}
	}
	if len(applied) == 0 && len(workflow.Spec.Overrides) > 0 {
		log.V(1).Info("No overrides matched", "total", len(workflow.Spec.Overrides),
			"platform", octx.Platform, "gpuArchitecture", octx.GPUArchitecture)
		r.eventf(workflow, corev1.EventTypeNormal, "NoOverridesMatched",
			"0 of %d overrides matched (platform=%s, gpuArchitecture=%s)",
			len(workflow.Spec.Overrides), octx.Platform, octx.GPUArchitecture)
	}
}

// discoverTargetNodes lists and filters nodes based on the target spec.
// Accepts a client.Reader so it can be called from both the reconciler and CLI tools.
//
// sliceReader serves the ResourceSlice fallback List. Reconcilers pass their
// uncached APIReader, because a cached List starts a cluster-wide informer
// that never syncs when the grant is missing. A nil sliceReader reads through
// reader, which is correct only for uncached readers (CLI clients, unit-test
// fakes).
//
// The second return value names the nodes that matched the target but were
// dropped for being cordoned. Callers that record coverage need it: a cordoned
// node was targeted and never tested, and without the names the run reports a
// clean PASSED over a fleet it only partly certified.
//
// The third names the nodes whose nvidia.com/gpu.product label was synthesized
// from ResourceSlice attributes rather than read off the stored Node. Reading
// that label is safe, but matching on it is not, because it exists only on the
// returned copies. Callers that build node affinity must consult it.
func discoverTargetNodes(
	ctx context.Context, reader, sliceReader client.Reader, target *nvcrev1alpha1.TargetSpec,
) (nodes []corev1.Node, cordoned, synthesizedProducts []string, err error) {
	nodeList := &corev1.NodeList{}
	var opts []client.ListOption

	if target != nil && len(target.NodeSelector) > 0 {
		opts = append(opts, client.MatchingLabels(target.NodeSelector))
	}

	if err := reader.List(ctx, nodeList, opts...); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to list nodes: %w", err)
	}

	nodes = nodeList.Items

	// If matchExpressions specified, post-filter nodes against each requirement
	if target != nil && len(target.MatchExpressions) > 0 {
		var filtered []corev1.Node
		for _, n := range nodes {
			if nodeMatchesExpressions(n, target.MatchExpressions) {
				filtered = append(filtered, n)
			}
		}
		nodes = filtered
	}

	// If nodeNames specified, filter to only those names
	if target != nil && len(target.NodeNames) > 0 {
		nameSet := make(map[string]bool, len(target.NodeNames))
		for _, n := range target.NodeNames {
			nameSet[n] = true
		}
		var filtered []corev1.Node
		for _, n := range nodes {
			if nameSet[n.Name] {
				filtered = append(filtered, n)
			}
		}
		nodes = filtered
	}

	// If taintSelectors, filter nodes that have ALL specified taints
	if target != nil && len(target.TaintSelectors) > 0 {
		var filtered []corev1.Node
		for _, n := range nodes {
			if nodeMatchesTaints(n, target.TaintSelectors) {
				filtered = append(filtered, n)
			}
		}
		nodes = filtered
	}

	// Filter out unschedulable (cordoned) nodes — they can't run workload pods
	// and would cause immediate JobHardwareFailed from the node health monitor.
	// Their names go back to the caller so the run can report what it skipped.
	//
	// Only GPU nodes count as skipped. A cordoned node without a GPU was never a
	// certification candidate, so losing it costs no coverage, and reporting it
	// would turn a fully certified fleet into INCOMPLETE over a node that could
	// never have been tested. That is reachable whenever the target is not the
	// usual gpu.present selector — a nodeNames list can pull in CPU nodes.
	//
	// Only skip cordoned nodes if there does not exist a taintSelectors entry which
	// targets the node.kubernetes.io/unschedulable taint.
	if !TargetsCordonedNodes(target) {
		var schedulable []corev1.Node
		for _, n := range nodes {
			if n.Spec.Unschedulable {
				if n.Labels[GPUNodeLabel] == present {
					cordoned = append(cordoned, n.Name)
				}
				continue
			}
			schedulable = append(schedulable, n)
		}
		nodes = schedulable
	}

	// Filter to GPU-equipped nodes only
	var gpuFiltered []corev1.Node
	for _, n := range nodes {
		if n.Labels[GPUNodeLabel] == present {
			gpuFiltered = append(gpuFiltered, n)
		}
	}
	nodes = gpuFiltered
	if sliceReader == nil {
		sliceReader = reader
	}
	synthesizedProducts = augmentGPUProductLabels(ctx, sliceReader, nodes)

	// Sort by name so discovery is reproducible. client.List gives no ordering
	// guarantee, and callers pick nodes[0] to decide the platform and use slice
	// order to break ties in the majority GPU-architecture rule (issue #77).
	// Unsorted, the same cluster could certify a different subset on each
	// reconcile: over one H100 node and one A100, two runs would flip between
	// certifying h100 and a100. Name order also matches how pkg/orchestration
	// already chunks nodes into groups.
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })

	// Sort the cordoned names for the same reason: they are written to status and
	// printed in the report, so an unsorted list would make the same cluster
	// produce a different report on each reconcile.
	sort.Strings(cordoned)
	sort.Strings(synthesizedProducts)

	return nodes, cordoned, synthesizedProducts, nil
}

// nodeMatchesTaints returns true if the node has ALL of the specified taints.
func nodeMatchesTaints(node corev1.Node, selectors []nvcrev1alpha1.TaintSelector) bool {
	for _, sel := range selectors {
		if !nodeHasTaint(node, sel) {
			return false
		}
	}
	return true
}

// nodeHasTaint returns true if the node has a taint matching the selector.
func nodeHasTaint(node corev1.Node, sel nvcrev1alpha1.TaintSelector) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key != sel.Key {
			continue
		}
		if sel.Value != "" && taint.Value != sel.Value {
			continue
		}
		if sel.Effect != "" && taint.Effect != sel.Effect {
			continue
		}
		return true
	}
	return false
}

// TargetsCordonedNodes returns true if the given targetSpec contains a taintSelectors entry which
// targets the node.kubernetes.io/unschedulable taint.
func TargetsCordonedNodes(target *nvcrev1alpha1.TargetSpec) bool {
	if target == nil {
		return false
	}
	for _, sel := range target.TaintSelectors {
		if sel.Key == corev1.TaintNodeUnschedulable {
			return true
		}
	}
	return false
}

// nodeMatchesExpressions returns true if the node satisfies ALL expressions.
// Converts NodeSelectorRequirements to a labels.Selector via apimachinery.
func nodeMatchesExpressions(node corev1.Node, exprs []corev1.NodeSelectorRequirement) bool {
	sel := k8slabels.NewSelector()
	for _, expr := range exprs {
		op, err := convertOperator(expr.Operator)
		if err != nil {
			return false
		}
		req, err := k8slabels.NewRequirement(expr.Key, op, expr.Values)
		if err != nil {
			return false
		}
		sel = sel.Add(*req)
	}
	return sel.Matches(k8slabels.Set(node.Labels))
}

func convertOperator(op corev1.NodeSelectorOperator) (selection.Operator, error) {
	switch op {
	case corev1.NodeSelectorOpIn:
		return selection.In, nil
	case corev1.NodeSelectorOpNotIn:
		return selection.NotIn, nil
	case corev1.NodeSelectorOpExists:
		return selection.Exists, nil
	case corev1.NodeSelectorOpDoesNotExist:
		return selection.DoesNotExist, nil
	default:
		return "", fmt.Errorf("unsupported operator: %s", op)
	}
}

// BuildTolerations creates tolerations from taint selectors. Exported so
// pkg/render builds the same tolerations the controller does.
func BuildTolerations(selectors []nvcrev1alpha1.TaintSelector) []corev1.Toleration {
	tolerations := make([]corev1.Toleration, len(selectors))
	for i, sel := range selectors {
		t := corev1.Toleration{
			Key:      sel.Key,
			Operator: corev1.TolerationOpEqual,
		}
		if sel.Value != "" {
			t.Value = sel.Value
		} else {
			t.Operator = corev1.TolerationOpExists
		}
		if sel.Effect != "" {
			t.Effect = sel.Effect
		}
		tolerations[i] = t
	}
	return tolerations
}

// hasRunningGroups returns true if any group is in Running phase.
// isBelowBandwidthThreshold checks if a Job's BandwidthMeasurement peak BusBW
// fails the given CEL threshold expression. Returns (below, pending, err) where:
//   - pending=true means to requeue and try again later (BM absent or not yet complete)
//   - err!=nil means the gate could not be evaluated, including a BM that completed
//     without final results; the caller should fail closed
func (r *WorkflowReconciler) isBelowBandwidthThreshold(ctx context.Context, jobName, namespace, expr string) (below bool, pending bool, err error) {
	var bwList nvcrev1alpha1.BandwidthMeasurementList
	if listErr := r.List(ctx, &bwList, matchingJobRef(namespace, jobName)...); listErr != nil {
		return false, false, fmt.Errorf("list BandwidthMeasurements: %w", listErr)
	}
	// The index constrains the list to this Job's name; keep only a
	// measurement created for this instance of it, not one left by an earlier
	// Job of the same name.
	job := &nvcrev1alpha1.Job{}
	key := client.ObjectKey{Namespace: namespace, Name: jobName}
	if err := r.Get(ctx, key, job); err != nil {
		// A cache miss is not proof of deletion; confirm before failing the
		// group. A Job that really is gone can never be evaluated, and
		// waiting on it would hold the diagnose round forever. Any other
		// error is transient and must not fail a healthy group.
		if err := r.jobReader().Get(ctx, key, job); err != nil {
			if apierrors.IsNotFound(err) {
				return false, false, fmt.Errorf("job %s no longer exists", jobName)
			}
			logf.FromContext(ctx).V(1).Info("Could not read Job for the bandwidth gate, requeueing",
				"job", jobName, "error", err)
			return false, true, nil
		}
	}
	var bm *nvcrev1alpha1.BandwidthMeasurement
	for i := range bwList.Items {
		if measuresJob(&bwList.Items[i], job) {
			bm = &bwList.Items[i]
			break
		}
	}
	if bm == nil {
		// No BandwidthMeasurement for this job yet — requeue and wait for it.
		return false, true, nil
	}

	// Results are provisional until the measurement completes from the Job's
	// full log (issue #404). A measurement that completed without final
	// results cannot be evaluated; failing the group keeps the gate closed.
	if !meta.IsStatusConditionTrue(bm.Status.Conditions, nvcrev1alpha1.BandwidthMeasurementComplete) {
		return false, true, nil
	}
	if !BandwidthFinal(bm) {
		reason := meta.FindStatusCondition(bm.Status.Conditions, nvcrev1alpha1.BandwidthMeasurementComplete).Reason
		return false, false, fmt.Errorf("BandwidthMeasurement %s completed without final results (%s)", bm.Name, reason)
	}
	measured := MaxBusBandwidth(bm.Status.Results)
	passed, evalErr := threshold.Evaluate(measured, expr)
	if evalErr != nil {
		return false, false, fmt.Errorf("evaluate bandwidth threshold for job %s: %w", jobName, evalErr)
	}
	return !passed, false, nil
}

// deleteWorkloadForJob deletes the workload (e.g., TrainJob) referenced by a Job
// to free GPU resources. The Job object itself is preserved.
func (r *WorkflowReconciler) deleteWorkloadForJob(ctx context.Context, job *nvcrev1alpha1.Job) {
	ref := job.Status.WorkloadRef
	if ref == nil {
		return
	}
	wl := &unstructured.Unstructured{}
	wl.SetAPIVersion(ref.APIVersion)
	wl.SetKind(ref.Kind)
	wl.SetName(ref.Name)
	wl.SetNamespace(ref.Namespace)
	if err := r.Delete(ctx, wl); err != nil && !apierrors.IsNotFound(err) {
		logf.FromContext(ctx).Error(err, "Failed to delete timed-out workload",
			"kind", ref.Kind, "name", ref.Name)
	}
}

// isJobTimedOut returns true if the group's job has exceeded timeoutPerJob.
//
// The clock starts when the Job first observed its workload running
// (job.status.workloadStartTime), not when the Job was created: a workload
// suspended by an admission controller (e.g. Kueue holding a TrainJob until
// quota is available) has not started, and failing healthy hardware for
// sitting in a queue would be a false certification result. While the
// workload exists but has not been observed running, no timeout accrues.
// Only when no workload has been created at all does the group's StartTime
// remain the bound, so a Job whose workload can never be created still
// terminates.
//
// While the Job reports a scheduling-blocked episode
// (job.status.schedulingBlockedSince), the clock is paused at the first
// blocked observation, grace window included; the Job controller advances
// workloadStartTime by the paused interval when the episode ends (ADR-083).
// The pause is bounded: a single blocked episode that lasts longer than
// timeoutPerJob times the Job out, whether or not its clock had started.
// Without that bound, a Job whose pods can never schedule (a node cordoned
// or removed mid-run, a request no node can satisfy) would never terminate.
// A permanently blocked Job therefore ends within the runtime it consumed
// before the block plus one timeoutPerJob.
func (r *WorkflowReconciler) isJobTimedOut(workflow *nvcrev1alpha1.Workflow, g *nvcrev1alpha1.GroupStatus, job *nvcrev1alpha1.Job) bool {
	timeout := workflow.Spec.Orchestration.Execution.TimeoutPerJob
	if timeout == nil {
		return false
	}
	if blocked := job.Status.SchedulingBlockedSince; blocked != nil {
		if time.Since(blocked.Time) > timeout.Duration {
			return true
		}
		if start := job.Status.WorkloadStartTime; start != nil {
			return blocked.Sub(start.Time) > timeout.Duration
		}
		return false
	}
	if start := job.Status.WorkloadStartTime; start != nil {
		return time.Since(start.Time) > timeout.Duration
	}
	if job.Status.WorkloadRef != nil {
		// Workload created but not yet observed running (e.g. suspended,
		// pending admission): the job has not started, do not time it out.
		return false
	}
	if g.StartTime == nil {
		return false
	}
	return time.Since(g.StartTime.Time) > timeout.Duration
}

// workflowDeadline returns the Workflow's absolute run deadline if configured.
func workflowDeadline(workflow *nvcrev1alpha1.Workflow) (time.Time, bool) {
	d := workflow.Spec.Orchestration.Execution.Deadline
	if d == nil || d.IsZero() {
		return time.Time{}, false
	}
	return d.Time, true
}

// isDeadlineExceeded reports whether the Workflow carries a run-level deadline
// and the current time is at or past it.
func (r *WorkflowReconciler) isDeadlineExceeded(workflow *nvcrev1alpha1.Workflow) bool {
	deadline, ok := workflowDeadline(workflow)
	if !ok {
		return false
	}
	return !r.clock().Before(deadline)
}

// clampRequeueToDeadline caps result.RequeueAfter so a Workflow with a run
// deadline reconciles promptly when the deadline arrives instead of polling
// past it.
func (r *WorkflowReconciler) clampRequeueToDeadline(workflow *nvcrev1alpha1.Workflow, result ctrl.Result) ctrl.Result {
	if result.RequeueAfter <= 0 {
		return result
	}
	deadline, ok := workflowDeadline(workflow)
	if !ok {
		return result
	}
	remaining := deadline.Sub(r.clock())
	// Once the deadline has passed, keep the caller's requeue interval.
	// Replacing it with requeueImmediate (50ms) would poll about twenty times
	// a second for the whole pod-drain or seal wait. The pre-expiry arm below
	// still wakes the Workflow at the deadline rather than one interval late.
	if remaining <= 0 {
		return result
	}
	if remaining < result.RequeueAfter {
		result.RequeueAfter = remaining
	}
	return result
}

func (r *WorkflowReconciler) requeueForWorkflow(workflow *nvcrev1alpha1.Workflow) ctrl.Result {
	return r.clampRequeueToDeadline(workflow, ctrl.Result{RequeueAfter: r.getJobRequeueInterval()})
}

func workflowDeadlineExceededMessage(workflow *nvcrev1alpha1.Workflow) string {
	if deadline, ok := workflowDeadline(workflow); ok {
		return fmt.Sprintf("Workflow terminated: Certification run deadline (%s) exceeded",
			deadline.UTC().Format(time.RFC3339))
	}
	return "Workflow terminated: Certification run deadline exceeded"
}

func markPendingGroupsFailed(orch *nvcrev1alpha1.OrchestrationStatus, now time.Time) *nvcrev1alpha1.OrchestrationStatus {
	ts := metav1.NewTime(now)
	for i := range orch.Groups {
		if orch.Groups[i].Phase == nvcrev1alpha1.GroupPending {
			orch.Groups[i].Phase = nvcrev1alpha1.GroupFailed
			orch.Groups[i].CompletionTime = &ts
		}
	}
	return orch
}

// failWorkflowForDeadline marks any remaining Pending groups Failed without
// launching them, records succeeded nodes from completed groups, and marks the
// Workflow Failed with ReasonRunDeadlineExceeded. Jobs and dependencies stay
// intact until the Certification deletes the Workflow, keeping results
// readable by `nvcrectl certification report`.
//
// Before failing Pending groups it recovers Jobs that were created but never
// recorded on group status (Create succeeded, status write lost). Those Jobs
// are adopted and failed through the deadline path so a terminal Workflow does
// not leave them running with nothing reconciling them (issue #521).
func (r *WorkflowReconciler) failWorkflowForDeadline(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
) (ctrl.Result, error) {
	if adopted, err := r.adoptOrphanedDeadlineJobs(ctx, workflow, orch); err != nil {
		return ctrl.Result{}, err
	} else if adopted {
		// Persist the adopted JobRefs and group phases. An adopted Job may
		// still be draining; keep reconciling until groups are terminal, then
		// return here to fail the Workflow.
		if err := r.setWorkflowInProgress(ctx, workflow, ReasonRunDeadlineExceeded,
			workflowDeadlineExceededMessage(workflow), applyOrchestration(orch),
			applySucceededNodesRef(workflow.Status.SucceededNodesRef),
			applyFailedNodesRef(workflow.Status.FailedNodesRef)); err != nil {
			return ctrl.Result{}, err
		}
		return r.requeueForWorkflow(workflow), nil
	}

	log := logf.FromContext(ctx)
	for i := range orch.Groups {
		if r.refreshComponentSeal(ctx, &orch.Groups[i]) {
			log.V(1).Info("Refreshed component seal before run-deadline failure",
				"group", orch.Groups[i].Name)
		}
		if err := reconcileRetainedSeals(ctx, r.Client, string(workflow.UID),
			componentShardNamespace(workflow), &orch.Groups[i]); err != nil {
			log.Error(err, "Could not confirm a group's surviving component result shards before deadline failure; holding rather than freezing overstated totals")
			return ctrl.Result{RequeueAfter: r.getJobRequeueInterval()}, nil
		}
		if err := reconcileUnverifiedSeal(ctx, r.Client, string(workflow.UID),
			componentShardNamespace(workflow), &orch.Groups[i]); err != nil {
			log.Error(err, "Could not confirm a group's component result shards before deadline failure; holding rather than publishing an unconfirmed count")
			return ctrl.Result{RequeueAfter: r.getJobRequeueInterval()}, nil
		}
	}

	markPendingGroupsFailed(orch, r.clock())

	if err := r.nodeResultsWriteError(ctx, workflow, r.recordSucceededNodes(ctx, workflow, succeededNodesForWorkflow(workflow)),
		"Failed to record succeeded nodes to ConfigMap"); err != nil {
		return ctrl.Result{}, err
	}

	extras := []func(*nvcrev1alpha1.Workflow) bool{
		applySucceededNodesRef(workflow.Status.SucceededNodesRef),
		applyFailedNodesRef(workflow.Status.FailedNodesRef),
		applyOrchestration(orch),
	}
	if r.hasValidationFailures(ctx, workflow) {
		extras = append(extras, applyWorkflowValidationFailed(
			"One or more Jobs failed performance threshold validation"))
	}

	return ctrl.Result{}, r.setWorkflowFailed(ctx, workflow, ReasonRunDeadlineExceeded,
		workflowDeadlineExceededMessage(workflow), extras...)
}

// adoptOrphanedDeadlineJobs finds Jobs that this Workflow already created for
// Pending groups (Create succeeded, group status write lost) and fails them
// through the deadline path. Returns adopted=true when at least one group was
// moved to Running so the caller requeues for drain.
func (r *WorkflowReconciler) adoptOrphanedDeadlineJobs(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
) (bool, error) {
	log := logf.FromContext(ctx)
	adopted := false
	now := metav1.NewTime(r.clock())
	for i := range orch.Groups {
		g := &orch.Groups[i]
		if g.Phase != nvcrev1alpha1.GroupPending || g.JobRef != nil {
			continue
		}
		jobName := r.getGroupJobName(workflow, g.Name, orch.CurrentIteration, g.Retries)
		job := &nvcrev1alpha1.Job{}
		if err := r.jobReader().Get(ctx, client.ObjectKey{Namespace: workflow.Namespace, Name: jobName}, job); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, fmt.Errorf("failed to look up orphaned Job %s for deadline recovery: %w", jobName, err)
		}
		if !metav1.IsControlledBy(job, workflow) {
			continue
		}
		log.Info("Adopting orphaned Job before run-deadline failure", "group", g.Name, "job", jobName)
		g.Phase = nvcrev1alpha1.GroupRunning
		g.JobRef = &nvcrev1alpha1.WorkloadReference{
			APIVersion: nvcrev1alpha1.GroupVersion.String(),
			Kind:       kindJob,
			Name:       job.Name,
			Namespace:  job.Namespace,
		}
		if g.StartTime == nil {
			g.StartTime = &now
		}
		if _, err := r.failJobForDeadline(ctx, workflow, orch, g, job); err != nil {
			return false, err
		}
		adopted = true
	}
	return adopted, nil
}

// schedulingBlockedMessage returns "job <name> scheduling blocked: <reason>"
// when the Job's InProgress condition carries WorkloadSchedulingBlocked, or
// "" otherwise. The Job condition message already relays the scheduler's
// diagnosis, so the Workflow relays it verbatim (ADR-083).
//
// A Job whose workload create is being rejected (WorkloadCreationRejected,
// issue #488) is relayed the same way, as "job <name> creation rejected:
// <reason>", so the Workflow does not report a group as running when nothing
// was created.
func schedulingBlockedMessage(job *nvcrev1alpha1.Job) string {
	cond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobInProgress)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return ""
	}
	switch cond.Reason {
	case ReasonWorkloadSchedulingBlocked:
		return fmt.Sprintf("job %s scheduling blocked: %s", job.Name, cond.Message)
	case ReasonWorkloadCreationRejected:
		return fmt.Sprintf("job %s creation rejected: %s", job.Name, cond.Message)
	default:
		return ""
	}
}

func (r *WorkflowReconciler) hasRunningGroups(orch *nvcrev1alpha1.OrchestrationStatus) bool {
	for _, g := range orch.Groups {
		if g.Phase == nvcrev1alpha1.GroupRunning {
			return true
		}
	}
	return false
}

// allGroupsTerminal returns true if all groups have reached Succeeded or Failed phase.
func (r *WorkflowReconciler) allGroupsTerminal(orch *nvcrev1alpha1.OrchestrationStatus) bool {
	for _, g := range orch.Groups {
		if g.Phase != nvcrev1alpha1.GroupSucceeded && g.Phase != nvcrev1alpha1.GroupFailed {
			return false
		}
	}
	return len(orch.Groups) > 0
}

// countRunningGroups returns the number of groups with Running phase.
func countRunningGroups(orch *nvcrev1alpha1.OrchestrationStatus) int {
	count := 0
	for _, g := range orch.Groups {
		if g.Phase == nvcrev1alpha1.GroupRunning {
			count++
		}
	}
	return count
}

// hasNodeOverlap returns true if any node in the candidate group is
// already used by a Running group. This prevents scheduling conflicts
// where concurrent jobs compete for GPU resources on the same node.
func hasNodeOverlap(candidate *nvcrev1alpha1.GroupStatus, allGroups []nvcrev1alpha1.GroupStatus) bool {
	runningNodes := make(map[string]bool)
	for _, g := range allGroups {
		if g.Phase == nvcrev1alpha1.GroupRunning && g.Name != candidate.Name {
			for _, node := range g.Nodes {
				runningNodes[node] = true
			}
		}
	}
	for _, node := range candidate.Nodes {
		if runningNodes[node] {
			return true
		}
	}
	return false
}

// launchPendingGroups creates Jobs for pending groups, respecting maxConcurrent and overflow constraints.
func (r *WorkflowReconciler) launchPendingGroups(ctx context.Context, workflow *nvcrev1alpha1.Workflow, orch *nvcrev1alpha1.OrchestrationStatus) (ctrl.Result, error) {
	maxConcurrent := workflow.Spec.Orchestration.Execution.MaxConcurrent
	running := countRunningGroups(orch)

	// Retire every retried group's earlier attempts first, whether or not the
	// group can launch this pass. Retiring takes no concurrency slot, so a
	// group held back by maxConcurrent or a node overlap with a group launched
	// earlier in this pass still releases its failed Job and job-scoped
	// dependencies. (While other groups are running, this function is not
	// reached; updateStatusFromJobs retires instead.) A retried group launches
	// only once its earlier attempts are gone.
	refsAtStart := slices.Clone(workflow.Status.DependencyRefs)
	retired, err := r.retirePendingGroups(ctx, workflow, orch)
	if err != nil {
		return ctrl.Result{}, err
	}

	launched := false
	for i := range orch.Groups {
		g := &orch.Groups[i]
		if g.Phase != nvcrev1alpha1.GroupPending {
			continue
		}

		// Respect maxConcurrent limit
		if maxConcurrent > 0 && running >= maxConcurrent {
			break
		}

		// Skip groups that share nodes with currently running groups.
		// This prevents GPU resource conflicts in diagnose-mode confirmation
		// stage where buddy pairings can reference the same nodes.
		if hasNodeOverlap(g, orch.Groups) {
			continue
		}

		if !retired[g.Name] {
			continue
		}

		// Past the run deadline, start no new groups. Pending groups stay
		// Pending and fail on a later pass once running groups drain.
		if r.isDeadlineExceeded(workflow) {
			break
		}

		refsBefore := len(workflow.Status.DependencyRefs)
		if err := r.createJobForGroup(ctx, workflow, g, orch); err != nil {
			if errors.Is(err, errDependencyNotReady) {
				logf.FromContext(ctx).Info("Waiting for ComputeDomain controller to create channel templates", "group", g.Name)
				return ctrl.Result{RequeueAfter: r.getJobRequeueInterval()}, nil
			}
			// A holder from the previous attempt appeared after the retirement
			// check. Leave the group Pending for the next pass to retire it.
			// The refs this attempt recorded are dropped rather than written
			// with the other groups' launches: a recorded ref makes the next
			// launch skip creating the group's copies, and this set is
			// incomplete. The next pass adopts the ones that exist.
			if errors.Is(err, errPreviousAttemptRetiring) {
				logf.FromContext(ctx).Info("Waiting for the previous attempt's objects to be deleted",
					"group", g.Name, "reason", err.Error())
				workflow.Status.DependencyRefs = workflow.Status.DependencyRefs[:refsBefore]
				continue
			}
			// Deadline passed while creating this group's dependencies. Drop
			// the incomplete refs, leave the group Pending, and stop launching
			// so the deadline path can fail remaining groups.
			if errors.Is(err, errRunDeadlineExceeded) {
				logf.FromContext(ctx).Info("Run deadline exceeded before Job create; leaving group pending",
					"group", g.Name)
				workflow.Status.DependencyRefs = workflow.Status.DependencyRefs[:refsBefore]
				break
			}
			// A name collision with a foreign Job or dependency is terminal:
			// retrying cannot succeed while the foreign object holds the name,
			// and adopting or deleting it is never safe.
			if collision, ok := errors.AsType[*nameCollisionError](err); ok {
				logf.FromContext(ctx).Error(err, "Name collision while launching group", "group", g.Name)
				// Persist refs for dependency copies created before the collision
				// so the finalizer can clean them up (conflict-safe via the extra
				// func) — this failure is terminal, so there is no retry that
				// could re-record them.
				if statusErr := r.setWorkflowFailed(ctx, workflow, collision.Reason, err.Error(),
					applyDependencyRefs(workflow.Status.DependencyRefs)); statusErr != nil {
					logf.FromContext(ctx).Error(statusErr, "Failed to update Workflow status after name collision")
					// setWorkflowFailed already retries conflicts, so a
					// surviving error is a real write failure. This branch is
					// terminal (no requeue): return the error so the Failed
					// status is retried rather than silently dropped.
					return ctrl.Result{}, statusErr
				}
				return ctrl.Result{}, nil
			}
			// A conflict with the persisted gang-scheduling intent is terminal
			// for the same reason: the intent and a created Job's workload
			// metadata are both immutable, so retrying only reproduces the
			// conflict while the Workflow sits at InProgress with nothing
			// naming the cause. Route it to the same terminal failure path
			// discovery uses.
			if conflict, ok := errors.AsType[*gangSchedulingConflictError](err); ok {
				logf.FromContext(ctx).Error(err, "Gang scheduling conflict while launching group", "group", g.Name)
				if statusErr := r.setWorkflowFailed(ctx, workflow, ReasonGangSchedulingConflict, conflict.Error(),
					applyDependencyRefs(workflow.Status.DependencyRefs)); statusErr != nil {
					logf.FromContext(ctx).Error(statusErr, "Failed to update Workflow status after gang scheduling conflict")
					return ctrl.Result{}, statusErr
				}
				return ctrl.Result{}, nil
			}
			// A forbidden job-scoped dependency write after the access check
			// passed means the binding went away mid-run, unless a fresh
			// review says otherwise. Groups launched earlier in this pass
			// are already running, so they are recorded first and this
			// group stays Pending for the check before the next launch.
			if launched && r.AccessReviewer != nil && apierrors.IsForbidden(err) {
				logf.FromContext(ctx).Info("Write forbidden while launching group; leaving it pending",
					"group", g.Name, "error", err.Error())
				break
			}
			if result, stop, waitErr := r.awaitAccessOnForbidden(ctx, workflow, err,
				applyDependencyRefs(workflow.Status.DependencyRefs)); stop {
				return result, waitErr
			}
			// Forbidden although a fresh review allows the write: an
			// admission policy, webhook or ResourceQuota rejected it.
			// Retrying would leave the group Pending, where neither
			// timeoutPerJob nor the access timeout runs, so the Workflow
			// fails now with the rejection's message (ADR-092).
			if r.AccessReviewer != nil && apierrors.IsForbidden(err) {
				return r.failLaunchRejected(ctx, workflow, err)
			}
			return ctrl.Result{}, err
		}
		running++
		launched = true
	}

	if launched {
		if err := r.setWorkflowInProgress(ctx, workflow, ReasonJobCreated,
			fmt.Sprintf("Iteration %d/%d: %d groups running",
				orch.CurrentIteration, effectiveIterations(workflow.Spec.Orchestration), running)); err != nil {
			return ctrl.Result{}, err
		}
	} else if dropped := droppedDependencyRefs(refsAtStart, workflow.Status.DependencyRefs); len(dropped) > 0 {
		// Retirement confirmed some copies gone but nothing launched to carry
		// the refs' removal, as when a retried group is still retiring or
		// waits for a slot. Write it on its own so status stops naming objects
		// that no longer exist.
		if err := updateStatusWithRetry(ctx, r.Client, workflow, removeDroppedDependencyRefs(dropped)); err != nil {
			return ctrl.Result{}, err
		}
	}

	return r.requeueForWorkflow(workflow), nil
}

// failLaunchRejected fails the Workflow for a launch write that admission or
// quota rejected: the Job itself (JobCreationError) or one of its job-scoped
// dependencies (DependencyCreationError). Refs for dependency copies created
// before the rejection are persisted so the finalizer can clean them up.
func (r *WorkflowReconciler) failLaunchRejected(ctx context.Context, workflow *nvcrev1alpha1.Workflow, err error) (ctrl.Result, error) {
	reason, message := ReasonDependencyCreationError, fmt.Sprintf("Failed to create dependency: %v", err)
	if _, ok := errors.AsType[*jobCreateError](err); ok {
		reason, message = ReasonJobCreationError, fmt.Sprintf("Failed to create Job: %v", err)
	}
	logf.FromContext(ctx).Error(err, "Launch write rejected by admission or quota")
	if statusErr := r.setWorkflowFailed(ctx, workflow, reason, message,
		applyDependencyRefs(workflow.Status.DependencyRefs)); statusErr != nil {
		return ctrl.Result{}, statusErr
	}
	return ctrl.Result{}, nil
}

// createJobForGroup creates a Job for a specific group, pinned to that group's nodes.
func (r *WorkflowReconciler) createJobForGroup(ctx context.Context, workflow *nvcrev1alpha1.Workflow, group *nvcrev1alpha1.GroupStatus, orch *nvcrev1alpha1.OrchestrationStatus) error {
	log := logf.FromContext(ctx)

	jobName := r.getGroupJobName(workflow, group.Name, orch.CurrentIteration, group.Retries)

	specCopy := groupJobSpec(workflow)

	// Work out the per-job dependency copies and the spec that references
	// them, without writing anything yet.
	prepared, err := prepareJobDependencies(workflow, group, orch, specCopy)
	if err != nil {
		return fmt.Errorf("failed to prepare job dependencies for group %s: %w", group.Name, err)
	}
	patchedSpec := prepared.Spec

	// Check the manifests this Job will actually be created from, against the
	// dependency set they actually reference, and do it before any API write.
	// Preparation renames the job-scoped copies and rewrites the spec's
	// references to match, so validating the Workflow's templates instead
	// would be checking documents nothing gets submitted from — and creating
	// first would leave a runtime dependency behind for a Job that never runs.
	//
	// This is also the check that covers groups and iterations launched on
	// later reconciles, long after discovery ran. The conflict is terminal —
	// the intent is immutable, so no retry can reconcile the two.
	if err := platform.ValidateResolvedJobTemplate(
		patchedSpec, prepared.EffectiveDependencies, workflow.Spec.GangScheduler,
		platform.JobTemplateWorkloadLabelsPath); err != nil {
		return &gangSchedulingConflictError{
			err: fmt.Errorf("group %s: %w", group.Name, err),
		}
	}

	// Refs are appended even when creation errors: copies created before a
	// terminal failure (e.g. a name collision on a later dependency) must be
	// tracked so the finalizer can clean them up.
	jobRefs, err := r.createJobDependencies(ctx, workflow, group, orch, prepared)
	if len(jobRefs) > 0 {
		workflow.Status.DependencyRefs = append(workflow.Status.DependencyRefs, jobRefs...)
		// Dep refs are written together with group status by setWorkflowInProgress.
		// An intermediate Status().Update() here would replace workflow.Status with
		// the API response, invalidating the caller's orch/group pointers and causing
		// group.Phase = Running (set below) to write to stale memory.
		// Crash recovery: if we crash before the final write, createJobDependencies
		// handles AlreadyExists on re-create and re-adds the refs.
	}
	if err != nil {
		return fmt.Errorf("failed to ensure job dependencies for group %s: %w", group.Name, err)
	}

	job := &nvcrev1alpha1.Job{
		Name:      jobName,
		Namespace: workflow.Namespace,
		Spec:      *patchedSpec,
	}

	// Constrain where this job's pods can land.
	adapter, err := workload.ForSpec(&job.Spec.Workload)
	if err != nil {
		return fmt.Errorf("failed to get workload adapter: %w", err)
	}

	placement := workflow.Spec.Orchestration.Placement
	target := workflow.Spec.Orchestration.Target
	unpinned := nvcrev1alpha1.IsUnpinned(placement)

	// Pinned jobs get a hostname term for their group. Unpinned jobs get one only
	// if the target named explicit nodeNames. Both get the target carried onto the
	// pods, which Pinned never did: the pin masked the gap by landing pods on hosts
	// the discovery filter had already approved. See ADR-089.
	var gpuProducts []string
	if orch != nil {
		gpuProducts = orch.GPUProducts
	}
	if affinity := BuildNodeAffinity(
		PinnedHostnames(placement, group.Nodes, target), target, gpuProducts,
	); affinity != nil {
		adapter.SetNodeAffinity(&job.Spec.Workload, affinity)
	}

	// Override workload numNodes to match the actual group size.
	// Handles: clamped values, "all nodes" mode, overflow groups, and bisection.
	//
	// Skipped under Unpinned, where group.Nodes is empty: writing 0 would stop the
	// job running, and writing anything else would desynchronize the trainer from
	// the ComputeDomain that GB200/GB300 catalog entries size from the same
	// templated NodesPerJob. The templated value is already the authoritative one.
	if !unpinned {
		adapter.SetNumNodes(&job.Spec.Workload, len(group.Nodes))
	}

	// Toleration injection precedence (see ADR-063), resolved by JobTolerations.
	//
	// Under Unpinned the blanket narrows to the named GPU taints rather than
	// disappearing. ADR-023 justified Exists on the grounds that "workloads are
	// already pinned to specific nodes via NodeAffinity"; without the pin it would
	// let a job onto any tainted node with free GPUs. Tolerating nothing would
	// leave the launcher unschedulable on the tainted GPU fleets this is meant to
	// run on, so UnpinnedMPITolerations names the taints the catalog's own runtime
	// patches already list. See ADR-089.
	if tolerations, apply := JobTolerations(
		target, unpinned, workload.HasLauncherTarget(&job.Spec.Workload),
	); apply {
		adapter.SetTolerations(&job.Spec.Workload, tolerations)
	}

	// Disable MNNVL for diagnose stages that require it.
	if orch != nil && orch.Diagnose != nil {
		applyDiagnoseMNNVLOverride(&job.Spec.Workload, orch.Diagnose, group.Nodes)
	}

	// If the given targetSpec has a taintSelector entry which targets the
	// node.kubernetes.io/unschedulable taint, clear the NodeHealthMonitor to
	// prevent HardwareFailures for cordoned nodes. Otherwise, use the default
	// NodeHealthMonitor if one has not been specified.
	if TargetsCordonedNodes(workflow.Spec.Orchestration.Target) {
		job.Spec.NodeHealthMonitor = nil
	} else if job.Spec.NodeHealthMonitor == nil {
		job.Spec.NodeHealthMonitor = &nvcrev1alpha1.NodeHealthMonitor{
			CEL: &nvcrev1alpha1.CELNodeHealthCheck{
				Expression: `node.spec.unschedulable == true`,
			},
		}
	}

	// Merge labels from template metadata
	labels := make(map[string]string)
	maps.Copy(labels, workflow.Spec.JobTemplate.Labels)
	labels["app.kubernetes.io/managed-by"] = managedByValue
	labels["nvcre.nvidia.com/workflow"] = workflow.Name
	labels["nvcre.nvidia.com/group"] = group.Name
	job.SetLabels(labels)

	// Merge annotations from template metadata and store group nodes.
	annotations := make(map[string]string)
	if len(workflow.Spec.JobTemplate.Annotations) > 0 {
		maps.Copy(annotations, workflow.Spec.JobTemplate.Annotations)
	}
	// Set only when the group has nodes. Under Unpinned it does not, and writing
	// an empty value would make the annotation present-but-blank, which reads as
	// "this job ran on no nodes" rather than "ask where the pods actually landed".
	// groupNodeNames falls back to live pod discovery on the absent key.
	if len(group.Nodes) > 0 {
		annotations["nvcre.nvidia.com/group-nodes"] = strings.Join(group.Nodes, ",")
	}
	job.SetAnnotations(annotations)

	// Set owner reference so the Job is garbage collected when the Workflow is deleted
	if err := controllerutil.SetControllerReference(workflow, job, r.Scheme); err != nil {
		return fmt.Errorf("failed to set owner reference on Job: %w", err)
	}

	// Expiry during dependency writes must not create a new Job. Leave the
	// group Pending for the existing deadline handling on a later reconcile.
	if r.isDeadlineExceeded(workflow) {
		return errRunDeadlineExceeded
	}

	log.Info("Creating Job for group", "name", jobName, "group", group.Name, "iteration", orch.CurrentIteration)
	if err := r.createOrAdoptJob(ctx, workflow, job); err != nil {
		return &jobCreateError{err: err}
	}

	if err := r.setDependencyOwners(ctx, job, jobRefs); err != nil {
		return err
	}

	now := metav1.Now()
	group.Phase = nvcrev1alpha1.GroupRunning
	group.JobRef = &nvcrev1alpha1.WorkloadReference{
		APIVersion: "nvcre.nvidia.com/v1alpha1",
		Kind:       kindJob,
		Name:       jobName,
		Namespace:  workflow.Namespace,
	}
	group.StartTime = &now

	return nil
}

// groupJobSpec returns a copy of the Job spec every group's Job starts from: the
// template, with the performance thresholds and measurement timeout from the
// Workflow's ValidationSpec. Launching and retiring both prepare job-scoped
// dependencies from it, so they agree on which copies a group has.
func groupJobSpec(workflow *nvcrev1alpha1.Workflow) *nvcrev1alpha1.JobSpec {
	spec := workflow.Spec.JobTemplate.Spec.DeepCopy()
	if v := workflow.Spec.Validation; v != nil && v.Performance != nil {
		if v.Performance.Thresholds != nil && len(v.Performance.Thresholds.Thresholds) > 0 {
			spec.Thresholds = v.Performance.Thresholds.Thresholds
		}
		if v.Performance.MeasurementTimeout != nil {
			spec.MeasurementTimeout = v.Performance.MeasurementTimeout
		}
	}
	return spec
}

// jobReader returns the APIReader when available, falling back to r.Client.
// The fallback is only safe when r.Client has no cache, as with the fake
// clients in unit tests that call the reconciler directly; SetupWithManager
// always sets APIReader so a manager-backed reconciler never takes it.
func (r *WorkflowReconciler) jobReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// createOrAdoptJob creates the Job or verifies the existing one belongs to this Workflow.
func (r *WorkflowReconciler) createOrAdoptJob(ctx context.Context, workflow *nvcrev1alpha1.Workflow, job *nvcrev1alpha1.Job) error {
	log := logf.FromContext(ctx)
	jobName := job.Name
	if err := r.Create(ctx, job); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			log.Error(err, "Failed to create Job", "name", jobName)
			return fmt.Errorf("failed to create Job %s: %w", jobName, err)
		}
		// Fetch the existing Job and verify it is the one this Workflow created —
		// a duplicate create caused by cache lag or a crash-retry. A foreign Job
		// with a colliding name is never adopted. Read live: the holder may have
		// been created moments ago, and cache lag is the case this is handling,
		// so a cached read here would just fail the reconcile (issue #385).
		if err := r.jobReader().Get(ctx, client.ObjectKeyFromObject(job), job); err != nil {
			return fmt.Errorf("failed to get existing Job %s: %w", jobName, err)
		}
		if !metav1.IsControlledBy(job, workflow) {
			// A foreign holder that is already terminating releases the name
			// shortly: retry with backoff instead of failing terminally.
			if !job.DeletionTimestamp.IsZero() {
				return fmt.Errorf("existing Job %q in namespace %q is being deleted; retrying",
					jobName, workflow.Namespace)
			}
			return &nameCollisionError{
				Reason: ReasonJobNameCollision,
				Message: fmt.Sprintf("Job %q already exists in namespace %q and is not controlled by Workflow %q; refusing to adopt it",
					jobName, workflow.Namespace, workflow.Name),
			}
		}
		// This Workflow's own Job, but on its way out. Each retry attempt has its
		// own name (getGroupJobName), so this is not a previous attempt being
		// retired; something else deleted this attempt's Job, and the Job
		// controller holds it with a finalizer until its pods have drained.
		// Adopting it would point the group at a Job that is about to vanish and
		// fail the group on the next pass. The name frees up shortly; retry with
		// backoff.
		if !job.DeletionTimestamp.IsZero() {
			return fmt.Errorf("previous Job %q in namespace %q is still being deleted; retrying",
				jobName, workflow.Namespace)
		}
		log.Info("Job already exists and is controlled by this Workflow, proceeding", "name", jobName)
	}
	return nil
}

// setDependencyOwners sets the Job as the owner of its job-scoped dependencies so they cascade on Job deletion.
func (r *WorkflowReconciler) setDependencyOwners(ctx context.Context, job *nvcrev1alpha1.Job, refs []nvcrev1alpha1.DependencyResourceRef) error {
	for _, ref := range refs {
		if ref.Kind == "" {
			continue
		}
		dep := &unstructured.Unstructured{}
		dep.SetAPIVersion(ref.APIVersion)
		dep.SetKind(ref.Kind)
		dep.SetName(ref.Name)
		dep.SetNamespace(ref.Namespace)
		if err := r.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
			return fmt.Errorf("failed to get dependency %s for owner reference: %w", ref.Name, err)
		}
		// Skip cluster-scoped resources — a namespaced Job cannot own them.
		// Cleanup is handled by cleanupScopedDependencies via DependencyRefs.
		if dep.GetNamespace() == "" {
			continue
		}
		if err := controllerutil.SetOwnerReference(job, dep, r.Scheme); err != nil {
			return fmt.Errorf("failed to set Job owner on dependency %s: %w", ref.Name, err)
		}
		if err := r.Update(ctx, dep); err != nil {
			return fmt.Errorf("failed to update dependency %s with Job owner: %w", ref.Name, err)
		}
	}
	return nil
}

// failTimedOutJob marks a Job that exceeded timeoutPerJob as failed and
// completes its group, reporting the outcome completeTerminalGroup reached:
// groupStillRunning while the group's pods drain.
func (r *WorkflowReconciler) failTimedOutJob(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
	g *nvcrev1alpha1.GroupStatus,
	job *nvcrev1alpha1.Job,
) (groupOutcome, error) {
	timeoutMsg := "Job exceeded timeoutPerJob"
	if job.Status.SchedulingBlockedSince != nil {
		timeoutMsg = "Job exceeded timeoutPerJob while its pods were unschedulable"
	}
	return r.failJobWithTimeout(ctx, workflow, orch, g, job, ReasonJobTimedOut, timeoutMsg)
}

// failJobForDeadline marks a running Job failed because its owning
// Certification's run deadline was exceeded, through the same timeout,
// node-attribution, and pod-drain path that timeoutPerJob uses (issue #521).
func (r *WorkflowReconciler) failJobForDeadline(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
	g *nvcrev1alpha1.GroupStatus,
	job *nvcrev1alpha1.Job,
) (groupOutcome, error) {
	timeoutMsg := "Job terminated: Certification run deadline exceeded"
	if job.Status.SchedulingBlockedSince != nil {
		timeoutMsg = "Job terminated: Certification run deadline exceeded while its pods were unschedulable"
	}
	return r.failJobWithTimeout(ctx, workflow, orch, g, job, ReasonRunDeadlineExceeded, timeoutMsg)
}

func (r *WorkflowReconciler) failJobWithTimeout(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
	g *nvcrev1alpha1.GroupStatus,
	job *nvcrev1alpha1.Job,
	reason, timeoutMsg string,
) (groupOutcome, error) {
	// Capture logs from running pods BEFORE deleting the workload.
	// For MPI tests, the launcher pod has the actual NCCL output.
	r.captureTimeoutLog(ctx, job)
	// Mark Job as failed. The Job object stays for the report.
	// Clear InProgress and Succeeded with the same loop the Job
	// tier uses, but keep this a single direct update: a conflict
	// must fail the reconcile rather than overwrite a concurrent
	// Job-tier verdict (ADR-086 decision B, ADR-080 decision 3).
	before := append([]metav1.Condition(nil), job.Status.Conditions...)
	applyExclusiveConditions(&job.Status.Conditions,
		[]string{nvcrev1alpha1.JobInProgress, nvcrev1alpha1.JobSucceeded, nvcrev1alpha1.JobFailed},
		nvcrev1alpha1.JobFailed, reason, timeoutMsg, job.Generation)
	// Attribute the timeout to the group's nodes. This path writes the Job
	// status directly rather than going through setJobFailed, which is the only
	// other place a failing Job seeds FailedNodes, so without this a timed-out
	// certification reports no failed nodes at all (ADR-099). The reason is
	// WorkloadFailed because the enum has no timeout value; the condition above
	// carries ReasonJobTimedOut or ReasonRunDeadlineExceeded, the same split the
	// threshold path already makes.
	//
	// A job that timed out while its pods were unschedulable is excluded. The
	// workload never ran on those nodes, and the Job tier already treats
	// scheduling-blocked time as not-running: it pauses the runtime clock and
	// skips stall detection. Recording them would make them indistinguishable
	// from nodes that ran and crashed, since only failedNodeDetails carries the
	// message that tells the two apart. The Job still fails and its condition
	// still explains why.
	if len(job.Status.FailedNodes) == 0 && job.Status.SchedulingBlockedSince == nil {
		job.Status.FailedNodes = noderesults.NodesWithFailureDetails(
			g.Nodes, ReasonWorkloadFailed, timeoutMsg)
	}
	if err := r.Status().Update(ctx, job); err != nil {
		return 0, fmt.Errorf("failed to update timed-out Job %s status: %w", job.Name, err)
	}
	for _, flip := range conditionFlip(before, job.Status.Conditions, []string{nvcrev1alpha1.JobFailed}) {
		if flip.After.Present && flip.After.Status == metav1.ConditionTrue {
			r.eventf(job, corev1.EventTypeWarning, flip.Condition.Reason, "%s", flip.Condition.Message)
		}
	}
	// Complete through the same path a re-observed terminal Job
	// takes: completeTerminalGroup deletes the workload (the Job
	// object is preserved for the report; only the TrainJob is
	// removed) and holds the group and its scoped dependencies
	// behind the pod-drain barrier (issue #121). Routing both the
	// no-pods and the pods-draining timeout completions through
	// one path keeps the side effects identical regardless of
	// drain timing; the timeout reason set above keeps the job
	// from being retried on either pass.
	return r.completeTerminalGroup(ctx, workflow, orch, g, job, getJobTerminalState(job))
}

// updateStatusFromJobs checks all running groups and updates their status from
// their Jobs. It also retires the earlier attempts of retried groups that are
// waiting to launch.
func (r *WorkflowReconciler) updateStatusFromJobs(ctx context.Context, workflow *nvcrev1alpha1.Workflow) (ctrl.Result, error) {
	orch := r.ensureOrchestrationStatus(workflow)

	// Stamp the backing PV of owned PVCs as soon as they bind. Job-scoped
	// PVCs cascade-delete with their Job on a real cluster, so waiting for a
	// cleanup path to stamp the PV can be too late (the PVC may already be
	// gone by then). See markPVsForOwnedPVCs.
	r.markPVsForOwnedPVCs(ctx, workflow)

	anyRunning := false
	statusChanged := false
	// changed names the groups this pass mutated. The tail write merges only
	// those into whatever the API server holds, so a group this pass did not
	// touch is never overwritten from a cached view that may be behind.
	changed := map[string]bool{}
	markChanged := func(g *nvcrev1alpha1.GroupStatus) {
		statusChanged = true
		changed[g.Name] = true
	}
	// stale is set when a group's cached state has been superseded on the API
	// server (see groupViewIsStale). The group is left alone this pass and the
	// reconcile requeues immediately to read the state the cache has not yet
	// delivered.
	stale := false
	// blockedMsg carries the first running Job's scheduling-blocked diagnosis
	// up to the Workflow condition (ADR-083).
	blockedMsg := ""
	var accessWriteErr error
	// A group that finished this pass deletes its job-scoped dependencies and
	// drops their refs in memory, and retirement below drops the refs of
	// copies it confirmed gone. The tail write carries those removals, as it
	// carries the groups. (A group this pass retries deletes nothing; its refs
	// stay until retirePreviousAttempts confirms the copies are gone.)
	refsBefore := slices.Clone(workflow.Status.DependencyRefs)

	// A retried group cannot launch while any group is running, and this is
	// the only branch a reconcile takes until then. Retire its earlier
	// attempts here, so the failed Job and its job-scoped dependencies (a
	// ComputeDomain on the group's nodes, say) do not outlive the slowest
	// sibling. This runs before the groups are observed, so it sees only
	// groups that were Pending in the status this pass read: their retry is
	// already written. A group this pass retries is retired on a later pass.
	if _, err := r.retirePendingGroups(ctx, workflow, orch); err != nil {
		return ctrl.Result{}, err
	}

	for i := range orch.Groups {
		g := &orch.Groups[i]
		if g.Phase != nvcrev1alpha1.GroupRunning || g.JobRef == nil {
			continue
		}
		outcome, blocked, err := r.observeRunningGroup(ctx, workflow, orch, g)
		if err != nil {
			if _, denied := errors.AsType[*accessDeniedWriteError](err); denied {
				// Earlier groups may already have completed or recorded a retry.
				// Persist their transitions before recording the wait; this
				// group's unfinished transition is not in changed.
				accessWriteErr = err
				break
			}
			return ctrl.Result{}, err
		}
		switch outcome {
		case groupStillRunning:
			anyRunning = true
			if blockedMsg == "" {
				blockedMsg = blocked
			}
		case groupChanged:
			markChanged(g)
		case groupViewStale:
			stale = true
		}
	}

	droppedRefs := droppedDependencyRefs(refsBefore, workflow.Status.DependencyRefs)
	if statusChanged || len(droppedRefs) > 0 || (anyRunning && accessWriteErr == nil) {
		runningCount := countRunningGroups(orch)
		msg := fmt.Sprintf("Iteration %d/%d: %d groups running",
			orch.CurrentIteration, effectiveIterations(workflow.Spec.Orchestration), runningCount)
		reason := ReasonJobRunning
		if blockedMsg != "" {
			reason = ReasonJobSchedulingBlocked
			msg = msg + "; " + blockedMsg
		}
		// The loop above mutated orch.Groups on workflow.Status directly. Hand
		// those phases to the condition write so they land in the same update:
		// updateStatusWithRetry skips the write when its mutate reports no change,
		// and refetches on conflict, so status mutated outside the callback is
		// dropped on both paths. That left a completed group stuck Running and the
		// Workflow never finished — a passing run reported as a timeout.
		//
		// Only the groups this pass changed are carried over, matched by name.
		// The others keep whatever the API server has, which matters after a
		// conflict refetch: this pass started from a cached view, and a group it
		// did not touch may already have moved on (a retry reset, say). Writing
		// the whole slice back would put that group where the stale view had
		// it, Running on a Job that no longer exists, and the next pass would
		// fail it.
		want := make([]nvcrev1alpha1.GroupStatus, len(orch.Groups))
		copy(want, orch.Groups)
		applyGroups := func(w *nvcrev1alpha1.Workflow) bool {
			if w.Status.Orchestration == nil || !statusChanged {
				return false
			}
			applied := false
			for i := range w.Status.Orchestration.Groups {
				name := w.Status.Orchestration.Groups[i].Name
				if !changed[name] {
					continue
				}
				for j := range want {
					if want[j].Name == name {
						w.Status.Orchestration.Groups[i] = want[j]
						applied = true
						break
					}
				}
			}
			return applied
		}
		statusTarget := workflow
		if accessWriteErr != nil {
			// applyGroups protects untouched groups after a conflict refetch,
			// but the first attempt would otherwise write the rejected group's
			// in-memory mutations too. Start from persisted status here.
			statusTarget = &nvcrev1alpha1.Workflow{}
			if err := r.jobReader().Get(ctx, client.ObjectKeyFromObject(workflow), statusTarget); err != nil {
				return ctrl.Result{}, fmt.Errorf("reload Workflow to preserve completed groups before the access wait: %w", err)
			}
		}
		// A group that completed this pass may have written node results and
		// pointed the Workflow at them. Carry those refs like the groups, so a
		// conflict refetch or the reload above does not drop them while the
		// ConfigMap they name survives. A denied write never sets a ref.
		if err := r.setWorkflowInProgress(ctx, statusTarget, reason, msg, applyGroups,
			applySucceededNodesRef(workflow.Status.SucceededNodesRef),
			applyFailedNodesRef(workflow.Status.FailedNodesRef),
			removeDroppedDependencyRefs(droppedRefs)); err != nil {
			return ctrl.Result{}, err
		}
	}

	if accessWriteErr != nil {
		return ctrl.Result{}, accessWriteErr
	}
	if stale {
		return ctrl.Result{RequeueAfter: requeueImmediate}, nil
	}
	// Requeue to check for more pending groups to launch or iteration completion
	return r.requeueForWorkflow(workflow), nil
}

// groupOutcome is what one pass of observeRunningGroup concluded about a group.
type groupOutcome int

const (
	// groupStillRunning: the group stays Running and nothing on it changed.
	groupStillRunning groupOutcome = iota
	// groupChanged: the group's status was mutated and must be written.
	groupChanged
	// groupViewStale: the cached group state has been superseded on the API
	// server; leave it alone this pass and requeue immediately.
	groupViewStale
)

// observeRunningGroup reconciles one Running group against its Job and reports
// what happened to it. blocked carries the Job's scheduling-blocked diagnosis
// when the group is still running (ADR-083), and is empty otherwise.
func (r *WorkflowReconciler) observeRunningGroup(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus, g *nvcrev1alpha1.GroupStatus,
) (outcome groupOutcome, blocked string, err error) {
	log := logf.FromContext(ctx)
	ref := g.JobRef
	ns := ref.Namespace
	if ns == "" {
		ns = workflow.Namespace
	}
	key := client.ObjectKey{Namespace: ns, Name: ref.Name}

	job := &nvcrev1alpha1.Job{}
	if err := r.Get(ctx, key, job); err != nil {
		if !apierrors.IsNotFound(err) {
			return 0, "", fmt.Errorf("failed to get Job %s: %w", ref.Name, err)
		}
		return r.observeMissingJob(ctx, workflow, orch, g, key)
	}

	// Treat a Job with DeletionTimestamp as deleted — its finalizer will
	// clean up the workload, but the Workflow should not wait for it
	// beyond the pod-drain barrier: the scoped dependencies below provide
	// DRA allocations to the workload's pods, and deleting them while
	// pods are still terminating causes CUDA error 719 (issue #121).
	if !job.DeletionTimestamp.IsZero() {
		if behind, err := r.groupViewIsStale(ctx, workflow, g, ref.Name); err != nil {
			return 0, "", err
		} else if behind {
			return groupViewStale, "", nil
		}
		// Attribute before the drain wait, not after. The barrier below holds
		// until the job's Running and Pending pods are gone, and once they are
		// there is nothing left to read placement from; the Job controller's
		// finalizer waits on the same drain, so the confirmed-deletion branch
		// arrives even later. This is the one reconcile that still sees the
		// pods, so it records what it finds, partial or not (terminal=true),
		// and the write goes out even though the group stays Running.
		backfilled := r.backfillGroupNodes(ctx, workflow, orch, g, job.Namespace, job.Name, true)
		if shouldWaitForPodDrain(ctx, newPodReader(r.Client, r.APIReader), job) {
			if backfilled {
				return groupChanged, "", nil
			}
			return groupStillRunning, "", nil
		}
		r.failGroupForLostJob(ctx, workflow, orch, g, key, "Job is being deleted, marking group as failed")
		return groupChanged, "", nil
	}

	ts := getJobTerminalState(job)

	// Record where the scheduler actually put this job, for modes where the
	// controller did not choose. Done before the terminal-state handling
	// below so a job that fails is attributed to its nodes rather than to
	// nothing, and told whether the job is terminal because that is the last
	// chance to record anything: the caller only visits Running groups.
	backfilled := r.backfillGroupNodes(ctx, workflow, orch, g, job.Namespace, job.Name, ts.terminal)

	if !ts.terminal {
		if r.isDeadlineExceeded(workflow) {
			log.Info("Run deadline exceeded, terminating workload", "group", g.Name, "job", ref.Name)
			r.backfillGroupNodes(ctx, workflow, orch, g, job.Namespace, job.Name, true)
			outcome, err = r.failJobForDeadline(ctx, workflow, orch, g, job)
			if err != nil {
				return 0, "", err
			}
			return outcome, "", nil
		}
		if r.isJobTimedOut(workflow, g, job) {
			log.Info("Job timed out, terminating workload", "group", g.Name, "job", ref.Name)
			// The timeout ends the group, so this is the last chance to record
			// where it ran. The backfill above was told terminal=false because
			// the Job itself is not terminal, and under Unpinned that leaves a
			// partially placed group's nodes unrecorded. Re-run it as terminal
			// so the attribution below has them.
			r.backfillGroupNodes(ctx, workflow, orch, g, job.Namespace, job.Name, true)
			outcome, err = r.failTimedOutJob(ctx, workflow, orch, g, job)
			if err != nil {
				return 0, "", err
			}
			return outcome, "", nil
		}
		if backfilled {
			// The write still has to happen; the group just also stays running,
			// which the caller's tail write covers because it runs whenever
			// anything changed or anything is running.
			return groupChanged, schedulingBlockedMessage(job), nil
		}
		return groupStillRunning, schedulingBlockedMessage(job), nil
	}

	// Keep the group running until the Job controller finishes threshold
	// evaluation (ValidationFailed=True/False). Measurement collection and
	// CEL evaluation happen only in the Job controller. Past the run deadline
	// an unknown verdict must not become a pass: fail the Job with
	// ReasonRunDeadlineExceeded instead of completing the group as Succeeded
	// (issue #521).
	if ts.succeeded && isJobAwaitingThresholdEvaluation(job) {
		if r.isDeadlineExceeded(workflow) {
			log.Info("Run deadline exceeded while awaiting threshold evaluation",
				"group", g.Name, "job", ref.Name)
			r.backfillGroupNodes(ctx, workflow, orch, g, job.Namespace, job.Name, true)
			outcome, err = r.failJobForDeadline(ctx, workflow, orch, g, job)
			if err != nil {
				return 0, "", err
			}
			return outcome, "", nil
		}
		log.V(1).Info("Waiting for job threshold evaluation", "group", g.Name, "job", ref.Name)
		if backfilled {
			return groupChanged, "", nil
		}
		return groupStillRunning, "", nil
	}

	outcome, err = r.completeTerminalGroup(ctx, workflow, orch, g, job, ts)
	if err != nil {
		return 0, "", err
	}
	if outcome == groupStillRunning && backfilled {
		return groupChanged, "", nil
	}
	return outcome, "", nil
}

// observeMissingJob handles a Running group whose Job is not in the cache.
//
// A cache miss is not proof of deletion. The Job informer and the Workflow
// informer are independent watches: the write that makes this group readable
// as Running comes after the Job's Create, so the first reconcile to arrive
// here carries no guarantee that the Job informer has caught up. Confirm
// against the API server before acting, because this branch is not reversible
// (issue #385).
//
// Once the absence is confirmed, no pod-drain barrier is needed: the Job's
// finalizer only unregisters after the workload's pods are gone (bounded by
// podDrainGracePeriod), so the pods have already drained. That reasoning
// applies to a confirmed absence only, which is why the uncached read is
// load-bearing and not a mere optimisation: an unconfirmed cache miss leaves
// running pods holding the DRA allocations cleaned up below.
func (r *WorkflowReconciler) observeMissingJob(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus, g *nvcrev1alpha1.GroupStatus, key client.ObjectKey,
) (groupOutcome, string, error) {
	log := logf.FromContext(ctx)
	job := &nvcrev1alpha1.Job{}
	if err := r.jobReader().Get(ctx, key, job); err == nil {
		log.V(1).Info("Job not yet in cache; leaving the group running", "group", g.Name, "job", key.Name)
		return groupStillRunning, "", nil
	} else if !apierrors.IsNotFound(err) {
		return 0, "", fmt.Errorf("failed to confirm Job %s: %w", key.Name, err)
	}
	if behind, err := r.groupViewIsStale(ctx, workflow, g, key.Name); err != nil {
		return 0, "", err
	} else if behind {
		return groupViewStale, "", nil
	}
	r.failGroupForLostJob(ctx, workflow, orch, g, key, "Job was deleted, marking group as failed")
	return groupChanged, "", nil
}

// failGroupForLostJob moves a Running group to Failed because its Job is gone
// or going, after a last attempt at attributing the failure. By the time either
// caller reaches this the pods have usually drained, so the backfill here is a
// backstop; the DeletionTimestamp branch records placement before its drain
// wait, and the backfill is a no-op once a list is recorded.
func (r *WorkflowReconciler) failGroupForLostJob(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus, g *nvcrev1alpha1.GroupStatus, key client.ObjectKey, why string,
) {
	logf.FromContext(ctx).Info(why, "group", g.Name, "job", key.Name)
	r.backfillGroupNodes(ctx, workflow, orch, g, key.Namespace, key.Name, true)
	r.cleanupScopedDependencies(ctx, workflow, "job", g.Name, orch.CurrentIteration)
	now := metav1.Now()
	g.Phase = nvcrev1alpha1.GroupFailed
	g.CompletionTime = &now
	g.JobRef = nil
}

// groupViewIsStale reports whether the cached Workflow this reconcile is acting
// on has already been superseded for the given group: in the Workflow as the API
// server has it now, the group is no longer Running on jobName in the same
// iteration and with the same retry count.
//
// It guards the two places updateStatusFromJobs fails a group because its Job
// is gone or going, and the retry decision in completeTerminalGroup. A retry
// moves a Running group to Pending, and retirePreviousAttempts deletes the
// failed attempt's Job on a later pass. The Job's deletion is a watch event in
// its own right, and the reconcile it triggers can start before the status
// write that recorded the retry has reached the informer cache. That reconcile
// then sees the group still Running on a Job that is being deleted, which is
// exactly what an external deletion looks like, and fails it; or, seeing the
// failed Job before its deletion, decides the retry a second time. Either way
// the retry budget is miscounted.
//
// The iteration reset in handleIterationComplete deletes Jobs too, but only of
// groups whose terminal phase was already in the cache it read, so no later
// view can show them Running and neither branch here is reachable for them.
//
// Both branches are irreversible, so like the Job existence check above them
// they confirm against the API server before acting. A live view that no longer
// has the group Running on this Job means the cached one is behind; the caller
// leaves the group alone and requeues, and the next reconcile reads the state
// the reset produced. A failed read is returned as an error so the controller's
// backoff applies, the same as a failed confirmation of the Job itself. Neither
// can wedge the Workflow: the cache converges on the live object, and once it
// has, the group is no longer Running and this path is not entered.
//
// Retries and the iteration are compared as well as the Job name. Attempts and
// iterations already have distinct Job names, so this does not depend on the
// naming scheme to tell them apart.
func (r *WorkflowReconciler) groupViewIsStale(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow, g *nvcrev1alpha1.GroupStatus, jobName string,
) (bool, error) {
	log := logf.FromContext(ctx)
	live := &nvcrev1alpha1.Workflow{}
	// jobReader is the uncached reader; its name predates this second use.
	if err := r.jobReader().Get(ctx, client.ObjectKeyFromObject(workflow), live); err != nil {
		return false, fmt.Errorf("failed to confirm group %s against the API server: %w", g.Name, err)
	}
	cachedIteration := 0
	if workflow.Status.Orchestration != nil {
		cachedIteration = workflow.Status.Orchestration.CurrentIteration
	}
	if live.Status.Orchestration != nil {
		for i := range live.Status.Orchestration.Groups {
			lg := &live.Status.Orchestration.Groups[i]
			if lg.Name != g.Name {
				continue
			}
			if lg.Phase == nvcrev1alpha1.GroupRunning && lg.JobRef != nil && lg.JobRef.Name == jobName &&
				lg.Retries == g.Retries && live.Status.Orchestration.CurrentIteration == cachedIteration {
				return false, nil
			}
			log.V(1).Info("Cached group state is behind the API server; leaving the group alone this pass",
				"group", g.Name, "job", jobName, "cachedPhase", g.Phase, "livePhase", lg.Phase)
			return true, nil
		}
	}
	log.V(1).Info("Group is absent from the live Workflow status; leaving it alone this pass",
		"group", g.Name, "job", jobName)
	return true, nil
}

// backfillGroupNodes records the nodes a group's Job actually landed on, and
// reports whether it changed the group.
//
// Only Unpinned needs this. Under Pinned the controller chose the nodes and
// wrote them at partition time, so g.Nodes is already authoritative and reading
// live pods could only disagree with it. Under Unpinned the scheduler chose, so
// the group starts with no nodes and this is the only way the Workflow learns
// which machines ran: every downstream consumer of placement, from succeeded and
// failed node accounting to the per-domain topology gauges, reads g.Nodes.
//
// While the job is still running the write is gated on a complete placement. A
// multi-node job is routinely observed with some pods bound and others still
// Pending, and persisting that prefix would leave a short list that every later
// read treats as the whole group, since the len(g.Nodes) == 0 guard would stop
// re-firing. Waiting costs one reconcile and makes a recorded list mean all of
// it.
//
// Once the job is terminal that gate has to come off. The caller's loop only
// visits groups that are still GroupRunning, so a terminal reconcile is the
// last one that can record anything, and a job that failed with half its pods
// bound is exactly the case attribution exists for: holding out for a complete
// list there would attribute the failure to no nodes at all. A partial list
// beats an empty one, and nothing re-reads it expecting NodesPerJob entries.
// It takes the Job's namespace and name rather than the object because two of
// its three call sites run on a Job that is gone or going: one has only the
// JobRef left to go on, and neither can wait for a live read. Pods outlive the
// Job object briefly in both cases, so the lookup still has something to find.
func (r *WorkflowReconciler) backfillGroupNodes(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
	g *nvcrev1alpha1.GroupStatus,
	jobNamespace, jobName string,
	terminal bool,
) bool {
	if !nvcrev1alpha1.IsUnpinned(workflow.Spec.Orchestration.Placement) ||
		len(g.Nodes) > 0 || r.NodeDiscoverer == nil {
		return false
	}

	log := logf.FromContext(ctx)
	names, err := r.NodeDiscoverer.DiscoverPlacedNodesForJob(ctx, jobNamespace, jobName)
	if err != nil {
		// Attribution is reporting detail, not a reason to fail a running job.
		// The next reconcile tries again.
		log.V(1).Info("Could not discover placed nodes yet", "group", g.Name, "job", jobName, "error", err)
		return false
	}
	if len(names) == 0 {
		return false
	}
	if !terminal && (orch.NodesPerJob <= 0 || len(names) != orch.NodesPerJob) {
		log.V(1).Info("Placement not complete yet, leaving the group's nodes unrecorded",
			"group", g.Name, "job", jobName, "placed", len(names), "expected", orch.NodesPerJob)
		return false
	}

	g.Nodes = names
	log.Info("Recorded unpinned group placement", "group", g.Name, "job", jobName, "nodes", names)
	return true
}

// resetUnpinnedGroupNodes clears a group's recorded placement before it runs
// again, under Unpinned only.
//
// Every reset of a group to Pending has to call this. The next job is one the
// scheduler places afresh, so the previous attempt's nodes are a guess about it,
// and backfillGroupNodes above only fires on an empty list: a stale list is never
// corrected, so the group reports having run wherever the first attempt happened
// to land. The list also reaches the Job through the group-nodes annotation,
// which groupNodeNames prefers over live pod discovery, so a failure after a
// retry would be attributed to nodes that ran the attempt before it.
//
// Pinned keeps its nodes. The controller assigned them, the job is recreated on
// the same hosts, and clearing them would lose the only record of the partition.
//
// Empty slice rather than nil: nodes is a required CRD field and nil marshals to
// null, which the API server rejects.
func resetUnpinnedGroupNodes(placement string, g *nvcrev1alpha1.GroupStatus) {
	if !nvcrev1alpha1.IsUnpinned(placement) {
		return
	}
	g.Nodes = []string{}
}

// completeTerminalGroup finishes a group whose Job reached a terminal state.
// On failure it terminates the workload first and holds the group open —
// groupStillRunning, no phase change, no dependency cleanup — until the workload's
// pods are gone (the pod-drain barrier, issue #121): the job-scoped
// dependencies provide DRA allocations (ComputeDomain channels) to those pods,
// and deleting them while pods are still terminating kills every pod process
// with CUDA error 719. The Job keeps its terminal conditions, so the next
// reconcile re-enters here and retries the check; podDrainGracePeriod bounds
// the wait. Once drained (or on success, whose pods have already exited) it
// cleans up job-scoped dependencies and moves the group to its final phase
// (groupChanged). A retry instead resets the group to Pending and leaves the
// Job and its dependencies for retirePreviousAttempts, or reports
// groupViewStale when the API server has already moved the group on.
func (r *WorkflowReconciler) completeTerminalGroup(
	ctx context.Context,
	workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus,
	g *nvcrev1alpha1.GroupStatus,
	job *nvcrev1alpha1.Job,
	ts jobTerminalState,
) (groupOutcome, error) {
	log := logf.FromContext(ctx)
	jobFailed := ts.failed || ts.hwFailed || ts.validationFailed

	// Hold the group until the Job tier has accounted for its per-component
	// rows. Ahead of the workload delete below on purpose: that call takes the
	// pods, and the pods' logs are where those rows come from. Bounded by
	// componentSealGracePeriod, and a no-op for a Job that declares none.
	if shouldWaitForComponentSeal(ctx, job) {
		log.V(1).Info("Waiting for the Job's component results to be sealed",
			"group", g.Name, "job", job.Name)
		return groupStillRunning, nil
	}

	if jobFailed {
		// Delete the workload to free GPUs and stop hanging pods. This happens
		// before the retry/terminal decision so pods start draining either way.
		r.deleteWorkloadForJob(ctx, job)
		if shouldWaitForPodDrain(ctx, newPodReader(r.Client, r.APIReader), job) {
			return groupStillRunning, nil
		}
	}

	// Retry unless the budget is spent. Timed-out jobs and Workflows past their
	// run deadline are excluded: the timeout path terminates them for good, and
	// without the exclusion a timed-out job re-entering here during the pod-drain
	// wait would be retried.
	retryLimit := workflow.Spec.Orchestration.Execution.RetryFailedGroups
	retry := jobFailed && retryLimit > 0 && g.Retries < retryLimit &&
		!isJobTimedOutFailure(job) && !r.isDeadlineExceeded(workflow)

	// Spending a retry is decided from this group's cached state, so confirm it
	// before touching anything: if the API server already has the group past
	// this attempt (the transition below was written, and the cache has not
	// caught up), deciding again would spend a second retry on the same failure.
	if retry {
		if behind, err := r.groupViewIsStale(ctx, workflow, g, job.Name); err != nil {
			return 0, err
		} else if behind {
			return groupViewStale, nil
		}
	}

	now := metav1.Now()
	g.CompletionTime = &now

	// Copy this attempt's component-result seal onto the group. Assigned by
	// attempt rather than accumulated, because this function is re-entered;
	// the Workflow total is recomputed from these entries (ADR-090).
	observeComponentSeal(g, job, g.Retries)

	if len(job.Status.FailedNodes) > 0 {
		if err := r.nodeResultsWriteError(ctx, workflow, r.recordFailedNodes(ctx, workflow, job.Status.FailedNodes),
			"Failed to record failed nodes to ConfigMap"); err != nil {
			return 0, err
		}
	}

	switch {
	case retry:
		log.Info("Retrying failed group", "group", g.Name, "retry", g.Retries+1, "limit", retryLimit)
		// Record the retry and delete nothing. The failed Job and its job-scoped
		// dependencies stay until the transition is written, and are retired by
		// retirePreviousAttempts before the next attempt launches. Deleting them
		// here, ahead of the write, lost the retry whenever the write did not
		// happen: a later group's error, a failed status update or a restart left
		// the group Running on a Job that was gone, and the next pass failed it
		// with retry budget unused (issue #389). Until the write lands, the group
		// is still Running on this failed Job, so the next pass reaches the same
		// decision, once.
		g.Retries++
		g.Phase = nvcrev1alpha1.GroupPending
		g.JobRef = nil
		g.StartTime = nil
		g.CompletionTime = nil
		resetUnpinnedGroupNodes(workflow.Spec.Orchestration.Placement, g)
	case jobFailed:
		// Clean up job-scoped deps on terminal failure (workload already
		// deleted and drained above).
		r.cleanupScopedDependencies(ctx, workflow, "job", g.Name, orch.CurrentIteration)
		g.Phase = nvcrev1alpha1.GroupFailed
		r.updateTopologyMetric(ctx, workflow)
	default:
		// Clean up job-scoped deps on success
		r.cleanupScopedDependencies(ctx, workflow, "job", g.Name, orch.CurrentIteration)
		g.Phase = nvcrev1alpha1.GroupSucceeded
		r.updateTopologyMetric(ctx, workflow)
	}

	log.Info("Group job completed", "group", g.Name, "phase", g.Phase, "job", job.Name)
	return groupChanged, nil
}

type jobTerminalState struct {
	hwFailed         bool
	failed           bool
	succeeded        bool
	validationFailed bool
	terminal         bool // hwFailed || failed || succeeded
}

// getJobTerminalState inspects Job conditions and returns a summary of its terminal state.
func getJobTerminalState(job *nvcrev1alpha1.Job) jobTerminalState {
	hwFailedCond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobHardwareFailed)
	jobFailedCond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobFailed)
	jobSucceededCond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobSucceeded)
	validationFailedCond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobValidationFailed)

	s := jobTerminalState{
		hwFailed:         hwFailedCond != nil && hwFailedCond.Status == metav1.ConditionTrue,
		failed:           jobFailedCond != nil && jobFailedCond.Status == metav1.ConditionTrue,
		succeeded:        jobSucceededCond != nil && jobSucceededCond.Status == metav1.ConditionTrue,
		validationFailed: validationFailedCond != nil && validationFailedCond.Status == metav1.ConditionTrue,
	}
	s.terminal = s.hwFailed || s.failed || s.succeeded
	return s
}

// isJobTimedOutFailure reports whether the Job's Failed condition was set by
// the Workflow timeout path (updateStatusFromJobs). Timed-out jobs are
// terminated by the Workflow and are never retried; the retry branch checks
// this because a timed-out job re-enters the terminal path while its pods
// drain (issue #121) instead of completing inside the timeout branch.
func isJobTimedOutFailure(job *nvcrev1alpha1.Job) bool {
	c := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobFailed)
	return c != nil && c.Status == metav1.ConditionTrue &&
		(c.Reason == ReasonJobTimedOut || c.Reason == ReasonRunDeadlineExceeded)
}

// handleIterationComplete handles the transition when all groups in the current iteration are terminal.
func (r *WorkflowReconciler) handleIterationComplete(ctx context.Context, workflow *nvcrev1alpha1.Workflow, orch *nvcrev1alpha1.OrchestrationStatus) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Freeze the component totals only once the Job tier has stopped changing
	// them. Both paths out of this function are destructive to a group's seal:
	// the terminal one publishes the final total from it, and the rollover
	// snapshots it and clears the list. A group that finalized on an expired
	// grace period copied a Writing seal, whose ShardCount is a claim written
	// before the first shard, and the Job tier lowers that claim to the shards
	// that exist as soon as it is re-driven. Freezing the claim instead leaves
	// the Workflow total above what the selector resolves, and nvcrectl refuses
	// the category for a run whose evidence is intact (ADR-090).
	//
	// Here rather than in updateStatusFromJobs, which is the obvious place and
	// the wrong one: reconcileJob branches on hasRunningGroups first, so once
	// every group is terminal that function is never called again, and the pass
	// that publishes the final total is this one.
	//
	// The refresh is not persisted on the waiting path. It is a pure read of the
	// Job, so the pass that proceeds re-derives it and writes it with the
	// orchestration state it belongs to.
	for i := range orch.Groups {
		r.refreshComponentSeal(ctx, &orch.Groups[i])
	}
	if waiting := awaitingComponentSeals(orch); waiting != "" {
		log.V(1).Info("Holding the iteration's verdict until the Job tier has sealed its component results",
			"group", waiting)
		return ctrl.Result{RequeueAfter: r.getJobRequeueInterval()}, nil
	}
	// Retry any retirement whose shard delete failed earlier.
	//
	// retireComponentSeals is otherwise reached only from retirePendingGroups,
	// which skips a group that is not Pending, so once the next attempt has
	// launched a failed delete is never retried for the rest of the run. The
	// seal is kept precisely so it CAN be retried, and nothing was retrying it:
	// the retained count then stayed in the total while its shards were partly
	// gone, so the resolved count came up short and the category's bundle was
	// refused permanently.
	//
	// Here because this is the pass that freezes the totals, and it runs
	// repeatedly while the verdict is held, so a transient failure converges.
	// A delete that succeeds drops the seal and the total stops counting it; one
	// that fails again keeps it, which is what the fold below then carries.
	for i := range orch.Groups {
		r.retireComponentSeals(ctx, workflow, &orch.Groups[i])
	}

	// The wait is over and any seal still non-terminal is an unconfirmed claim.
	// Publishing it would put the total above what the selector walk resolves
	// and refuse the category, so the claim is replaced by the shards that
	// actually exist and the seal is marked Partial.
	// Every retained seal corrected against what survived, which is the last
	// point at which it can be. A retirement that failed again leaves counts
	// describing shards that are partly gone, and both exits from here freeze
	// them: the terminal one publishes the total, and rollover folds it into a
	// bare total carrying neither the Job name nor the bound, so nothing
	// afterwards can name those shards or retry the delete.
	for i := range orch.Groups {
		if err := reconcileRetainedSeals(ctx, r.Client, string(workflow.UID),
			componentShardNamespace(workflow), &orch.Groups[i]); err != nil {
			log.Error(err, "Could not confirm a group's surviving component result shards; "+
				"holding the verdict rather than freezing counts that may overstate them")
			return ctrl.Result{RequeueAfter: r.getJobRequeueInterval()}, nil
		}
	}

	for i := range orch.Groups {
		if err := reconcileUnverifiedSeal(ctx, r.Client, string(workflow.UID),
			componentShardNamespace(workflow), &orch.Groups[i]); err != nil {
			// Requeued rather than published. This pass either snapshots the
			// seal or finalizes the Workflow, and a terminal Workflow is never
			// revised, so carrying on would freeze a claim nothing confirmed.
			log.Error(err, "Could not confirm a group's component result shards; "+
				"holding the verdict rather than publishing an unconfirmed count")
			return ctrl.Result{RequeueAfter: r.getJobRequeueInterval()}, nil
		}
	}

	orch.CompletedIterations++
	log.Info("Iteration completed", "iteration", orch.CompletedIterations,
		"total", effectiveIterations(workflow.Spec.Orchestration))

	// Past the run deadline, stop before publishing success or advancing to
	// another diagnose round / repeatCount iteration. Collect the current
	// diagnose round's validated outcomes first so HealthyNodes still records
	// groups that already passed (skipping any whose bandwidth is still pending).
	if r.isDeadlineExceeded(workflow) {
		if workflow.Spec.Orchestration.Diagnose != nil && orch.Diagnose != nil {
			_, _ = r.collectDiagnoseRoundResults(ctx, workflow, orch, orch.Diagnose)
		}
		return r.failWorkflowForDeadline(ctx, workflow, orch)
	}

	// Diagnose mode: advance through screening → bisection → confirmation stages.
	if workflow.Spec.Orchestration.Diagnose != nil {
		return r.handleDiagnoseRoundComplete(ctx, workflow, orch)
	}

	if orch.CompletedIterations < effectiveIterations(workflow.Spec.Orchestration) {
		// Snapshot iteration results before resetting groups.
		orch.IterationHistory = append(orch.IterationHistory, snapshotIteration(orch))

		// The snapshot above has one seal slot per group, so a superseded
		// attempt whose shard delete failed does not fit in it. Fold it into the
		// retired totals before the reset below clears the list, or the total
		// loses shards that are still on the cluster and the category's bundle
		// is refused for the rest of the run. Before the reset for a second
		// reason: the reset zeroes Retries, which is what tells the superseded
		// seals from the live one.
		foldSupersededComponentSeals(orch)

		// Delete completed Jobs BEFORE cleaning up iteration-scoped deps.
		// Dependencies (ComputeDomain, ResourceClaimTemplate) provide DRA allocations
		// that workloads need; deleting them first causes CUDA failure 719.
		for _, g := range orch.Groups {
			if g.JobRef == nil {
				continue
			}
			job := &nvcrev1alpha1.Job{}
			job.Name = g.JobRef.Name
			job.Namespace = g.JobRef.Namespace
			log.Info("Deleting completed iteration Job", "job", g.JobRef.Name, "iteration", orch.CompletedIterations)
			if err := r.Delete(ctx, job); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("failed to delete Job %s: %w", g.JobRef.Name, err)
			}
		}

		// Clean up iteration-scoped deps in reverse topological order.
		for _, g := range orch.Groups {
			r.cleanupScopedDependencies(ctx, workflow, "iteration", g.Name, orch.CompletedIterations)
		}

		// More iterations to go — reset all group phases to Pending
		orch.CurrentIteration = orch.CompletedIterations + 1
		for i := range orch.Groups {
			orch.Groups[i].Phase = nvcrev1alpha1.GroupPending
			orch.Groups[i].JobRef = nil
			orch.Groups[i].StartTime = nil
			orch.Groups[i].CompletionTime = nil
			orch.Groups[i].Retries = 0
			// Cleared with Retries, or iteration N+1 inherits N's seals and
			// they are counted in both Groups and IterationHistory.
			orch.Groups[i].ComponentSeals = nil
			resetUnpinnedGroupNodes(workflow.Spec.Orchestration.Placement, &orch.Groups[i])
		}

		// The mutations above (CompletedIterations, IterationHistory, group
		// resets) were applied to the cached object. Hand them to the condition
		// write via applyOrchestration so they are re-applied inside the
		// updateStatusWithRetry closure and survive a 409 conflict re-fetch.
		if err := r.setWorkflowInProgress(ctx, workflow, ReasonIterationCompleted,
			fmt.Sprintf("Iteration %d/%d completed, starting next",
				orch.CompletedIterations, effectiveIterations(workflow.Spec.Orchestration)),
			applyOrchestration(orch)); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueImmediate}, nil
	}

	// All iterations complete — set final status
	return r.setFinalStatus(ctx, workflow)
}

// initDiagnose creates screening groups for adaptive fault isolation.
func initDiagnose(nodeInfos []orchestration.NodeInfo, spec *nvcrev1alpha1.DiagnoseSpec, orch *nvcrev1alpha1.OrchestrationStatus) ([]orchestration.Group, int, error) {
	groups, err := orchestration.ScreenGroups(orchestration.DiagnoseScreenInput{
		Nodes:       nodeInfos,
		TopologyKey: spec.TopologyKey,
	})
	if err != nil {
		return nil, 0, err
	}
	nodesPerJob := 0
	if len(groups) > 0 {
		nodesPerJob = len(groups[0].Nodes)
	}
	orch.Diagnose = &nvcrev1alpha1.DiagnoseStatus{
		Stage: nvcrev1alpha1.DiagnoseStageIntraScreening,
	}
	return groups, nodesPerJob, nil
}

// handleDiagnoseRoundComplete advances the diagnose algorithm through its stages:
// intra-screening → intra-screening-no-nvl → inter-screening → bisection → confirmation → done.
func (r *WorkflowReconciler) handleDiagnoseRoundComplete(ctx context.Context, workflow *nvcrev1alpha1.Workflow, orch *nvcrev1alpha1.OrchestrationStatus) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	diag := orch.Diagnose
	spec := workflow.Spec.Orchestration.Diagnose
	diag.Round++

	minGroupSize := max(spec.MinGroupSize, 1)

	failedGroups, pending := r.collectDiagnoseRoundResults(ctx, workflow, orch, diag)
	if pending {
		diag.Round-- // undo increment; round hasn't actually completed
		log.Info("Bandwidth measurement results pending, requeueing before advancing diagnose stage")
		return ctrl.Result{RequeueAfter: r.getJobRequeueInterval()}, nil
	}

	switch diag.Stage {

	// --- Stage 1a complete: re-run intra-clique without NVLink ---
	case nvcrev1alpha1.DiagnoseStageIntraScreening:
		recordScreeningResults(orch, diag, failedGroups)
		// Skip the no-NVL stage if MNNVL is already disabled in the base job template —
		// the intra-screening already ran without NVLink, so re-testing would be identical.
		if isMNNVLEnabledInJobTemplate(&workflow.Spec.JobTemplate) {
			noNVLGroups := buildNoNVLGroups(diag)
			if len(noNVLGroups) > 0 {
				diag.Stage = nvcrev1alpha1.DiagnoseStageIntraScreeningNoNVL
				return r.diagnoseSetGroups(ctx, workflow, orch, diag, noNVLGroups,
					fmt.Sprintf("Intra-screening with NVL done: %d healthy, %d suspect. Re-testing without NVL.",
						len(diag.HealthyNodes), len(diag.SuspectNodes)))
			}
		} else {
			log.Info("MNNVL not enabled in job template, skipping no-NVL stage")
		}
		// No groups to test or MNNVL disabled — fall through to inter-screening logic.
		fallthrough

	// --- Stage 1b complete: build inter-domain test from healthy representatives ---
	case nvcrev1alpha1.DiagnoseStageIntraScreeningNoNVL:
		if diag.Stage == nvcrev1alpha1.DiagnoseStageIntraScreeningNoNVL {
			processNoNVLScreeningResults(orch, diag, failedGroups)
		}

		// Select one healthy representative per screening group.
		interGroup := buildInterDomainGroup(diag.HealthyNodes, orch.Groups)
		diag.RepresentativeNodes = interGroup.Nodes

		if len(interGroup.Nodes) < 2 {
			// Not enough healthy domains — skip inter-screening.
			if len(diag.SuspectNodes) == 0 {
				return r.diagnoseDone(ctx, workflow, diag, "All domains healthy, no faults detected")
			}
			// Preserve per-clique boundaries for bisection.
			perClique := failedScreeningGroups(diag)
			if len(perClique) == 0 {
				perClique = []orchestration.Group{{Name: "intra-suspects", Nodes: diag.SuspectNodes}}
			}
			diag.SuspectNodes = nil
			return r.diagnoseNextGroups(ctx, workflow, orch, diag, minGroupSize, perClique)
		}

		diag.Stage = nvcrev1alpha1.DiagnoseStageInterScreening
		return r.diagnoseSetGroups(ctx, workflow, orch, diag,
			[]orchestration.Group{interGroup},
			fmt.Sprintf("Screening done: %d healthy, %d suspect nodes. Testing inter-domain fabric.",
				len(diag.HealthyNodes), len(diag.SuspectNodes)))

	// --- Stage 1b complete: merge intra + inter failures, start bisection ---
	case nvcrev1alpha1.DiagnoseStageInterScreening:
		// Rebuild per-clique groups from stashed suspects (preserve clique boundaries).
		var toSplit []orchestration.Group
		if len(diag.SuspectNodes) > 0 {
			perClique := failedScreeningGroups(diag)
			if len(perClique) > 0 {
				toSplit = perClique
			} else {
				toSplit = []orchestration.Group{{Name: "intra-suspects", Nodes: diag.SuspectNodes}}
			}
			diag.SuspectNodes = nil
		}
		toSplit = append(toSplit, failedGroups...)

		if len(toSplit) == 0 {
			return r.diagnoseDone(ctx, workflow, diag, "All screening passed, no faults detected")
		}
		return r.diagnoseNextGroups(ctx, workflow, orch, diag, minGroupSize, toSplit)

	// --- Bisection round complete: continue splitting or move to confirmation ---
	case nvcrev1alpha1.DiagnoseStageBisection:
		return r.handleDiagnoseBisection(ctx, workflow, orch, diag, minGroupSize, failedGroups)

	// --- Cross-boundary probing complete: record infrastructure faults ---
	case nvcrev1alpha1.DiagnoseStageCrossBoundary:
		return r.handleDiagnoseCrossBoundary(ctx, workflow, orch, diag, minGroupSize, failedGroups)

	// --- Confirmation complete: report results ---
	case nvcrev1alpha1.DiagnoseStageConfirmation:
		var confirmedFaulty []string
		var cleared []string
		for _, g := range failedGroups {
			if len(g.Nodes) > 0 {
				confirmedFaulty = append(confirmedFaulty, g.Nodes[0])
			}
		}
		for _, g := range orch.Groups {
			if g.Phase == nvcrev1alpha1.GroupSucceeded && len(g.Nodes) > 0 {
				cleared = append(cleared, g.Nodes[0])
			}
		}
		// Update suspects: remove cleared nodes, keep only confirmed faulty.
		diag.SuspectNodes = confirmedFaulty
		diag.HealthyNodes = appendUniqueNodes(diag.HealthyNodes, cleared...)

		if len(confirmedFaulty) == 0 {
			return r.diagnoseDone(ctx, workflow, diag,
				"All suspects cleared, no faults confirmed")
		}

		msg := fmt.Sprintf("Diagnosis complete: %d faulty nodes confirmed", len(confirmedFaulty))
		log.Info(msg)

		if err := r.nodeResultsWriteError(ctx, workflow, r.recordFailedNodes(ctx, workflow, noderesults.NodesWithFailureDetails(confirmedFaulty, ReasonWorkloadFailed, msg)),
			"Failed to record failed nodes to ConfigMap"); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.nodeResultsWriteError(ctx, workflow, r.recordSucceededNodes(ctx, workflow, succeededNodesForWorkflow(workflow)),
			"Failed to record succeeded nodes to ConfigMap"); err != nil {
			return ctrl.Result{}, err
		}
		diag.Stage = nvcrev1alpha1.DiagnoseStageComplete

		return ctrl.Result{}, r.setWorkflowFailed(ctx, workflow, ReasonIterationsFailed, msg,
			applySucceededNodesRef(workflow.Status.SucceededNodesRef),
			applyFailedNodesRef(workflow.Status.FailedNodesRef),
			applyOrchestration(orch))

	default:
		return ctrl.Result{}, fmt.Errorf("unknown diagnose stage: %s", diag.Stage)
	}
}

// handleDiagnoseBisection handles bisection round completion.
func (r *WorkflowReconciler) handleDiagnoseBisection(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus, diag *nvcrev1alpha1.DiagnoseStatus,
	minGroupSize int, failedGroups []orchestration.Group,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Detect "both-halves-pass" (BHP) pattern: sibling bisection groups
	// that both succeeded indicate an infrastructure fault at the boundary.
	groupResults := make([]orchestration.GroupResult, 0, len(orch.Groups))
	for _, g := range orch.Groups {
		groupResults = append(groupResults, orchestration.GroupResult{
			Name:    g.Name,
			Nodes:   g.Nodes,
			Domains: g.Domains,
			Passed:  g.Phase == nvcrev1alpha1.GroupSucceeded,
		})
	}
	// Process failed groups first: move minGroupSize groups to suspects,
	// keep larger groups for further splitting. This must happen BEFORE
	// BHP detection so suspects are captured even if cross-boundary probing triggers.
	var toSplit []orchestration.Group
	for _, g := range failedGroups {
		if len(g.Nodes) <= minGroupSize {
			diag.SuspectNodes = appendUniqueNodes(diag.SuspectNodes, g.Nodes...)
		} else {
			toSplit = append(toSplit, g)
		}
	}

	// Detect "both-halves-pass" (BHP) pattern: sibling bisection groups
	// that both succeeded indicate an infrastructure fault at the boundary.
	bhpResults := orchestration.DetectBothHalvesPass(groupResults)
	if len(bhpResults) > 0 {
		probes := make([]nvcrev1alpha1.CrossBoundaryProbe, 0, len(bhpResults))
		for _, bhp := range bhpResults {
			log.Info("Both-halves-pass detected — infrastructure fault candidate",
				"domain", bhp.Domain, "halfA", len(bhp.HalfA), "halfB", len(bhp.HalfB))
			probes = append(probes, nvcrev1alpha1.CrossBoundaryProbe{
				Domain: bhp.Domain, HalfA: bhp.HalfA, HalfB: bhp.HalfB, ProbeRound: 0,
			})
			// Remove BHP nodes from healthy (they were marked healthy by bisection pass)
			// — they're part of an infrastructure fault, not confirmed healthy.
			diag.HealthyNodes = removeNodes(diag.HealthyNodes, bhp.HalfA)
			diag.HealthyNodes = removeNodes(diag.HealthyNodes, bhp.HalfB)
		}
		// Build cross-boundary probe groups for all BHP results.
		probeGroups := make([]orchestration.Group, 0, len(probes)*2)
		for i, p := range probes {
			probeGroups = append(probeGroups, orchestration.BuildCrossBoundaryGroups(p.HalfA, p.HalfB, i)...)
		}
		diag.CrossBoundaryState = &nvcrev1alpha1.CrossBoundaryState{
			PendingProbes: probes,
			OriginStage:   nvcrev1alpha1.DiagnoseStageBisection,
		}
		diag.Stage = nvcrev1alpha1.DiagnoseStageCrossBoundary
		return r.diagnoseSetGroups(ctx, workflow, orch, diag, probeGroups,
			fmt.Sprintf("Both-halves-pass detected in %d groups. Probing cross-boundary infrastructure.",
				len(bhpResults)))
	}

	if len(toSplit) == 0 && len(failedGroups) == 0 && len(diag.SuspectNodes) == 0 {
		return r.diagnoseDone(ctx, workflow, diag, "Bisection complete: all groups passed")
	}
	if len(toSplit) == 0 {
		return r.diagnoseNextGroups(ctx, workflow, orch, diag, minGroupSize, nil)
	}
	return r.diagnoseNextGroups(ctx, workflow, orch, diag, minGroupSize, toSplit)
}

// handleDiagnoseCrossBoundary processes cross-boundary probing results.
// Failed mixed groups narrow the infrastructure fault; passing groups clear
// the boundary. When all probes resolve, results are stored as InfrastructureFaults
// and the algorithm returns to bisection/confirmation for remaining work.
func (r *WorkflowReconciler) handleDiagnoseCrossBoundary(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus, diag *nvcrev1alpha1.DiagnoseStatus,
	minGroupSize int, failedGroups []orchestration.Group,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	cbState := diag.CrossBoundaryState
	if cbState == nil {
		return ctrl.Result{}, fmt.Errorf("cross-boundary state is nil")
	}

	failedSet := map[string]bool{}
	for _, g := range failedGroups {
		failedSet[g.Name] = true
	}

	// Process each pending probe: check if its mixed groups passed or failed.
	var nextProbes []nvcrev1alpha1.CrossBoundaryProbe
	for i, probe := range cbState.PendingProbes {
		mix0 := fmt.Sprintf("cross-%d-mix0", i)
		mix1 := fmt.Sprintf("cross-%d-mix1", i)
		mix0Failed := failedSet[mix0]
		mix1Failed := failedSet[mix1]

		if !mix0Failed && !mix1Failed {
			// Both passed — transient issue, restore nodes to healthy.
			log.Info("Cross-boundary probe cleared (transient)", "domain", probe.Domain)
			diag.HealthyNodes = appendUniqueNodes(diag.HealthyNodes, probe.HalfA...)
			diag.HealthyNodes = appendUniqueNodes(diag.HealthyNodes, probe.HalfB...)
			continue
		}

		if mix0Failed && mix1Failed {
			// Both failed — full infrastructure fault across the boundary.
			log.Info("Infrastructure fault confirmed (full boundary)", "domain", probe.Domain)
			diag.InfrastructureFaults = append(diag.InfrastructureFaults, nvcrev1alpha1.InfrastructureFault{
				Domain: probe.Domain,
				GroupA: probe.HalfA,
				GroupB: probe.HalfB,
				Stage:  cbState.OriginStage,
			})
			continue
		}

		// One failed, one passed — narrow down.
		// The failing mixed group exercised the faulty boundary segment.
		// If we can still narrow further, queue another probe round.
		probe.ProbeRound++
		if probe.ProbeRound > 4 || (len(probe.HalfA) <= 2 && len(probe.HalfB) <= 2) {
			// Max rounds or min size — record as infrastructure fault.
			log.Info("Infrastructure fault localized", "domain", probe.Domain,
				"halfA", len(probe.HalfA), "halfB", len(probe.HalfB))
			diag.InfrastructureFaults = append(diag.InfrastructureFaults, nvcrev1alpha1.InfrastructureFault{
				Domain: probe.Domain,
				GroupA: probe.HalfA,
				GroupB: probe.HalfB,
				Stage:  cbState.OriginStage,
			})
			continue
		}

		// Narrow: find which mixed group failed and split its contributing halves.
		if mix0Failed {
			// Mix-0 used first halves of A and B. Narrow to those.
			midA := max(len(probe.HalfA)/2, 1)
			midB := max(len(probe.HalfB)/2, 1)
			probe.HalfA = probe.HalfA[:midA]
			probe.HalfB = probe.HalfB[:midB]
		} else {
			// Mix-1 used second halves. Narrow to those.
			midA := max(len(probe.HalfA)/2, 1)
			midB := max(len(probe.HalfB)/2, 1)
			probe.HalfA = probe.HalfA[midA:]
			probe.HalfB = probe.HalfB[midB:]
		}
		nextProbes = append(nextProbes, probe)
	}

	if len(nextProbes) > 0 {
		// More probing needed — build next round of mixed groups.
		var probeGroups []orchestration.Group
		for i, p := range nextProbes {
			probeGroups = append(probeGroups, orchestration.BuildCrossBoundaryGroups(p.HalfA, p.HalfB, i)...)
		}
		cbState.PendingProbes = nextProbes
		return r.diagnoseSetGroups(ctx, workflow, orch, diag, probeGroups,
			fmt.Sprintf("Cross-boundary probing: narrowing %d infrastructure faults", len(nextProbes)))
	}

	// All probes resolved — clear cross-boundary state and return to bisection/confirmation.
	diag.CrossBoundaryState = nil

	// If there are pending suspects from earlier bisection, proceed to confirmation.
	if len(diag.SuspectNodes) > 0 {
		return r.diagnoseNextGroups(ctx, workflow, orch, diag, minGroupSize, nil)
	}

	// Check if infrastructure faults were found.
	if len(diag.InfrastructureFaults) > 0 {
		diag.Stage = nvcrev1alpha1.DiagnoseStageComplete
		msg := fmt.Sprintf("Diagnosis complete: %d infrastructure faults detected", len(diag.InfrastructureFaults))
		log.Info(msg)
		return ctrl.Result{}, r.setWorkflowFailed(ctx, workflow, ReasonIterationsFailed, msg,
			applySucceededNodesRef(workflow.Status.SucceededNodesRef),
			applyFailedNodesRef(workflow.Status.FailedNodesRef),
			applyOrchestration(orch))
	}

	return r.diagnoseDone(ctx, workflow, diag, "Cross-boundary probing complete: no faults confirmed")
}

// failedScreeningGroups rebuilds per-clique groups from screening results.
func failedScreeningGroups(diag *nvcrev1alpha1.DiagnoseStatus) []orchestration.Group {
	var groups []orchestration.Group
	for domain, sr := range diag.ScreeningResults {
		if !sr.Passed {
			groups = append(groups, orchestration.Group{
				Name:    "intra-" + domain,
				Nodes:   sr.Nodes,
				Domains: []string{domain},
			})
		}
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	return groups
}

// diagnoseNextGroups bisects failed groups or transitions to confirmation if converged.
func (r *WorkflowReconciler) diagnoseNextGroups(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus, diag *nvcrev1alpha1.DiagnoseStatus,
	minGroupSize int, failedGroups []orchestration.Group,
) (ctrl.Result, error) {
	result := orchestration.Bisect(orchestration.BisectInput{
		FailedGroups: failedGroups,
		MinGroupSize: minGroupSize,
		Round:        diag.Round,
	})

	if result.Converged {
		for _, g := range result.Groups {
			diag.SuspectNodes = appendUniqueNodes(diag.SuspectNodes, g.Nodes...)
		}
		// Remove any nodes already confirmed healthy from suspects.
		healthySet := make(map[string]bool, len(diag.HealthyNodes))
		for _, n := range diag.HealthyNodes {
			healthySet[n] = true
		}
		var filtered []string
		for _, n := range diag.SuspectNodes {
			if !healthySet[n] {
				filtered = append(filtered, n)
			}
		}
		diag.SuspectNodes = filtered
		// Build confirmation pairs: each suspect paired with a healthy reference.
		groups := orchestration.BuildConfirmationGroups(diag.SuspectNodes, diag.HealthyNodes)
		if len(groups) == 0 {
			msg := fmt.Sprintf("No healthy reference node; %d suspects marked failed", len(diag.SuspectNodes))
			if err := r.nodeResultsWriteError(ctx, workflow, r.recordFailedNodes(ctx, workflow, noderesults.NodesWithFailureDetails(diag.SuspectNodes, ReasonWorkloadFailed, msg)),
				"Failed to record failed nodes to ConfigMap"); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.nodeResultsWriteError(ctx, workflow, r.recordSucceededNodes(ctx, workflow, succeededNodesForWorkflow(workflow)),
				"Failed to record succeeded nodes to ConfigMap"); err != nil {
				return ctrl.Result{}, err
			}
			diag.Stage = nvcrev1alpha1.DiagnoseStageComplete
			return ctrl.Result{}, r.setWorkflowFailed(ctx, workflow, ReasonIterationsFailed, msg,
				applySucceededNodesRef(workflow.Status.SucceededNodesRef),
				applyFailedNodesRef(workflow.Status.FailedNodesRef),
				applyOrchestration(orch))
		}
		diag.Stage = nvcrev1alpha1.DiagnoseStageConfirmation
		return r.diagnoseSetGroups(ctx, workflow, orch, diag, groups,
			fmt.Sprintf("Bisection converged: %d suspects, starting confirmation", len(diag.SuspectNodes)))
	}

	diag.Stage = nvcrev1alpha1.DiagnoseStageBisection
	return r.diagnoseSetGroups(ctx, workflow, orch, diag, result.Groups,
		fmt.Sprintf("Bisection round %d: %d groups", diag.Round, len(result.Groups)))
}

// diagnoseSetGroups replaces the current groups and advances the iteration.
func (r *WorkflowReconciler) diagnoseSetGroups(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus, diag *nvcrev1alpha1.DiagnoseStatus,
	groups []orchestration.Group, msg string,
) (ctrl.Result, error) {
	logf.FromContext(ctx).Info(msg, "stage", diag.Stage, "round", diag.Round)

	// Fold the outgoing groups' seals into the retired totals BEFORE the list
	// is discarded. Fault isolation rebuilds the groups every round and never
	// snapshots an iteration, so without this a round's rows vanish from the
	// Workflow total the moment the next round's groups are installed.
	foldRetiredComponentResults(orch)

	orch.Groups = make([]nvcrev1alpha1.GroupStatus, len(groups))
	for i, g := range groups {
		orch.Groups[i] = nvcrev1alpha1.GroupStatus{
			Name: g.Name, Nodes: g.Nodes, Domains: g.Domains,
			Phase: nvcrev1alpha1.GroupPending,
		}
	}
	orch.TotalGroups = len(groups)
	orch.CurrentIteration = orch.CompletedIterations + 1

	// Groups, TotalGroups, CurrentIteration above — plus the CompletedIterations
	// increment and diagnose stage/round transitions made by callers — live on
	// the cached object. Re-apply them inside the retry closure so a 409
	// conflict re-fetch does not silently drop them.
	if err := r.setWorkflowInProgress(ctx, workflow, ReasonIterationCompleted, msg, applyOrchestration(orch)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueImmediate}, nil
}

// diagnoseDone sets the workflow as succeeded with the given message.
func (r *WorkflowReconciler) diagnoseDone(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	diag *nvcrev1alpha1.DiagnoseStatus, msg string,
) (ctrl.Result, error) {
	diag.Stage = nvcrev1alpha1.DiagnoseStageComplete
	logf.FromContext(ctx).Info(msg, "round", diag.Round,
		"healthy", len(diag.HealthyNodes), "suspects", len(diag.SuspectNodes))

	if err := r.nodeResultsWriteError(ctx, workflow, r.recordSucceededNodes(ctx, workflow, succeededNodesForWorkflow(workflow)),
		"Failed to record succeeded nodes to ConfigMap"); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.setWorkflowSucceeded(ctx, workflow, ReasonJobCompleted, msg,
		applySucceededNodesRef(workflow.Status.SucceededNodesRef),
		applyOrchestration(workflow.Status.Orchestration))
}

// buildInterDomainGroup selects one healthy representative per screening group.
func buildInterDomainGroup(healthyNodes []string, groups []nvcrev1alpha1.GroupStatus) orchestration.Group {
	healthySet := make(map[string]bool, len(healthyNodes))
	for _, n := range healthyNodes {
		healthySet[n] = true
	}

	var reps []string
	var domains []string
	for _, g := range groups {
		for _, node := range g.Nodes {
			if healthySet[node] {
				reps = append(reps, node)
				if len(g.Domains) > 0 {
					domains = append(domains, g.Domains[0])
				}
				break
			}
		}
	}
	return orchestration.Group{Name: "inter-domain", Nodes: reps, Domains: domains}
}

// snapshotIteration captures the current group outcomes as an IterationResult.
func snapshotIteration(orch *nvcrev1alpha1.OrchestrationStatus) nvcrev1alpha1.IterationResult {
	result := nvcrev1alpha1.IterationResult{
		Iteration: orch.CurrentIteration,
		Groups:    make([]nvcrev1alpha1.GroupIterationResult, len(orch.Groups)),
	}
	for i, g := range orch.Groups {
		var jobName string
		if g.JobRef != nil {
			jobName = g.JobRef.Name
		}
		result.Groups[i] = nvcrev1alpha1.GroupIterationResult{
			Name:           g.Name,
			Phase:          g.Phase,
			JobName:        jobName,
			StartTime:      g.StartTime.DeepCopy(),
			CompletionTime: g.CompletionTime.DeepCopy(),
			ComponentSeal:  liveSeal(g).DeepCopy(),
		}
	}
	return result
}

// ensureOrchestrationStatus initializes the orchestration status if nil.
func (r *WorkflowReconciler) ensureOrchestrationStatus(workflow *nvcrev1alpha1.Workflow) *nvcrev1alpha1.OrchestrationStatus {
	if workflow.Status.Orchestration == nil {
		workflow.Status.Orchestration = &nvcrev1alpha1.OrchestrationStatus{}
	}
	return workflow.Status.Orchestration
}

// setFinalStatus sets the terminal Workflow status after all iterations complete.
// Jobs and dependencies are NOT deleted here — they are cleaned up by handleDeletion()
// when the Workflow is eventually deleted by the Certification controller. This preserves
// GoodputMeasurement and BandwidthMeasurement resources (owned by Workflow via OwnerReference)
// so the certification report can read metrics across all iterations before teardown.
func (r *WorkflowReconciler) setFinalStatus(ctx context.Context, workflow *nvcrev1alpha1.Workflow) (ctrl.Result, error) {
	totalIter := effectiveIterations(workflow.Spec.Orchestration)

	// Count failed groups across all iterations
	failedGroups := r.countFailedGroups(workflow)

	if failedGroups > 0 {
		isDeadline := r.hasDeadlineExceededFailures(ctx, workflow)
		isHardware := r.hasHardwareFailures(ctx, workflow)
		hasValidation := r.hasValidationFailures(ctx, workflow)

		reason := ReasonIterationsFailed
		msg := fmt.Sprintf("%d groups failed across %d iterations", failedGroups, totalIter)
		if isDeadline {
			reason = ReasonRunDeadlineExceeded
			msg = workflowDeadlineExceededMessage(workflow)
		} else if isHardware {
			reason = ReasonJobHardwareFailed
			msg += "; hardware failures occurred on one or more nodes"
		} else if hasValidation {
			reason = ReasonJobValidationFailed
		}

		if err := r.nodeResultsWriteError(ctx, workflow, r.recordSucceededNodes(ctx, workflow, succeededNodesForWorkflow(workflow)),
			"Failed to record succeeded nodes to ConfigMap"); err != nil {
			return ctrl.Result{}, err
		}

		extras := []func(*nvcrev1alpha1.Workflow) bool{
			applySucceededNodesRef(workflow.Status.SucceededNodesRef),
			applyFailedNodesRef(workflow.Status.FailedNodesRef),
			// applyOrchestration persists the final iteration's CompletedIterations
			// increment made by handleIterationComplete through a 409 re-fetch.
			applyOrchestration(workflow.Status.Orchestration),
		}
		if hasValidation {
			// Supplementary quality signal alongside the exclusive Failed
			// condition: it lets consumers (the WorkloadRun controller,
			// certification reports) tell a threshold miss apart from an
			// execution failure. Set whenever any Job failed threshold
			// validation, even when hardware failures win the Failed reason,
			// so mixed-failure runs do not lose the quality signal.
			extras = append(extras, applyWorkflowValidationFailed(
				"One or more Jobs failed performance threshold validation"))
		}

		return ctrl.Result{}, r.setWorkflowFailed(ctx, workflow, reason, msg, extras...)
	}

	msg := fmt.Sprintf("All %d iterations completed successfully", totalIter)

	if err := r.nodeResultsWriteError(ctx, workflow, r.recordSucceededNodes(ctx, workflow, succeededNodesForWorkflow(workflow)),
		"Failed to record succeeded nodes to ConfigMap"); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.setWorkflowSucceeded(ctx, workflow, ReasonJobCompleted, msg,
		applySucceededNodesRef(workflow.Status.SucceededNodesRef),
		applyOrchestration(workflow.Status.Orchestration))
}

// countFailedGroups counts groups with Failed phase across all iterations.
func (r *WorkflowReconciler) countFailedGroups(workflow *nvcrev1alpha1.Workflow) int {
	if workflow.Status.Orchestration == nil {
		return 0
	}
	count := 0
	// Count from iteration history (completed non-final iterations).
	for _, iter := range workflow.Status.Orchestration.IterationHistory {
		for _, g := range iter.Groups {
			if g.Phase == nvcrev1alpha1.GroupFailed {
				count++
			}
		}
	}
	// Count from current (final) groups.
	for _, g := range workflow.Status.Orchestration.Groups {
		if g.Phase == nvcrev1alpha1.GroupFailed {
			count++
		}
	}
	return count
}

// hasValidationFailures checks if any failed group's Job has the ValidationFailed condition.
// Used by setFinalStatus to distinguish validation failures from other failure types.
func (r *WorkflowReconciler) hasValidationFailures(ctx context.Context, workflow *nvcrev1alpha1.Workflow) bool {
	return r.anyFailedGroupJobHasCondition(ctx, workflow, nvcrev1alpha1.JobValidationFailed)
}

// hasHardwareFailures checks if any failed group's Job has the HardwareFailed condition.
func (r *WorkflowReconciler) hasHardwareFailures(ctx context.Context, workflow *nvcrev1alpha1.Workflow) bool {
	return r.anyFailedGroupJobHasCondition(ctx, workflow, nvcrev1alpha1.JobHardwareFailed)
}

// hasDeadlineExceededFailures checks if any failed group's Job has a Failed
// condition with ReasonRunDeadlineExceeded.
func (r *WorkflowReconciler) hasDeadlineExceededFailures(ctx context.Context, workflow *nvcrev1alpha1.Workflow) bool {
	if workflow.Status.Orchestration == nil {
		return false
	}
	for _, g := range workflow.Status.Orchestration.Groups {
		if g.Phase != nvcrev1alpha1.GroupFailed || g.JobRef == nil {
			continue
		}
		ns := g.JobRef.Namespace
		if ns == "" {
			ns = workflow.Namespace
		}
		job := &nvcrev1alpha1.Job{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: g.JobRef.Name}, job); err != nil {
			continue
		}
		if c := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobFailed); c != nil &&
			c.Status == metav1.ConditionTrue && c.Reason == ReasonRunDeadlineExceeded {
			return true
		}
	}
	return false
}

// anyFailedGroupJobHasCondition reports whether the Job behind any failed group
// carries conditionType with status True.
//
// Jobs that cannot be fetched are skipped rather than treated as a failure:
// setFinalStatus uses this to pick a more specific failure reason, and a
// transient read error should leave the generic reason in place rather than
// assert a cause that was never observed.
func (r *WorkflowReconciler) anyFailedGroupJobHasCondition(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow, conditionType string,
) bool {
	if workflow.Status.Orchestration == nil {
		return false
	}
	for _, g := range workflow.Status.Orchestration.Groups {
		if g.Phase != nvcrev1alpha1.GroupFailed || g.JobRef == nil {
			continue
		}
		ns := g.JobRef.Namespace
		if ns == "" {
			ns = workflow.Namespace
		}
		job := &nvcrev1alpha1.Job{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: g.JobRef.Name}, job); err != nil {
			continue
		}
		if CondIsTrue(job.Status.Conditions, conditionType) {
			return true
		}
	}
	return false
}

// deleteTerminalJobs deletes all Jobs referenced by the current iteration's groups.
// The Job controller's finalizer handles workload cleanup and metrics.
// updateTopologyMetric recomputes the topology validated nodes gauge from all succeeded groups.
func (r *WorkflowReconciler) updateTopologyMetric(ctx context.Context, workflow *nvcrev1alpha1.Workflow) {
	log := logf.FromContext(ctx)
	topologyKey := getTopologyKey(workflow)
	if topologyKey == "" {
		log.V(1).Info("Skipping topology metrics: no topology key")
		return
	}
	orch := workflow.Status.Orchestration
	if orch == nil {
		log.V(1).Info("Skipping topology metrics: no orchestration status")
		return
	}

	// Step 1: Collect nodes from failed groups per domain.
	failedNodes := make(map[string]bool)
	failedDomainNodes := make(map[string]map[string]bool) // domain -> set of node names
	for _, g := range orch.Groups {
		if g.Phase == nvcrev1alpha1.GroupFailed {
			for _, nodeName := range g.Nodes {
				failedNodes[nodeName] = true
				domain := r.getNodeDomain(ctx, nodeName, topologyKey, g.Domains)
				if domain != "" {
					if failedDomainNodes[domain] == nil {
						failedDomainNodes[domain] = make(map[string]bool)
					}
					failedDomainNodes[domain][nodeName] = true
				}
			}
		}
	}

	// Step 2: Collect unique validated nodes per domain from succeeded groups,
	// excluding any node that appears in a failed group.
	domainNodes := make(map[string]map[string]bool) // domain -> set of node names
	for _, g := range orch.Groups {
		if g.Phase != nvcrev1alpha1.GroupSucceeded {
			continue
		}
		for _, nodeName := range g.Nodes {
			if failedNodes[nodeName] {
				continue // Node failed in another group — not validated.
			}
			domain := r.getNodeDomain(ctx, nodeName, topologyKey, g.Domains)
			if domain != "" {
				if domainNodes[domain] == nil {
					domainNodes[domain] = make(map[string]bool)
				}
				domainNodes[domain][nodeName] = true
			}
		}
	}

	// Step 3: Set per-node gauges.
	toSliceMap := func(m map[string]map[string]bool) map[string][]string {
		result := make(map[string][]string, len(m))
		for domain, nodeSet := range m {
			nodes := make([]string, 0, len(nodeSet))
			for n := range nodeSet {
				nodes = append(nodes, n)
			}
			result[domain] = nodes
		}
		return result
	}
	validatedMap := toSliceMap(domainNodes)
	failedMap := toSliceMap(failedDomainNodes)
	log.V(1).Info("Recording topology metrics",
		"topologyKey", topologyKey,
		"validatedDomains", len(validatedMap),
		"failedDomains", len(failedMap),
		"totalGroups", len(orch.Groups))
	recordTopologyValidatedNodes(workflow.Namespace, workflow.Name, topologyKey, validatedMap)
	recordTopologyFailedNodes(workflow.Namespace, workflow.Name, topologyKey, failedMap)
}

// getTopologyKey returns the topology key from the workflow spec, or "" if not set.
func getTopologyKey(workflow *nvcrev1alpha1.Workflow) string {
	if workflow.Spec.Orchestration.Topology != nil {
		return workflow.Spec.Orchestration.Topology.TopologyKey
	}
	return ""
}

// getNodeDomain returns the topology domain for a node. When the group spans a
// single domain, it returns that domain directly (fast path). For multi-domain
// groups (overflow), it looks up the node's actual label.
func (r *WorkflowReconciler) getNodeDomain(ctx context.Context, nodeName, topologyKey string, groupDomains []string) string {
	if len(groupDomains) == 1 {
		return groupDomains[0]
	}
	// Multi-domain group (overflow): look up node's actual label.
	node := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return ""
	}
	return node.Labels[topologyKey]
}

// buildGroupStatuses converts orchestration groups into GroupStatus objects,
// populating DomainNodeCounts for multi-domain groups using node topology labels.
func buildGroupStatuses(groups []orchestration.Group, nodeInfos []orchestration.NodeInfo, topo *nvcrev1alpha1.TopologySpec) []nvcrev1alpha1.GroupStatus {
	// Build node→domain lookup for DomainNodeCounts.
	nodeDomainMap := make(map[string]string)
	if topo != nil && topo.TopologyKey != "" {
		for _, ni := range nodeInfos {
			if d := ni.Labels[topo.TopologyKey]; d != "" {
				nodeDomainMap[ni.Name] = d
			}
		}
	}

	statuses := make([]nvcrev1alpha1.GroupStatus, len(groups))
	for i, g := range groups {
		// GroupStatus.Nodes is a required CRD field, so a nil slice marshals to
		// null and the API server rejects the whole status update as "Required
		// value". An unpinned group genuinely has no nodes until the scheduler
		// places its pods, so normalize to an empty list: present and honest.
		nodes := g.Nodes
		if nodes == nil {
			nodes = []string{}
		}
		statuses[i] = nvcrev1alpha1.GroupStatus{
			Name:     g.Name,
			Nodes:    nodes,
			Domains:  g.Domains,
			Overflow: g.Overflow,
			Phase:    nvcrev1alpha1.GroupPending,
		}
		if len(g.Domains) > 1 && len(nodeDomainMap) > 0 {
			counts := make(map[string]int)
			for _, n := range g.Nodes {
				if d := nodeDomainMap[n]; d != "" {
					counts[d]++
				}
			}
			statuses[i].DomainNodeCounts = counts
		}
	}
	return statuses
}

// collectAllDomainNodes returns domain → node list for all groups.
// Most groups span a single domain, so assigns all nodes to that domain.
// Multi-domain groups assign each node to every domain (conservative for cleanup).
func collectAllDomainNodes(groups []nvcrev1alpha1.GroupStatus) map[string][]string {
	result := make(map[string][]string)
	for _, g := range groups {
		if len(g.Domains) == 1 {
			result[g.Domains[0]] = append(result[g.Domains[0]], g.Nodes...)
		} else {
			for _, domain := range g.Domains {
				result[domain] = append(result[domain], g.Nodes...)
			}
		}
	}
	return result
}

// setWorkflowInProgress sets the Workflow to InProgress state.
func (r *WorkflowReconciler) setWorkflowInProgress(ctx context.Context, workflow *nvcrev1alpha1.Workflow, reason, message string, extra ...func(*nvcrev1alpha1.Workflow) bool) error {
	return r.setExclusiveCondition(ctx, workflow, nvcrev1alpha1.WorkflowInProgress, reason, message, extra...)
}

// setWorkflowSucceeded sets the Workflow to Succeeded state.
// extra funcs are applied inside the updateStatusWithRetry closure so their
// status mutations survive 409 conflict re-fetches.
func (r *WorkflowReconciler) setWorkflowSucceeded(ctx context.Context, workflow *nvcrev1alpha1.Workflow, reason, message string, extra ...func(*nvcrev1alpha1.Workflow) bool) error {
	return r.setExclusiveCondition(ctx, workflow, nvcrev1alpha1.WorkflowSucceeded, reason, message, extra...)
}

// setWorkflowFailed sets the Workflow to Failed state.
// extra funcs are applied inside the updateStatusWithRetry closure so their
// status mutations survive 409 conflict re-fetches.
func (r *WorkflowReconciler) setWorkflowFailed(ctx context.Context, workflow *nvcrev1alpha1.Workflow, reason, message string, extra ...func(*nvcrev1alpha1.Workflow) bool) error {
	return r.setExclusiveCondition(ctx, workflow, nvcrev1alpha1.WorkflowFailed, reason, message, extra...)
}

// applySucceededNodesRef returns an extra func suitable for setWorkflowSucceeded
// and setWorkflowFailed that re-applies ref inside the updateStatusWithRetry
// closure. Without this, SucceededNodesRef set on the stale object before the
// call is silently discarded when the API server returns a 409 conflict and the
// object is re-fetched.
func applySucceededNodesRef(ref *corev1.TypedLocalObjectReference) func(*nvcrev1alpha1.Workflow) bool {
	if ref == nil {
		return nil
	}
	return func(w *nvcrev1alpha1.Workflow) bool {
		cur := w.Status.SucceededNodesRef
		if cur != nil && cur.Name == ref.Name && cur.Kind == ref.Kind {
			return false
		}
		w.Status.SucceededNodesRef = ref
		return true
	}
}

// applyExclusionRecord returns an extra func suitable for setWorkflowFailed
// that re-applies the excludedNodes/exclusionReason coverage record inside the
// updateStatusWithRetry closure. discoverAndPartition writes the record onto
// the in-memory orchestration status and then fails; without this, a 409
// conflict re-fetches the object in place (wiping the orchestration fields)
// and the retry re-applies only the conditions — and since the Workflow is
// terminal afterwards, nothing ever recomputes the record. The values are
// captured, not read through the orchestration pointer, because the re-fetch
// overwrites what that pointer refers to.
func applyExclusionRecord(excludedNodes []string, exclusionReason string) func(*nvcrev1alpha1.Workflow) bool {
	if len(excludedNodes) == 0 && exclusionReason == "" {
		return nil
	}
	return func(w *nvcrev1alpha1.Workflow) bool {
		if w.Status.Orchestration == nil {
			w.Status.Orchestration = &nvcrev1alpha1.OrchestrationStatus{}
		}
		orch := w.Status.Orchestration
		if slices.Equal(orch.ExcludedNodes, excludedNodes) && orch.ExclusionReason == exclusionReason {
			return false
		}
		orch.ExcludedNodes = excludedNodes
		orch.ExclusionReason = exclusionReason
		return true
	}
}

// applyFailedNodesRef returns an extra func suitable for setWorkflowFailed that
// re-applies ref inside the updateStatusWithRetry closure. Without this,
// FailedNodesRef set on the stale object before the call (e.g. by
// recordFailedNodes) is silently discarded when the API server returns a 409
// conflict and the object is re-fetched.
func applyFailedNodesRef(ref *corev1.TypedLocalObjectReference) func(*nvcrev1alpha1.Workflow) bool {
	if ref == nil {
		return nil
	}
	return func(w *nvcrev1alpha1.Workflow) bool {
		cur := w.Status.FailedNodesRef
		if cur != nil && cur.Name == ref.Name && cur.Kind == ref.Kind {
			return false
		}
		w.Status.FailedNodesRef = ref
		return true
	}
}

// applyWorkflowValidationFailed returns an extra func for setWorkflowFailed that
// sets the supplementary WorkflowValidationFailed condition alongside the
// exclusive Failed condition. ValidationFailed is deliberately NOT part of the
// exclusive InProgress/Succeeded/Failed trio (see workflow_types.go): it is an
// independent quality signal that distinguishes "the workload ran but missed
// its thresholds" from "the workload broke". Applied inside the
// updateStatusWithRetry closure so it survives 409 conflict re-fetches.
func applyWorkflowValidationFailed(message string) func(*nvcrev1alpha1.Workflow) bool {
	return func(w *nvcrev1alpha1.Workflow) bool {
		return meta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{
			Type:               nvcrev1alpha1.WorkflowValidationFailed,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonJobValidationFailed,
			Message:            message,
			ObservedGeneration: w.GetGeneration(),
		})
	}
}

// applyOrchestration returns an extra func suitable for the setWorkflow* status
// writers that re-applies the caller-computed orchestration state inside the
// updateStatusWithRetry closure. Iteration and diagnose transitions mutate
// workflow.Status.Orchestration on the cached object before the condition
// write; on a 409 conflict the object is re-fetched in place and only closure
// mutations are re-applied, so the CompletedIterations increment, group
// resets, and diagnose stage transitions are silently dropped. Snapshotting
// the desired state and re-applying it inside the closure makes those
// mutations survive the retry.
//
// It reports a change unconditionally: every call site has just advanced the
// orchestration state, so the persisted state always lags what the caller
// computed and the write must not be skipped as a no-op even when the
// conditions happen to be unchanged. Comparing against the passed object
// cannot detect this, because that object already carries the mutation.
//
// Replacing the whole struct is safe against concurrent writers: the Workflow
// reconciler is the sole writer of status.orchestration and controller-runtime
// serialises reconciles per object. The remaining window is a serial
// stale-cache replay — a reconcile starting from a cached object that predates
// this reconciler's own prior writes recomputes the same transition and, on a
// 409 re-fetch, overwrites fresher orchestration state with the recomputed
// snapshot. The recomputation is deterministic, so counters and history
// converge to identical values; the only state that can be reverted is a group
// launch (Running phase, JobRef) from an intervening reconcile, which
// self-heals on the next pass because createJobForGroup adopts the existing
// Job on AlreadyExists and re-adds its dependency refs.
func applyOrchestration(orch *nvcrev1alpha1.OrchestrationStatus) func(*nvcrev1alpha1.Workflow) bool {
	if orch == nil {
		return nil
	}
	want := orch.DeepCopy()
	return func(w *nvcrev1alpha1.Workflow) bool {
		w.Status.Orchestration = want.DeepCopy()
		return true
	}
}

// droppedDependencyRefs returns the refs in before that after no longer holds.
func droppedDependencyRefs(before, after []nvcrev1alpha1.DependencyResourceRef) []nvcrev1alpha1.DependencyResourceRef {
	kept := make(map[string]bool, len(after))
	for _, ref := range after {
		kept[scopedDependencyRefKey(ref)] = true
	}
	var dropped []nvcrev1alpha1.DependencyResourceRef
	for _, ref := range before {
		if !kept[scopedDependencyRefKey(ref)] {
			dropped = append(dropped, ref)
		}
	}
	return dropped
}

// removeDependencyRefs returns an extra func that removes the given
// dependency refs inside the updateStatusWithRetry closure, the counterpart of
// applyDependencyRefs for refs whose objects this pass deleted. Without it the
// removal is lost when the write starts from a refetched or reloaded object.
func removeDependencyRefs(refs []nvcrev1alpha1.DependencyResourceRef) func(*nvcrev1alpha1.Workflow) bool {
	if len(refs) == 0 {
		return nil
	}
	drop := make(map[string]bool, len(refs))
	for _, ref := range refs {
		drop[scopedDependencyRefKey(ref)] = true
	}
	return func(w *nvcrev1alpha1.Workflow) bool {
		kept := w.Status.DependencyRefs[:0:0]
		for _, ref := range w.Status.DependencyRefs {
			if !drop[scopedDependencyRefKey(ref)] {
				kept = append(kept, ref)
			}
		}
		if len(kept) == len(w.Status.DependencyRefs) {
			return false
		}
		w.Status.DependencyRefs = kept
		return true
	}
}

// removeDroppedDependencyRefs is removeDependencyRefs for refs already dropped
// from the status being written. On that object the removal finds nothing left
// to remove and would report no change, skipping a write whose only purpose is
// the removal. So the first attempt reports a change; the removal is still
// applied on every attempt, for a write that starts from a refetched or
// reloaded object.
func removeDroppedDependencyRefs(refs []nvcrev1alpha1.DependencyResourceRef) func(*nvcrev1alpha1.Workflow) bool {
	if len(refs) == 0 {
		return nil
	}
	remove, first := removeDependencyRefs(refs), true
	return func(w *nvcrev1alpha1.Workflow) bool {
		changed := remove(w)
		if first {
			first = false
			return true
		}
		return changed
	}
}

// applyDependencyRefs returns an extra func for setWorkflowFailed that
// re-applies the given dependency refs inside the updateStatusWithRetry
// closure. Refs appended to workflow.Status.DependencyRefs in memory (e.g.
// copies created before a dependency name collision) would otherwise be
// silently discarded when the API server returns a 409 conflict and the object
// is re-fetched — and on a terminal failure there is no retry to re-record
// them, so the created objects would leak untracked.
func applyDependencyRefs(refs []nvcrev1alpha1.DependencyResourceRef) func(*nvcrev1alpha1.Workflow) bool {
	if len(refs) == 0 {
		return nil
	}
	return func(w *nvcrev1alpha1.Workflow) bool {
		existing := make(map[string]bool, len(w.Status.DependencyRefs))
		for _, ref := range w.Status.DependencyRefs {
			existing[scopedDependencyRefKey(ref)] = true
		}
		changed := false
		for _, ref := range refs {
			if !existing[scopedDependencyRefKey(ref)] {
				w.Status.DependencyRefs = append(w.Status.DependencyRefs, ref)
				changed = true
			}
		}
		return changed
	}
}

// setExclusiveCondition sets one condition True and all others False (mutually exclusive).
func (r *WorkflowReconciler) setExclusiveCondition(ctx context.Context, workflow *nvcrev1alpha1.Workflow, conditionType, reason, message string, extra ...func(*nvcrev1alpha1.Workflow) bool) error {
	// Recompute the component-result totals from the status this write is
	// applying, never incrementally, so the total converges across the
	// re-entry, conflict retries and restarts that a `+=` would double-count
	// (ADR-090).
	//
	// Finality comes from conditionType rather than from the conditions on the
	// object, because every extra runs BEFORE applyExclusiveConditions does:
	// reading the conditions here sees the phase this write is replacing, so on
	// the one write that makes the Workflow terminal it still reads InProgress
	// and no run could ever publish a final total. Deriving it from the phase
	// being applied also keeps a future terminal call site correct by
	// construction, since all three go through this function.
	//
	// Appended last so it runs after any applyOrchestration extra has written
	// the orchestration state it sums. Recomputing on non-orchestration writes
	// is free: it is a pure function of status, so it rewrites the same value
	// and reports no change.
	final := conditionType == nvcrev1alpha1.WorkflowSucceeded ||
		conditionType == nvcrev1alpha1.WorkflowFailed
	extra = append(slices.Clone(extra), func(w *nvcrev1alpha1.Workflow) bool {
		return recomputeComponentResults(&w.Status, string(w.UID), final)
	})

	changed, transition, err := setExclusiveStatusCondition(ctx, r.Client, workflow,
		func(w *nvcrev1alpha1.Workflow) *[]metav1.Condition { return &w.Status.Conditions },
		[]string{
			nvcrev1alpha1.WorkflowInProgress,
			nvcrev1alpha1.WorkflowSucceeded,
			nvcrev1alpha1.WorkflowFailed,
		},
		conditionType, reason, message, extra...,
	)
	if err != nil {
		return err
	}
	if transition != nil {
		r.eventf(workflow,
			transitionEventType(transition.NewTrueType, nvcrev1alpha1.WorkflowFailed),
			transition.Condition.Reason, "%s", transition.Condition.Message)
	}
	if changed {
		logf.FromContext(ctx).Info("Workflow status updated", "status", conditionType, "reason", reason)
	}
	return nil
}

// getGroupJobName returns the name for a Job created for a specific group,
// iteration and retry attempt.
//
// Each attempt gets its own name, so a retried group never shares a name with
// the attempt it replaces: the previous attempt's Job can be retired after the
// retry is recorded, and nothing (a cached read, an adoption on AlreadyExists,
// a measurement looked up by Job name) can mistake one attempt for the other.
// Attempt 0 keeps the name it had before attempts were indexed. Truncate hashes
// the full raw name, so attempts stay distinct after truncation.
func (r *WorkflowReconciler) getGroupJobName(workflow *nvcrev1alpha1.Workflow, groupName string, iteration, attempt int) string {
	var raw string
	isDiagnose := workflow.Spec.Orchestration.Diagnose != nil
	if !isDiagnose && !hasMultipleIterations(workflow.Spec.Orchestration) && workflow.Status.Orchestration != nil && workflow.Status.Orchestration.TotalGroups <= 1 {
		raw = workflow.Name + "-job"
	} else {
		raw = fmt.Sprintf("%s-%s-iter-%d", workflow.Name, groupName, iteration)
	}
	if attempt > 0 {
		raw = fmt.Sprintf("%s-retry-%d", raw, attempt)
	}
	return naming.Truncate(raw, naming.MaxJobNameLen)
}

// getJobRequeueInterval returns the configured requeue interval or the default.
func (r *WorkflowReconciler) getJobRequeueInterval() time.Duration {
	if r.JobRequeueInterval > 0 {
		return r.JobRequeueInterval
	}
	return defaultWorkflowRequeueInterval
}

// captureTimeoutLog captures tail logs from running pods before a timed-out workload
// is deleted. For MPI tests, targets the launcher pod (which has the actual NCCL
// output), preferring a running one to one that already finished. Falls back to
// a node pod, a running one first, when no launcher ran. The record's reason is
// Timeout, which describes the Job; its exit code is the selected container's
// (see timeoutContainer).
// Best-effort: errors are logged, not returned.
func (r *WorkflowReconciler) captureTimeoutLog(ctx context.Context, job *nvcrev1alpha1.Job) {
	log := logf.FromContext(ctx)
	if r.Clientset == nil {
		return
	}

	// The Job's workload pods. They carry the job label, which the MPI
	// launcher does not, so the launchers are listed by their JobSet labels
	// and put first (issue #546).
	pods, err := newPodReader(r.Client, r.APIReader).JobPods(ctx, job.Namespace, job.Name)
	if err != nil {
		log.V(1).Info("Failed to list pods for timeout log capture", "error", err)
		return
	}
	launchers, err := launcherPods(ctx, r.Client, r.APIReader, job)
	if err != nil {
		log.V(1).Info("Failed to list launcher pods for timeout log capture", "error", err)
		launchers = nil
	}
	pods = append(launchers, pods...)

	// Find the best pod to capture logs from, the first one in this order:
	// 1. a running launcher (MPI tests, it has the actual test output)
	// 2. a launcher that ran: one that failed or succeeded just before the
	//    timeout still holds the diagnosis, which a worker's sshd output does
	//    not (issue #546)
	// 3. a running node pod
	// 4. a node pod that ran
	var targetPod *corev1.Pod
	targetRank := 0
	for i := range pods {
		pod := &pods[i]
		running := pod.Status.Phase == corev1.PodRunning
		if !running && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			continue
		}
		isLauncher := i < len(launchers) || pod.Labels["trainer.kubeflow.org/trainjob-ancestor-step"] == "trainer"
		rank := 1
		if !isLauncher {
			rank += 2
		}
		if !running {
			rank++
		}
		if targetPod == nil || rank < targetRank {
			targetPod, targetRank = pod, rank
		}
		if targetRank == 1 {
			break // running launcher found, use it
		}
	}
	if targetPod == nil {
		log.V(1).Info("No running pods found for timeout log capture")
		return
	}

	containerName, exitCode := timeoutContainer(targetPod)
	// A record already made, such as a launcher failure launcherFailureLog
	// read before the timeout, is kept if this pod's log cannot be opened,
	// rather than replaced by a record with no tail.
	prior := job.Status.FailureLog
	job.Status.FailureLog = &nvcrev1alpha1.FailureLog{
		PodName:  targetPod.Name,
		NodeName: targetPod.Spec.NodeName,
		ExitCode: exitCode,
		Reason:   "Timeout",
	}

	tailLines := int64(failureLogTailLines)
	logOpts := &corev1.PodLogOptions{
		Container: containerName,
		TailLines: &tailLines,
	}
	req := r.Clientset.CoreV1().Pods(targetPod.Namespace).GetLogs(targetPod.Name, logOpts)
	stream, err := podlogs.OpenStream(ctx, req)
	if err != nil {
		log.V(1).Info("Failed to stream pod logs for timeout capture", "pod", targetPod.Name, "error", err)
		if prior != nil {
			job.Status.FailureLog = prior
		}
		return
	}
	defer stream.Close() //nolint:errcheck

	tail, err := readLogTail(stream, failureLogMaxBytes)
	if err != nil {
		log.V(1).Info("Failed to read pod logs", "pod", targetPod.Name, "error", err)
	}
	job.Status.FailureLog.Tail = tail
	log.Info("Captured timeout log", "pod", targetPod.Name, "node", targetPod.Spec.NodeName,
		"exitCode", exitCode, "bytes", len(tail))
}

// timeoutContainer returns the container of the pod captureTimeoutLog selected
// whose log the timeout record carries, and that container's exit code.
//
// A pod that already finished is read as a failure record is: the container
// failedContainerOf picks, so a launcher that exited 1 is recorded with exit
// code 1 rather than 0, and one that failed in an init container (the KAI
// launcher wait) is read there. Otherwise it is the main container, the one
// named "node" or else the first, with its exit code if it has terminated. A
// running pod's main container has not, so its record keeps exit code 0, as
// before.
func timeoutContainer(pod *corev1.Pod) (string, int32) {
	if pod.Status.Phase != corev1.PodRunning {
		if _, cs := failedContainerOf([]corev1.Pod{*pod}, nil); cs != nil {
			return cs.Name, cs.State.Terminated.ExitCode
		}
	}
	name := ""
	for _, c := range pod.Spec.Containers {
		if name == "" || c.Name == labelNode {
			name = c.Name
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == name && cs.State.Terminated != nil {
			return name, cs.State.Terminated.ExitCode
		}
	}
	return name, 0
}

// handleDeletion handles the cleanup when a Workflow is being deleted.
// Phase 1: Delete all owned Jobs and wait for them to be fully removed (workloads terminated).
// Phase 2: Delete all dependency resources in reverse topological order.
// Phase 3: Patch PVs for deleted PVCs (only works after PV transitions to Released).
// Phase 4: Remove the finalizer once all PVs are handled.
//
// Jobs must be deleted before dependencies because dependencies (ComputeDomain,
// ResourceClaimTemplate) provide DRA allocations for GPU interconnects. Deleting
// them while workload pods are still running causes CUDA failure 719.
//
// The Phase 1 wait is also the pod-drain barrier for this path (issue #121):
// the Job finalizer only unregisters once the workload's pods are gone
// (bounded by podDrainGracePeriod, see shouldWaitForPodDrain), so "no Job
// objects remain" implies "no workload pods remain" and Phase 2 cannot revoke
// a DRA allocation that a terminating pod still holds. This keeps the
// finalizer path correct without garbage collection: the explicit deletes
// below are still required under envtest, and the drain wait is bounded, so a
// stuck Terminating pod delays Workflow deletion by at most the grace period.
func (r *WorkflowReconciler) handleDeletion(ctx context.Context, workflow *nvcrev1alpha1.Workflow) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(workflow, workflowFinalizer) {
		return ctrl.Result{}, nil
	}

	log.Info("Handling deletion of Workflow")

	// Delete this Workflow's component-result shards explicitly. The owner
	// reference cleans them up on a real cluster, but envtest has no garbage
	// collector, so without this a test cannot assert the cleanup it never
	// sees. Names come from the durable seals the totals are computed from, so
	// no list permission on ConfigMaps is needed.
	if err := r.deleteWorkflowComponentShards(ctx, workflow); err != nil {
		log.V(1).Info("Could not delete component result shards", "error", err)
	}

	// Stamp the backing PV of every owned PVC while the PVCs still exist:
	// Phase 1 deletes the Jobs, and job-scoped PVCs cascade-delete with them
	// on a real cluster — before Phase 2 could fetch the PVC and stamp its PV.
	// Without the stamp, Phase 3 would leave an owned PV on Retain forever.
	r.markPVsForOwnedPVCs(ctx, workflow)

	// Phase 1: Delete ALL owned Jobs (including completed iteration Jobs) by label selector.
	// This is necessary because envtest has no GC controller, and with multiple iterations
	// there may be completed Jobs from previous iterations that are no longer referenced.
	// The Job controller's finalizer handles workload (TrainJob) deletion and pod termination.
	jobList := &nvcrev1alpha1.JobList{}
	listOpts := []client.ListOption{
		client.InNamespace(workflow.Namespace),
		client.MatchingLabels{"nvcre.nvidia.com/workflow": workflow.Name},
	}
	if err := r.List(ctx, jobList, listOpts...); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list Jobs for deletion: %w", err)
	}
	// An empty cached list is not proof the Jobs have drained, and everything
	// below treats it as exactly that: Phase 1 deletes nothing, the wait below
	// is skipped, and Phase 2 revokes the job-scoped dependencies that back the
	// workload's DRA allocations. A Workflow deleted shortly after a group's
	// Job is created is enough to reach it, because the Job informer need not
	// have caught up. That kills pods still holding those allocations with CUDA
	// error 719 and skips the pod-drain barrier from #121, which is the same
	// cache-miss-as-deletion mistake this change removes from the running path.
	if len(jobList.Items) == 0 {
		if err := r.jobReader().List(ctx, jobList, listOpts...); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to confirm Jobs for deletion: %w", err)
		}
	}
	for i := range jobList.Items {
		if jobList.Items[i].DeletionTimestamp.IsZero() {
			log.Info("Deleting owned Job", "name", jobList.Items[i].Name)
			// UID precondition: never delete a same-named Job that replaced the
			// listed one between the List above and this delete.
			if err := r.Delete(ctx, &jobList.Items[i], client.Preconditions{UID: new(jobList.Items[i].UID)}); err != nil &&
				!apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return ctrl.Result{}, fmt.Errorf("failed to delete Job %s: %w", jobList.Items[i].Name, err)
			}
		}
	}

	// Wait for all Jobs to be fully removed. The Job finalizer deletes the
	// workload and then holds until the workload's pods are gone (the
	// pod-drain barrier in JobReconciler.handleDeletion, bounded by
	// podDrainGracePeriod), so once no Job objects remain it is safe to
	// remove the dependencies that provide their DRA allocations.
	if len(jobList.Items) > 0 {
		log.Info("Waiting for Jobs to complete deletion before removing dependencies", "remaining", len(jobList.Items))
		return ctrl.Result{RequeueAfter: r.getJobRequeueInterval()}, nil
	}

	// Phase 2: Delete all dependency resources in reverse topological order.
	// Since DependencyRefs are stored in creation (topological) order,
	// reversing ensures dependents are deleted before their dependencies.
	//
	// Every delete is gated on ownership: the object is fetched and verified to
	// carry this Workflow's creation identity first. A foreign object with a
	// colliding name (e.g. a user's pre-existing PVC recorded by an older
	// controller version) is skipped and logged — we never delete what we did
	// not create. Foreign PVCs are remembered so Phase 3 does not patch their
	// backing PV's reclaim policy either.
	//
	// A read or delete forbidden in a terminating namespace is left to the
	// namespace controller; see recordDependencyCleanupError.
	var depErrs []error
	foreignRefs := make(map[string]bool)
	for _, ref := range reverseDependencyRefs(workflow.Status.DependencyRefs) {
		obj, err := r.getDependencyObject(ctx, ref)
		if err != nil {
			depErrs = r.recordDependencyCleanupError(ctx, ref, err, depErrs,
				"Failed to fetch dependency resource before deletion")
			continue
		}
		if obj == nil {
			continue // already gone
		}
		if !dependencyOwnedForCleanup(obj, workflow) {
			log.Info("Skipping dependency resource not owned by this Workflow",
				"scope", ref.Scope, "kind", ref.Kind, "name", ref.Name)
			foreignRefs[dependencyRefKey(ref)] = true
			continue
		}
		if ref.Kind == kindPVC {
			// Stamp the backing PV with our creation identity before the PVC
			// disappears — cleanupPVForPVC (Phase 3) only patches PVs that
			// carry it.
			if err := r.markPVOwnedByWorkflow(ctx, workflow, obj); err != nil {
				log.Error(err, "Failed to mark PV for owned PVC before deletion", "name", ref.Name)
				depErrs = append(depErrs, err)
				continue
			}
		}
		log.Info("Deleting dependency resource", "scope", ref.Scope, "kind", ref.Kind, "name", ref.Name)
		// The UID precondition closes the window between the ownership check
		// above and this delete: if the owned object was replaced by a
		// same-named foreign one in between, the API server rejects the delete
		// with a conflict and we leave the newcomer alone.
		if err := r.Delete(ctx, obj, client.Preconditions{UID: new(obj.GetUID())}); err != nil && !apierrors.IsNotFound(err) {
			if apierrors.IsConflict(err) {
				log.Info("Skipping dependency resource replaced since ownership check",
					"scope", ref.Scope, "kind", ref.Kind, "name", ref.Name)
				foreignRefs[dependencyRefKey(ref)] = true
				continue
			}
			depErrs = r.recordDependencyCleanupError(ctx, ref, err, depErrs,
				"Failed to delete dependency resource")
		}
	}
	if err := errors.Join(depErrs...); err != nil {
		return ctrl.Result{}, err
	}

	// Phase 3: Patch PVs for deleted PVCs. The PV must be Released (not Bound)
	// for the reclaim policy patch to stick — if still Bound, requeue.
	// PVCs identified as foreign in Phase 2 are excluded, and cleanupPVForPVC
	// itself refuses to patch a PV that does not carry this Workflow's creation
	// identity — a PV backing a same-named PVC that is already gone (e.g. a
	// foreign ref recorded by a pre-fix controller whose PVC its owner deleted)
	// is left untouched.
	var pvPending bool
	for _, ref := range workflow.Status.DependencyRefs {
		if ref.Kind != kindPVC || foreignRefs[dependencyRefKey(ref)] {
			continue
		}
		if !r.cleanupPVForPVC(ctx, workflow, ref.Namespace, ref.Name) {
			pvPending = true
		}
	}
	if pvPending {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Clean up topology metrics.
	if orch := workflow.Status.Orchestration; orch != nil {
		if topologyKey := getTopologyKey(workflow); topologyKey != "" {
			allDomainNodes := collectAllDomainNodes(orch.Groups)
			cleanupTopologyMetrics(workflow.Namespace, workflow.Name, topologyKey, allDomainNodes)
		}
	}

	// Phase 4: Remove finalizer
	log.Info("Removing finalizer from Workflow")
	patch := client.MergeFrom(workflow.DeepCopy())
	controllerutil.RemoveFinalizer(workflow, workflowFinalizer)
	if err := r.Patch(ctx, workflow, patch); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
	}

	return ctrl.Result{}, nil
}

// recordDependencyCleanupError records a dependency read or delete that failed
// during teardown, and returns errs with it appended.
//
// A Forbidden in a terminating namespace is skipped rather than recorded
// (ADR-092 decision 5): the RoleBinding that granted access may already be
// gone with the namespace, and the namespace controller deletes what is left.
// Recording it would hold the finalizer, and so the namespace, Terminating
// forever. If the namespace cannot be read, both errors are recorded and the
// finalizer stays. Each error is classified where it happens, so one skipped
// dependency does not stop the others being deleted.
func (r *WorkflowReconciler) recordDependencyCleanupError(
	ctx context.Context, ref nvcrev1alpha1.DependencyResourceRef, err error, errs []error, msg string,
) []error {
	log := logf.FromContext(ctx)
	skip, nsErr := forbiddenInTerminatingNamespace(ctx, r.jobReader(), ref.Namespace, err)
	if skip {
		log.V(1).Info("Leaving dependency resource to the terminating namespace",
			"scope", ref.Scope, "kind", ref.Kind, "name", ref.Name, "error", err.Error())
		return errs
	}
	log.Error(err, msg, "name", ref.Name)
	return append(errs, err, nsErr)
}

// effectiveIterations returns the number of normal iterations to run, ensuring at least 1.
func effectiveIterations(orch nvcrev1alpha1.OrchestrationSpec) int {
	if orch.Iterations < 1 {
		return 1
	}
	return orch.Iterations
}

// hasMultipleIterations returns true if the orchestration uses multiple iterations.
func hasMultipleIterations(orch nvcrev1alpha1.OrchestrationSpec) bool {
	return orch.Iterations > 1
}

// appendUniqueNodes appends nodes to a slice, skipping duplicates.
func appendUniqueNodes(existing []string, newNodes ...string) []string {
	seen := make(map[string]bool, len(existing))
	for _, s := range existing {
		seen[s] = true
	}
	for _, s := range newNodes {
		if !seen[s] {
			existing = append(existing, s)
			seen[s] = true
		}
	}
	return existing
}

// removeNodes removes specified nodes from a slice.
// recordScreeningResults saves per-domain screening results and stashes failed nodes.
func recordScreeningResults(orch *nvcrev1alpha1.OrchestrationStatus, diag *nvcrev1alpha1.DiagnoseStatus, failedGroups []orchestration.Group) {
	failedNames := failedGroupNameSet(failedGroups)
	diag.ScreeningResults = make(map[string]nvcrev1alpha1.DomainScreeningResult)
	for _, g := range orch.Groups {
		domain := g.Name
		if len(g.Domains) > 0 {
			domain = g.Domains[0]
		}
		diag.ScreeningResults[domain] = nvcrev1alpha1.DomainScreeningResult{
			Nodes:  g.Nodes,
			Passed: g.Phase == nvcrev1alpha1.GroupSucceeded && !failedNames[g.Name],
		}
	}
	for _, g := range failedGroups {
		diag.SuspectNodes = appendUniqueNodes(diag.SuspectNodes, g.Nodes...)
	}
}

// failedGroupNameSet builds a lookup set of group names that
// collectDiagnoseRoundResults classified as failed (including groups whose
// Job succeeded but whose measured bandwidth fell below the configured
// threshold). Used by screening-result recorders to flag those groups as
// not-passed instead of relying solely on g.Phase.
func failedGroupNameSet(failedGroups []orchestration.Group) map[string]bool {
	set := make(map[string]bool, len(failedGroups))
	for _, g := range failedGroups {
		set[g.Name] = true
	}
	return set
}

// buildNoNVLGroups rebuilds screening groups for the no-NVL stage.
func buildNoNVLGroups(diag *nvcrev1alpha1.DiagnoseStatus) []orchestration.Group {
	groups := make([]orchestration.Group, 0, len(diag.ScreeningResults))
	for domain, result := range diag.ScreeningResults {
		groups = append(groups, orchestration.Group{
			Name: "screen-no-nvl-" + domain, Nodes: result.Nodes, Domains: []string{domain},
		})
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	return groups
}

// processNoNVLScreeningResults records no-NVL screening outcomes and updates suspects.
// failedGroups carries the threshold-aware verdict from collectDiagnoseRoundResults
// so groups that passed by phase but fell below the bandwidth threshold are still
// recorded as not-passed and routed into the suspect set for follow-up.
func processNoNVLScreeningResults(orch *nvcrev1alpha1.OrchestrationStatus, diag *nvcrev1alpha1.DiagnoseStatus, failedGroups []orchestration.Group) {
	failedNames := failedGroupNameSet(failedGroups)
	diag.NoNVLScreeningResults = make(map[string]nvcrev1alpha1.DomainScreeningResult)
	for _, g := range orch.Groups {
		domain := g.Name
		if len(g.Domains) > 0 {
			domain = g.Domains[0]
		}
		result := nvcrev1alpha1.DomainScreeningResult{
			Nodes:  g.Nodes,
			Passed: g.Phase == nvcrev1alpha1.GroupSucceeded && !failedNames[g.Name],
		}
		diag.NoNVLScreeningResults[domain] = result
		if !result.Passed {
			diag.SuspectNodes = appendUniqueNodes(diag.SuspectNodes, g.Nodes...)
			diag.NoNVLSuspectNodes = appendUniqueNodes(diag.NoNVLSuspectNodes, g.Nodes...)
			diag.HealthyNodes = removeNodes(diag.HealthyNodes, g.Nodes)
		}
	}
}

func removeNodes(existing []string, toRemove []string) []string {
	rm := make(map[string]bool, len(toRemove))
	for _, n := range toRemove {
		rm[n] = true
	}
	var result []string
	for _, n := range existing {
		if !rm[n] {
			result = append(result, n)
		}
	}
	return result
}

// collectDiagnoseRoundResults collects pass/fail outcomes from a completed diagnose
// round, applying bandwidth threshold reclassification. Returns failed groups and
// whether any bandwidth measurements are still pending (caller should requeue).
func (r *WorkflowReconciler) collectDiagnoseRoundResults(
	ctx context.Context, workflow *nvcrev1alpha1.Workflow,
	orch *nvcrev1alpha1.OrchestrationStatus, diag *nvcrev1alpha1.DiagnoseStatus,
) ([]orchestration.Group, bool) {
	log := logf.FromContext(ctx)

	var bwThresholdExpr string
	if v := workflow.Spec.Validation; v != nil && v.Performance != nil &&
		v.Performance.Thresholds != nil {
		bwThresholdExpr = v.Performance.Thresholds.Thresholds["busBandwidthGBps"]
	}

	var failedGroups []orchestration.Group
	for _, g := range orch.Groups {
		switch g.Phase {
		case nvcrev1alpha1.GroupSucceeded:
			if bwThresholdExpr != "" && g.JobRef != nil {
				below, pending, bwErr := r.isBelowBandwidthThreshold(ctx, g.JobRef.Name, workflow.Namespace, bwThresholdExpr)
				if bwErr != nil {
					log.Error(bwErr, "Bandwidth threshold could not be evaluated, treating group as failed", "group", g.Name)
					failedGroups = append(failedGroups, orchestration.Group{
						Name: g.Name, Nodes: g.Nodes, Domains: g.Domains,
					})
					continue
				}
				if pending {
					log.V(1).Info("Bandwidth measurement pending for group, requeueing", "group", g.Name)
					return nil, true
				}
				if below {
					log.Info("Group passed but bandwidth below threshold, treating as failed",
						"group", g.Name)
					failedGroups = append(failedGroups, orchestration.Group{
						Name: g.Name, Nodes: g.Nodes, Domains: g.Domains,
					})
					continue
				}
			}
			diag.HealthyNodes = appendUniqueNodes(diag.HealthyNodes, g.Nodes...)
		case nvcrev1alpha1.GroupFailed:
			failedGroups = append(failedGroups, orchestration.Group{
				Name: g.Name, Nodes: g.Nodes, Domains: g.Domains,
			})
		}
	}
	return failedGroups, false
}

// applyDiagnoseMNNVLOverride disables MNNVL for diagnose stages that require it:
// no-NVL screening, cross-boundary probing (when origin stage ran without NVL),
// and bisection/confirmation when the group contains no-NVL suspects.
func applyDiagnoseMNNVLOverride(spec *nvcrev1alpha1.WorkloadSpec, diag *nvcrev1alpha1.DiagnoseStatus, nodes []string) {
	switch diag.Stage {
	case nvcrev1alpha1.DiagnoseStageIntraScreeningNoNVL:
		overrideMNNVL(spec, "0")
	case nvcrev1alpha1.DiagnoseStageCrossBoundary:
		if diag.CrossBoundaryState != nil &&
			diag.CrossBoundaryState.OriginStage != nvcrev1alpha1.DiagnoseStageIntraScreening {
			overrideMNNVL(spec, "0")
		}
	case nvcrev1alpha1.DiagnoseStageBisection, nvcrev1alpha1.DiagnoseStageConfirmation:
		if len(diag.NoNVLSuspectNodes) > 0 {
			noNVLSet := make(map[string]bool, len(diag.NoNVLSuspectNodes))
			for _, n := range diag.NoNVLSuspectNodes {
				noNVLSet[n] = true
			}
			for _, n := range nodes {
				if noNVLSet[n] {
					overrideMNNVL(spec, "0")
					return
				}
			}
		}
	}
}

// overrideMNNVL sets NCCL_MNNVL_ENABLE on the trainer. It checks Args first,
// then Env, and appends as an env var if not found in either.
func overrideMNNVL(spec *nvcrev1alpha1.WorkloadSpec, value string) {
	if spec.TrainJob == nil || spec.TrainJob.Trainer == nil {
		return
	}
	trainer := spec.TrainJob.Trainer

	// Check Args for inline NCCL_MNNVL_ENABLE=...
	for i, a := range trainer.Args {
		if strings.HasPrefix(a, "NCCL_MNNVL_ENABLE=") {
			trainer.Args[i] = "NCCL_MNNVL_ENABLE=" + value
			return
		}
	}

	// Check Env vars.
	for i, e := range trainer.Env {
		if e.Name == mnnvlEnableEnvVar {
			trainer.Env[i].Value = value
			return
		}
	}

	// Not found — add as env var.
	trainer.Env = append(trainer.Env, corev1.EnvVar{
		Name: mnnvlEnableEnvVar, Value: value,
	})
}

// isMNNVLEnabledInJobTemplate checks whether the base job template has
// NCCL_MNNVL_ENABLE set to a non-zero value in either Trainer.Args or Trainer.Env.
// Returns false if the env var is absent or set to "0".
func isMNNVLEnabledInJobTemplate(tmpl *nvcrev1alpha1.JobTemplateSpec) bool {
	if tmpl.Spec.Workload.TrainJob == nil || tmpl.Spec.Workload.TrainJob.Trainer == nil {
		return false
	}
	trainer := tmpl.Spec.Workload.TrainJob.Trainer
	for _, a := range trainer.Args {
		if a == "NCCL_MNNVL_ENABLE=0" {
			return false
		}
		if strings.HasPrefix(a, "NCCL_MNNVL_ENABLE=") {
			return true
		}
	}
	for _, e := range trainer.Env {
		if e.Name == mnnvlEnableEnvVar {
			return e.Value != "0"
		}
	}
	return false
}

// ensureWorkflowDependencies creates workflow-scoped dependency resources before the first Job starts.
// Idempotent: skips dependencies already tracked in status.DependencyRefs.
// Dependency refs are accumulated in the workflow object in memory but NOT persisted.
// The caller's subsequent Status().Update() (e.g. setWorkflowInProgress, job status
// updates) writes the full status including any new dependency refs.
func (r *WorkflowReconciler) ensureWorkflowDependencies(ctx context.Context, workflow *nvcrev1alpha1.Workflow) error {
	// Classify deps by reachability from the job template. Workload metadata is
	// excluded because its arbitrary values are not dependency references.
	jobSpecJSON, err := marshalJobSpecForDependencyClassification(&workflow.Spec.JobTemplate.Spec)
	if err != nil {
		return fmt.Errorf("failed to marshal job spec for classification: %w", err)
	}
	workflowDeps, _ := classifyDependencies(workflow.Spec.Dependencies, jobSpecJSON)
	if len(workflowDeps) == 0 {
		return nil
	}

	// Order for safe creation
	workflowDeps = orderDependencies(workflowDeps)

	// Count existing workflow-scoped refs for idempotency
	existingCount := 0
	for _, ref := range workflow.Status.DependencyRefs {
		if ref.Scope == "" || ref.Scope == "workflow" {
			existingCount++
		}
	}
	if existingCount >= len(workflowDeps) {
		return nil
	}

	for i, dep := range workflowDeps {
		// Skip already-created dependencies (partial resume after crash)
		if i < existingCount {
			continue
		}

		ref, _, err := r.createDependencyResource(ctx, workflow, workflow, dep)
		if err != nil {
			return err
		}
		ref.Scope = "workflow"
		workflow.Status.DependencyRefs = append(workflow.Status.DependencyRefs, *ref)
	}
	return nil
}

// hasPVCDependency checks if the Workflow has a PVC dependency with the given name.
func (r *WorkflowReconciler) hasPVCDependency(workflow *nvcrev1alpha1.Workflow, pvcName string) bool {
	for _, dep := range workflow.Spec.Dependencies {
		var obj unstructured.Unstructured
		if err := json.Unmarshal(dep.Raw, &obj.Object); err != nil {
			continue
		}
		if obj.GetKind() == kindPVC && obj.GetName() == pvcName {
			return true
		}
	}
	return false
}

// createDependencyResource creates a single dependency resource from its RawExtension.
// If an optional pre-built unstructured object is provided, it is used instead of
// unmarshaling from dep.Raw (used for job-scoped deps with suffixed names).
// The owner parameter sets an owner reference on the resource for GC cascading.
// Pass nil for a job-scoped copy, which gets its Job as owner later
// (setDependencyOwners); a nil owner is also what marks the create as
// job-scoped, so an existing holder is checked against the group attempt.
func (r *WorkflowReconciler) createDependencyResource(ctx context.Context, owner client.Object, workflow *nvcrev1alpha1.Workflow, dep nvcrev1alpha1.DependencySpec, prebuilt ...*unstructured.Unstructured) (*nvcrev1alpha1.DependencyResourceRef, bool, error) {
	log := logf.FromContext(ctx)
	jobScoped := owner == nil

	var obj *unstructured.Unstructured
	if len(prebuilt) > 0 && prebuilt[0] != nil {
		obj = prebuilt[0]
	} else {
		obj = &unstructured.Unstructured{}
		if err := json.Unmarshal(dep.Raw, &obj.Object); err != nil {
			return nil, false, fmt.Errorf("failed to unmarshal dependency resource: %w", err)
		}
	}

	// Detect cluster-scoped resources (e.g. ClusterTrainingRuntime) so we can
	// skip namespace defaulting and owner references. Fall back to assuming
	// namespaced if the REST mapper can't resolve the GVK.
	clusterScoped := false
	if namespaced, err := r.IsObjectNamespaced(obj); err == nil {
		clusterScoped = !namespaced
	}

	// Default namespace to workflow namespace for namespaced resources
	if obj.GetNamespace() == "" && !clusterScoped {
		obj.SetNamespace(workflow.Namespace)
	}

	// Set owner reference for GC cascading.
	// Skip cluster-scoped resources — a namespaced Workflow/Job cannot own them.
	// Cleanup is handled by cleanupScopedDependencies/handleDeletion via DependencyRefs.
	if owner != nil && !clusterScoped {
		if err := controllerutil.SetOwnerReference(owner, obj, r.Scheme); err != nil {
			return nil, false, fmt.Errorf("failed to set owner reference on dependency: %w", err)
		}
	}

	// Add tracking label
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[labelWorkflowTracking] = workflow.Name
	obj.SetLabels(labels)

	// Record a UID-strong creation identity. Owner references cannot carry it
	// for every dependency (cluster-scoped resources cannot reference a
	// namespaced Workflow, and job-scoped copies are created before their Job),
	// so the Workflow UID is stamped as an annotation on all of them. It is
	// what the AlreadyExists path below and the cleanup paths verify.
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[annotationWorkflowUID] = string(workflow.GetUID())
	obj.SetAnnotations(annotations)

	log.Info("Creating dependency resource", "apiVersion", obj.GetAPIVersion(), "kind", obj.GetKind(), "name", obj.GetName())
	created := true
	live := obj
	if err := r.Create(ctx, obj); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, false, fmt.Errorf("failed to create dependency %s/%s %s: %w",
				obj.GetAPIVersion(), obj.GetKind(), obj.GetName(), err)
		}
		// Never adopt a pre-existing object blindly. Fetch it and verify it is
		// the one this Workflow created (a duplicate create caused by cache lag
		// or a crash-retry). A foreign object with a colliding name fails the
		// Workflow and is NOT recorded for cleanup.
		existing := &unstructured.Unstructured{}
		existing.SetAPIVersion(obj.GetAPIVersion())
		existing.SetKind(obj.GetKind())
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), existing); err != nil {
			return nil, false, fmt.Errorf("failed to get existing dependency %s %s: %w",
				obj.GetKind(), obj.GetName(), err)
		}
		if !dependencyOwnedByWorkflow(existing, workflow) {
			location := obj.GetName()
			if obj.GetNamespace() != "" {
				location = obj.GetNamespace() + "/" + obj.GetName()
			}
			// A foreign holder that is already terminating releases the name
			// shortly: retry with backoff instead of failing terminally.
			if existing.GetDeletionTimestamp() != nil {
				return nil, false, fmt.Errorf("dependency %s %q already exists but is being deleted; retrying",
					obj.GetKind(), location)
			}
			return nil, false, &nameCollisionError{
				Reason: ReasonDependencyNameCollision,
				Message: fmt.Sprintf("dependency %s %q already exists and is not owned by Workflow %q; refusing to adopt it",
					obj.GetKind(), location, workflow.Name),
			}
		}
		// This Workflow's own job-scoped copy, but not one this create can
		// stand in for. Copies keep their names across a group's retries, so
		// the holder may be the previous attempt's copy, on its way out or
		// not yet retired. Binding the new attempt to it would hand its pods
		// an object that is about to vanish (a ComputeDomain mid-deletion,
		// say). The launch waits for retirement instead.
		//
		// Workflow-scoped dependencies are created once, not per attempt, and
		// are adopted as they always were, even while terminating: their
		// caller has no retirement to wait on, and treats any error other
		// than a name collision as a failure of the Workflow.
		if jobScoped && (existing.GetDeletionTimestamp() != nil || dependencyAttempt(existing) != dependencyAttempt(obj)) {
			return nil, false, fmt.Errorf("dependency %s %q is being deleted or belongs to a previous attempt: %w",
				obj.GetKind(), obj.GetName(), errPreviousAttemptRetiring)
		}
		log.Info("Dependency resource already exists and is owned by this Workflow, proceeding", "name", obj.GetName())
		created = false
		live = existing
	}

	// A PVC dependency that is already bound (spec.volumeName set) gets its
	// backing PV stamped with the creation identity right away. Job-scoped
	// PVCs carry a Job owner reference, so on a real cluster the API server
	// cascade-deletes them with their Job — potentially before any cleanup
	// path can fetch the PVC and stamp the PV. Stamping while the PVC exists
	// (here, on every status poll, and again at the start of deletion) makes
	// the identity survive any deletion order. A failure here is non-fatal:
	// markPVsForOwnedPVCs retries on the next reconcile.
	if live.GetKind() == kindPVC {
		if err := r.markPVOwnedByWorkflow(ctx, workflow, live); err != nil {
			log.Error(err, "Failed to mark PV for owned PVC at creation", "name", live.GetName())
		}
	}

	return &nvcrev1alpha1.DependencyResourceRef{
		APIVersion: obj.GetAPIVersion(),
		Kind:       obj.GetKind(),
		Name:       obj.GetName(),
		Namespace:  obj.GetNamespace(),
	}, created, nil
}

// markPVsForOwnedPVCs stamps the workflow-uid creation identity on the PV
// bound to every tracked PVC dependency that this Workflow owns. Job-scoped
// PVCs carry a Job owner reference, so on a real cluster the API server
// cascade-deletes them with their Job — before handleDeletion Phase 2 (or
// cleanupScopedDependencies) can fetch the PVC and stamp its PV via
// markPVOwnedByWorkflow. Once the PVC is gone the PV can no longer be proven
// ours, and cleanupPVForPVC would leave an owned PV on Retain forever.
// Stamping while the PVC still exists (at dependency creation, on every
// status poll, and at the start of deletion before the Jobs — and therefore
// the job-scoped PVCs — go away) makes the identity survive any deletion
// order. Foreign PVCs are never a stamping source: ownership is verified on
// the PVC before its PV is touched.
func (r *WorkflowReconciler) markPVsForOwnedPVCs(ctx context.Context, workflow *nvcrev1alpha1.Workflow) {
	log := logf.FromContext(ctx)
	for _, ref := range workflow.Status.DependencyRefs {
		if ref.Kind != kindPVC {
			continue
		}
		pvc, err := r.getDependencyObject(ctx, ref)
		if err != nil || pvc == nil {
			continue // transient fetch error or already gone; retried on the next pass
		}
		if !dependencyOwnedForCleanup(pvc, workflow) {
			continue
		}
		if err := r.markPVOwnedByWorkflow(ctx, workflow, pvc); err != nil {
			log.Error(err, "Failed to mark PV for owned PVC", "pvc", ref.Name)
		}
	}
}

// markPVOwnedByWorkflow stamps the Workflow's creation identity (the
// workflow-uid annotation) on the PV bound to an owned PVC that is about to be
// deleted. cleanupPVForPVC later requires that annotation before flipping the
// PV's reclaim policy — once the PVC is gone the PV found by claimRef cannot
// otherwise be proven ours, and a same-named foreign or legacy-recorded PVC's
// backing PV must never be patched from Retain to Delete.
// pvc is the owned PVC as fetched by the cleanup path (unstructured).
func (r *WorkflowReconciler) markPVOwnedByWorkflow(ctx context.Context, workflow *nvcrev1alpha1.Workflow, pvc *unstructured.Unstructured) error {
	volumeName, _, err := unstructured.NestedString(pvc.Object, "spec", "volumeName")
	if err != nil || volumeName == "" {
		return nil // unbound PVC: no PV to mark (and none will be found by claimRef)
	}
	pv := &corev1.PersistentVolume{}
	if err := r.Get(ctx, client.ObjectKey{Name: volumeName}, pv); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get PV %s for PVC %s: %w", volumeName, pvc.GetName(), err)
	}
	if pv.Annotations[annotationWorkflowUID] == string(workflow.GetUID()) {
		return nil
	}
	patch := client.MergeFrom(pv.DeepCopy())
	if pv.Annotations == nil {
		pv.Annotations = make(map[string]string)
	}
	pv.Annotations[annotationWorkflowUID] = string(workflow.GetUID())
	if err := r.Patch(ctx, pv, patch); err != nil {
		return fmt.Errorf("failed to mark PV %s as owned: %w", volumeName, err)
	}
	return nil
}

// cleanupPVForPVC patches the PV backing a PVC from Retain to Delete.
// It finds the PV via the PVC (if it still exists) or by scanning claimRefs.
// The patch is only applied to PVs carrying this Workflow's creation identity
// (stamped by markPVOwnedByWorkflow before the owned PVC was deleted): a PV
// backing someone else's same-named PVC is left untouched.
// Returns true if the PV is handled (patched, already Delete, not ours, or
// not found). Returns false if the PV is still Bound and needs a retry.
func (r *WorkflowReconciler) cleanupPVForPVC(ctx context.Context, workflow *nvcrev1alpha1.Workflow, namespace, name string) bool {
	log := logf.FromContext(ctx)
	var pvName string

	// PVCs are never cached (ClientOptions), so this read goes to the API
	// server. A read forbidden in a terminating namespace takes the claimRef
	// fallback below, which uses the cluster-wide PV index.
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pvc); err == nil {
		pvName = pvc.Spec.VolumeName
	} else {
		// PVC already gone; find PV by claimRef.
		pvName = r.findPVByClaimRef(ctx, namespace, name)
	}

	if pvName == "" {
		return true
	}

	pv := &corev1.PersistentVolume{}
	if err := r.Get(ctx, client.ObjectKey{Name: pvName}, pv); err != nil {
		return true // PV gone
	}

	if pv.Annotations[annotationWorkflowUID] != string(workflow.GetUID()) {
		log.Info("Skipping PV reclaim policy patch: PV does not carry this Workflow's creation identity",
			"pv", pvName, "pvc", name)
		return true
	}

	if pv.Status.Phase == corev1.VolumeBound {
		log.V(1).Info("PV still bound, will retry", "pv", pvName, "pvc", name)
		return false
	}

	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		return true // already Delete
	}

	patch := client.MergeFrom(pv.DeepCopy())
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
	if err := r.Patch(ctx, pv, patch); err != nil {
		log.Error(err, "Failed to patch PV reclaim policy", "pv", pvName)
		return false
	}
	log.Info("Patched PV reclaim policy from Retain to Delete", "pv", pvName, "pvc", name)
	return true
}

// findPVByClaimRef finds the PV that was bound to the given PVC.
//
// Uses the pvClaimRefIndexField index rather than listing every PersistentVolume
// in the cluster: PVs are cluster-scoped and a full scan on a large cluster is
// both slow and allocation-heavy for what is a single-key lookup.
func (r *WorkflowReconciler) findPVByClaimRef(ctx context.Context, pvcNamespace, pvcName string) string {
	pvList := &corev1.PersistentVolumeList{}
	if err := r.List(ctx, pvList,
		client.MatchingFields{pvClaimRefIndexField: pvcNamespace + "/" + pvcName},
	); err != nil {
		logf.FromContext(ctx).V(1).Info("Failed to look up PV by claimRef",
			"pvc", pvcNamespace+"/"+pvcName, "error", err)
		return ""
	}
	if len(pvList.Items) == 0 {
		return ""
	}
	return pvList.Items[0].Name
}

// isTerminal returns true if the Workflow has reached a terminal state (Succeeded or Failed).
func (r *WorkflowReconciler) isTerminal(workflow *nvcrev1alpha1.Workflow) bool {
	if cond := meta.FindStatusCondition(workflow.Status.Conditions, nvcrev1alpha1.WorkflowSucceeded); cond != nil && cond.Status == metav1.ConditionTrue {
		return true
	}
	if cond := meta.FindStatusCondition(workflow.Status.Conditions, nvcrev1alpha1.WorkflowFailed); cond != nil && cond.Status == metav1.ConditionTrue {
		return true
	}
	return false
}

// eventf emits a Kubernetes event if the Recorder is configured.
// Safe to call when Recorder is nil (e.g. in unit tests).
func (r *WorkflowReconciler) eventf(obj runtime.Object, eventType, reason, messageFmt string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(obj, nil, eventType, reason, reason, "%s", formatEventNote(messageFmt, args...))
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *WorkflowReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Falling back to the cached client would re-read the same stale cache and
	// fail a group whose Job is running (issue #385).
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.NodeDiscoverer == nil {
		r.NodeDiscoverer = nodemonitor.NewNodeDiscoverer(mgr.GetClient(),
			newPodReader(mgr.GetClient(), mgr.GetAPIReader()))
	}
	if r.AccessReviewer == nil {
		r.AccessReviewer = NewAccessReviewer(mgr.GetClient())
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&nvcrev1alpha1.Workflow{}).
		Owns(&nvcrev1alpha1.Job{}).
		Named("workflow").
		WithOptions(controlleropts.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}
