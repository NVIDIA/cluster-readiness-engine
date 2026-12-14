// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controlleropts "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	trainerv1alpha1 "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/catalog"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/platform"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/workload"
)

// WorkloadRunReconciler reconciles a WorkloadRun object.
type WorkloadRunReconciler struct {
	client.Client
	// APIReader is an uncached client used to confirm that a Workflow missing
	// from the informer cache is really gone. Right after Create, the
	// WorkloadRun's workflowRef write can reach the cache before the new
	// Workflow does; without a direct read that lag looks like a deletion and
	// fails the run (issue #352).
	APIReader client.Reader
	Scheme    *kruntime.Scheme
	Recorder  events.EventRecorder
	// MaxConcurrentReconciles bounds the number of WorkloadRun objects reconciled concurrently.
	MaxConcurrentReconciles int
}

// workflowReader returns the APIReader when available, falling back to
// r.Client. The fallback is only safe when r.Client has no cache, as with the
// fake clients in unit tests that call Reconcile directly; SetupWithManager
// always sets APIReader so a manager-backed reconciler never takes it.
func (r *WorkloadRunReconciler) workflowReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workloadruns,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workloadruns/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workloadruns/finalizers,verbs=update
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workflows,verbs=get;list;watch;create;update;patch;delete

const workloadRunRequeueInterval = 15 * time.Second

// workloadRunKind is the Kind an owner reference carries when a WorkloadRun
// controls the object.
const workloadRunKind = "WorkloadRun"

// Shared reason constants are in helpers.go (ReasonWorkflowCreated, etc.).

func (r *WorkloadRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var run nvcrev1alpha1.WorkloadRun
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// If terminal, nothing to do.
	if condIsTrue(run.Status.Conditions, nvcrev1alpha1.WorkloadRunSucceeded) ||
		condIsTrue(run.Status.Conditions, nvcrev1alpha1.WorkloadRunFailed) {
		return ctrl.Result{}, nil
	}

	// If Workflow exists, mirror its status.
	if run.Status.WorkflowRef != nil {
		return r.mirrorWorkflowStatus(ctx, &run)
	}

	// Build and create Workflow.
	log.Info("Building Workflow for WorkloadRun")

	// Guard: exec is the default framework; spec.framework.exec must be non-nil when
	// no other framework is configured, or buildJobTemplate will nil-dereference.
	if run.Spec.Framework.Torch == nil && run.Spec.Framework.MPI == nil && run.Spec.Framework.Exec == nil {
		message := fmt.Sprintf("workloadrun %s: exec framework selected but spec.framework.exec is nil", run.Name)
		if err := r.setWorkloadRunConditionAndUpdate(ctx, &run,
			nvcrev1alpha1.WorkloadRunFailed, ReasonBuildFailed, message); err != nil {
			r.warnf(&run, ReasonBuildFailedStatusUpdateFailed,
				"WorkloadRun build failed: %s; recording the WorkloadRun Failed condition also failed: %v",
				message, err)
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	workflowSpec, notes, buildErr := r.buildWorkflowSpecWithWarning(ctx, &run)
	if buildErr != nil {
		// A transient node discovery or ResourceSlice list failure: the next
		// reconcile can still succeed, so requeue rather than fail the run.
		// The Warning says why nothing has happened yet; repeats of the same
		// message collapse into one event series rather than one per retry.
		// The InProgress condition says the same on the object itself, so
		// a run that never starts does not sit with an empty status.
		if _, ok := errors.AsType[*retryableCreateError](buildErr); ok {
			log.Info("Building the Workflow failed for a retryable reason, will retry", "cause", buildErr.Error())
			message := fmt.Sprintf("Building the Workflow failed and will be retried: %v", buildErr)
			r.warnf(&run, ReasonWorkflowBuildRetrying, "%s", message)
			if err := r.setWorkflowBuildRetrying(ctx, &run, message); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: workloadRunRequeueInterval}, nil
		}
		// The spec is immutable, so this cannot succeed on a later reconcile;
		// fail the WorkloadRun rather than retrying forever. Record it the way
		// every other terminal write in this file does: a bare Status().Update
		// drops the condition on a conflict, and the next pass then re-runs the
		// same deterministic build failure and re-emits the Warning below.
		reason := ReasonBuildFailed
		if _, ok := errors.AsType[*fabricValidationError](buildErr); ok {
			reason = ReasonFabricValidationFailed
		}
		message := fmt.Sprintf("workloadrun %s: %v", run.Name, buildErr)
		if err := r.setWorkloadRunConditionAndUpdate(ctx, &run,
			nvcrev1alpha1.WorkloadRunFailed, reason, message); err != nil {
			r.warnf(&run, ReasonBuildFailedStatusUpdateFailed,
				"WorkloadRun build failed: %s; recording the WorkloadRun Failed condition also failed: %v",
				message, err)
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	workflow := &nvcrev1alpha1.Workflow{
		Name:      run.Name,
		Namespace: run.Namespace,
		Labels: map[string]string{
			"app.kubernetes.io/managed-by":  managedByValue,
			"nvcre.nvidia.com/workload-run": run.Name,
		},
		Spec: *workflowSpec,
	}

	if err := controllerutil.SetControllerReference(&run, workflow, r.Scheme); err != nil {
		return ctrl.Result{}, fmt.Errorf("setting owner reference: %w", err)
	}

	if err := r.Create(ctx, workflow); err == nil {
		// Only the reconcile whose Create succeeded warns, so a retry that
		// adopts the Workflow it already created does not repeat it
		// (ADR-094).
		if notes.archFallbackMessage != "" {
			r.warnf(&run, ReasonGPUArchitectureDefaults, "%s", notes.archFallbackMessage)
		}
		if notes.capacityExclusionMessage != "" {
			r.warnf(&run, "InsufficientGPUCapacity", "%s", notes.capacityExclusionMessage)
		}
		if notes.fabric.Notice != "" {
			r.normalf(&run, ReasonFabricDetection, "%s", notes.fabric.Notice)
		}
	} else {
		if !apierrors.IsAlreadyExists(err) {
			// One event per failed Create attempt. This path is only reached
			// while status.workflowRef is unset.
			r.warnf(&run, ReasonWorkflowCreationError,
				"Failed to create Workflow %s: %v", workflow.Name, err)
			return ctrl.Result{}, fmt.Errorf("creating Workflow: %w", err)
		}
		// The name is taken, which does not say who took it. Creating the
		// Workflow and recording workflowRef are two separate writes, so a
		// Workflow this very run created can outlive a failed status write and
		// leave the ref unset. Requeueing without deciding would then re-enter
		// this branch forever and strand the run with an empty status (#383).
		//
		// Read uncached: the holder may have been created moments ago, and the
		// cache is exactly what is behind in the case this guards.
		existing := &nvcrev1alpha1.Workflow{}
		if err := r.workflowReader().Get(ctx, client.ObjectKeyFromObject(workflow), existing); err != nil {
			return ctrl.Result{}, fmt.Errorf("getting existing Workflow %s: %w", workflow.Name, err)
		}
		switch {
		case !metav1.IsControlledBy(existing, &run) && !existing.DeletionTimestamp.IsZero():
			// Foreign, but on its way out: the name is released shortly, so
			// this is a retry rather than a terminal collision. Same split the
			// Certification and Workflow tiers make.
			log.Info("Foreign Workflow holding the name is terminating; waiting",
				"workflow", workflow.Name)
			return ctrl.Result{RequeueAfter: workloadRunRequeueInterval}, nil
		case ownedByPredecessor(existing, &run):
			// The child of an earlier WorkloadRun of this name, left behind by a
			// delete and recreate. Background propagation is the default, so the
			// garbage collector has not stamped a DeletionTimestamp on it yet and
			// the branch above does not catch it. Its owner is gone by definition
			// (this run holds the name now), so the collector will remove it and
			// release the name. Failing here would make every recreate terminal,
			// and the terminal short-circuit at the top of Reconcile would keep
			// it failed long after the holder was collected.
			log.Info("Workflow left by a deleted WorkloadRun of this name still holds it; waiting",
				"workflow", workflow.Name)
			return ctrl.Result{RequeueAfter: workloadRunRequeueInterval}, nil
		case !metav1.IsControlledBy(existing, &run):
			// A live Workflow owned by something unrelated. Adopting it would
			// bind this run to a Workflow it does not own and mirror a stranger's
			// result, so this is terminal. Say so: requeueing in silence would
			// leave the run with an empty status and no events forever, which is
			// the #383 symptom this fix exists to remove.
			message := fmt.Sprintf(
				"Workflow %q already exists in namespace %q and is not controlled by WorkloadRun %q; refusing to adopt it",
				workflow.Name, run.Namespace, run.Name)
			// The Warning event comes from the Failed transition itself; a
			// warnf here would duplicate it.
			if err := r.setWorkloadRunConditionAndUpdate(ctx, &run,
				nvcrev1alpha1.WorkloadRunFailed, ReasonWorkflowNameCollision, message); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		case !existing.DeletionTimestamp.IsZero():
			// Ours, but on its way out and still holding workflowFinalizer.
			// Recording the ref now would mirror its deletion straight into a
			// terminal Failed/WorkflowDeleted, which is #352. The name is
			// released shortly, so wait for it.
			log.Info("Own Workflow is terminating; waiting for the name", "workflow", workflow.Name)
			return ctrl.Result{RequeueAfter: workloadRunRequeueInterval}, nil
		}
		// Ours and live: a previous reconcile created it and failed to record
		// the ref. Fall through and record it now.
		log.Info("Adopting Workflow this WorkloadRun already created", "workflow", workflow.Name)
	}

	// Record the ref inside the status-write callback, not before it: a
	// conflict refetches the run in place, which would discard an assignment
	// made out here and leave the ref unset again.
	setRef := func(o *nvcrev1alpha1.WorkloadRun) bool {
		o.Status.WorkflowRef = &nvcrev1alpha1.WorkflowReference{
			Name:      workflow.Name,
			Namespace: workflow.Namespace,
		}
		if notes.fabric.Surface {
			o.Status.ResolvedFabric = nvcrev1alpha1.Fabric(notes.fabric.Fabric)
		}
		return true
	}
	if err := r.setWorkloadRunConditionAndUpdate(ctx, &run,
		nvcrev1alpha1.WorkloadRunInProgress, ReasonWorkflowCreated,
		fmt.Sprintf("Workflow %s created", workflow.Name), setRef); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("Created Workflow", "workflow", workflow.Name)
	return ctrl.Result{RequeueAfter: workloadRunRequeueInterval}, nil
}

// ownedByPredecessor reports whether existing is the child of an earlier
// WorkloadRun that carried run's name. The controller reference is enough to
// tell that apart from a genuinely foreign holder: a reference naming a
// WorkloadRun called run.Name with a different UID can only point at an object
// that no longer exists, because run is what holds that name now. The garbage
// collector will collect existing, so the caller waits rather than failing.
func ownedByPredecessor(existing *nvcrev1alpha1.Workflow, run *nvcrev1alpha1.WorkloadRun) bool {
	owner := metav1.GetControllerOf(existing)
	if owner == nil {
		return false
	}
	return owner.APIVersion == nvcrev1alpha1.GroupVersion.String() &&
		owner.Kind == workloadRunKind &&
		owner.Name == run.Name &&
		owner.UID != run.UID
}

// mirrorWorkflowStatus copies the Workflow's terminal conditions to the WorkloadRun.
func (r *WorkloadRunReconciler) mirrorWorkflowStatus(ctx context.Context, run *nvcrev1alpha1.WorkloadRun) (ctrl.Result, error) {
	var workflow nvcrev1alpha1.Workflow
	key := client.ObjectKey{Name: run.Status.WorkflowRef.Name, Namespace: run.Namespace}
	if err := r.Get(ctx, key, &workflow); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		// A cache miss is not proof of deletion: the cache can observe
		// workflowRef before the Workflow it names. Only a live read decides.
		// While the cache lags, the Owns watch reconciles again once the
		// Workflow arrives; the requeue is a safety net.
		if err := r.workflowReader().Get(ctx, key, &workflow); err == nil {
			logf.FromContext(ctx).V(1).Info("Workflow not yet in cache; waiting", "workflow", key.Name)
			return ctrl.Result{RequeueAfter: workloadRunRequeueInterval}, nil
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.setWorkloadRunConditionAndUpdate(ctx, run,
			nvcrev1alpha1.WorkloadRunFailed, ReasonWorkflowDeleted, "Workflow was deleted")
	}

	// Every field mirrored from the Workflow is applied through this callback so
	// that a conflict retry, which refetches the run in place, re-applies it.
	// Mirroring outside the callback would be silently dropped on that refetch.
	mirror := func(o *nvcrev1alpha1.WorkloadRun) bool {
		// Mirror detected platform/GPU from orchestration status.
		if workflow.Status.Orchestration != nil {
			o.Status.DetectedPlatform = workflow.Status.Orchestration.DetectedPlatform
			o.Status.DetectedGPUArchitecture = workflow.Status.Orchestration.DetectedGPUArchitecture
		}

		// Mirror the succeeded-nodes and failed-nodes ConfigMap references.
		o.Status.SucceededNodesRef = workflow.Status.SucceededNodesRef
		o.Status.FailedNodesRef = workflow.Status.FailedNodesRef

		// Mirror validation failed (independent condition) BEFORE the terminal
		// mirrors below: the Workflow controller sets ValidationFailed alongside
		// Failed, so mirroring it after the Failed early-return would leave this
		// code unreachable in the only case it exists for (issue #67).
		if condIsTrue(workflow.Status.Conditions, nvcrev1alpha1.WorkflowValidationFailed) {
			msg := condMsg(workflow.Status.Conditions, nvcrev1alpha1.WorkflowValidationFailed)
			meta.SetStatusCondition(&o.Status.Conditions, metav1.Condition{
				Type:    nvcrev1alpha1.WorkloadRunValidationFailed,
				Status:  metav1.ConditionTrue,
				Reason:  ReasonThresholdViolation,
				Message: msg,
			})
		}
		return true
	}

	// Mirror terminal conditions.
	if condIsTrue(workflow.Status.Conditions, nvcrev1alpha1.WorkflowSucceeded) {
		return ctrl.Result{}, r.setWorkloadRunConditionAndUpdate(ctx, run,
			nvcrev1alpha1.WorkloadRunSucceeded, ReasonWorkflowSucceeded, "Workflow completed successfully",
			mirror)
	}
	if condIsTrue(workflow.Status.Conditions, nvcrev1alpha1.WorkflowFailed) {
		msg := condMsg(workflow.Status.Conditions, nvcrev1alpha1.WorkflowFailed)
		// A threshold miss gets a distinguishing reason so consumers can tell
		// "the run worked but missed its numbers" apart from "the run broke".
		// Keyed off the Workflow's Failed reason, not the ValidationFailed
		// condition, so a mixed hardware+validation failure keeps the generic
		// reason (hardware takes precedence) while ValidationFailed above
		// still carries the quality signal.
		reason := ReasonWorkflowFailed
		if condReason(workflow.Status.Conditions, nvcrev1alpha1.WorkflowFailed) == ReasonJobValidationFailed {
			reason = ReasonWorkflowValidationFailed
		}
		return ctrl.Result{}, r.setWorkloadRunConditionAndUpdate(ctx, run,
			nvcrev1alpha1.WorkloadRunFailed, reason, msg, mirror)
	}

	if err := updateStatusWithRetry(ctx, r.Client, run, mirror); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: workloadRunRequeueInterval}, nil
}

// setWorkloadRunCondition sets a condition with mutual exclusivity for execution conditions.
func (r *WorkloadRunReconciler) setWorkloadRunCondition(run *nvcrev1alpha1.WorkloadRun, condType, reason, message string) {
	executionTypes := []string{
		nvcrev1alpha1.WorkloadRunInProgress,
		nvcrev1alpha1.WorkloadRunSucceeded,
		nvcrev1alpha1.WorkloadRunFailed,
	}
	for _, t := range executionTypes {
		status := metav1.ConditionFalse
		r2, msg := "Superseded", ""
		if t == condType {
			status = metav1.ConditionTrue
			r2 = reason
			msg = message
		}
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:    t,
			Status:  status,
			Reason:  r2,
			Message: msg,
		})
	}
}

// setWorkloadRunConditionAndUpdate sets condType exclusively and persists the
// status, retrying on conflict.
//
// extra carries any other status mutation that belongs in the same write. It
// must be passed here rather than applied by the caller beforehand: a conflict
// refetches the run in place, so anything mutated outside this callback is
// silently discarded on the retry. That is how a lost write used to strand a
// run with no workflowRef and no conditions at all (#383).
// setWorkflowBuildRetrying records InProgress with ReasonWorkflowBuildRetrying
// while the Workflow build waits on a retryable failure. It writes only when
// the condition changes, so a run retrying on the same error does not write
// its status on every requeue. It emits no transition event: the
// WorkflowBuildRetrying Warning beside it already reports the same thing.
func (r *WorkloadRunReconciler) setWorkflowBuildRetrying(
	ctx context.Context, run *nvcrev1alpha1.WorkloadRun, message string,
) error {
	return updateStatusWithRetry(ctx, r.Client, run, func(o *nvcrev1alpha1.WorkloadRun) bool {
		if c := meta.FindStatusCondition(o.Status.Conditions, nvcrev1alpha1.WorkloadRunInProgress); c != nil &&
			c.Status == metav1.ConditionTrue && c.Reason == ReasonWorkflowBuildRetrying && c.Message == message {
			return false
		}
		r.setWorkloadRunCondition(o, nvcrev1alpha1.WorkloadRunInProgress, ReasonWorkflowBuildRetrying, message)
		return true
	})
}

func (r *WorkloadRunReconciler) setWorkloadRunConditionAndUpdate(
	ctx context.Context,
	run *nvcrev1alpha1.WorkloadRun,
	condType, reason, message string,
	extra ...func(*nvcrev1alpha1.WorkloadRun) bool,
) error {
	executionTypes := []string{
		nvcrev1alpha1.WorkloadRunInProgress,
		nvcrev1alpha1.WorkloadRunSucceeded,
		nvcrev1alpha1.WorkloadRunFailed,
	}
	var previousTrueType, newTrueType string
	if err := updateStatusWithRetry(ctx, r.Client, run, func(o *nvcrev1alpha1.WorkloadRun) bool {
		for _, f := range extra {
			if f != nil {
				f(o)
			}
		}
		before := append([]metav1.Condition(nil), o.Status.Conditions...)
		r.setWorkloadRunCondition(o, condType, reason, message)
		previousTrueType = trueConditionType(before, executionTypes)
		// A run still retrying its Workflow build had not started, so its
		// first real InProgress gets the transition event all the same.
		if c := meta.FindStatusCondition(before, previousTrueType); c != nil && c.Reason == ReasonWorkflowBuildRetrying {
			previousTrueType = ""
		}
		newTrueType = trueConditionType(o.Status.Conditions, executionTypes)
		return true
	}); err != nil {
		return err
	}
	if previousTrueType != newTrueType && newTrueType != "" {
		condition := meta.FindStatusCondition(run.Status.Conditions, newTrueType)
		if condition != nil {
			r.eventf(run, transitionEventType(newTrueType, nvcrev1alpha1.WorkloadRunFailed),
				condition.Reason, "%s", condition.Message)
		}
	}
	return nil
}

// NodesPerJobForScale returns how many nodes a single Job should span.
// intra-node means each node is tested on its own, so one node per Job however
// many the run targets; the Workflow then makes one group per node. Anything
// else keeps the requested count.
//
// It lives here so the reconcile path and the "workloadrun render" preview in
// pkg/workloadrun (which imports this package) apply the same rule — issue #85
// was the controller not applying it at all.
func NodesPerJobForScale(orch *nvcrev1alpha1.WorkloadOrchestration, numNodes int32) int32 {
	if orch != nil && orch.TestScale == nvcrev1alpha1.TestScaleIntraNode {
		return 1
	}
	return numNodes
}

// buildWorkflowSpec translates a WorkloadRunSpec into a WorkflowSpec.
//
// It returns an error when the workload-object labels cannot be composed, for
// example when workloadMetadata names the gang scheduler's queue key with a
// different queue than gangScheduler configures.
func (r *WorkloadRunReconciler) buildWorkflowSpec(ctx context.Context, run *nvcrev1alpha1.WorkloadRun) (*nvcrev1alpha1.WorkflowSpec, error) {
	ws, _, err := r.buildWorkflowSpecWithWarning(ctx, run)
	return ws, err
}

// resolveWRFabric resolves the fabric the way a Certification resolves it
// (ADR-110): an explicit spec.fabric is validated against the discovered
// nodes and fails the run if they cannot carry it; otherwise AWS GB300 is
// detected and every other target takes its platform default. A transient
// ResourceSlice list failure comes back as a *retryableCreateError.
func (r *WorkloadRunReconciler) resolveWRFabric(
	ctx context.Context, spec *nvcrev1alpha1.WorkloadRunSpec, platformName, gpuArch string, nodes []corev1.Node,
) (FabricResolution, error) {
	fabric, err := resolveFabric(ctx, r.workflowReader(), spec.Fabric, platformName, gpuArch, nodes)
	if err == nil {
		return fabric, nil
	}
	if _, ok := errors.AsType[*fabricValidationError](err); ok {
		return fabric, err
	}
	return fabric, &retryableCreateError{err: fmt.Errorf("fabric detection: %w", err)}
}

// settleUserFabricOverrides returns the user's spec.overrides with every
// when.fabric matcher settled against the resolved fabric, once it is known
// from spec.fabric or from discovered nodes. The Workflow controller
// re-applies them with its own context, which has no spec.fabric; with
// neither known, the matchers are left for it to resolve against the nodes it
// discovers. The platform overrides carry no matcher: their template already
// chose the fabric's blocks.
func settleUserFabricOverrides(
	spec *nvcrev1alpha1.WorkloadRunSpec, nodesFound bool, fabric FabricResolution,
) []nvcrev1alpha1.OverrideSpec {
	if spec.Fabric == "" && !nodesFound {
		return spec.Overrides
	}
	return resolveFabricOverrides(spec.Overrides, fabric.Fabric)
}

// wrBuildNotes is what buildWorkflowSpecWithWarning resolves besides the spec
// that Reconcile reports once the Workflow is created.
type wrBuildNotes struct {
	// archFallbackMessage is the GPUArchitectureDefaults message, or "".
	archFallbackMessage string
	// capacityExclusionMessage is the InsufficientGPUCapacity warning when a
	// custom gpuResourceName run excludes under-capacity nodes before creating
	// the Workflow, or "".
	capacityExclusionMessage string
	// fabric is the resolved fabric (ADR-110).
	fabric FabricResolution
}

// buildWorkflowSpecWithWarning is buildWorkflowSpec plus the
// GPUArchitectureDefaults message to emit once the Workflow is created, or ""
// when the detected architecture is listed in gpu-defaults.yaml (ADR-094).
// Reconcile emits it only after a successful Create so a retry does not
// repeat it; the tests that only need the spec call buildWorkflowSpec.
func (r *WorkloadRunReconciler) buildWorkflowSpecWithWarning(
	ctx context.Context, run *nvcrev1alpha1.WorkloadRun,
) (*nvcrev1alpha1.WorkflowSpec, wrBuildNotes, error) {
	spec := &run.Spec

	if err := ValidateWRPlacement(spec.Orchestration); err != nil {
		return nil, wrBuildNotes{}, err
	}

	// Best-effort node discovery for GPU + platform defaults. The Workflow
	// controller does its own authoritative discovery and will fail if no
	// nodes match.
	gpusPerNode := catalog.GPUDefaults("", "").GpusPerNode
	mlnxPerNode := int32(0)
	enableMNNVL := false
	detectedPlatform := ""
	gpuArch := ""
	archFallbackMessage := ""
	// Cordoned nodes are discarded here: this call only detects GPU and platform
	// defaults, and a WorkloadRun has no coverage verdict to qualify. A failed
	// discovery is retried rather than read as "no nodes": the defaults, and
	// the fabric the platform override template commits to (ADR-110), would
	// otherwise be decided without the nodes, and an explicit spec.fabric
	// would go unvalidated. A target that matches no node is not an error; the
	// Workflow then fails on its own discovery.
	nodes, _, _, err := discoverTargetNodes(ctx, r.Client, r.APIReader, spec.Target)
	if err != nil {
		return nil, wrBuildNotes{}, &retryableCreateError{err: fmt.Errorf("discovering target nodes: %w", err)}
	}
	if len(nodes) > 0 {
		gpuArch = DetectGPUArchitecture(nodes)
		detectedPlatform = DetectPlatform(nodes)
		nd := catalog.GPUDefaults(gpuArch, detectedPlatform)
		gpusPerNode = nd.GpusPerNode
		mlnxPerNode = nd.MlnxPerNode
		enableMNNVL = DefaultEnableMNNVL(gpuArch)
	}

	if spec.GpusPerNode != nil {
		gpusPerNode = *spec.GpusPerNode
	}
	if spec.MlnxPerNode != nil {
		mlnxPerNode = *spec.MlnxPerNode
	}
	// An architecture missing from gpu-defaults.yaml had no node shape and
	// fell back to the Go-side default unless the spec set the counts;
	// Reconcile says so on the WorkloadRun, with the resolved counts, once the
	// Workflow is created instead of running silently at the wrong rank count
	// (ADR-094). With no nodes gpuArch is "" and the message stays empty.
	archFallbackMessage = gpuArchFallbackMessage(gpuArch, gpusPerNode, mlnxPerNode, gpuArchFieldHintWorkloadRun)
	// The NIC resource name has no architecture default: it depends on the
	// RDMA device plugin the site runs. The field always wins; when it is
	// unset on the on-prem GB200/GB300 or x86 HGX B200/B300 target the
	// overrides match, detection
	// fills the gap from node allocatable, but only when exactly one
	// candidate (rdma/* or nvidia.com/mlnxnics) is allocatable at the
	// resolved mlnxPerNode count — the amount the templates will request per
	// container — on every discovered target node. Zero or multiple
	// candidates means nothing is injected and a Normal event says why;
	// detection never guesses (ADR-075).
	// An explicit networkAttachments list owns the NIC wiring (issue #400),
	// so detection is skipped rather than adding a second NIC request.
	nicResourceName := ""
	if len(spec.NetworkAttachments) == 0 {
		nicDetected := resolveNICResourceName(
			spec.NicResourceName, detectedPlatform, gpuArch, nodes, mlnxPerNode)
		nicResourceName = nicDetected.Name
		if nicDetected.Ran && nicResourceName == "" {
			r.normalf(run, ReasonNICResourceDetection, "%s", nicDetectionMessage(nicDetected))
		}
	}
	if spec.EnableMNNVL != nil {
		enableMNNVL = *spec.EnableMNNVL
	}

	gpuResourceName, gpuRes, effectiveGPUs, procPerNode := resolveWRGPUResource(spec, gpusPerNode)

	// Workflow-tier capacity exclusion only inspects nvidia.com/gpu because
	// WorkflowSpec has no gpuResourceName field. For custom GPU resources,
	// filter under-capacity nodes here so default Pinned placement never pins
	// a job onto a host that cannot satisfy the request (ADR-112).
	capacityExcluded, capacityExclusionMessage, err := checkCustomGPUCapacity(nodes, gpuRes, effectiveGPUs)
	if err != nil {
		return nil, wrBuildNotes{}, err
	}

	fabric, err := r.resolveWRFabric(ctx, spec, detectedPlatform, gpuArch,
		fabricNodesForResource(nodes, effectiveGPUs, gpuRes))
	if err != nil {
		return nil, wrBuildNotes{}, err
	}

	// Determine framework type.
	frameworkType := FrameworkExec
	if spec.Framework.Torch != nil {
		frameworkType = "torch"
	} else if spec.Framework.MPI != nil {
		frameworkType = "mpi"
	}

	// A user volume, mount or init container that reuses a built-in name or
	// path is refused here, before the Workflow exists, with the checks the
	// render path runs.
	if err := platform.ValidateWorkloadVolumes(spec.Volumes, spec.VolumeMounts, frameworkType, spec.Config != nil); err != nil {
		return nil, wrBuildNotes{}, err
	}
	if err := platform.ValidateWorkloadInitContainers(spec.InitContainers); err != nil {
		return nil, wrBuildNotes{}, err
	}

	// Build merged env vars.
	baseEnv := platform.BaseNCCLEnvVars(enableMNNVL)
	mergedEnv := platform.MergeEnvVars(baseEnv, spec.Env)

	// Collect volumes and mounts, injecting config volume if needed.
	volumes := append([]corev1.Volume{}, spec.Volumes...)
	volumeMounts := append([]corev1.VolumeMount{}, spec.VolumeMounts...)
	if spec.Config != nil {
		configMapName := fmt.Sprintf("%s-config", run.Name)
		if spec.Config.ConfigMapRef != nil {
			configMapName = spec.Config.ConfigMapRef.Name
		}
		volumes = append(volumes, corev1.Volume{
			Name: platform.ConfigVolumeName,
			ConfigMap: &corev1.ConfigMapVolumeSource{
				Name:        configMapName,
				DefaultMode: func() *int32 { m := int32(0755); return &m }(),
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      platform.ConfigVolumeName,
			MountPath: platform.ConfigMountPath,
		})
	}

	// Scale-adjusted node count: testScale intra-node sizes each Job to a
	// single node so the Workflow partitions the target into one group per
	// node — the same rule the render path applies.
	nodesPerJob := NodesPerJobForScale(spec.Orchestration, spec.NumNodes)

	// Build runtime dependency.
	rtCfg := platform.RuntimeConfig{
		EntryName:       run.Name,
		Image:           spec.Image,
		NodesPerJob:     nodesPerJob,
		GpusPerNode:     procPerNode,
		GpuResourceName: gpuResourceName,
		Env:             mergedEnv,
		Volumes:         volumes,
		VolumeMounts:    volumeMounts,
		InitContainers:  spec.InitContainers,
		Resources:       spec.Resources,
	}
	if spec.GangScheduler != nil {
		rtCfg.GangSchedulerName = spec.GangScheduler.SchedulerName
		rtCfg.GangSchedulerQueue = spec.GangScheduler.Queue
		rtCfg.GangSchedulerQueueLabelKey = spec.GangScheduler.QueueLabelKey
	}

	var runtimeDep nvcrev1alpha1.DependencySpec
	switch frameworkType {
	case FrameworkTorch:
		runtimeDep = platform.BuildTorchRuntime(rtCfg)
	case FrameworkMPI:
		runtimeDep = platform.BuildMPIRuntime(rtCfg)
	default:
		runtimeDep = platform.BuildExecRuntime(rtCfg)
	}

	// Build dependencies list.
	deps := []nvcrev1alpha1.DependencySpec{runtimeDep}

	// ConfigMap dependency (if inline config provided).
	if spec.Config != nil && len(spec.Config.Inline) > 0 {
		deps = append(deps, buildWRConfigMapDep(run.Name, spec.Config.Inline))
	}

	// PVC dependency (if checkpoint enabled).
	if spec.Checkpoint != nil {
		deps = append(deps, buildWRPVCDep(run.Name, spec.Checkpoint))
	}

	// Build OrchestrationSpec.
	orch := buildWROrchestration(spec)
	if len(capacityExcluded) > 0 {
		orch.Target = excludeNodesFromTarget(orch.Target, capacityExcluded)
	}

	// Build platform overrides.
	overrideCfg := platform.OverrideConfig{
		EntryName:         run.Name,
		NodesPerJob:       nodesPerJob,
		GpusPerNode:       procPerNode,
		GpuRequestPerNode: effectiveGPUs,
		GpuResourceName:   gpuResourceName,
		MlnxPerNode:       mlnxPerNode,
		NicResourceName:   nicResourceName,
		Fabric:            fabric.Surfaced(),
		EFAPerNode:        fabric.EFAPerNode,
		EnableMNNVL:       enableMNNVL,
		FrameworkType:     frameworkType,
		UserEnv:           spec.Env,
	}
	wrOverrides := platform.BuildOverrides(overrideCfg)

	// networkAttachments, once the platform overrides exist. The runtime gets
	// the annotation and one device per entry, and every platform override
	// patch that requests one of the same resources is raised by the same
	// count. The Workflow controller applies these overrides later and an
	// override replaces a scalar, so writing the sum into the runtime alone
	// would let Azure's nvidia.com/mlnxnics: 8 replace 8 plus one entry. With
	// both written, the request is 9 whether or not the override matches,
	// as on the Certification path, where the list is step 4 of
	// ApplyResolvedWorkflowTransforms after overrides resolve. The user's own
	// spec.overrides are appended below untouched and are still the last word
	// on the rendered objects, as for every other WorkloadRun field.
	if err := platform.ApplyNetworkAttachmentsToDependencies(deps, spec.NetworkAttachments); err != nil {
		return nil, wrBuildNotes{}, err
	}
	if err := platform.ApplyNetworkAttachmentsToOverrides(wrOverrides, spec.NetworkAttachments); err != nil {
		return nil, wrBuildNotes{}, err
	}

	octx := OverrideContext{
		Platform:        detectedPlatform,
		GPUArchitecture: gpuArch,
		Fabric:          fabric.Fabric,
	}

	// Pre-template overrides: modify the WorkloadRun spec before the job
	// template is built so that changes are baked in at construction time.
	applyWRPreTemplateOverrides(spec, wrOverrides, octx)

	// Build JobTemplate.
	jobTemplate := r.buildJobTemplate(run, frameworkType, procPerNode, mergedEnv)

	// Post-template overrides: modify the built job template before the
	// Workflow CR is created so changes are stored in well-known fields
	// rather than relying on the CRD schema to preserve override subfields.
	applyWRPostTemplateOverrides(jobTemplate, wrOverrides, octx)

	// Extract the base OverrideSpec slice for the WorkflowSpec and append
	// user's custom overrides.
	overrides := make([]nvcrev1alpha1.OverrideSpec, 0, len(wrOverrides)+len(spec.Overrides))
	for _, o := range wrOverrides {
		overrides = append(overrides, o.OverrideSpec)
	}
	overrides = append(overrides, settleUserFabricOverrides(spec, len(nodes) > 0, fabric)...)

	workflowSpec := &nvcrev1alpha1.WorkflowSpec{
		JobTemplate:   *jobTemplate,
		Orchestration: *orch,
		Dependencies:  deps,
		Overrides:     overrides,
	}

	// Build validation spec.
	if len(spec.Thresholds) > 0 {
		workflowSpec.Validation = &nvcrev1alpha1.ValidationSpec{
			Performance: &nvcrev1alpha1.PerformanceValidationSpec{
				Enabled: true,
				Thresholds: &nvcrev1alpha1.ThresholdSpec{
					Thresholds: spec.Thresholds,
				},
			},
		}
	}

	if err := platform.ApplyWorkloadRunScheduling(
		workflowSpec, spec.GangScheduler, spec.WorkloadMetadata); err != nil {
		return nil, wrBuildNotes{}, err
	}

	return workflowSpec, wrBuildNotes{
		archFallbackMessage:      archFallbackMessage,
		capacityExclusionMessage: capacityExclusionMessage,
		fabric:                   fabric,
	}, nil
}

// buildJobTemplate constructs the JobTemplateSpec for the workload.
// env is the merged env buildWorkflowSpec puts on the runtime containers. The
// MPI launcher forwards the same env with -x, so the ranks (which see only
// what mpirun forwards) never disagree with the worker env.
func (r *WorkloadRunReconciler) buildJobTemplate(run *nvcrev1alpha1.WorkloadRun, frameworkType string, gpusPerNode int32, env []corev1.EnvVar) *nvcrev1alpha1.JobTemplateSpec {
	spec := &run.Spec

	// Build trainer spec based on framework.
	var command []string
	var args []string

	switch frameworkType {
	case FrameworkTorch:
		torch := spec.Framework.Torch
		if torch.Module != "" {
			command = []string{"torchrun"}
			args = append([]string{"-m", torch.Module}, torch.Args...)
		} else {
			command = []string{"torchrun"}
			args = append([]string{torch.Script}, torch.Args...)
		}
	case FrameworkMPI:
		mpi := spec.Framework.MPI
		command = []string{"timeout", "3600", mpi.MpirunPath}
		args = slices.Concat(
			[]string{
				"-N", fmt.Sprintf("%d", gpusPerNode),
				"--allow-run-as-root",
				"--mca", "plm_rsh_args",
				"-o StrictHostKeyChecking=no -o ConnectionAttempts=10",
			},
			platform.MPIEnvArgs(env, mpi.MpiArgs),
			mpi.MpiArgs,
			[]string{mpi.Binary},
			mpi.Args,
		)
	default: // exec
		exec := spec.Framework.Exec
		command = exec.Command
		args = exec.Args
	}

	// Build the TrainJobSpec. NumNodes is scale-adjusted: the Workflow
	// controller partitions the target by the trainer's node count, so
	// testScale intra-node must land here as 1 for one group per node.
	numNodes := NodesPerJobForScale(spec.Orchestration, spec.NumNodes)
	trainJobSpec := &trainerv1alpha1.TrainJobSpec{
		RuntimeRef: trainerv1alpha1.RuntimeRef{
			Name: fmt.Sprintf("%s-runtime", run.Name),
			Kind: func() *string { s := "TrainingRuntime"; return &s }(),
		},
		Trainer: &trainerv1alpha1.Trainer{
			Image:          &spec.Image,
			Command:        command,
			Args:           args,
			NumNodes:       &numNodes,
			NumProcPerNode: &gpusPerNode,
		},
	}

	// MPI runs have a launcher replicated job that must be pinned and
	// tolerated like the workers (issue #175 UAT: an unregistered launcher
	// gets no node affinity from the Workflow controller and schedules on
	// arbitrary nodes). Pull secrets are applied to every registered job,
	// so the launcher has to be registered before SetImagePullSecrets runs.
	if frameworkType == FrameworkMPI {
		workload.EnsureLauncherTarget(trainJobSpec)
	}

	workload.SetImagePullSecrets(trainJobSpec, spec.ImagePullSecrets)

	jobSpec := nvcrev1alpha1.JobSpec{
		Workload: nvcrev1alpha1.WorkloadSpec{
			TrainJob: trainJobSpec,
		},
		NodeHealthMonitor: &nvcrev1alpha1.NodeHealthMonitor{
			CEL: &nvcrev1alpha1.CELNodeHealthCheck{
				Expression: "node.spec.unschedulable == true",
			},
		},
	}

	if spec.GoodputMeasurement != nil {
		jobSpec.GoodputMeasurement = spec.GoodputMeasurement
	}
	if spec.BandwidthMeasurement != nil {
		jobSpec.BandwidthMeasurement = spec.BandwidthMeasurement
	}

	if spec.Checkpoint != nil {
		pvcName := fmt.Sprintf("%s-checkpoint-pvc", run.Name)
		maxRestarts := int32(0)
		if spec.Checkpoint.MaxRestarts != nil {
			maxRestarts = *spec.Checkpoint.MaxRestarts
		}
		jobSpec.Checkpoint = &nvcrev1alpha1.CheckpointConfig{
			PVCName:     pvcName,
			MaxRestarts: &maxRestarts,
		}
	}

	return &nvcrev1alpha1.JobTemplateSpec{
		Spec: jobSpec,
	}
}

// buildWRConfigMapDep creates a ConfigMap dependency from inline config data.
func buildWRConfigMapDep(name string, data map[string]string) nvcrev1alpha1.DependencySpec {
	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       kindConfigMap,
		"metadata": map[string]any{
			"name":   fmt.Sprintf("%s-config", name),
			"labels": map[string]any{"app": name},
		},
		"data": data,
	}
	raw, _ := json.Marshal(cm)
	return nvcrev1alpha1.DependencySpec{Raw: raw}
}

// buildWRPVCDep creates a PVC dependency for checkpoint storage.
func buildWRPVCDep(name string, checkpoint *nvcrev1alpha1.WorkloadRunCheckpoint) nvcrev1alpha1.DependencySpec {
	pvc := map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata": map[string]any{
			"name":   fmt.Sprintf("%s-checkpoint-pvc", name),
			"labels": map[string]any{"app": name},
		},
		"spec": map[string]any{
			"accessModes": []string{"ReadWriteMany"},
			"resources":   map[string]any{"requests": map[string]any{"storage": checkpoint.StorageSize}},
		},
	}
	if checkpoint.StorageClassName != nil {
		pvc["spec"].(map[string]any)["storageClassName"] = *checkpoint.StorageClassName
	}
	raw, _ := json.Marshal(pvc)
	return nvcrev1alpha1.DependencySpec{Raw: raw}
}

// resolveWRTimeout turns a user-supplied timeoutPerJob into a duration, falling
// back to the WorkloadRun default. An unparseable value falls back too rather
// than leaving the Job unbounded, which is what used to happen silently.
func resolveWRTimeout(v string) *metav1.Duration {
	if v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return &metav1.Duration{Duration: d}
		}
	}
	d, err := time.ParseDuration(catalog.DefaultWorkloadRunTimeoutPerJob)
	if err != nil {
		return nil
	}
	return &metav1.Duration{Duration: d}
}

// buildWROrchestration constructs the OrchestrationSpec from WorkloadRunSpec.
func buildWROrchestration(spec *nvcrev1alpha1.WorkloadRunSpec) *nvcrev1alpha1.OrchestrationSpec {
	orch := &nvcrev1alpha1.OrchestrationSpec{
		Target:     spec.Target,
		Iterations: 1,
	}
	if spec.Orchestration != nil {
		if spec.Orchestration.RepeatCount != nil {
			orch.Iterations = int(*spec.Orchestration.RepeatCount)
		}
		// Only readable inside this branch: the whole orchestration block is
		// optional, and a WorkloadRun without one stays Pinned, which is the
		// behavior every existing run already has.
		orch.Placement = spec.Orchestration.Placement
		switch spec.Orchestration.TestScale {
		case nvcrev1alpha1.TestScaleIntraNode:
			// Handled by NodesPerJobForScale in buildWorkflowSpec and
			// buildJobTemplate: one node per Job, so the Workflow makes one
			// group per node. Nothing to set on the orchestration itself.
		case "intra-rack":
			// TopologyKey is set by platform override (workloadrun.yaml)
			// to the platform's physical rack label.
			orch.Topology = &nvcrev1alpha1.TopologySpec{
				StrictDomain: true,
			}
		}
		exec := nvcrev1alpha1.ExecutionSpec{}
		if spec.Orchestration.MaxConcurrent != nil {
			exec.MaxConcurrent = int(*spec.Orchestration.MaxConcurrent)
		}
		exec.TimeoutPerJob = resolveWRTimeout(spec.Orchestration.TimeoutPerJob)
		orch.Execution = exec
	}
	// A WorkloadRun with no orchestration block at all still needs a bound;
	// otherwise isJobTimedOut can never fire and the Job runs until someone
	// notices.
	if orch.Execution.TimeoutPerJob == nil {
		orch.Execution.TimeoutPerJob = resolveWRTimeout("")
	}
	return orch
}

// resolveWRGPUResource resolves the GPU extended resource name, the effective
// per-node GPU request (honouring explicit spec.resources entries), and the
// per-node rank count for job templates and runtime mlPolicy.
func resolveWRGPUResource(
	spec *nvcrev1alpha1.WorkloadRunSpec, gpusPerNode int32,
) (string, corev1.ResourceName, int32, int32) {
	gpuResourceName := ""
	if spec.GpuResourceName != nil {
		gpuResourceName = *spec.GpuResourceName
	}
	gpuRes := platform.ResolveGPUResourceName(gpuResourceName)
	effectiveGPUs := platform.EffectiveGPURequest(spec.Resources, gpusPerNode, gpuRes)
	procPerNode := effectiveGPUs
	if procPerNode <= 0 {
		procPerNode = gpusPerNode
	}
	return gpuResourceName, gpuRes, effectiveGPUs, procPerNode
}

// checkCustomGPUCapacity filters out under-capacity nodes for a custom
// gpuResourceName before the Workflow is created (ADR-112). It is a no-op for
// the default nvidia.com/gpu resource, which the Workflow controller already
// checks.
func checkCustomGPUCapacity(
	nodes []corev1.Node, gpuRes corev1.ResourceName, effectiveGPUs int32,
) ([]gpuCapacityExclusion, string, error) {
	if gpuRes == platform.DefaultGPUResourceName || len(nodes) == 0 || effectiveGPUs <= 0 {
		return nil, "", nil
	}
	_, archNodes := detectGPUArchConsistent(nodes)
	capableNodes, excluded := filterNodesByResourceCapacity(archNodes, gpuRes, effectiveGPUs)
	if len(excluded) == 0 {
		return nil, "", nil
	}
	if len(capableNodes) == 0 {
		return nil, "", fmt.Errorf(
			"no node can supply the %d %s the workload requests per node; best available is %d",
			effectiveGPUs, gpuRes, maxAllocatableGPUs(excluded))
	}
	msg := fmt.Sprintf(
		"Excluded %d node(s) with fewer than %d allocatable %s: %s",
		len(excluded), effectiveGPUs, gpuRes, gpuShortfallDetail(excluded))
	return excluded, msg, nil
}

// excludeNodesFromTarget returns a copy of target that excludes every node in
// excluded via both NodeNames filtering (when set) and a kubernetes.io/hostname
// NotIn matchExpression.
func excludeNodesFromTarget(target *nvcrev1alpha1.TargetSpec, excluded []gpuCapacityExclusion) *nvcrev1alpha1.TargetSpec {
	var out *nvcrev1alpha1.TargetSpec
	if target != nil {
		out = target.DeepCopy()
	} else {
		out = &nvcrev1alpha1.TargetSpec{}
	}
	excludedSet := make(map[string]struct{}, len(excluded))
	excludedNames := make([]string, 0, len(excluded))
	for _, e := range excluded {
		excludedSet[e.Node] = struct{}{}
		excludedNames = append(excludedNames, e.Node)
	}
	if len(out.NodeNames) > 0 {
		kept := make([]string, 0, len(out.NodeNames))
		for _, n := range out.NodeNames {
			if _, drop := excludedSet[n]; !drop {
				kept = append(kept, n)
			}
		}
		out.NodeNames = kept
	}
	out.MatchExpressions = append(out.MatchExpressions, corev1.NodeSelectorRequirement{
		Key:      corev1.LabelHostname,
		Operator: corev1.NodeSelectorOpNotIn,
		Values:   excludedNames,
	})
	return out
}

// condIsTrue checks if a condition type is True.
func condIsTrue(conditions []metav1.Condition, condType string) bool {
	c := meta.FindStatusCondition(conditions, condType)
	return c != nil && c.Status == metav1.ConditionTrue
}

// condMsg returns the message for a condition type.
func condMsg(conditions []metav1.Condition, condType string) string {
	c := meta.FindStatusCondition(conditions, condType)
	if c != nil {
		return c.Message
	}
	return ""
}

// condReason returns the reason for a condition type.
func condReason(conditions []metav1.Condition, condType string) string {
	c := meta.FindStatusCondition(conditions, condType)
	if c != nil {
		return c.Reason
	}
	return ""
}

// eventf emits an event if the Recorder is configured.
func (r *WorkloadRunReconciler) eventf(obj kruntime.Object, eventType, reason, messageFmt string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(obj, nil, eventType, reason, reason, "%s", formatEventNote(messageFmt, args...))
	}
}

// warnf emits a Warning event if the Recorder is configured.
//
// Safe to call when Recorder is nil (e.g. in unit tests, or any embedding that
// constructs WorkloadRunReconciler directly).
func (r *WorkloadRunReconciler) warnf(obj kruntime.Object, reason, messageFmt string, args ...any) {
	r.eventf(obj, corev1.EventTypeWarning, reason, messageFmt, args...)
}

// normalf emits a Normal event if the Recorder is configured. Used for
// advisory outcomes that are not failures, like NIC resource auto-detection
// declining to pick a candidate (ReasonNICResourceDetection).
//
// Safe to call when Recorder is nil, like warnf.
func (r *WorkloadRunReconciler) normalf(obj kruntime.Object, reason, messageFmt string, args ...any) {
	r.eventf(obj, corev1.EventTypeNormal, reason, messageFmt, args...)
}

func (r *WorkloadRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Falling back to the cached client would re-read the same stale cache
	// and reintroduce the false WorkflowDeleted failure (issue #352).
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&nvcrev1alpha1.WorkloadRun{}).
		Owns(&nvcrev1alpha1.Workflow{}).
		WithOptions(controlleropts.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}

// applyWRPreTemplateOverrides applies overrides that must modify the WorkloadRun
// spec before buildJobTemplate is called. Results are baked into the spec fields
// consumed by buildJobTemplate (e.g. MPI.MpiArgs).
func applyWRPreTemplateOverrides(spec *nvcrev1alpha1.WorkloadRunSpec, overrides []platform.WorkloadRunOverride, octx OverrideContext) {
	for _, o := range overrides {
		matches, err := matchesWhen(o.When, octx)
		if err != nil || !matches {
			continue
		}
		if len(o.MPIArgs) > 0 && spec.Framework.MPI != nil {
			spec.Framework.MPI.MpiArgs = append(o.MPIArgs, spec.Framework.MPI.MpiArgs...)
		}
	}
}

// applyWRPostTemplateOverrides applies overrides that modify the already-built
// JobTemplate. Results are stored in well-known trainer fields so they are
// preserved in the Workflow CR without requiring new CRD schema fields.
func applyWRPostTemplateOverrides(jt *nvcrev1alpha1.JobTemplateSpec, overrides []platform.WorkloadRunOverride, octx OverrideContext) {
	var preCommands []string
	for _, o := range overrides {
		matches, err := matchesWhen(o.When, octx)
		if err != nil || !matches {
			continue
		}
		preCommands = append(preCommands, o.PreCommand...)
	}
	applyPreCommands(jt, preCommands)
}
