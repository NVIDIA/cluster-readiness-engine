// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controlleropts "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	trainerv1alpha1 "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/naming"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/nodemonitor"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/nodemonitor/cel"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/noderesults"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/podlogs"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/podread"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/threshold"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/workload"
)

const (
	// kindJob is the Kind value for Job object references.
	kindJob = "Job"

	// kindConfigMap is the Kind value for ConfigMap object references.
	kindConfigMap = "ConfigMap"

	// jobFinalizer is the finalizer added to Job resources to ensure cleanup
	jobFinalizer = "nvcre.nvidia.com/finalizer"

	// labelJobKey is the label key set on workload objects and pods to record
	// the owning Job's name.
	labelJobKey = "nvcre.nvidia.com/job"

	// workloadRequeueInterval is the safety-net requeue interval for workload status polling.
	// Primary status updates are event-driven via Owns(), but this ensures eventual consistency.
	workloadRequeueInterval = 15 * time.Second

	// defaultGoodputSampleInterval matches the default in the GoodputMeasurement controller.
	// Used as a stall detection buffer when the GM spec doesn't set sampleInterval.
	defaultGoodputSampleInterval = 60 * time.Second

	// defaultStartupStallTimeout is the time to wait after application start
	// for the first training step before declaring a startup stall.
	defaultStartupStallTimeout = 20 * time.Minute

	// defaultSchedulingStallGrace is how long workload pods may remain
	// unschedulable before the Job surfaces WorkloadSchedulingBlocked
	// (ADR-083). Overridable via spec.schedulingStallGraceSeconds.
	defaultSchedulingStallGrace = 5 * time.Minute

	// DefaultWorkloadCreationDeadline bounds how long a rejected workload
	// create is retried before the Job fails (issue #488). cmd/manager's
	// --workload-creation-deadline overrides it. It is independent
	// of timeoutPerJob, which may be unset, and long enough to cover a
	// TrainingRuntime created moments before the TrainJob.
	DefaultWorkloadCreationDeadline = 10 * time.Minute

	// Job tier reason constants are in helpers.go.

	// defaultMeasurementTimeout is how long after the Job succeeds to wait for
	// measurement data before failing threshold validation. Prevents indefinite
	// requeue when measurements never arrive (e.g., log parsing failure).
	defaultMeasurementTimeout = 5 * time.Minute

	// reasonMeasurementTimeout indicates threshold validation failed because
	// measurement data did not arrive within the allowed window.
	reasonMeasurementTimeout = "MeasurementTimeout"

	// reasonThresholdsMet indicates threshold validation passed explicitly.
	reasonThresholdsMet = "ThresholdsMet"

	// reasonUnknownThresholdKey indicates threshold validation failed because
	// the Job spec names a threshold key that is not in the threshold registry.
	reasonUnknownThresholdKey = "UnknownThresholdKey"
)

// JobReconciler reconciles a Job object
type JobReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	Clientset      *kubernetes.Clientset
	NodeDiscoverer *nodemonitor.NodeDiscoverer
	Recorder       events.EventRecorder
	// LogFetcher reads pod logs; if nil, a Clientset-backed one is used.
	//
	// The seam exists so component-result ingestion is testable: the
	// integration harness injects a fake driven by input_logs_*.txt files,
	// the same way it does for the two measurement controllers. Without it the
	// whole write path could only be exercised against a live cluster.
	LogFetcher podlogs.PodLogFetcher

	// APIReader reads straight from the API server, bypassing the informer
	// cache, so a workload missing from the cache is confirmed gone before
	// anything acts on its absence.
	APIReader client.Reader
	// MaxConcurrentReconciles bounds the number of Job objects reconciled concurrently.
	MaxConcurrentReconciles int

	// WorkloadRequeueInterval is how often to poll workload status when job is in progress.
	// If zero, defaults to workloadRequeueInterval (15s).
	WorkloadRequeueInterval time.Duration

	// MeasurementTimeout is how long after the Job succeeds to wait for measurement
	// data before failing threshold validation. If zero, defaults to defaultMeasurementTimeout (5m).
	MeasurementTimeout time.Duration

	// WorkloadCreationDeadline is how long a rejected workload create is
	// retried before the Job fails. If zero, defaults to
	// DefaultWorkloadCreationDeadline (10m).
	WorkloadCreationDeadline time.Duration

	// LauncherPodCache holds only MPI launcher pods, those labelled
	// podread.LauncherLabel, and backs the launcher pod watch and nothing else
	// (ADR-102, amendment). The manager's cache refuses every Pod informer.
	// cmd/manager builds it with NewLauncherPodCache and adds it to the
	// manager; if nil, SetupWithManager does both.
	LauncherPodCache cache.Cache

	// AccessReviewer tells an RBAC denial of the workload create from an
	// admission or quota rejection (ADR-092). The manager shares one with the
	// WorkflowReconciler, so both read the same cached answers. If nil,
	// SetupWithManager uses NewAccessReviewer.
	AccessReviewer AccessReviewer

	// detectorCache caches compiled CEL detectors by expression string to avoid
	// recompiling on every reconcile. Protected by detectorCacheMu.
	detectorCache   map[string]*cel.Detector
	detectorCacheMu sync.Mutex
}

// workloadReader returns the APIReader when available, falling back to
// r.Client. The fallback exists for tests that construct the reconciler
// directly; SetupWithManager always sets APIReader so a manager-backed
// reconciler never takes it.
func (r *JobReconciler) workloadReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// getWorkloadRequeueInterval returns the effective requeue interval for workload status polling.
func (r *JobReconciler) getWorkloadRequeueInterval() time.Duration {
	if r.WorkloadRequeueInterval > 0 {
		return r.WorkloadRequeueInterval
	}
	return workloadRequeueInterval
}

// getWorkloadCreationDeadline returns the effective workload creation deadline.
func (r *JobReconciler) getWorkloadCreationDeadline() time.Duration {
	if r.WorkloadCreationDeadline > 0 {
		return r.WorkloadCreationDeadline
	}
	return DefaultWorkloadCreationDeadline
}

// getMeasurementTimeout returns the effective timeout for waiting on measurement data
// after a Job has succeeded. Priority: Job.Spec > reconciler field > default (5m).
func (r *JobReconciler) getMeasurementTimeout(job *nvcrev1alpha1.Job) time.Duration {
	return measurementTimeoutFor(job, r.MeasurementTimeout)
}

// measurementTimeoutFor resolves a Job's measurement timeout: its spec, else
// the configured value, else defaultMeasurementTimeout.
func measurementTimeoutFor(job *nvcrev1alpha1.Job, configured time.Duration) time.Duration {
	if job.Spec.MeasurementTimeout != nil && job.Spec.MeasurementTimeout.Duration > 0 {
		return job.Spec.MeasurementTimeout.Duration
	}
	if configured > 0 {
		return configured
	}
	return defaultMeasurementTimeout
}

// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=jobs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=jobs/finalizers,verbs=update
//
// TrainJob reads stay in nvcre-manager-role, cluster-wide, because Owns()
// watches them across all namespaces. Writes are in nvcre-run-role, granted
// per run namespace (ADR-092).
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainjobs,verbs=get;list;watch
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainjobs/status,verbs=get
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainjobs,verbs=create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *JobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	startTime := time.Now()
	log := logf.FromContext(ctx).WithValues("job", req.Name, "namespace", req.Namespace)
	ctx = logf.IntoContext(ctx, log)

	log.V(1).Info("Starting reconciliation")

	// Fetch the Job instance
	job := &nvcrev1alpha1.Job{}
	if err := r.Get(ctx, req.NamespacedName, job); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Job resource not found, likely deleted")
			return ctrl.Result{}, nil
		}
		recordReconcile(req.Namespace, req.Name, "", "error")
		return ctrl.Result{}, fmt.Errorf("failed to get Job: %w", err)
	}

	workflow := job.Labels["nvcre.nvidia.com/workflow"]

	// Defer metrics recording
	defer func() {
		duration := time.Since(startTime).Seconds()
		observeReconcileDuration(job.Namespace, job.Name, workflow, duration)
		log.V(1).Info("Reconciliation complete", "duration_seconds", duration)
	}()

	// Handle deletion
	if !job.DeletionTimestamp.IsZero() {
		log.Info("Job is being deleted, handling cleanup")
		result, err := r.handleDeletion(ctx, job)
		if err != nil {
			recordReconcile(job.Namespace, job.Name, workflow, "error")
		} else {
			recordReconcile(job.Namespace, job.Name, workflow, "success")
		}
		return result, err
	}

	// Add finalizer if not present. A successful add ends this reconcile; the
	// resulting watch event drives the next one.
	if added, err := ensureFinalizer(ctx, r.Client, job, jobFinalizer); err != nil || added {
		if err != nil {
			recordReconcile(job.Namespace, job.Name, workflow, "error")
			return ctrl.Result{}, err
		}
		recordReconcile(job.Namespace, job.Name, workflow, "success")
		return ctrl.Result{}, nil
	}

	// Reconcile the workload
	result, err := r.reconcileWorkload(ctx, job)
	if err != nil {
		recordReconcile(job.Namespace, job.Name, workflow, "error")
		return result, err
	}

	// Produce and store this attempt's per-component result rows (ADR-090).
	//
	// After the workload reconcile, so the verdict is already persisted: this
	// pass requeues a failed shard write without ever holding back the Job's
	// terminal condition. It is a no-op until the Job is terminal, and seals a
	// positive "nothing owed" for a Job that declares no component results.
	if crResult, crErr := r.reconcileComponentResults(ctx, job); crErr != nil {
		recordReconcile(job.Namespace, job.Name, workflow, "error")
		return crResult, crErr
	} else if crResult.RequeueAfter > 0 {
		recordReconcile(job.Namespace, job.Name, workflow, "requeue")
		return crResult, nil
	}

	// Check for hardware failures if monitoring is configured
	// and job is not in a terminal state
	if job.Spec.NodeHealthMonitor != nil && !r.isTerminalState(job) {
		if hwResult, hwErr := r.checkNodeHealth(ctx, job); hwErr != nil {
			log.Error(hwErr, "Failed to check node health",
				"expression", job.Spec.NodeHealthMonitor.CEL.Expression)
			// Don't fail reconciliation, just log the error
		} else if hwResult.RequeueAfter > 0 {
			recordReconcile(job.Namespace, job.Name, workflow, "requeue")
			return hwResult, nil
		}
	}

	recordReconcile(job.Namespace, job.Name, workflow, "success")
	return result, nil
}

// handleDeletion handles the cleanup when a Job is being deleted
func (r *JobReconciler) handleDeletion(ctx context.Context, job *nvcrev1alpha1.Job) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(job, jobFinalizer) {
		return ctrl.Result{}, nil
	}

	log.Info("Handling deletion of Job")

	// Delete the associated workload if we have a reference to it
	if err := r.deleteWorkloadByRef(ctx, job); err != nil {
		return ctrl.Result{}, err
	}

	// Pod-drain barrier (issue #121): the workload delete above only starts
	// the teardown — pods keep running (Terminating) after the workload
	// object is gone. Waiters on Job deletion — the Workflow's handleDeletion
	// and its Job-NotFound group handling — treat "Job object gone" as the
	// signal that it is safe to delete the dependency resources
	// (ComputeDomain, ResourceClaimTemplate) whose DRA allocations those pods
	// still hold. Keep the finalizer until the pods are gone so that signal
	// is truthful; podDrainGracePeriod (measured from the Job's own
	// deletionTimestamp inside drainStart) bounds the wait so a pod stuck
	// Terminating cannot wedge Job deletion forever.
	if shouldWaitForPodDrain(ctx, newPodReader(r.Client, r.APIReader), job) {
		log.Info("Waiting for workload pods to terminate before removing Job finalizer")
		return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
	}

	// Clean up metrics for this job
	cleanupJobMetrics(job.Namespace, job.Name)

	// Remove finalizer
	log.Info("Removing finalizer from Job")
	patch := client.MergeFrom(job.DeepCopy())
	controllerutil.RemoveFinalizer(job, jobFinalizer)
	if err := r.Patch(ctx, job, patch); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
	}

	log.Info("Job deletion complete")
	return ctrl.Result{}, nil
}

// deleteWorkloadByRef deletes the workload referenced by the Job's status.
// Returns nil if the workload is already gone or the adapter cannot be resolved.
func (r *JobReconciler) deleteWorkloadByRef(ctx context.Context, job *nvcrev1alpha1.Job) error {
	ref := job.Status.WorkloadRef
	if ref == nil {
		return nil
	}

	adapter, err := workload.ForSpec(&job.Spec.Workload)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Failed to resolve workload adapter")
		return nil // non-fatal: adapter mismatch shouldn't block cleanup
	}

	obj := adapter.NewObject()
	ns := ref.Namespace
	if ns == "" {
		ns = job.Namespace
	}

	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, obj); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to get workload %s/%s: %w", ref.Kind, ref.Name, err)
	}

	if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		// Forbidden in a terminating namespace: the RoleBinding that granted
		// the delete may be gone already, and the namespace controller
		// deletes the workload anyway. Retrying would hold this finalizer,
		// the Workflow's that waits on it, and the namespace (ADR-092
		// decision 5). A failed namespace read keeps the finalizer instead.
		skip, nsErr := forbiddenInTerminatingNamespace(ctx, r.workloadReader(), ns, err)
		if nsErr != nil {
			return errors.Join(fmt.Errorf("failed to delete workload %s/%s: %w", ref.Kind, ref.Name, err), nsErr)
		}
		if skip {
			logf.FromContext(ctx).V(1).Info("Leaving workload to the terminating namespace",
				"kind", ref.Kind, "name", ref.Name, "error", err.Error())
			return nil
		}
		return fmt.Errorf("failed to delete workload %s/%s: %w", ref.Kind, ref.Name, err)
	}
	return nil
}

// reconcileWorkload ensures the workload exists and is up to date
func (r *JobReconciler) reconcileWorkload(ctx context.Context, job *nvcrev1alpha1.Job) (ctrl.Result, error) {
	// If the Job is already in a terminal state, preserve the workload and
	// its pods for log inspection (both success and failure). Cleanup
	// happens via owner reference cascade when the Certification is deleted.
	if r.isTerminalState(job) {
		if isJobAwaitingThresholdEvaluation(job) {
			// A Job can finish while the measurement of an earlier Job of the
			// same name (see ensureBandwidthMeasurement) is still being
			// deleted; create its own once that one is gone, or the thresholds
			// wait on nothing.
			if err := r.ensureGoodputMeasurement(ctx, job); err != nil {
				logf.FromContext(ctx).Error(err, "Failed to ensure GoodputMeasurement")
			}
			if err := r.ensureBandwidthMeasurement(ctx, job); err != nil {
				logf.FromContext(ctx).Error(err, "Failed to ensure BandwidthMeasurement")
			}
			if r.checkPerformanceThresholds(ctx, job) {
				return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
			}
		}
		return ctrl.Result{}, nil
	}

	// If we already have a workload reference in status, check its status
	if job.Status.WorkloadRef != nil {
		// These stay non-fatal so a measurement problem cannot block workload
		// status updates. Correctness is preserved by checkPerformanceThresholds,
		// which fails closed when a configured threshold has no measured value.
		// The event exists so a persistent creation failure is visible rather
		// than only appearing later as an opaque MeasurementTimeout.
		if err := r.ensureGoodputMeasurement(ctx, job); err != nil {
			logf.FromContext(ctx).Error(err, "Failed to ensure GoodputMeasurement")
			r.warnf(job, ReasonMeasurementCreationError,
				"Failed to ensure GoodputMeasurement: %v", err)
		}
		if err := r.ensureBandwidthMeasurement(ctx, job); err != nil {
			logf.FromContext(ctx).Error(err, "Failed to ensure BandwidthMeasurement")
			r.warnf(job, ReasonMeasurementCreationError,
				"Failed to ensure BandwidthMeasurement: %v", err)
		}
		return r.updateStatusFromWorkload(ctx, job)
	}

	// No workload reference yet — create it from spec
	return r.createWorkloadFromSpec(ctx, job)
}

// createWorkloadFromSpec creates a new workload resource from the Job's inline workload spec.
func (r *JobReconciler) createWorkloadFromSpec(ctx context.Context, job *nvcrev1alpha1.Job) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	adapter, err := workload.ForSpec(&job.Spec.Workload)
	if err != nil {
		if statusErr := r.setJobFailed(ctx, job, ReasonWorkloadCreationError,
			fmt.Sprintf("Unsupported workload type: %v", err)); statusErr != nil {
			log.Error(statusErr, "Failed to update Job status")
		}
		return ctrl.Result{}, fmt.Errorf("failed to resolve workload adapter: %w", err)
	}

	// Deep-copy the spec and inject the NVCRE pod label automatically
	specCopy := job.Spec.Workload.DeepCopy()
	adapter.InjectPodLabel(specCopy, labelJobKey, job.Name)
	// The MPI launcher gets a label of its own, which the launcher pod cache
	// selects on, so the launcher stays out of every read of the job label
	// (ADR-102, amendment).
	workload.InjectLauncherPodLabel(specCopy, podread.LauncherLabel, job.Name)

	workloadName := r.getWorkloadName(job)
	obj, err := workload.BuildObject(
		adapter, workloadName, job.Namespace, specCopy, job.Spec.WorkloadMetadata)
	if err != nil {
		if statusErr := r.setJobFailed(ctx, job, ReasonWorkloadCreationError,
			fmt.Sprintf("Failed to build workload: %v", err)); statusErr != nil {
			log.Error(statusErr, "Failed to update Job status")
		}
		return ctrl.Result{}, fmt.Errorf("failed to build workload: %w", err)
	}

	// Set labels for identification
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels["app.kubernetes.io/managed-by"] = managedByValue
	labels[labelJobKey] = job.Name
	obj.SetLabels(labels)

	// Set owner reference so the workload is garbage collected when the Job is deleted
	if err := controllerutil.SetControllerReference(job, obj, r.Scheme); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to set owner reference on workload: %w", err)
	}

	gvk := adapter.GVK()
	log.Info("Creating workload", "kind", gvk.Kind, "name", workloadName)
	reason := ReasonWorkloadCreated
	message := fmt.Sprintf("Workload %s/%s created and is starting", gvk.Kind, workloadName)
	switch createErr := r.Create(ctx, obj); {
	case createErr == nil:
		// Record workload creation metric
		recordWorkloadCreated(job.Namespace, job.Name, job.Labels["nvcre.nvidia.com/workflow"])
		log.Info("Workload created successfully", "kind", gvk.Kind, "name", workloadName)
	case apierrors.IsAlreadyExists(createErr):
		// Creating the workload and recording status.WorkloadRef are two
		// separate writes, and the reference is what routes every later
		// reconcile to updateStatusFromWorkload. When the second write is
		// lost the reference stays nil, so the next pass lands back here and
		// the name is already taken. Without this branch that is permanent:
		// the Create fails the same way on every pass, backing off forever
		// over a workload this Job owns and is running right now.
		//
		// AlreadyExists is proof the holder is on the API server, so the read
		// that decides whose it is bypasses the cache; a NotFound from the
		// cache there would be lag by definition.
		existing := adapter.NewObject()
		if getErr := r.workloadReader().Get(ctx,
			client.ObjectKey{Namespace: job.Namespace, Name: workloadName}, existing); getErr != nil {
			// Says nothing about the holder: retry rather than deciding.
			return ctrl.Result{}, fmt.Errorf("failed to get existing workload %s/%s: %w",
				gvk.Kind, workloadName, getErr)
		}
		if !metav1.IsControlledBy(existing, job) {
			// A foreign holder that is already terminating releases the name
			// shortly: retry with backoff instead of failing terminally. The
			// workload name is derived from the Job name, and this tier's
			// finalizer deletes the workload and then waits out pod drain, so
			// a Job recreated under a name its predecessor just released lands
			// here on nothing worse than timing. Failing is terminal at this
			// tier, so without this the recreated Job never runs.
			if !existing.GetDeletionTimestamp().IsZero() {
				log.Info("Workload name held by a terminating workload; waiting",
					"kind", gvk.Kind, "name", workloadName)
				return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
			}
			// A workload this Job does not own. Adopting it would mirror a
			// stranger's result into this Job's status, so fail rather than
			// report on work that is not ours.
			if statusErr := r.setJobFailed(ctx, job, ReasonWorkloadCreationError,
				fmt.Sprintf("Workload %s/%s already exists and is not owned by this Job",
					gvk.Kind, workloadName)); statusErr != nil {
				log.Error(statusErr, "Failed to update Job status")
			}
			return ctrl.Result{}, nil
		}
		log.Info("Adopting workload already created by this Job", "kind", gvk.Kind, "name", workloadName)
		reason = ReasonWorkloadAdopted
		message = fmt.Sprintf("Workload %s/%s was already created by this Job and has been adopted",
			gvk.Kind, workloadName)
	default:
		return r.handleWorkloadCreateError(ctx, job, gvk, workloadName, createErr)
	}

	// Set initial InProgress status, recording the workload reference inside
	// the status-write callback. updateStatusWithRetry refetches the Job in
	// place on a 409, so a reference set on this copy beforehand is dropped
	// while the write still reports success — which is exactly the state the
	// AlreadyExists branch above exists to dig out of.
	if err := r.setJobInProgress(ctx, job, reason, message,
		func(j *nvcrev1alpha1.Job) bool {
			ref := &nvcrev1alpha1.WorkloadReference{
				APIVersion: gvk.GroupVersion().String(),
				Kind:       gvk.Kind,
				Name:       workloadName,
				Namespace:  job.Namespace,
			}
			changed := j.Status.WorkloadCreationRejectedSince != nil
			j.Status.WorkloadCreationRejectedSince = nil
			if j.Status.WorkloadRef != nil && *j.Status.WorkloadRef == *ref {
				return changed
			}
			j.Status.WorkloadRef = ref
			return true
		}); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
	}

	return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
}

// isWorkloadCreateRejection reports whether a workload create error is the
// API server refusing the object (admission webhook or policy denial,
// ResourceQuota, validation) rather than a failure to reach it. Only
// rejections can run against the workload creation deadline; other errors
// keep retrying with backoff as before. A Forbidden error may still be an
// RBAC denial, which classifyWorkloadCreateError separates out.
func isWorkloadCreateRejection(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)
}

// workloadCreateErrorClass is how a failed workload create is handled.
type workloadCreateErrorClass int

const (
	// createErrorTransient: the request did not reach a verdict on the
	// object (timeout, throttling, connection error). Retried unbounded.
	createErrorTransient workloadCreateErrorClass = iota
	// createErrorRBACDenied: the controller lacks create permission in the
	// namespace. The Job retries without writing status and without this
	// deadline. The bound is the Workflow's: while a running group's Job has
	// no workload (groupAwaitingWorkload), gateNamespaceAccess runs the full
	// access check, finds the denial and waits with
	// NamespacePermissionsMissing until --namespace-access-timeout (ADR-092).
	// timeoutPerJob, when set, still applies as well.
	createErrorRBACDenied
	// createErrorAccessUnknown: Forbidden, but the access review failed, so
	// RBAC cannot be ruled out. Retried unbounded; the deadline never runs on
	// an unconfirmed answer.
	createErrorAccessUnknown
	// createErrorRejected: admission, policy, quota or validation refused the
	// object. Runs against the workload creation deadline.
	createErrorRejected
)

// classifyWorkloadCreateError sorts a failed workload create (issue #488).
// A Forbidden create is confirmed with a fresh access review, the way ADR-092
// does for dependencies: an admission webhook, ValidatingAdmissionPolicy or
// ResourceQuota denial also comes back Forbidden, and only those count as
// rejections.
func (r *JobReconciler) classifyWorkloadCreateError(ctx context.Context, namespace string,
	gvk schema.GroupVersionKind, createErr error,
) (workloadCreateErrorClass, error) {
	if !isWorkloadCreateRejection(createErr) {
		return createErrorTransient, nil
	}
	if !apierrors.IsForbidden(createErr) {
		return createErrorRejected, nil
	}
	if r.AccessReviewer == nil {
		return createErrorAccessUnknown, errors.New("no access reviewer configured")
	}
	gr, ok := forbiddenGroupResource(createErr)
	if !ok {
		mapping, err := r.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return createErrorAccessUnknown, fmt.Errorf("resolve resource for %s: %w", gvk.Kind, err)
		}
		gr = mapping.Resource.GroupResource()
	}
	checks := []AccessCheck{{Group: gr.Group, Resource: gr.Resource, Verb: verbCreate}}
	// A cached denial is reused, so a create that stays RBAC-denied sends at
	// most one review per cache TTL instead of one per retry. A cached allow
	// is not: it may predate a removed binding, and treating that as an
	// admission rejection would start the clock on an RBAC denial.
	if cached, ok := r.AccessReviewer.(CachedAccessReviewer); ok && len(cached.CachedDenials(namespace, checks)) > 0 {
		return createErrorRBACDenied, nil
	}
	denied, err := r.AccessReviewer.Review(ctx, namespace, checks, true)
	if err != nil {
		return createErrorAccessUnknown, err
	}
	if len(denied) > 0 {
		return createErrorRBACDenied, nil
	}
	return createErrorRejected, nil
}

// forbiddenGroupResource returns the group and resource a Forbidden API error
// names. The API server fills StatusDetails with the resource it refused, so
// the review asks about exactly what was denied.
func forbiddenGroupResource(err error) (schema.GroupResource, bool) {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return schema.GroupResource{}, false
	}
	details := status.Status().Details
	if details == nil || details.Kind == "" {
		return schema.GroupResource{}, false
	}
	return schema.GroupResource{Group: details.Group, Resource: details.Kind}, true
}

// handleWorkloadCreateError handles a failed workload create (issue #488).
// Every failure is returned so controller-runtime retries with backoff,
// because some rejections clear on their own: a TrainingRuntime that is not
// ready yet, quota that frees up. A rejection also marks the Job InProgress
// with WorkloadCreationRejected and starts a persisted clock on the first
// rejected attempt; once the rejection outlasts the workload creation
// deadline, the Job fails with the rejection's message. Without that bound a
// permanent denial, such as an admission policy rule, is retried for as long
// as the Job exists when timeoutPerJob is unset.
//
// The failure records no failed nodes: nothing ran, and the rejection says
// nothing about the hardware, so the group's nodes must not reach the
// Certification's failed-node list (the same as failTimedOutJob).
func (r *JobReconciler) handleWorkloadCreateError(ctx context.Context, job *nvcrev1alpha1.Job,
	gvk schema.GroupVersionKind, name string, createErr error,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	kind := gvk.Kind
	class, reviewErr := r.classifyWorkloadCreateError(ctx, job.Namespace, gvk, createErr)
	switch class {
	case createErrorTransient, createErrorRBACDenied, createErrorAccessUnknown:
		if reviewErr != nil {
			log.Error(reviewErr, "Could not confirm whether a Forbidden workload create is an RBAC denial; "+
				"retrying without the workload creation deadline", "kind", kind, "name", name)
		}
		log.Error(createErr, "Failed to create workload, will retry", "kind", kind, "name", name)
		r.warnf(job, ReasonWorkloadCreationError, "Failed to create %s/%s: %v", kind, name, createErr)
		return ctrl.Result{}, fmt.Errorf("failed to create workload: %w", createErr)
	case createErrorRejected:
	}

	deadline := r.getWorkloadCreationDeadline()
	if since := job.Status.WorkloadCreationRejectedSince; since != nil && time.Since(since.Time) >= deadline {
		msg := fmt.Sprintf("Workload %s/%s creation rejected for longer than %s: %v",
			kind, name, deadline, createErr)
		log.Info("Workload creation deadline exceeded, failing Job", "kind", kind, "name", name)
		if err := r.setExclusiveCondition(ctx, job, nvcrev1alpha1.JobFailed, ReasonWorkloadCreationError, msg); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
		}
		return ctrl.Result{}, nil
	}

	log.Info("Workload create rejected, will retry", "kind", kind, "name", name, "error", createErr.Error())
	msg := fmt.Sprintf("Workload %s/%s: %v", kind, name, createErr)
	started, err := r.markWorkloadCreationRejected(ctx, job, msg)
	if err != nil {
		log.Error(err, "Failed to record workload creation rejection")
	}
	if started {
		r.warnf(job, ReasonWorkloadCreationRejected, "%s", msg)
	}
	return ctrl.Result{}, fmt.Errorf("failed to create workload: %w", createErr)
}

// markWorkloadCreationRejected sets InProgress/WorkloadCreationRejected and
// starts the rejection clock if it is not running. It reports whether the
// Job entered the rejected state on this write, so the caller emits one
// Warning when the state starts rather than one per retried create.
//
// started is computed inside the mutation, which a conflict retry reruns,
// but the stop guard can end the retry before the mutation runs (the
// Workflow timed the Job out in between). The stored Job then never took on
// the rejected state, so the result also requires that the write happened.
func (r *JobReconciler) markWorkloadCreationRejected(ctx context.Context, job *nvcrev1alpha1.Job, msg string) (bool, error) {
	started := false
	wrote, _, err := setExclusiveStatusConditionUnless(ctx, r.Client, job,
		func(j *nvcrev1alpha1.Job) *[]metav1.Condition { return &j.Status.Conditions },
		[]string{nvcrev1alpha1.JobInProgress, nvcrev1alpha1.JobSucceeded, nvcrev1alpha1.JobFailed},
		nvcrev1alpha1.JobInProgress, ReasonWorkloadCreationRejected, msg,
		r.isTerminalState,
		func(j *nvcrev1alpha1.Job) bool {
			cond := meta.FindStatusCondition(j.Status.Conditions, nvcrev1alpha1.JobInProgress)
			started = cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != ReasonWorkloadCreationRejected
			if j.Status.WorkloadCreationRejectedSince != nil {
				return false
			}
			now := metav1.Now()
			j.Status.WorkloadCreationRejectedSince = &now
			return true
		})
	if err != nil {
		return false, err
	}
	return wrote && started, nil
}

// handleWorkloadNotFound handles a cache miss on the Job's workload: it
// confirms the absence against the API server, then restarts from checkpoint
// or fails the Job.
func (r *JobReconciler) handleWorkloadNotFound(ctx context.Context, job *nvcrev1alpha1.Job,
	ref *nvcrev1alpha1.WorkloadReference, adapter workload.Adapter, ns string) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	// A cached NotFound is not proof of deletion, and nothing below is
	// reversible: restartFromCheckpoint spends a restart out of
	// maxRestarts and resets the stall state, and its own cached read
	// would skip the Delete, so the workload it thinks it replaced
	// keeps running and holding GPUs while a second one is created
	// under the same name. Without a restart budget the Job is failed
	// outright. The workload informer is not the one that enqueued
	// this reconcile, so confirm the absence against the API server
	// before acting on it.
	live := adapter.NewObject()
	if liveErr := r.workloadReader().Get(ctx,
		client.ObjectKey{Namespace: ns, Name: ref.Name}, live); liveErr == nil {
		log.Info("Workload missing from cache but present on the API server; waiting",
			"kind", ref.Kind, "name", ref.Name)
		return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
	} else if !apierrors.IsNotFound(liveErr) {
		// A failed read is not an absence. Surface it.
		return ctrl.Result{}, fmt.Errorf("failed to confirm workload %s/%s: %w",
			ref.Kind, ref.Name, liveErr)
	}
	// Workload was deleted externally — treat as a failure.
	// Check if we should restart from checkpoint (same as WorkloadFailed).
	if r.shouldRestart(ctx, job) {
		log.Info("Workload deleted externally, restarting from checkpoint",
			"kind", ref.Kind, "name", ref.Name)
		return r.restartFromCheckpoint(ctx, job, ref, adapter)
	}
	if err := r.setJobFailed(ctx, job, ReasonWorkloadFailed,
		fmt.Sprintf("Workload %s/%s was deleted", ref.Kind, ref.Name)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
	}
	return ctrl.Result{}, nil
}

// updateStatusFromWorkload updates the Job status based on the workload status conditions
func (r *JobReconciler) updateStatusFromWorkload(ctx context.Context, job *nvcrev1alpha1.Job) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	ref := job.Status.WorkloadRef

	adapter, err := workload.ForSpec(&job.Spec.Workload)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to resolve workload adapter: %w", err)
	}

	obj := adapter.NewObject()
	ns := ref.Namespace
	if ns == "" {
		ns = job.Namespace
	}

	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return r.handleWorkloadNotFound(ctx, job, ref, adapter, ns)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get workload %s/%s: %w", ref.Kind, ref.Name, err)
	}

	status, err := adapter.GetStatus(obj)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to read workload status: %w", err)
	}

	switch status.Phase {
	case workload.WorkloadFailed:
		// Check if we should restart from checkpoint
		if r.shouldRestart(ctx, job) {
			return r.restartFromCheckpoint(ctx, job, ref, adapter)
		}
		// No restart — mark Job as Failed
		message := fmt.Sprintf("Workload %s/%s has failed", ref.Kind, ref.Name)
		if status.Message != "" {
			message = fmt.Sprintf("Workload %s/%s failed: %s", ref.Kind, ref.Name, status.Message)
		}
		if err := r.setJobFailed(ctx, job, ReasonWorkloadFailed, message); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
		}
		return ctrl.Result{}, nil

	case workload.WorkloadSucceeded:
		message := fmt.Sprintf("Workload %s/%s completed successfully", ref.Kind, ref.Name)
		if status.Message != "" {
			message = fmt.Sprintf("Workload %s/%s completed: %s", ref.Kind, ref.Name, status.Message)
		}
		if err := r.setJobSucceeded(ctx, job, ReasonWorkloadCompleted, message); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
		}
		// Check performance thresholds (independent of execution state).
		// The Job is already Succeeded; this may additionally set the
		// ValidationFailed condition if thresholds are not met.
		// If measurements aren't ready yet, requeue to check later.
		if r.checkPerformanceThresholds(ctx, job) {
			return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
		}
		return ctrl.Result{}, nil

	case workload.WorkloadPending:
		// The workload has not started — e.g. a TrainJob suspended by Kueue
		// until quota is admitted. It is NOT running: skip stall detection and
		// leave WorkloadStartTime unset, so queued time never counts against
		// timeoutPerJob or the stall budget and no node failures are
		// attributed. Requeue and wait for it to start.
		message := fmt.Sprintf("Workload %s/%s is pending", ref.Kind, ref.Name)
		if status.Message != "" {
			message = fmt.Sprintf("Workload %s/%s is pending: %s", ref.Kind, ref.Name, status.Message)
		}
		log.V(1).Info("Workload is pending, waiting for it to start",
			"kind", ref.Kind, "name", ref.Name, "reason", status.Reason)
		if err := r.setJobInProgress(ctx, job, ReasonWorkloadPending, message); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
		}
		return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil

	default:
		// The startup-stall clamp must hold on the very reconcile that first
		// observes the workload running — right after an admission controller
		// unsuspends it, and especially after a checkpoint restart, where the
		// GoodputMeasurement's anchors were reset to the restart initiation
		// and would otherwise charge the replacement workload's queued time to
		// the stall budget on the deciding reconcile. The candidate timestamp
		// is passed to the stall check explicitly; job.Status is only mutated
		// inside the persisting status write below, so a Job declared stalled
		// on this reconcile never carries a workloadStartTime it did not
		// record while running.
		//
		// Scheduling-stall check (ADR-083). checkSchedulingBlocked owns the
		// schedulingBlockedSince marker and the clock accounting around it:
		// while the marker is set the timeoutPerJob clock is paused at the
		// marker (see WorkflowReconciler.isJobTimedOut), and when the episode
		// ends WorkloadStartTime is advanced by the paused interval. Stall
		// detection is skipped for the whole episode, grace window included.
		blocked, blockMsg := r.checkSchedulingBlocked(ctx, job)
		if blocked {
			log.V(1).Info("Workload pods are unschedulable", "kind", ref.Kind, "name", ref.Name)
			if err := r.setJobInProgress(ctx, job, ReasonWorkloadSchedulingBlocked, blockMsg); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
			}
			return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
		}
		if job.Status.SchedulingBlockedSince != nil {
			// Within the grace window: the clock is already paused at the
			// marker; requeue until the pods schedule or grace elapses.
			return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
		}

		workloadStart := job.Status.WorkloadStartTime
		var firstObservedRunning *metav1.Time
		if workloadStart == nil {
			now := metav1.Now()
			firstObservedRunning = &now
			workloadStart = firstObservedRunning
		}

		// Check for stall before marking as running. Workers that have all
		// exited 0 are not stalled: the workload finished and the TrainJob
		// has yet to report it (issue #575).
		if stalled, stallMsg := r.checkStallTimeout(ctx, job, workloadStart); stalled &&
			!r.workersExitedCleanly(ctx, job, obj, adapter) {
			if r.shouldRestart(ctx, job) {
				return r.restartFromCheckpoint(ctx, job, ref, adapter)
			}
			if err := r.setJobFailed(ctx, job, ReasonWorkloadStalled, stallMsg); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
			}
			return ctrl.Result{}, nil
		}

		log.V(1).Info("Workload is running", "kind", ref.Kind, "name", ref.Name)
		// The batch Job may remove a pod before the TrainJob reports failure.
		failureLog := r.runningFailureLog(ctx, job, obj.GetCreationTimestamp())
		// Persist the observation in the same status write as the condition.
		// timeoutPerJob (Workflow controller) and the startup stall budget are
		// measured from this timestamp, so a workload that sat suspended in an
		// admission queue is only "on the clock" from the moment it actually
		// started. Persisting it makes the accounting survive controller
		// restarts.
		if err := r.setJobInProgress(ctx, job, ReasonWorkloadRunning,
			fmt.Sprintf("Workload %s/%s is running", ref.Kind, ref.Name),
			func(j *nvcrev1alpha1.Job) bool {
				if firstObservedRunning == nil {
					// Already persisted on a previous reconcile.
					return false
				}
				if j.Status.WorkloadStartTime != nil {
					// The conflict-retry refetch found a value persisted by a
					// concurrent writer; keep it.
					return false
				}
				j.Status.WorkloadStartTime = firstObservedRunning
				return true
			},
			func(j *nvcrev1alpha1.Job) bool {
				return storeFailureLog(j, failureLog)
			}); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
		}
		return ctrl.Result{RequeueAfter: r.getWorkloadRequeueInterval()}, nil
	}
}

// shouldRestart checks whether a failed Job should be restarted from checkpoint.
// It returns true only if the Job has a Checkpoint config, restarts remain, and a checkpoint exists.
func (r *JobReconciler) shouldRestart(ctx context.Context, job *nvcrev1alpha1.Job) bool {
	if job.Spec.Checkpoint == nil {
		return false
	}
	maxRestarts := int32(0)
	if job.Spec.Checkpoint.MaxRestarts != nil {
		maxRestarts = *job.Spec.Checkpoint.MaxRestarts
	}
	if job.Status.RestartCount >= maxRestarts {
		return false
	}
	return r.hasCheckpoint(ctx, job)
}

// hasCheckpoint returns true if there is a GoodputMeasurement for this Job instance that has
// recorded at least one checkpoint step (LastCheckpointStep > 0).
func (r *JobReconciler) hasCheckpoint(ctx context.Context, job *nvcrev1alpha1.Job) bool {
	log := logf.FromContext(ctx)
	var measurements nvcrev1alpha1.GoodputMeasurementList
	if err := r.List(ctx, &measurements, matchingJobRef(job.Namespace, job.Name)...); err != nil {
		log.Error(err, "Failed to list GoodputMeasurements")
		return false
	}
	for _, m := range measurements.Items {
		// The measurement of an earlier Job of the same name can outlive it
		// while its delete waits on the finalizer; its checkpoints are not
		// this Job's.
		if !measuresJob(&m, job) {
			continue
		}
		if m.Status.LastCheckpointStep > 0 {
			return true
		}
	}
	return false
}

// workersExitedCleanly reports whether every worker pod of the current
// workload has exited successfully (issue #575). A training framework stops
// logging steps once it reaches its configured exit, then saves its exit
// checkpoint and exits 0, and the workload reports completion some time after
// that. Until it does, the adapter reports the workload as running and the
// stall budget keeps counting from the last logged step. A stall verdict over
// workers that have all exited 0 would fail a finished run, so the caller
// waits for the workload's own verdict instead. timeoutPerJob still bounds
// the wait.
//
// The pods are the Job's workers, read from the cache: every one carries the
// job label. An MPI launcher does not, so it is not read here; a failed
// launcher fails the workload, which reports it. Pods created before the
// current workload belong to the one a checkpoint restart replaced under the
// same name, and are left out, as in launcherPods. No pods, or a failed read,
// is not evidence that the run finished, so both return false.
//
// Every worker index the workload asks for must have a Succeeded pod: a
// sibling that exited 0 says nothing about an index whose pod is not there
// yet, so a missing index, or a node count the adapter cannot report, keeps
// the stall verdict. A worker index is the pod's
// batch.kubernetes.io/job-completion-index label, or its annotation of the
// same name when the label is absent; a pod with neither counts under its own
// name.
func (r *JobReconciler) workersExitedCleanly(ctx context.Context, job *nvcrev1alpha1.Job, current client.Object, adapter workload.Adapter) bool {
	want, err := adapter.NodesRequired(&job.Spec.Workload)
	if err != nil || want < 1 {
		logf.FromContext(ctx).V(1).Info("Worker count unknown for the worker exit check", "error", err)
		return false
	}
	pods, err := newPodReader(r.Client, r.APIReader).JobPods(ctx, job.Namespace, job.Name)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Failed to list pods for the worker exit check", "error", err)
		return false
	}
	created := current.GetCreationTimestamp()
	exited := make(map[string]struct{}, want)
	for i := range pods {
		if pods[i].CreationTimestamp.Before(&created) {
			continue
		}
		if pods[i].Status.Phase != corev1.PodSucceeded {
			return false
		}
		idx, ok := pods[i].Labels[batchv1.JobCompletionIndexAnnotation]
		if !ok {
			idx, ok = pods[i].Annotations[batchv1.JobCompletionIndexAnnotation]
		}
		if !ok {
			idx = "pod/" + pods[i].Name
		}
		exited[idx] = struct{}{}
	}
	if len(exited) < want {
		return false
	}
	logf.FromContext(ctx).Info("Stall budget exceeded after every worker exited successfully; waiting for the workload to report completion")
	return true
}

// checkStallTimeout checks if the workload has stalled based on the configured
// stallMultiplier and step timing from the associated GoodputMeasurement.
// Returns (true, message) if the workload is stalled, (false, "") otherwise.
// Does NOT update Job status.
//
// Two stall modes:
//  1. Startup stall: applicationStartTime is set but no training step has arrived
//     within the startup timeout.
//  2. Training stall: steps were arriving but stopped for longer than
//     stallMultiplier * avgStepTime * logInterval.
//
// The threshold includes the GoodputMeasurement's sample interval to account
// for log parsing lag: LastStepTimestamp reflects the last step the GM parsed,
// not the last step the workload produced. Without this buffer, the stall
// detector fires false positives when the GM hasn't read logs recently.
func (r *JobReconciler) checkStallTimeout(ctx context.Context, job *nvcrev1alpha1.Job, workloadStart *metav1.Time) (bool, string) {
	if job.Spec.StallMultiplier == nil {
		return false, ""
	}

	gm := findJobGoodputMeasurement(ctx, r.Client, job)
	if gm == nil {
		return false, ""
	}

	if gm.Status.LastStepTimestamp == nil || gm.Status.AvgStepTimeSec == "" {
		// No training steps yet. Measure elapsed from application start if
		// available, otherwise from measurement start. This catches both
		// post-init stalls (app started but no steps) and pre-init stalls
		// (NCCL hang, crash loop — app never started).
		since, ok := startupStallAnchor(gm, workloadStart, job.Status.SchedulingResumedTime)
		if !ok {
			return false, ""
		}
		timeout := defaultStartupStallTimeout
		if job.Spec.StartupStallTimeoutSeconds != nil {
			timeout = time.Duration(*job.Spec.StartupStallTimeoutSeconds) * time.Second
		}
		// Add 2x sample interval buffer (same rationale as training stall).
		if gm.Spec.SampleInterval != nil {
			timeout += time.Duration(gm.Spec.SampleInterval.Seconds()) * 2 * time.Second
		} else {
			timeout += 2 * defaultGoodputSampleInterval
		}
		elapsed := time.Since(since)
		if elapsed > timeout {
			logf.FromContext(ctx).Info("Startup stall detected",
				"elapsed", elapsed.Seconds(),
				"timeout", timeout.Seconds(),
				"hasApplicationStart", gm.Status.ApplicationStartTime != nil)
			return true, "Workload stalled: no training step observed within startup timeout"
		}
		return false, ""
	}

	avgStepTime := parseStallFloat(gm.Status.AvgStepTimeSec)
	if avgStepTime <= 0 {
		return false, ""
	}

	logInterval := max(gm.Status.LogInterval, 1)
	stallThreshold := float64(*job.Spec.StallMultiplier) * avgStepTime * float64(logInterval)

	// Add 2x the GM's sample interval as a buffer. LastStepTimestamp is only
	// updated when the GM reconciles, so elapsed time grows with wall clock
	// even while the workload is progressing. The 2x factor accounts for the
	// sample interval itself plus scheduling jitter and API server latency
	// that may delay the GM's reconcile beyond its nominal interval.
	if gm.Spec.SampleInterval != nil {
		stallThreshold += 2 * gm.Spec.SampleInterval.Seconds()
	} else {
		stallThreshold += 2 * defaultGoodputSampleInterval.Seconds()
	}

	// A scheduling-blocked episode that ended after the last step restarts
	// the training-stall budget from the recovery instant: the blocked time
	// was not the workload's to spend (ADR-083).
	since := gm.Status.LastStepTimestamp.Time
	if resumed := job.Status.SchedulingResumedTime; resumed != nil && resumed.After(since) {
		since = resumed.Time
	}
	elapsed := time.Since(since).Seconds()

	if elapsed > stallThreshold {
		logf.FromContext(ctx).Info("Workload stall detected",
			"elapsed", elapsed,
			"threshold", stallThreshold,
			"stallMultiplier", *job.Spec.StallMultiplier,
			"avgStepTime", avgStepTime,
			"logInterval", logInterval)
		return true, "Workload stalled: no training step within the configured threshold"
	}

	return false, ""
}

// checkSchedulingBlocked reports whether the workload's pods are stuck
// unschedulable (ADR-083). Detection: at least one workload pod has
// PodScheduled=False/Unschedulable and no nodeName, and the blocked state has
// persisted past the grace window (spec.schedulingStallGraceSeconds, default
// 300s). Returns (true, message) only after the grace window elapses; the
// message relays the scheduler's own diagnosis from the pod's
// PodScheduled=False condition message.
//
// Grace-window state is persisted on Job.status.schedulingBlockedSince so
// controller restarts do not reset the clock. The detector owns both the set
// (first observation of blocked pods) and the clear (successful list with no
// blocked pods). The marker also pauses the timeoutPerJob clock from the
// first observation, not from the end of grace: grace only delays the
// condition. On clear, WorkloadStartTime is advanced by the paused interval
// (preserving the runtime consumed before the block) and
// schedulingResumedTime is stamped for training-stall accounting.
//
// Does NOT update Job status. Never writes terminal state: a scheduling stall
// is frequently transient. The Workflow controller bounds it instead: a
// single blocked episode longer than timeoutPerJob times the Job out.
func (r *JobReconciler) checkSchedulingBlocked(ctx context.Context, job *nvcrev1alpha1.Job) (bool, string) {
	// Detection runs on every reconcile of a non-terminal workload, including
	// after the clock started: the common failure is workload created (clock
	// started on reconcile 1) and the pod rejected by the scheduler on
	// reconcile 2.
	// The condition message follows the caller's "Workload <kind>/<name> is
	// running" format. WorkloadRef is always set once the workload exists;
	// fall back to the Job identity if it somehow is not.
	kind, name := "Workload", job.Name
	if ref := job.Status.WorkloadRef; ref != nil {
		kind, name = ref.Kind, ref.Name
	}

	pods, err := newPodReader(r.Client, r.APIReader).JobPods(ctx, job.Namespace, job.Name)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Failed to list pods for scheduling check", "error", err)
		return false, ""
	}

	// Find the first blocked pod and relay its scheduling diagnosis: the
	// scheduler already wrote it into the PodScheduled condition; NVCRE
	// relays it. The condition holds the full, latest diagnosis, whereas the
	// FailedScheduling Event copy is truncated and can carry stale text.
	var diagnosis string
	blocked := false
	for i := range pods {
		pod := &pods[i]
		if pod.Spec.NodeName != "" {
			continue
		}
		// Only pods the scheduler has explicitly rejected count as blocked:
		// PodScheduled=False with reason Unschedulable. A pod with no
		// PodScheduled condition has not been processed yet, and a pod with
		// reason SchedulingGated is held on purpose (for example by a DRA
		// ResourceClaim controller); neither is a scheduler rejection.
		schedulingRejected := false
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodScheduled &&
				cond.Status == corev1.ConditionFalse &&
				cond.Reason == corev1.PodReasonUnschedulable {
				schedulingRejected = true
				if diagnosis == "" {
					diagnosis = cond.Message
				}
				break
			}
		}
		if schedulingRejected {
			blocked = true
		}
	}
	if !blocked {
		// Pods can schedule (or none exist yet): end any prior episode. The
		// detector is the only writer of the marker, and the clear happens
		// only on a successful list that found no blocked pods, so a
		// transient list error cannot reset the grace clock.
		if job.Status.SchedulingBlockedSince != nil {
			if err := r.setJobInProgress(ctx, job, ReasonWorkloadRunning,
				fmt.Sprintf("Workload %s/%s is running", kind, name),
				func(j *nvcrev1alpha1.Job) bool {
					if j.Status.SchedulingBlockedSince == nil {
						return false
					}
					resumeFromSchedulingBlock(j, metav1.Now())
					return true
				}); err != nil {
				logf.FromContext(ctx).Error(err, "Failed to clear schedulingBlockedSince")
			}
		}
		return false, ""
	}

	now := metav1.Now()
	if job.Status.SchedulingBlockedSince == nil {
		// First observation of this blocked episode: record it and requeue.
		// The condition surfaces only after the grace window, on a later
		// reconcile.
		if err := r.setJobInProgress(ctx, job, ReasonWorkloadRunning,
			fmt.Sprintf("Workload %s/%s is running", kind, name),
			func(j *nvcrev1alpha1.Job) bool {
				if j.Status.SchedulingBlockedSince != nil {
					return false
				}
				j.Status.SchedulingBlockedSince = &now
				return true
			}); err != nil {
			logf.FromContext(ctx).Error(err, "Failed to record schedulingBlockedSince")
		}
		return false, ""
	}

	grace := defaultSchedulingStallGrace
	if job.Spec.SchedulingStallGraceSeconds != nil {
		grace = time.Duration(*job.Spec.SchedulingStallGraceSeconds) * time.Second
	}
	if time.Since(job.Status.SchedulingBlockedSince.Time) < grace {
		return false, ""
	}

	message := "Workload pods are unschedulable"
	if diagnosis != "" {
		message = message + ": " + diagnosis
	}
	return true, message
}

// resumeFromSchedulingBlock ends a scheduling-blocked episode at now. The
// timeoutPerJob clock was paused at the marker, so WorkloadStartTime moves
// forward by the paused interval: the workload keeps exactly the budget it had
// left before the block, and repeated blocks cannot extend it. A workload
// whose clock never started keeps WorkloadStartTime unset; the first-observe
// logic stamps it once the workload runs.
func resumeFromSchedulingBlock(j *nvcrev1alpha1.Job, now metav1.Time) {
	blockedSince := j.Status.SchedulingBlockedSince.Time
	if start := j.Status.WorkloadStartTime; start != nil {
		pausedFrom := blockedSince
		if start.After(pausedFrom) {
			pausedFrom = start.Time
		}
		if paused := now.Sub(pausedFrom); paused > 0 {
			shifted := metav1.NewTime(start.Add(paused))
			j.Status.WorkloadStartTime = &shifted
		}
	}
	j.Status.SchedulingBlockedSince = nil
	j.Status.SchedulingResumedTime = &now
}

// startupStallAnchor returns the time the startup-stall budget is measured
// from, or false when startup stall detection cannot run yet.
//
// The base anchor is the GoodputMeasurement's ApplicationStartTime (first
// application framework log marker) or, before that arrives, its StartTime.
// The anchor is then clamped forward to workloadStart — the Job's persisted
// status.workloadStartTime, or the candidate timestamp on the reconcile that
// first observes the workload running — so time spent suspended in an
// admission queue (e.g. Kueue) never counts against the startup budget. The
// clamp matters after a checkpoint restart, where the GM StartTime is reset
// to the restart initiation and would otherwise include any queued time of
// the replacement workload.
//
// The anchor is also clamped forward to schedulingResumedTime, the end of the
// last scheduling-blocked episode (ADR-083). Shifting workloadStartTime alone
// is not enough: when the application or measurement timestamp is later than
// the shifted start, the blocked interval would still count against the
// startup budget. Recovery restarts the startup budget, matching the
// training-stall policy.
//
// workloadStart alone is deliberately not an anchor: before the GM has
// sampled a running pod there is no evidence the workload is unhealthy
// (image pulls and scheduling can legitimately take a long time), and
// timeoutPerJob already bounds that phase.
func startupStallAnchor(gm *nvcrev1alpha1.GoodputMeasurement, workloadStart, schedulingResumed *metav1.Time) (time.Time, bool) {
	var since time.Time
	switch {
	case gm.Status.ApplicationStartTime != nil:
		since = gm.Status.ApplicationStartTime.Time
	case gm.Status.StartTime != nil:
		since = gm.Status.StartTime.Time
	default:
		return time.Time{}, false
	}
	for _, t := range []*metav1.Time{workloadStart, schedulingResumed} {
		if t != nil && t.After(since) {
			since = t.Time
		}
	}
	return since, true
}

// parseStallFloat parses a string to float64 for stall detection, returning 0 on error.
func parseStallFloat(s string) float64 {
	if s == "" {
		return 0
	}
	var f float64
	_, _ = fmt.Sscanf(s, "%f", &f)
	return f
}

// MaxBusBandwidth returns the maximum bus bandwidth across all message sizes in the results.
// It is the value the busBandwidthGBps threshold gate evaluates.
// Returns 0 if no results are present.
func MaxBusBandwidth(results []nvcrev1alpha1.BandwidthResult) float64 {
	var max float64
	for _, r := range results {
		bw := parseStallFloat(r.BusBW)
		if bw > max {
			max = bw
		}
	}
	return max
}

// checkPerformanceThresholds evaluates CEL-based thresholds after workload success.
// Thresholds are on Job.Spec.Thresholds (map[string]string). Measured values are
// collected from BandwidthMeasurement and GoodputMeasurement status fields.
// If any threshold is violated, the ValidationFailed condition is set on the Job.
// Returns true if measurements are pending and the caller should requeue.
func (r *JobReconciler) checkPerformanceThresholds(ctx context.Context, job *nvcrev1alpha1.Job) bool {
	if len(job.Spec.Thresholds) == 0 {
		return false
	}
	log := logf.FromContext(ctx)

	// Reject unknown threshold keys before waiting for measurements. An
	// unknown key can never be measured — collectJobMeasuredValues only emits
	// registry keys — so letting it reach the missing-key path below would
	// stall until it surfaced as a misleading MeasurementTimeout. Fail
	// validation immediately, naming the offending key.
	if keyErr := threshold.ValidateKeysError(job.Spec.Thresholds); keyErr != nil {
		log.Info("Threshold check failed: unknown threshold key", "message", keyErr.Error())
		if err := r.setJobValidationStatus(ctx, job, metav1.ConditionTrue, reasonUnknownThresholdKey, keyErr.Error()); err != nil {
			log.Error(err, "Failed to set ValidationFailed for unknown threshold key")
		}
		return false
	}

	measured := collectJobMeasuredValues(ctx, r.Client, job)

	if missing := missingJobThresholdKeys(job.Spec.Thresholds, measured); len(missing) > 0 {
		if r.measurementTimedOut(job) {
			log.Info("Measurement timeout exceeded, failing threshold validation",
				"missingKeys", missing, "timeout", r.getMeasurementTimeout(job))
			if err := r.setJobValidationStatus(ctx, job, metav1.ConditionTrue, reasonMeasurementTimeout,
				fmt.Sprintf("Measurement data not available within %s for keys: %v",
					r.getMeasurementTimeout(job), missing)); err != nil {
				log.Error(err, "Failed to set ValidationFailed for measurement timeout")
			}
			return false
		}
		log.V(1).Info("Threshold configured but measurement data not yet available, requeueing",
			"missingKeys", missing)
		return true
	}

	violations, evalErr := threshold.EvaluateAll(job.Spec.Thresholds, measured)
	if evalErr != nil {
		// Unreachable when the upfront key check above passed, but fail loudly
		// rather than treating an evaluation error as a pass.
		log.Error(evalErr, "Threshold evaluation failed")
		if err := r.setJobValidationStatus(ctx, job, metav1.ConditionTrue, reasonUnknownThresholdKey, evalErr.Error()); err != nil {
			log.Error(err, "Failed to set ValidationFailed for threshold evaluation error")
		}
		return false
	}
	if len(violations) > 0 {
		v := violations[0]
		log.Info("Threshold check failed", "key", v.Key, "reason", v.Reason, "message", v.Message)
		if err := r.setJobValidationStatus(ctx, job, metav1.ConditionTrue, v.Reason, v.Message); err != nil {
			log.Error(err, "Failed to set ValidationFailed")
		}
		return false
	}

	if err := r.setJobValidationStatus(ctx, job, metav1.ConditionFalse, reasonThresholdsMet, "All performance thresholds satisfied"); err != nil {
		log.Error(err, "Failed to set ValidationFailed=False for threshold pass")
	}
	return false
}

// measurementTimedOut returns true if the Job has been in Succeeded state longer
// than the measurement timeout, meaning we've waited long enough for data.
func (r *JobReconciler) measurementTimedOut(job *nvcrev1alpha1.Job) bool {
	succeededCond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobSucceeded)
	if succeededCond == nil || succeededCond.Status != metav1.ConditionTrue {
		return false
	}
	return time.Since(succeededCond.LastTransitionTime.Time) > r.getMeasurementTimeout(job)
}

// maxAlgBandwidth returns the maximum algorithm bandwidth across all message sizes.
func maxAlgBandwidth(results []nvcrev1alpha1.BandwidthResult) float64 {
	var m float64
	for _, r := range results {
		bw := parseStallFloat(r.AlgBW)
		if bw > m {
			m = bw
		}
	}
	return m
}

// setJobValidationFailed sets the ValidationFailed condition independently of execution state.
// This mirrors setJobHardwareFailed — the condition is additive, not exclusive.
func (r *JobReconciler) setJobValidationStatus(ctx context.Context, job *nvcrev1alpha1.Job, status metav1.ConditionStatus, reason, message string) error {
	changed := false
	var flip *conditionFlipResult
	err := updateStatusWithRetry(ctx, r.Client, job, func(j *nvcrev1alpha1.Job) bool {
		flip = nil
		before := append([]metav1.Condition(nil), j.Status.Conditions...)
		if status == metav1.ConditionTrue && len(j.Status.FailedNodes) == 0 {
			j.Status.FailedNodes = noderesults.NodesWithFailureDetails(r.groupNodeNames(ctx, j), ReasonThresholdViolation, message)
		}
		c := meta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
			Type:               nvcrev1alpha1.JobValidationFailed,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: j.Generation,
		})
		if flips := conditionFlip(before, j.Status.Conditions, []string{nvcrev1alpha1.JobValidationFailed}); len(flips) > 0 {
			flip = &flips[0]
		}
		changed = changed || c
		return c
	})
	if err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}
	if flip != nil && flip.After.Present {
		switch {
		case flip.After.Status == metav1.ConditionTrue:
			r.warnf(job, flip.Condition.Reason, "%s", flip.Condition.Message)
		case !flip.Before.Present && flip.After.Status == metav1.ConditionFalse:
			r.eventf(job, corev1.EventTypeNormal, flip.Condition.Reason, "%s", flip.Condition.Message)
		}
	}
	if changed {
		logf.FromContext(ctx).Info("ValidationFailed condition set", "reason", reason)
	}
	return nil
}

// restartFromCheckpoint deletes the failed workload, increments the restart count,
// clears the workload reference, and requeues so that reconcileWorkload() will
// create a fresh workload from spec on the next loop.
func (r *JobReconciler) restartFromCheckpoint(ctx context.Context, job *nvcrev1alpha1.Job, ref *nvcrev1alpha1.WorkloadReference, adapter workload.Adapter) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Delete the failed workload
	obj := adapter.NewObject()
	ns := ref.Namespace
	if ns == "" {
		ns = job.Namespace
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, obj); err == nil {
		if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to delete workload for restart: %w", err)
		}
	}

	// Clear workload reference and increment restart count. WorkloadStartTime
	// is cleared with it: the replacement workload gets a fresh timeout and
	// stall budget, recorded when it is first observed running.
	job.Status.WorkloadRef = nil
	job.Status.WorkloadStartTime = nil
	job.Status.SchedulingBlockedSince = nil
	job.Status.SchedulingResumedTime = nil
	job.Status.RestartCount++

	// Reset stall detection: clear step state and reset StartTime so
	// the startup stall timeout starts fresh from the restart.
	if gm := findJobGoodputMeasurement(ctx, r.Client, job); gm != nil {
		gm.Status.LastStepTimestamp = nil
		gm.Status.AvgStepTimeSec = ""
		gm.Status.ApplicationStartTime = nil
		now := metav1.Now()
		gm.Status.StartTime = &now
		if err := r.Status().Update(ctx, gm); err != nil {
			log.Error(err, "Failed to reset stall detection state on GoodputMeasurement")
		}
	}

	maxRestarts := int32(0)
	if job.Spec.Checkpoint.MaxRestarts != nil {
		maxRestarts = *job.Spec.Checkpoint.MaxRestarts
	}

	log.Info("Restarting workload from checkpoint",
		"restartCount", job.Status.RestartCount,
		"maxRestarts", maxRestarts)

	// Stay InProgress with restart reason
	if err := r.setJobInProgress(ctx, job, "WorkloadRestarting",
		fmt.Sprintf("Restarting workload from checkpoint (restart %d/%d)",
			job.Status.RestartCount, maxRestarts), clearFailureLog); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Job status: %w", err)
	}

	// Delay before creating the new workload so the GoodputMeasurement
	// controller has time to read final training logs from the terminating
	// pods. Use 2× the goodput sampleInterval as the grace period.
	grace := 30 * time.Second
	if job.Spec.GoodputMeasurement != nil && job.Spec.GoodputMeasurement.SampleInterval != nil {
		grace = 2 * job.Spec.GoodputMeasurement.SampleInterval.Duration
	}

	// Next reconcile: reconcileWorkload() → no workloadRef → createWorkloadFromSpec()
	return ctrl.Result{RequeueAfter: grace}, nil
}

// setJobInProgress sets the Job status to InProgress. Optional extra status
// mutations are applied inside the same retry-on-conflict write as the
// condition, so they are re-applied to a fresh object on 409 and never lost.
func (r *JobReconciler) setJobInProgress(ctx context.Context, job *nvcrev1alpha1.Job, reason, message string, extra ...func(*nvcrev1alpha1.Job) bool) error {
	return r.setExclusiveCondition(ctx, job, nvcrev1alpha1.JobInProgress, reason, message, extra...)
}

// setJobSucceeded sets the Job status to Succeeded and clears evidence from
// an attempted run that succeeded after retrying.
func (r *JobReconciler) setJobSucceeded(ctx context.Context, job *nvcrev1alpha1.Job, reason, message string) error {
	return r.setExclusiveCondition(ctx, job, nvcrev1alpha1.JobSucceeded, reason, message, clearFailureLog)
}

// clearFailureLog drops a provisional failure record when the workload
// succeeds or restarts from a checkpoint.
func clearFailureLog(j *nvcrev1alpha1.Job) bool {
	if j.Status.FailureLog == nil {
		return false
	}
	j.Status.FailureLog = nil
	return true
}

// setJobFailed sets the Job status to Failed and captures failure logs.
//
// Both captureFailureLog and FailedNodes are set inside the updateStatusWithRetry
// closure (via the extra function passed to setExclusiveStatusCondition) so that
// on a 409 conflict the retry re-applies them to the freshly-fetched object.
// Setting them on the stale object before the closure would cause them to be
// silently discarded whenever the API server returns a conflict.
func (r *JobReconciler) setJobFailed(ctx context.Context, job *nvcrev1alpha1.Job, reason, message string) error {
	changed, transition, err := setExclusiveStatusConditionUnless(ctx, r.Client, job,
		func(j *nvcrev1alpha1.Job) *[]metav1.Condition { return &j.Status.Conditions },
		[]string{
			nvcrev1alpha1.JobInProgress,
			nvcrev1alpha1.JobSucceeded,
			nvcrev1alpha1.JobFailed,
		},
		nvcrev1alpha1.JobFailed, reason, message,
		r.isTerminalState,
		func(j *nvcrev1alpha1.Job) bool {
			c := r.captureFailureLog(ctx, j)
			if len(j.Status.FailedNodes) == 0 {
				j.Status.FailedNodes = noderesults.NodesWithFailureDetails(r.groupNodeNames(ctx, j), ReasonWorkloadFailed, message)
				c = true
			}
			return c
		},
	)
	if err != nil {
		return err
	}
	if transition != nil {
		r.eventf(job, transitionEventType(transition.NewTrueType, nvcrev1alpha1.JobFailed),
			transition.Condition.Reason, "%s", transition.Condition.Message)
	}
	if changed {
		logf.FromContext(ctx).Info("Job status updated", "status", nvcrev1alpha1.JobFailed, "reason", reason)
	}
	return nil
}

// failureLogTailLines is the number of log lines requested from a failed pod.
//
// This was 30, which is right for a workload whose last line is the error, and
// wrong for one that prints a structured document. dcgmi diag --json ends with
// closing braces and a metadata block, so 30 lines of a failed run stored 392
// bytes ending in "status" : "Pass" and named no failing test. Measured against
// dcgm 4.5.2 on an A100.
const failureLogTailLines = 800

// failureLogMaxBytes caps what is stored in Job.status.failureLog.tail. The
// requested lines are usually well inside this; the cap only guards a workload
// that prints very long lines.
const failureLogMaxBytes = 32 * 1024

// readLogTail returns the last max bytes of r.
//
// The byte cap has to trim from the front, keeping the end of the stream.
// Reading the first max bytes instead would drop the most recent output, which
// is the part a failure record needs.
func readLogTail(r io.Reader, max int) (string, error) {
	buf := make([]byte, 0, max)
	chunk := make([]byte, 32*1024)
	for {
		n, readErr := r.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			if len(buf) > max {
				buf = append(buf[:0], buf[len(buf)-max:]...)
			}
		}
		if readErr == io.EOF {
			return string(buf), nil
		}
		if readErr != nil {
			return string(buf), readErr
		}
	}
}

func canCaptureFailureLog(job *nvcrev1alpha1.Job) bool {
	prior := job.Status.FailureLog
	return prior == nil || (prior.Tail == "" && prior.ContainerID != "")
}

// matchesFailureLogTermination limits recovery to the original container
// attempt. The name of a pod can survive several container restarts.
func matchesFailureLogTermination(prior *nvcrev1alpha1.FailureLog, podName, containerID string) bool {
	return prior == nil || (prior.PodName == podName && prior.ContainerID != "" && prior.ContainerID == containerID)
}

// storeFailureLog keeps the first exit metadata. Recheck identity here
// because a status write can retry against a fresh Job.
func storeFailureLog(job *nvcrev1alpha1.Job, candidate *nvcrev1alpha1.FailureLog) bool {
	if candidate == nil {
		return false
	}
	prior := job.Status.FailureLog
	if prior == nil {
		job.Status.FailureLog = candidate
		return true
	}
	if prior.Tail != "" || candidate.Tail == "" ||
		!matchesFailureLogTermination(prior, candidate.PodName, candidate.ContainerID) {
		return false
	}
	prior.Tail = candidate.Tail
	return true
}

// captureFailureLog finds the pod that caused the failure and stores its last
// N log lines in job.Status.FailureLog. It reports whether the record changed.
func (r *JobReconciler) captureFailureLog(ctx context.Context, job *nvcrev1alpha1.Job) bool {
	log := logf.FromContext(ctx)
	if r.Clientset == nil || !canCaptureFailureLog(job) {
		return false
	}

	// The Job's workload pods, from the cache through the job index.
	pods, err := newPodReader(r.Client, r.APIReader).JobPods(ctx, job.Namespace, job.Name)
	if err != nil {
		log.V(1).Info("Failed to list pods for failure log capture", "error", err)
		return false
	}
	launchers, err := launcherPods(ctx, r.Client, r.APIReader, job)
	if err != nil {
		log.V(1).Info("Failed to list launcher pods for failure log capture", "error", err)
		return false
	}
	// Launchers first: FinishedAt has one-second precision, the workers' sshd
	// usually exits in the same second as the launcher, and failedContainerOf
	// keeps the first container on a tie.
	pods = append(launchers, pods...)

	prior := job.Status.FailureLog
	failedPod, failedContainer := failedContainerOf(pods, prior)
	if failedPod != nil && storeFailureLog(job, r.readFailureLog(ctx, failedPod, failedContainer, false)) {
		return true
	}
	if prior != nil {
		// The observed worker may still expose its exit only in lastState.
		// Keep its metadata if neither the current nor previous log is readable.
		return storeFailureLog(job, r.previousWorkerFailureLog(ctx, pods, metav1.Time{}, prior))
	}
	// Record why there is no log rather than leaving the field unset. A Job whose
	// pod was reaped before the failure was recorded (backoff limit exceeded, for
	// example) would otherwise carry no diagnostics at all, and the operator would
	// see a failed Job with nothing to read.
	reason := "NoTerminatedContainer"
	tail := "pods for this Job were found, but none had a container terminated with a non-zero exit code"
	if len(pods) == 0 {
		reason = "PodNotFound"
		tail = "no pods for this Job were found when the failure was recorded; the pod was most likely deleted before its logs could be read"
	}
	job.Status.FailureLog = &nvcrev1alpha1.FailureLog{Reason: reason, Tail: tail}
	log.Info("No failed pod available for failure log capture", "reason", reason)
	return true
}

// JobSet labels every pod with the names of its JobSet and replicatedJob. The
// JobSet is named after the workload.
const (
	jobSetNameLabel        = "jobset.sigs.k8s.io/jobset-name"
	replicatedJobNameLabel = "jobset.sigs.k8s.io/replicatedjob-name"
)

// launcherPods lists the MPI launcher pods of the Job's workload. They need a
// lookup of their own: the nvcre.nvidia.com/job label is injected only into
// the worker replicatedJob (see workerTargetJob in pkg/workload), so the
// launcher, whose log is the diagnosis when an MPI run fails or times out, is
// not among the pods that label selects, and the manager's cache does not hold
// it. They are read live through podread.WorkloadPods (ADR-102). The launcher
// pod cache backs only the watch.
//
// Only pods of the current workload are returned. restartFromCheckpoint
// deletes the workload and creates its replacement under the same name, and
// the old pods are garbage-collected in the background, so a launcher that
// failed before the restart can still match the labels and would otherwise be
// reported for the replacement. The pods carry no reference to the TrainJob,
// and the JobSet UID they do carry (jobset.sigs.k8s.io/jobset-uid) cannot be
// checked without read access to JobSets, which the controller does not have.
// The creation time tells the generations apart instead: every pod of the
// current workload was created after it, and the old pods before the old
// workload was deleted, at least the restart grace period earlier. A workload
// that is already gone leaves nothing to compare against, so its pods are kept.
//
// A pod carrying the DisruptionTarget condition is left out as well. The
// launcher Job's podFailurePolicy (launcherPodFailurePolicy in pkg/platform)
// ignores such a failure and replaces the pod without counting it, so an
// evicted or preempted launcher did not decide the run, and recording it would
// keep it as the failure cause if the replacement later failed: a record
// with a captured tail is kept through terminal failure.
func launcherPods(ctx context.Context, cached, live client.Reader, job *nvcrev1alpha1.Job) ([]corev1.Pod, error) {
	ref := job.Status.WorkloadRef
	if ref == nil {
		return nil, nil
	}
	ns := ref.Namespace
	if ns == "" {
		ns = job.Namespace
	}
	launchers, err := newPodReader(cached, live).WorkloadPods(ctx, ns, ref.Name, workload.LauncherJobName)
	if err != nil {
		return nil, err
	}
	counted := launchers[:0]
	for i := range launchers {
		if !isDisruptionTarget(&launchers[i]) {
			counted = append(counted, launchers[i])
		}
	}
	if len(counted) == 0 {
		return nil, nil
	}

	adapter, err := workload.ForSpec(&job.Spec.Workload)
	if err != nil {
		return nil, err
	}
	current := adapter.NewObject()
	if err := cached.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, current); err != nil {
		if apierrors.IsNotFound(err) {
			return counted, nil
		}
		return nil, err
	}
	created := current.GetCreationTimestamp()
	pods := counted[:0]
	for i := range counted {
		if !counted[i].CreationTimestamp.Before(&created) {
			pods = append(pods, counted[i])
		}
	}
	return pods, nil
}

// isDisruptionTarget reports whether the pod carries DisruptionTarget=True,
// the condition the launcher Job's podFailurePolicy ignores.
func isDisruptionTarget(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// launcherFailureLog returns the failure record of the workload's MPI launcher
// if a launcher pod has failed and its log excerpt is still missing.
//
// It runs while the workload still reports running, because the record cannot
// wait for the workload to fail. When the launcher Job fails, JobSet deletes
// it, and its pods with it, before the TrainJob turns Failed: Mokka measured
// the failed launcher pod gone about half a second after it failed, so the
// capture in setJobFailed found only the workers and named none of them (issue
// #498). The launcher pod watch in SetupWithManager brings the reconcile here
// as soon as the pod fails.
func (r *JobReconciler) launcherFailureLog(ctx context.Context, job *nvcrev1alpha1.Job) *nvcrev1alpha1.FailureLog {
	if r.Clientset == nil || !canCaptureFailureLog(job) {
		return nil
	}
	pods, err := launcherPods(ctx, r.Client, r.APIReader, job)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Failed to list launcher pods for failure log capture", "error", err)
		return nil
	}
	pod, container := failedContainerOf(pods, job.Status.FailureLog)
	if pod == nil {
		return nil
	}
	return r.readFailureLog(ctx, pod, container, false)
}

// runningFailureLog collects evidence before the batch Job can remove the
// pod. For a workload with an MPI launcher, keep the launcher as the source
// of early evidence. For an OnFailure worker, the next restart replaces
// LastTerminationState and its previous log.
func (r *JobReconciler) runningFailureLog(ctx context.Context, job *nvcrev1alpha1.Job, workloadCreated metav1.Time) *nvcrev1alpha1.FailureLog {
	if r.Clientset == nil || !canCaptureFailureLog(job) {
		return nil
	}
	launcherLog := r.launcherFailureLog(ctx, job)
	if launcherLog != nil || workload.HasLauncherTarget(&job.Spec.Workload) {
		return launcherLog
	}
	pods, err := newPodReader(r.Client, r.APIReader).JobPods(ctx, job.Namespace, job.Name)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Failed to list retrying pods for failure capture", "error", err)
		return nil
	}
	return r.previousWorkerFailureLog(ctx, pods, workloadCreated, job.Status.FailureLog)
}

func (r *JobReconciler) previousWorkerFailureLog(ctx context.Context, pods []corev1.Pod, workloadCreated metav1.Time, prior *nvcrev1alpha1.FailureLog) *nvcrev1alpha1.FailureLog {
	var firstPod *corev1.Pod
	var firstContainer *corev1.ContainerStatus
	for i := range pods {
		pod := &pods[i]
		if pod.Spec.RestartPolicy != corev1.RestartPolicyOnFailure ||
			pod.CreationTimestamp.Before(&workloadCreated) || isDisruptionTarget(pod) {
			continue
		}
		for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
			for j := range statuses {
				status := &statuses[j]
				term := status.LastTerminationState.Terminated
				if term == nil || term.ExitCode == 0 ||
					!matchesFailureLogTermination(prior, pod.Name, term.ContainerID) {
					continue
				}
				if firstContainer == nil || failsBefore(term, firstContainer.LastTerminationState.Terminated) {
					firstPod, firstContainer = pod, status
				}
			}
		}
	}
	if firstPod == nil {
		return nil
	}
	return r.readFailureLog(ctx, firstPod, firstContainer, true)
}

// readFailureLog returns the failure record of one failed container, with the
// tail of its log. An unavailable log leaves the tail empty for a later retry.
// A clean read with no bytes records that the container produced no output.
func (r *JobReconciler) readFailureLog(ctx context.Context, pod *corev1.Pod, container *corev1.ContainerStatus, previous bool) *nvcrev1alpha1.FailureLog {
	log := logf.FromContext(ctx)
	terminated := container.State.Terminated
	if previous {
		terminated = container.LastTerminationState.Terminated
	}
	fl := &nvcrev1alpha1.FailureLog{
		PodName:     pod.Name,
		NodeName:    pod.Spec.NodeName,
		ExitCode:    terminated.ExitCode,
		Reason:      terminated.Reason,
		ContainerID: terminated.ContainerID,
	}

	// Fetch tail of logs from the failed container.
	tailLines := int64(failureLogTailLines)
	logOpts := &corev1.PodLogOptions{
		Container: container.Name,
		TailLines: &tailLines,
		Previous:  previous,
	}
	req := r.Clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, logOpts)
	stream, err := podlogs.OpenStream(ctx, req)
	if err != nil {
		log.V(1).Info("Failed to stream pod logs for failure capture", "pod", pod.Name, "error", err)
		return fl
	}
	defer stream.Close() //nolint:errcheck

	tail, err := readLogTail(stream, failureLogMaxBytes)
	fl.Tail = tail
	if err != nil {
		log.V(1).Info("Failed to read pod logs", "pod", pod.Name, "error", err)
	} else if tail == "" {
		fl.Tail = "the failed container produced no log output"
	}
	log.Info("Captured failure log", "pod", pod.Name, "node", pod.Spec.NodeName,
		"exitCode", fl.ExitCode, "bytes", len(tail))
	return fl
}

// failedContainerOf picks the container whose failure the Job reports. With
// no prior observation, it prefers an OOMKilled container, then the one that
// terminated non-zero earliest. Order matters because the failure is recorded
// while the rest of the workload is being torn down: when an MPI launcher
// fails, JobSet stops the workers, and a worker whose sshd exits non-zero on
// the way down must not be reported in place of the launcher, which stopped
// first. List order is not a substitute; it carries no meaning.
//
// Init containers count too. Under KAI the launcher's wait for the workers
// runs in an init container (launcherWaitScript), and with restartPolicy
// Never its failure ends the pod there, so its log, which names the worker
// that never answered, is the diagnosis.
func failedContainerOf(pods []corev1.Pod, prior *nvcrev1alpha1.FailureLog) (*corev1.Pod, *corev1.ContainerStatus) {
	var failedPod *corev1.Pod
	var failedContainer *corev1.ContainerStatus
	for i := range pods {
		pod := &pods[i]
		for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
			for j := range statuses {
				cs := &statuses[j]
				term := cs.State.Terminated
				if term == nil || term.ExitCode == 0 ||
					!matchesFailureLogTermination(prior, pod.Name, term.ContainerID) {
					continue
				}
				if failedContainer == nil || failsBefore(term, failedContainer.State.Terminated) {
					failedPod = pod
					failedContainer = cs
				}
			}
		}
	}
	return failedPod, failedContainer
}

// failsBefore reports whether termination a outranks b as the Job's failure:
// OOMKilled over any other reason, then the earlier finish. A zero FinishedAt
// sorts last, so a recorded time always wins over a missing one.
func failsBefore(a, b *corev1.ContainerStateTerminated) bool {
	if aOOM, bOOM := a.Reason == "OOMKilled", b.Reason == "OOMKilled"; aOOM != bOOM {
		return aOOM
	}
	switch {
	case a.FinishedAt.IsZero():
		return false
	case b.FinishedAt.IsZero():
		return true
	default:
		return a.FinishedAt.Before(&b.FinishedAt)
	}
}

// setJobHardwareFailed sets the HardwareFailed condition and records the failed nodes.
// This condition is independent of job execution state (InProgress/Succeeded/Failed).
//
// unparam is silenced on reason: production has one caller and it always passes
// ReasonHardwareFailureDetected. The parameter is kept so this setter mirrors
// setJobValidationStatus, whose reason genuinely varies, and so the reason the
// ADR-080 verdict hook emits is always the one the caller wrote.
//
//nolint:unparam
func (r *JobReconciler) setJobHardwareFailed(ctx context.Context, job *nvcrev1alpha1.Job, reason, message string, failedNodes []nvcrev1alpha1.FailedNode) error {
	log := logf.FromContext(ctx)

	// Whether this is the first hardware failure is evaluated against the state
	// this attempt observed, so it is recomputed inside the retry rather than
	// captured from a possibly-stale read.
	var isFirstFailure, changed bool
	var flip *conditionFlipResult
	err := updateStatusWithRetry(ctx, r.Client, job, func(j *nvcrev1alpha1.Job) bool {
		flip = nil
		before := append([]metav1.Condition(nil), j.Status.Conditions...)
		isFirstFailure = len(j.Status.FailedNodes) == 0 && len(failedNodes) > 0
		j.Status.FailedNodes = failedNodes

		// Set HardwareFailed independently — it is not exclusive with the
		// InProgress/Succeeded/Failed set.
		c := meta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
			Type:               nvcrev1alpha1.JobHardwareFailed,
			Status:             metav1.ConditionTrue,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: j.Generation,
		})
		if flips := conditionFlip(before, j.Status.Conditions, []string{nvcrev1alpha1.JobHardwareFailed}); len(flips) > 0 {
			flip = &flips[0]
		}
		changed = changed || c
		return c
	})
	if err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}
	if flip != nil && flip.After.Present && flip.After.Status == metav1.ConditionTrue {
		r.warnf(job, flip.Condition.Reason, "%s", flip.Condition.Message)
	}

	if changed {
		// Record metrics
		workflow := job.Labels["nvcre.nvidia.com/workflow"]
		nodeNames := noderesults.FailedNodeNames(failedNodes)
		if isFirstFailure {
			recordFirstHardwareFailure(job.Namespace, job.Name, workflow)
		}
		recordHardwareFailure(job.Namespace, job.Name, workflow, nodeNames)

		log.Info("Hardware failure condition set",
			"failedNodes", nodeNames,
			"totalFailedNodes", len(failedNodes))
	}
	return nil
}

// isTerminalState checks if the job is in a terminal state (Succeeded or Failed).
// Note: HardwareFailed is NOT a terminal state - job execution continues regardless of hardware failures.
func (r *JobReconciler) isTerminalState(job *nvcrev1alpha1.Job) bool {
	succeededCond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobSucceeded)
	if succeededCond != nil && succeededCond.Status == metav1.ConditionTrue {
		return true
	}

	failedCond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobFailed)
	if failedCond != nil && failedCond.Status == metav1.ConditionTrue {
		return true
	}

	return false
}

// checkNodeHealth evaluates node health for the job using the configured detector.
// Node health evaluation is parallelized for performance with large node counts.
// The failed nodes list is additive - nodes that recover are NOT removed from the list.
func (r *JobReconciler) checkNodeHealth(ctx context.Context, job *nvcrev1alpha1.Job) (ctrl.Result, error) { //nolint:unparam
	startTime := time.Now()
	log := logf.FromContext(ctx)

	if job.Spec.NodeHealthMonitor == nil || job.Spec.NodeHealthMonitor.CEL == nil {
		return ctrl.Result{}, nil
	}

	// Get or compile the CEL detector — cache by expression string to avoid
	// recompiling on every reconcile (cel.NewEnv + compile + link is expensive).
	expr := job.Spec.NodeHealthMonitor.CEL.Expression
	r.detectorCacheMu.Lock()
	if r.detectorCache == nil {
		r.detectorCache = make(map[string]*cel.Detector)
	}
	detector, ok := r.detectorCache[expr]
	if !ok {
		var err error
		detector, err = cel.NewDetector(expr)
		if err != nil {
			r.detectorCacheMu.Unlock()
			return ctrl.Result{}, fmt.Errorf("failed to create CEL detector: %w", err)
		}
		r.detectorCache[expr] = detector
	}
	r.detectorCacheMu.Unlock()

	// Discover nodes running the job's workload via nvcre.nvidia.com/job label
	nodeNames, err := r.NodeDiscoverer.DiscoverNodesForJob(ctx, job.Namespace, job.Name)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to discover nodes: %w", err)
	}

	if len(nodeNames) == 0 {
		log.V(1).Info("No nodes found running workload pods", "job", job.Name)
		return ctrl.Result{}, nil
	}

	log.V(1).Info("Starting node health evaluation", "nodeCount", len(nodeNames))

	// Fetch all nodes in parallel
	nodes, errs := r.NodeDiscoverer.GetNodes(ctx, nodeNames)
	for _, fetchErr := range errs {
		log.Error(fetchErr, "Failed to get node")
	}

	// Evaluate node health in parallel using goroutines
	// CEL evaluation is deterministic and CPU-bound, so parallelization improves performance
	type nodeResult struct {
		nodeName string
		failed   bool
		reason   string
		message  string
	}

	var (
		resultsCh = make(chan nodeResult, len(nodes))
		wg        sync.WaitGroup
	)

	for _, node := range nodes {
		wg.Add(1)
		go func(n *corev1.Node) {
			defer wg.Done()

			result, evalErr := detector.Detect(ctx, n)
			if evalErr != nil {
				log.Error(evalErr, "Failed to evaluate node health", "node", n.Name)
				return
			}

			if result.Failed {
				resultsCh <- nodeResult{
					nodeName: n.Name,
					failed:   true,
					reason:   result.Reason,
					message:  result.Message,
				}
			}
		}(node)
	}

	// Close channel when all goroutines complete
	go func() {
		wg.Wait()
		close(resultsCh)
	}()

	// Collect newly detected failed nodes, keeping each node's own message.
	//
	// The detector evaluates one node at a time and returns why that node
	// failed, so this is real per-node evidence rather than a group-scoped
	// guess. Flattening it to names and re-deriving one constant would discard
	// the only per-node attribution the system produces (ADR-099). Nodes whose
	// detector supplied no message fall back to the constant.
	var newFailedNodes []string
	detectorMessages := make(map[string]string)
	for result := range resultsCh {
		if result.failed {
			log.Info("Hardware failure detected on node",
				"node", result.nodeName,
				"reason", result.reason,
				"message", result.message)
			newFailedNodes = append(newFailedNodes, result.nodeName)
			if result.message != "" {
				detectorMessages[result.nodeName] = result.message
			}
		}
	}

	// Record metrics for node health check
	duration := time.Since(startTime).Seconds()
	observeNodeHealthCheckDuration(job.Namespace, job.Name, job.Labels["nvcre.nvidia.com/workflow"], duration)
	recordNodesEvaluated(job.Namespace, job.Name, job.Labels["nvcre.nvidia.com/workflow"], len(nodes))

	log.V(1).Info("Node health evaluation complete",
		"nodesEvaluated", len(nodes),
		"newFailuresDetected", len(newFailedNodes),
		"duration_seconds", duration)

	// Merge with existing failed nodes (additive - nodes that recover stay in the list)
	// This ensures flappy nodes only appear once and recovered nodes aren't removed.
	// CEL-detected failures are attributed to ReasonHardwareFailureDetected.
	incoming := noderesults.NodesWithPerNodeDetails(newFailedNodes, ReasonHardwareFailureDetected,
		func(name string) string {
			if msg := detectorMessages[name]; msg != "" {
				return msg
			}
			return defaultNodeHealthFailureMessage
		})
	allFailedNodes, hasNewFailures := mergeFailedNodes(job.Status.FailedNodes, incoming)

	// Only update if there are actual new failures (deep comparison, not just length)
	if hasNewFailures {
		message := fmt.Sprintf("Hardware failure detected on node(s): %v", noderesults.FailedNodeNames(allFailedNodes))
		if err := r.setJobHardwareFailed(ctx, job, ReasonHardwareFailureDetected, message, allFailedNodes); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to set HardwareFailed condition: %w", err)
		}
	}

	return ctrl.Result{}, nil
}

// mergeFailedNodes merges newly detected FailedNode entries into the existing
// list, deduplicating by the (name, reason) pair and sorting the result. Existing
// entries are preserved (nodes are never removed from the list). Returns the
// merged list and a boolean indicating whether any new (name, reason) attribution
// was added — so a new reason for an already-listed node still counts as a new
// failure.
//
// Entries arrive already built so each can carry its own message; building them
// here from a name list and one constant is what discarded per-node detector
// output before ADR-099.
func mergeFailedNodes(existing, incoming []nvcrev1alpha1.FailedNode) ([]nvcrev1alpha1.FailedNode, bool) {
	existingSet := make(map[[2]string]struct{}, len(existing))
	for _, fn := range existing {
		existingSet[[2]string{fn.Name, string(fn.Reason)}] = struct{}{}
	}

	hasNewFailures := false
	for _, fn := range incoming {
		if fn.Name == "" {
			continue
		}
		if _, exists := existingSet[[2]string{fn.Name, string(fn.Reason)}]; !exists {
			hasNewFailures = true
		}
	}

	merged := sortMergedFailedNodes(existing, incoming)
	return merged, hasNewFailures
}

// groupNodeNames returns the deduped, sorted names of the nodes this Job ran on.
//
// The group-nodes annotation is the answer whenever the Workflow controller
// picked the nodes, which it does in every placement mode but Unpinned. Under
// Unpinned there is nothing to annotate at creation time, because the scheduler
// has not placed anything yet, so the names are read back off the Job's own pods.
//
// The fallback is a live read rather than a cached snapshot on purpose. The
// alternative is for the Workflow controller to patch the annotation once it
// observes placement, which makes two controllers write the same object and
// freezes an answer that is stale as soon as a pod reschedules. Reading at the
// moment the question is asked, in the controller that owns the question, has
// neither problem.
//
// Returns nil when nothing is known, which is the honest answer for a Job whose
// pods were never bound: callers record no failed nodes rather than a wrong one.
func (r *JobReconciler) groupNodeNames(ctx context.Context, job *nvcrev1alpha1.Job) []string {
	raw := job.Annotations["nvcre.nvidia.com/group-nodes"]
	if raw == "" {
		if r.NodeDiscoverer == nil {
			return nil
		}
		names, err := r.NodeDiscoverer.DiscoverPlacedNodesForJob(ctx, job.Namespace, job.Name)
		if err != nil {
			logf.FromContext(ctx).V(1).Info("Could not discover nodes for failure attribution",
				"job", job.Name, "error", err)
			return nil
		}
		return names
	}
	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	var nodes []string
	for _, p := range parts {
		n := strings.TrimSpace(p)
		if n == "" {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		nodes = append(nodes, n)
	}
	sort.Strings(nodes)
	return nodes
}

// setExclusiveCondition sets a job execution condition to True and all other execution conditions to False.
// This ensures only one of InProgress/Succeeded/Failed is True at any given time.
// Note: HardwareFailed is NOT part of this exclusive set - it's independent.
func (r *JobReconciler) setExclusiveCondition(ctx context.Context, job *nvcrev1alpha1.Job, conditionType, reason, message string, extra ...func(*nvcrev1alpha1.Job) bool) error {
	// Only job execution states are mutually exclusive; HardwareFailed is set
	// independently and must not be cleared here.
	// Recheck terminality after conflict refetch, not just at reconcile entry.
	// A Workflow timeout may have won while this reconcile observed the workload.
	changed, transition, err := setExclusiveStatusConditionUnless(ctx, r.Client, job,
		func(j *nvcrev1alpha1.Job) *[]metav1.Condition { return &j.Status.Conditions },
		[]string{
			nvcrev1alpha1.JobInProgress,
			nvcrev1alpha1.JobSucceeded,
			nvcrev1alpha1.JobFailed,
		},
		conditionType, reason, message,
		r.isTerminalState,
		extra...,
	)
	if err != nil {
		return err
	}
	if transition != nil {
		r.eventf(job, transitionEventType(transition.NewTrueType, nvcrev1alpha1.JobFailed),
			transition.Condition.Reason, "%s", transition.Condition.Message)
	}

	if changed {
		logf.FromContext(ctx).Info("Job status updated", "status", conditionType, "reason", reason)
	}
	return nil
}

// getWorkloadName returns the name of the workload for a given Job
func (r *JobReconciler) getWorkloadName(job *nvcrev1alpha1.Job) string {
	return naming.Truncate(job.Name+"-workload", naming.MaxWorkloadNameLen)
}

// getGoodputMeasurementName returns the name of the auto-created GoodputMeasurement for a given Job
func (r *JobReconciler) getGoodputMeasurementName(job *nvcrev1alpha1.Job) string {
	return goodputMeasurementName(job.Name)
}

// goodputMeasurementName is the name of the GoodputMeasurement the Job
// controller creates for the Job named jobName.
func goodputMeasurementName(jobName string) string {
	return naming.Truncate(jobName+"-goodput", naming.MaxK8sNameLen)
}

// bandwidthMeasurementName is the name of the BandwidthMeasurement the Job
// controller creates for the Job named jobName.
func bandwidthMeasurementName(jobName string) string {
	return naming.Truncate(jobName+"-bandwidth", naming.MaxK8sNameLen)
}

// getOwnerWorkflow returns the parent Workflow for a Job by looking up its OwnerReference.
// Measurements are owned by the Workflow (not the Job) so they survive iteration restarts.
func (r *JobReconciler) getOwnerWorkflow(ctx context.Context, job *nvcrev1alpha1.Job) *nvcrev1alpha1.Workflow {
	for _, ref := range job.OwnerReferences {
		if ref.Kind == "Workflow" {
			wf := &nvcrev1alpha1.Workflow{}
			if err := r.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: job.Namespace}, wf); err == nil {
				return wf
			}
		}
	}
	return nil
}

// ensureGoodputMeasurement creates a GoodputMeasurement child resource if the Job has
// spec.goodputMeasurement configured and the resource doesn't already exist.
func (r *JobReconciler) ensureGoodputMeasurement(ctx context.Context, job *nvcrev1alpha1.Job) error {
	if job.Spec.GoodputMeasurement == nil {
		return nil
	}

	log := logf.FromContext(ctx)
	gmName := r.getGoodputMeasurementName(job)

	existing := &nvcrev1alpha1.GoodputMeasurement{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: job.Namespace, Name: gmName}, existing); err == nil {
		if measuresJob(existing, job) {
			return nil
		}
		// The measurement of an earlier Job of the same name, which outlives
		// its Job because the Workflow owns it (see ensureBandwidthMeasurement
		// for when a Job is still replaced under its name). The
		// GoodputMeasurement controller never re-measures a Complete one, so
		// left in place it would stand in for this Job in thresholds and stall
		// detection. Replace it, as ensureBandwidthMeasurement does; the next
		// reconcile creates the new one once it is gone.
		if existing.DeletionTimestamp.IsZero() {
			log.Info("Replacing GoodputMeasurement of an earlier Job with the same name", "name", gmName)
			if err := r.Delete(ctx, existing, client.Preconditions{UID: new(existing.UID)}); err != nil &&
				!apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return fmt.Errorf("failed to delete stale GoodputMeasurement: %w", err)
			}
		}
		return nil
	}

	apiGroup := "nvcre.nvidia.com"
	gm := &nvcrev1alpha1.GoodputMeasurement{
		Name:      gmName,
		Namespace: job.Namespace,
		Labels: map[string]string{
			labelManagedBy: managedByValue,
			labelJobKey:    job.Name,
		},
		Annotations: map[string]string{annotationJobUID: string(job.UID)},
		Spec: nvcrev1alpha1.GoodputMeasurementSpec{
			JobRef: corev1.TypedLocalObjectReference{
				APIGroup: &apiGroup,
				Kind:     kindJob,
				Name:     job.Name,
			},
			LogProfileRef:  job.Spec.GoodputMeasurement.LogProfileRef,
			SampleInterval: job.Spec.GoodputMeasurement.SampleInterval,
		},
	}

	// Own by Workflow so measurements survive iteration restarts (Job deletion).
	// Fall back to Job ownership if the Workflow is not found.
	if wf := r.getOwnerWorkflow(ctx, job); wf != nil {
		if err := controllerutil.SetControllerReference(wf, gm, r.Scheme); err != nil {
			return fmt.Errorf("failed to set owner reference on GoodputMeasurement: %w", err)
		}
	} else {
		if err := controllerutil.SetControllerReference(job, gm, r.Scheme); err != nil {
			return fmt.Errorf("failed to set owner reference on GoodputMeasurement: %w", err)
		}
	}

	log.Info("Creating GoodputMeasurement", "name", gmName)
	if err := r.Create(ctx, gm); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("failed to create GoodputMeasurement: %w", err)
	}

	return nil
}

func (r *JobReconciler) ensureBandwidthMeasurement(ctx context.Context, job *nvcrev1alpha1.Job) error {
	if job.Spec.BandwidthMeasurement == nil {
		return nil
	}

	log := logf.FromContext(ctx)
	bmName := bandwidthMeasurementName(job.Name)

	existing := &nvcrev1alpha1.BandwidthMeasurement{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: job.Namespace, Name: bmName}, existing); err == nil {
		if measuresJob(existing, job) {
			return nil
		}
		// The measurement of an earlier Job of the same name. The Workflow
		// owns measurements, so they outlive their Job. A group retry no
		// longer causes this: each attempt's Job has its own name
		// (getGroupJobName), and retirePreviousAttempts deletes the earlier
		// attempts' measurements. A Job can still be replaced under its name,
		// as when a controller from before attempt-indexed names relaunched a
		// retried group, or a Workflow is recreated under the same name before
		// its old measurements are collected. Left in place the measurement
		// would stand in for this Job's, so replace it; the next reconcile
		// creates the new one once it is gone.
		if existing.DeletionTimestamp.IsZero() {
			log.Info("Replacing BandwidthMeasurement of an earlier Job with the same name", "name", bmName)
			if err := r.Delete(ctx, existing, client.Preconditions{UID: new(existing.UID)}); err != nil &&
				!apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return fmt.Errorf("failed to delete stale BandwidthMeasurement: %w", err)
			}
		}
		return nil
	}

	apiGroup := "nvcre.nvidia.com"
	labels := map[string]string{
		labelManagedBy: managedByValue,
		labelJobKey:    job.Name,
	}
	// Capture the workflow once so recording and cleanup use the same label after
	// the Job may already have been removed.
	if workflow := job.Labels[labelWorkflowTracking]; workflow != "" {
		labels[labelWorkflowTracking] = workflow
	}
	bm := &nvcrev1alpha1.BandwidthMeasurement{
		Name:        bmName,
		Namespace:   job.Namespace,
		Labels:      labels,
		Annotations: map[string]string{annotationJobUID: string(job.UID)},
		Spec: nvcrev1alpha1.BandwidthMeasurementSpec{
			JobRef: corev1.TypedLocalObjectReference{
				APIGroup: &apiGroup,
				Kind:     kindJob,
				Name:     job.Name,
			},
			LogProfileRef:  job.Spec.BandwidthMeasurement.LogProfileRef,
			SampleInterval: job.Spec.BandwidthMeasurement.SampleInterval,
			TestType:       job.Spec.BandwidthMeasurement.TestType,
		},
	}

	// Own by Workflow so measurements survive iteration restarts (Job deletion).
	if wf := r.getOwnerWorkflow(ctx, job); wf != nil {
		if err := controllerutil.SetControllerReference(wf, bm, r.Scheme); err != nil {
			return fmt.Errorf("failed to set owner reference on BandwidthMeasurement: %w", err)
		}
	} else {
		if err := controllerutil.SetControllerReference(job, bm, r.Scheme); err != nil {
			return fmt.Errorf("failed to set owner reference on BandwidthMeasurement: %w", err)
		}
	}

	log.Info("Creating BandwidthMeasurement", "name", bmName)
	if err := r.Create(ctx, bm); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("failed to create BandwidthMeasurement: %w", err)
	}

	return nil
}

// eventf emits an event if the Recorder is configured.
func (r *JobReconciler) eventf(obj runtime.Object, eventType, reason, messageFmt string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(obj, nil, eventType, reason, reason, "%s", formatEventNote(messageFmt, args...))
	}
}

// warnf emits a Warning event if the Recorder is configured.
//
// Safe to call when Recorder is nil (e.g. in unit tests, or any embedding that
// constructs JobReconciler directly).
func (r *JobReconciler) warnf(obj runtime.Object, reason, messageFmt string, args ...any) {
	r.eventf(obj, corev1.EventTypeWarning, reason, messageFmt, args...)
}

// SetupWithManager sets up the controller with the Manager.
func (r *JobReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Initialize node discoverer if not set
	if r.NodeDiscoverer == nil {
		r.NodeDiscoverer = nodemonitor.NewNodeDiscoverer(mgr.GetClient(),
			newPodReader(mgr.GetClient(), mgr.GetAPIReader()))
	}

	// Default the uncached reader so a manager-backed reconciler can never end
	// up confirming a cache miss against the same cache.
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.AccessReviewer == nil {
		r.AccessReviewer = NewAccessReviewer(mgr.GetClient())
	}
	if r.LauncherPodCache == nil {
		launcherPodCache, err := NewLauncherPodCache(mgr)
		if err != nil {
			return err
		}
		r.LauncherPodCache = launcherPodCache
	}

	b := ctrl.NewControllerManagedBy(mgr).
		For(&nvcrev1alpha1.Job{}).
		// Watch owned workload resources for status changes (event-driven reconciliation)
		Owns(&trainerv1alpha1.TrainJob{}).
		Owns(&nvcrev1alpha1.GoodputMeasurement{})

	return b.
		// A restored namespace grant wakes Jobs whose workload creates may
		// otherwise remain under the error rate limiter's delayed retry.
		Watches(
			&nvcrev1alpha1.Workflow{},
			handler.EnqueueRequestsFromMapFunc(namespaceAccessToJobs),
			builder.WithPredicates(namespaceAccessGrantedPredicate()),
		).
		// BandwidthMeasurements are owned by the Workflow when there is one,
		// so Owns cannot map them back to the Job; the Job is named in spec.
		Watches(
			&nvcrev1alpha1.BandwidthMeasurement{},
			handler.EnqueueRequestsFromMapFunc(bandwidthMeasurementToJob),
			builder.WithPredicates(bandwidthCompletedPredicate()),
		).
		// A failed MPI launcher pod is deleted with its Job within about a
		// second, before the workload reports the failure; this watch lets
		// launcherFailureLog read its log first. It runs on the launcher pod
		// cache, since the manager's cache refuses every Pod informer
		// (ADR-102).
		WatchesRawSource(source.Kind(r.LauncherPodCache, client.Object(&corev1.Pod{}),
			handler.EnqueueRequestsFromMapFunc(launcherPodToJob),
			launcherFailedPredicate(),
		)).
		// Watch Nodes for health changes - maps node events to jobs via pod lookups
		Watches(
			&corev1.Node{},
			handler.EnqueueRequestsFromMapFunc(r.nodeToJobRequests),
			builder.WithPredicates(r.nodeHealthChangePredicate()),
		).
		Named("job").
		WithOptions(controlleropts.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}

// nodeToJobRequests maps a Node event to Job reconcile requests for all Jobs with pods on that node
func (r *JobReconciler) nodeToJobRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}

	// Find all pods running on this node that have the NVCRE job label.
	//
	// This runs in the watch path for every Node event in the cluster, so it must
	// stay a keyed lookup. The index is registered unconditionally at manager
	// startup; if the read fails it is a transient cache error, and falling back
	// to an unfiltered cluster-wide Pod list would turn that into a list storm.
	pods, err := newPodReader(r.Client, r.APIReader).JobPodsOnNode(ctx, node.Name)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Failed to list pods for node, skipping enqueue",
			"node", node.Name, "error", err)
		return nil
	}

	requests := make(map[string]reconcile.Request)
	for _, pod := range pods {
		// The index already constrains this, but a pod can be rescheduled between
		// the indexed read and here; re-check rather than enqueue the wrong Job.
		if pod.Spec.NodeName != node.Name {
			continue
		}

		if jobName, ok := pod.Labels[labelJobKey]; ok {
			key := pod.Namespace + "/" + jobName
			requests[key] = reconcile.Request{
				Namespace: pod.Namespace,
				Name:      jobName,
			}
		}
	}

	result := make([]reconcile.Request, 0, len(requests))
	for _, req := range requests {
		result = append(result, req)
	}
	return result
}

// launcherPodToJob maps an MPI launcher pod to its Job, which the pod names
// in podread.LauncherLabel. The workload is created in the Job's namespace,
// so the pod's namespace is the Job's.
func launcherPodToJob(_ context.Context, obj client.Object) []reconcile.Request {
	jobName := obj.GetLabels()[podread.LauncherLabel]
	if jobName == "" {
		return nil
	}
	return []reconcile.Request{{Namespace: obj.GetNamespace(), Name: jobName}}
}

// launcherFailedPredicate passes the event in which an MPI launcher pod is
// first seen with a container that exited non-zero. Create counts too, so a
// launcher that failed while the controller was down is still read if the pod
// remains. A launcher the launcher Job ignores (DisruptionTarget, see
// launcherPods) does not pass.
func launcherFailedPredicate() predicate.Predicate {
	isFailedLauncher := func(obj client.Object) bool {
		pod, ok := obj.(*corev1.Pod)
		if !ok || pod.Labels[replicatedJobNameLabel] != workload.LauncherJobName || isDisruptionTarget(pod) {
			return false
		}
		failed, _ := failedContainerOf([]corev1.Pod{*pod}, nil)
		return failed != nil
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isFailedLauncher(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return isFailedLauncher(e.ObjectNew) && !isFailedLauncher(e.ObjectOld)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// nodeHealthChangePredicate filters node events to only health-relevant changes
func (r *JobReconciler) nodeHealthChangePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, ok1 := e.ObjectOld.(*corev1.Node)
			newNode, ok2 := e.ObjectNew.(*corev1.Node)
			if !ok1 || !ok2 {
				return false
			}

			// Trigger on condition changes
			if !nodeConditionsEqual(oldNode.Status.Conditions, newNode.Status.Conditions) {
				return true
			}

			// Trigger on taint changes
			if !nodeTaintsEqual(oldNode.Spec.Taints, newNode.Spec.Taints) {
				return true
			}

			// Trigger on label changes (for GPUd-style health labels)
			if !mapsEqual(oldNode.Labels, newNode.Labels) {
				return true
			}

			// Trigger on cordon/uncordon
			if oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable {
				return true
			}

			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false // Node deletion handled differently
		},
	}
}

// nodeConditionsEqual compares two slices of node conditions for equality
func nodeConditionsEqual(a, b []corev1.NodeCondition) bool {
	if len(a) != len(b) {
		return false
	}
	condMap := make(map[corev1.NodeConditionType]corev1.ConditionStatus)
	for _, c := range a {
		condMap[c.Type] = c.Status
	}
	for _, c := range b {
		if condMap[c.Type] != c.Status {
			return false
		}
	}
	return true
}

// nodeTaintsEqual compares two slices of taints for equality
func nodeTaintsEqual(a, b []corev1.Taint) bool {
	if len(a) != len(b) {
		return false
	}
	taintMap := make(map[string]corev1.Taint)
	for _, t := range a {
		taintMap[t.Key] = t
	}
	for _, t := range b {
		if existing, ok := taintMap[t.Key]; !ok || existing.Value != t.Value || existing.Effect != t.Effect {
			return false
		}
	}
	return true
}

// mapsEqual compares two string maps for equality
func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Field indexes used here are defined and registered in indexes.go.
