// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controlleropts "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/catalog"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/naming"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/platform"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/workload"
)

// waitingForNodesMessage explains a wait that is otherwise invisible: which
// selector matched nothing, and how much of the discovery window is left.
// When taintSelectors targets the node.kubernetes.io/unschedulable taint,
// cordoned nodes count.
func waitingForNodesMessage(cert *nvcrev1alpha1.Certification) string {
	remaining := max((nodeDiscoveryTimeout - time.Since(cert.CreationTimestamp.Time)).Round(time.Second), 0)
	sel := "any node"
	if len(cert.Spec.Target.NodeSelector) > 0 {
		parts := make([]string, 0, len(cert.Spec.Target.NodeSelector))
		for k, v := range cert.Spec.Target.NodeSelector {
			parts = append(parts, fmt.Sprintf("%s=%s", k, v))
		}
		sort.Strings(parts)
		sel = strings.Join(parts, ",")
	}
	if TargetsCordonedNodes(&cert.Spec.Target) {
		return fmt.Sprintf(
			"No nodes (including unschedulable) match %s; retrying for up to %s more.",
			sel, remaining)
	}
	return fmt.Sprintf(
		"No schedulable nodes match %s; retrying for up to %s more."+
			" Nodes that are cordoned or unschedulable do not count.",
		sel, remaining)
}

// errNoNodesMatch is returned when discoverTargetNodes finds zero nodes matching
// the certification's target nodeSelector. This is retryable because the
// informer cache may not have synced or nodes may still be joining the cluster.
var errNoNodesMatch = errors.New("no nodes match target")

const (
	certificationFinalizer              = "nvcre.nvidia.com/certification-finalizer"
	defaultCertificationRequeueInterval = 15 * time.Second
	nodeDiscoveryTimeout                = 5 * time.Minute

	categoryStatusPending    = "Pending"
	categoryStatusInProgress = "InProgress"
	categoryStatusSucceeded  = "Succeeded"
	categoryStatusFailed     = "Failed"

	labelCertification   = "nvcre.nvidia.com/certification"
	labelCategoryDomain  = "nvcre.nvidia.com/category-domain"
	labelCategoryVariant = "nvcre.nvidia.com/category-variant"
	// annotationRequestedTestScale carries the testScale the operator asked for
	// through to the report, which otherwise infers it from what was applied.
	annotationRequestedTestScale = "nvcre.nvidia.com/requested-test-scale"

	labelManagedBy = "app.kubernetes.io/managed-by"
	managedByValue = "nvcre"
)

// CertificationReconciler reconciles a Certification object
type CertificationReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// APIReader reads straight from the API server, bypassing the informer
	// cache, so a cache miss on a child Workflow can be confirmed against the
	// live cluster before it is treated as a deletion (issue #384).
	APIReader               client.Reader
	WorkflowRequeueInterval time.Duration
	// MaxConcurrentReconciles bounds the number of Certification objects reconciled concurrently.
	MaxConcurrentReconciles int

	// now is the clock for run-level deadline and discovery timeout checks; nil means time.Now.
	now func() time.Time
}

func (r *CertificationReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// ValidateRunTimeout validates a Certification's spec.runTimeout value.
// An empty value means no run-level deadline is configured and is valid.
func ValidateRunTimeout(raw string) error {
	if raw == "" {
		return nil
	}
	_, err := parseRunTimeout(raw)
	return err
}

func parseRunTimeout(raw string) (time.Duration, error) {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid runTimeout %q: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid runTimeout %q: must be greater than zero", raw)
	}
	return d, nil
}

// certificationDeadline computes the absolute run deadline for certification
// anchored on metadata.creationTimestamp. Returns (zero, false, nil) when
// spec.runTimeout is unset or creationTimestamp is zero.
func certificationDeadline(certification *nvcrev1alpha1.Certification) (time.Time, bool, error) {
	if certification.Spec.RunTimeout == "" {
		return time.Time{}, false, nil
	}
	d, err := parseRunTimeout(certification.Spec.RunTimeout)
	if err != nil {
		return time.Time{}, false, err
	}
	if certification.CreationTimestamp.IsZero() {
		return time.Time{}, false, nil
	}
	return certification.CreationTimestamp.Add(d), true, nil
}

func certificationDeadlineExceededMessage(certification *nvcrev1alpha1.Certification, deadline time.Time) string {
	if !deadline.IsZero() {
		return fmt.Sprintf("Certification run deadline (%s, at %s) exceeded",
			certification.Spec.RunTimeout, deadline.UTC().Format(time.RFC3339))
	}
	if certification.Spec.RunTimeout != "" {
		return fmt.Sprintf("Certification run deadline (%s) exceeded", certification.Spec.RunTimeout)
	}
	return "Certification run deadline exceeded"
}

// requeueForCertification returns a ctrl.Result whose RequeueAfter does not
// overshoot the Certification's run deadline when one is set.
func (r *CertificationReconciler) requeueForCertification(certification *nvcrev1alpha1.Certification) ctrl.Result {
	interval := r.getRequeueInterval()
	deadline, hasDeadline, err := certificationDeadline(certification)
	if err != nil || !hasDeadline {
		return ctrl.Result{RequeueAfter: interval}
	}
	remaining := deadline.Sub(r.clock())
	if remaining <= 0 {
		return ctrl.Result{RequeueAfter: requeueImmediate}
	}
	return ctrl.Result{RequeueAfter: min(interval, remaining)}
}

// workflowReader returns the APIReader when available, falling back to
// r.Client. The fallback is only safe when r.Client has no cache, as with the
// fake clients in unit tests that call Reconcile directly; SetupWithManager
// always sets APIReader so a manager-backed reconciler never takes it.
func (r *CertificationReconciler) workflowReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=certifications,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=certifications/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=certifications/finalizers,verbs=update
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workflows,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=nvcre.nvidia.com,resources=workflows/status,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=k8s.cni.cncf.io,resources=network-attachment-definitions,verbs=get;list

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *CertificationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	certification := &nvcrev1alpha1.Certification{}
	if err := r.Get(ctx, req.NamespacedName, certification); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Certification resource not found, likely deleted")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get Certification: %w", err)
	}

	// Handle deletion
	if !certification.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, certification)
	}

	// Add finalizer if not present. A successful add ends this reconcile; the
	// resulting watch event drives the next one.
	if added, err := ensureFinalizer(ctx, r.Client, certification, certificationFinalizer); err != nil || added {
		return ctrl.Result{}, err
	}

	// Reconcile the Workflows
	return r.reconcileWorkflows(ctx, certification)
}

// reconcileWorkflows ensures Workflows are created sequentially for each category
// and their status is reflected on the Certification.
func (r *CertificationReconciler) reconcileWorkflows(ctx context.Context, certification *nvcrev1alpha1.Certification) (ctrl.Result, error) {
	if r.isTerminal(certification) {
		// Verify child Workflows are actually terminal. A Workflow with repeatCount
		// may restart after a failed iteration, making the Certification's terminal
		// state stale. If any Workflow is still running, recover to InProgress.
		if r.recoverIfWorkflowStillRunning(ctx, certification) {
			return ctrl.Result{RequeueAfter: requeueImmediate}, nil
		}
		return ctrl.Result{}, nil
	}

	deadline, hasDeadline, err := certificationDeadline(certification)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Invalid certification runTimeout")
		return ctrl.Result{}, r.setCertificationFailed(ctx, certification, ReasonInvalidRunTimeout, err.Error())
	}

	if hasDeadline && !r.clock().Before(deadline) {
		return r.handleRunDeadlineExceeded(ctx, certification, deadline)
	}

	// If we already have category statuses, process the next category
	if len(certification.Status.CategoryStatuses) > 0 {
		return r.processNextCategory(ctx, certification)
	}

	// No category statuses yet — initialize and create the first Workflow
	return r.initializeCategoryStatuses(ctx, certification)
}

// failAllSpecCategories returns a status-write callback that initializes
// CategoryStatuses for every spec category as Failed when the run deadline
// expires before any category status was persisted.
func failAllSpecCategories(c *nvcrev1alpha1.Certification) bool {
	if len(c.Status.CategoryStatuses) > 0 {
		return failPendingCategoriesFrom(0)(c)
	}
	statuses := make([]nvcrev1alpha1.CertificationCategoryStatus, 0, len(c.Spec.Categories))
	for _, cat := range c.Spec.Categories {
		statuses = append(statuses, nvcrev1alpha1.CertificationCategoryStatus{
			Domain:  cat.Domain,
			Variant: cat.Variant,
			Status:  categoryStatusFailed,
		})
	}
	if apiequality.Semantic.DeepEqual(c.Status.CategoryStatuses, statuses) {
		return false
	}
	c.Status.CategoryStatuses = statuses
	return true
}

// failPendingCategoriesFrom returns a status-write callback that marks every
// non-terminal category from startIdx onward as Failed without touching already
// terminal categories or existing WorkflowRefs.
func failPendingCategoriesFrom(startIdx int) func(*nvcrev1alpha1.Certification) bool {
	return func(c *nvcrev1alpha1.Certification) bool {
		changed := false
		for i := max(startIdx, 0); i < len(c.Status.CategoryStatuses); i++ {
			st := c.Status.CategoryStatuses[i].Status
			if st != categoryStatusSucceeded && st != categoryStatusFailed {
				c.Status.CategoryStatuses[i].Status = categoryStatusFailed
				changed = true
			}
		}
		return changed
	}
}

// ensureWorkflowDeadline patches spec.orchestration.execution.deadline onto an
// owned running Workflow when it was not set at creation time, so the Workflow
// controller terminates it through the existing timeout path.
func (r *CertificationReconciler) ensureWorkflowDeadline(
	ctx context.Context, certification *nvcrev1alpha1.Certification,
	workflow *nvcrev1alpha1.Workflow, deadline time.Time,
) error {
	if workflow.Spec.Orchestration.Execution.Deadline != nil && !workflow.Spec.Orchestration.Execution.Deadline.IsZero() {
		return nil
	}
	if !metav1.IsControlledBy(workflow, certification) {
		return nil
	}
	patch := client.MergeFrom(workflow.DeepCopy())
	workflow.Spec.Orchestration.Execution.Deadline = &metav1.Time{Time: deadline}
	if err := r.Patch(ctx, workflow, patch); err != nil {
		return fmt.Errorf("failed to set run deadline on Workflow %s: %w", workflow.Name, err)
	}
	return nil
}

// handleRunDeadlineExceeded enforces spec.runTimeout once the deadline has
// passed: no new Workflows are created, any active child Workflow is driven to
// termination through its deadline/timeout path so its pods drain and partial
// results remain intact for reporting, pending categories are marked Failed,
// and the Certification transitions to Failed with ReasonRunDeadlineExceeded.
func (r *CertificationReconciler) handleRunDeadlineExceeded(
	ctx context.Context, certification *nvcrev1alpha1.Certification, deadline time.Time,
) (ctrl.Result, error) {
	deadlineMsg := certificationDeadlineExceededMessage(certification, deadline)

	if len(certification.Status.CategoryStatuses) == 0 {
		return r.handleRunDeadlineWithoutStatuses(ctx, certification, deadlineMsg)
	}

	activeIdx := -1
	for i, catStatus := range certification.Status.CategoryStatuses {
		if catStatus.Status != categoryStatusSucceeded && catStatus.Status != categoryStatusFailed {
			activeIdx = i
			break
		}
	}
	if activeIdx == -1 {
		return r.finalizeCertification(ctx, certification)
	}

	if certification.Status.CategoryStatuses[activeIdx].Status != categoryStatusInProgress {
		return r.handleRunDeadlinePendingCategory(ctx, certification, activeIdx, deadlineMsg)
	}

	return r.handleRunDeadlineActiveCategory(ctx, certification, activeIdx, deadline, deadlineMsg)
}

// handleRunDeadlineWithoutStatuses handles a run deadline firing before any
// category statuses were persisted. It checks whether category 0's Workflow
// already exists from a pass whose status write was lost (issue #566) so a
// running child Workflow is never abandoned.
func (r *CertificationReconciler) handleRunDeadlineWithoutStatuses(
	ctx context.Context, certification *nvcrev1alpha1.Certification, deadlineMsg string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if len(certification.Spec.Categories) > 0 {
		workflowName, err := r.adoptExistingWorkflow(ctx, certification, certification.Spec.Categories[0])
		if err != nil {
			log.Info("Failed to check for existing Workflow at run deadline, will retry", "cause", err.Error())
			return ctrl.Result{RequeueAfter: r.getRequeueInterval()}, nil
		}
		if workflowName != "" {
			adoptFirst := func(c *nvcrev1alpha1.Certification) bool {
				statuses := make([]nvcrev1alpha1.CertificationCategoryStatus, 0, len(c.Spec.Categories))
				for _, cat := range c.Spec.Categories {
					statuses = append(statuses, nvcrev1alpha1.CertificationCategoryStatus{
						Domain:  cat.Domain,
						Variant: cat.Variant,
						Status:  categoryStatusPending,
					})
				}
				statuses[0].Status = categoryStatusInProgress
				statuses[0].WorkflowRef = &nvcrev1alpha1.WorkflowReference{
					Name:      workflowName,
					Namespace: c.Namespace,
				}
				if apiequality.Semantic.DeepEqual(c.Status.CategoryStatuses, statuses) {
					return false
				}
				c.Status.CategoryStatuses = statuses
				return true
			}
			if err := r.setCertificationInProgress(ctx, certification, ReasonRunDeadlineExceeded,
				fmt.Sprintf("%s; waiting for active Workflow %s to terminate", deadlineMsg, workflowName),
				adoptFirst); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
			}
			return ctrl.Result{RequeueAfter: requeueImmediate}, nil
		}
	}

	if err := r.setCertificationFailed(ctx, certification, ReasonRunDeadlineExceeded, deadlineMsg,
		failAllSpecCategories); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
	}
	return ctrl.Result{}, nil
}

// handleRunDeadlinePendingCategory handles a run deadline firing while
// activeIdx is still Pending: adopts an already-created Workflow if one exists
// (issue #566), otherwise fails all remaining categories without creating any
// new Workflows.
func (r *CertificationReconciler) handleRunDeadlinePendingCategory(
	ctx context.Context, certification *nvcrev1alpha1.Certification, activeIdx int, deadlineMsg string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if activeIdx < len(certification.Spec.Categories) {
		workflowName, err := r.adoptExistingWorkflow(ctx, certification, certification.Spec.Categories[activeIdx])
		if err != nil {
			log.Info("Failed to check for existing Workflow at run deadline, will retry", "cause", err.Error())
			return ctrl.Result{RequeueAfter: r.getRequeueInterval()}, nil
		}
		if workflowName != "" {
			adopt := categoryMutation(activeIdx, func(cs *nvcrev1alpha1.CertificationCategoryStatus) {
				cs.Status = categoryStatusInProgress
				cs.WorkflowRef = &nvcrev1alpha1.WorkflowReference{
					Name:      workflowName,
					Namespace: certification.Namespace,
				}
			})
			if err := r.setCertificationInProgress(ctx, certification, ReasonRunDeadlineExceeded,
				fmt.Sprintf("%s; waiting for active Workflow %s to terminate", deadlineMsg, workflowName),
				adopt); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
			}
			return ctrl.Result{RequeueAfter: requeueImmediate}, nil
		}
	}

	if err := r.setCertificationFailed(ctx, certification, ReasonRunDeadlineExceeded, deadlineMsg,
		failPendingCategoriesFrom(activeIdx)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
	}
	return ctrl.Result{}, nil
}

// handleRunDeadlineActiveCategory drives an InProgress category's Workflow to
// termination once the run deadline has passed and mirrors its final results.
func (r *CertificationReconciler) handleRunDeadlineActiveCategory(
	ctx context.Context, certification *nvcrev1alpha1.Certification, activeIdx int, deadline time.Time, deadlineMsg string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	catStatus := &certification.Status.CategoryStatuses[activeIdx]

	if catStatus.WorkflowRef == nil {
		if err := r.setCertificationFailed(ctx, certification, ReasonRunDeadlineExceeded, deadlineMsg,
			failPendingCategoriesFrom(activeIdx)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
		}
		return ctrl.Result{}, nil
	}

	ns := catStatus.WorkflowRef.Namespace
	if ns == "" {
		ns = certification.Namespace
	}
	key := client.ObjectKey{Namespace: ns, Name: catStatus.WorkflowRef.Name}
	workflow := &nvcrev1alpha1.Workflow{}
	if err := r.Get(ctx, key, workflow); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to get Workflow %s: %w", catStatus.WorkflowRef.Name, err)
		}
		// Confirm absence against the API server before failing (issue #384).
		if liveErr := r.workflowReader().Get(ctx, key, workflow); liveErr == nil {
			log.V(1).Info("Workflow not yet in cache at run deadline; waiting",
				"workflow", key.Name, "domain", catStatus.Domain, "variant", catStatus.Variant)
			return ctrl.Result{RequeueAfter: r.getRequeueInterval()}, nil
		} else if !apierrors.IsNotFound(liveErr) {
			return ctrl.Result{}, fmt.Errorf("failed to confirm Workflow %s: %w", key.Name, liveErr)
		}
		if err := r.setCertificationFailed(ctx, certification, ReasonRunDeadlineExceeded, deadlineMsg,
			failPendingCategoriesFrom(activeIdx)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
		}
		return ctrl.Result{}, nil
	}

	writeCategory := func(status string) func(*nvcrev1alpha1.Certification) bool {
		return categoryMutation(activeIdx, func(cs *nvcrev1alpha1.CertificationCategoryStatus) {
			if workflow.Status.SucceededNodesRef != nil {
				cs.SucceededNodesRef = workflow.Status.SucceededNodesRef.DeepCopy()
			}
			if workflow.Status.FailedNodesRef != nil {
				cs.FailedNodesRef = workflow.Status.FailedNodesRef.DeepCopy()
			}
			if workflow.Status.ComponentResults != nil {
				cs.ComponentResults = workflow.Status.ComponentResults.DeepCopy()
			}
			if status != "" {
				cs.Status = status
			}
		})
	}

	if cond := meta.FindStatusCondition(workflow.Status.Conditions, nvcrev1alpha1.WorkflowFailed); cond != nil && cond.Status == metav1.ConditionTrue {
		if err := r.setCertificationFailed(ctx, certification, ReasonRunDeadlineExceeded, deadlineMsg,
			writeCategory(categoryStatusFailed),
			failPendingCategoriesFrom(activeIdx+1),
			mirrorWorkflowValidationFailed(workflow, validationFailedCategoryName(certification, activeIdx))); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
		}
		return ctrl.Result{}, nil
	}

	if cond := meta.FindStatusCondition(workflow.Status.Conditions, nvcrev1alpha1.WorkflowSucceeded); cond != nil && cond.Status == metav1.ConditionTrue {
		if activeIdx+1 < len(certification.Status.CategoryStatuses) {
			if err := r.setCertificationFailed(ctx, certification, ReasonRunDeadlineExceeded, deadlineMsg,
				writeCategory(categoryStatusSucceeded),
				failPendingCategoriesFrom(activeIdx+1)); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
			}
			return ctrl.Result{}, nil
		}
		if err := r.setCertificationInProgress(ctx, certification, ReasonWorkflowRunning,
			fmt.Sprintf("Workflow for category %s/%s succeeded, finalizing", catStatus.Domain, catStatus.Variant),
			writeCategory(categoryStatusSucceeded)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
		}
		return ctrl.Result{RequeueAfter: requeueImmediate}, nil
	}

	// Active Workflow is still running. Ensure its deadline is stamped so the
	// Workflow controller terminates running Jobs through the timeout/drain path,
	// and wait for the Workflow to become terminal so results are preserved.
	if err := r.ensureWorkflowDeadline(ctx, certification, workflow, deadline); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.setCertificationInProgress(ctx, certification, ReasonRunDeadlineExceeded,
		fmt.Sprintf("%s; waiting for active Workflow %s to terminate", deadlineMsg, workflow.Name),
		writeCategory("")); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
	}
	return ctrl.Result{RequeueAfter: r.getRequeueInterval()}, nil
}

// initializeCategoryStatuses validates all categories, initializes their statuses as Pending,
// and creates the Workflow for the first category.
func (r *CertificationReconciler) initializeCategoryStatuses(ctx context.Context, certification *nvcrev1alpha1.Certification) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Validate all categories in the catalog upfront (fail-fast on unknown category)
	for _, category := range certification.Spec.Categories {
		if entry := catalog.Lookup(category.Domain, category.Variant); entry == nil {
			log.Error(nil, "Unknown certification category", "domain", category.Domain, "variant", category.Variant)
			if statusErr := r.setCertificationFailed(ctx, certification, ReasonCategoryNotFound,
				fmt.Sprintf("Unknown certification category: %s/%s", category.Domain, category.Variant)); statusErr != nil {
				log.Error(statusErr, "Failed to update Certification status after category lookup failure")
			}
			return ctrl.Result{}, fmt.Errorf("unknown certification category: %s/%s", category.Domain, category.Variant)
		}
	}

	// Fail fast on resources the CRD schema cannot reject (ADR-105), before any
	// category runs. Terminal like an unknown category, since the spec is
	// immutable, so return only a failed status write: that is retried, and a
	// recorded Failed needs no requeue.
	if err := ValidateCertificationResources(&certification.Spec); err != nil {
		log.Error(err, "Invalid certification resources")
		return ctrl.Result{}, r.setCertificationFailed(ctx, certification, ReasonInvalidResources, err.Error())
	}

	// Create Workflow for the first category
	if len(certification.Spec.Categories) == 0 {
		return ctrl.Result{}, fmt.Errorf("certification has no categories")
	}
	firstCategory := certification.Spec.Categories[0]
	// A Workflow this Certification already created for the first category
	// means an earlier pass got past every check below and its status write
	// was lost (issue #566). Adopt it before running them again.
	workflowName, err := r.adoptExistingWorkflow(ctx, certification, firstCategory)
	// Which of the two empty resolved fabrics the status write below gets, and
	// so whether it may store it: see recordedFabric.
	adopted := err == nil && workflowName != ""
	var resolvedFabric nvcrev1alpha1.Fabric
	if err == nil && !adopted {
		// Detect the OCI RDMA network for every category before the first
		// Workflow exists (ADR-103). Each category's creation detects again,
		// to catch a NAD that changes during the run. Other errors are left
		// to that creation.
		if err := r.preflightOCISecondaryNetwork(ctx, certification); err != nil {
			if snErr, ok := errors.AsType[*secondaryNetworkError](err); ok {
				if statusErr := r.setCertificationFailed(ctx, certification, ReasonSecondaryNetworkDetectionFailed, snErr.Message); statusErr != nil {
					log.Error(statusErr, "Failed to update Certification status after OCI RDMA network detection failure")
					return ctrl.Result{}, statusErr
				}
				return ctrl.Result{}, nil
			}
			if _, ok := errors.AsType[*retryableCreateError](err); ok {
				log.Info("OCI RDMA network detection failed for a retryable reason, will retry", "cause", err.Error())
				return r.requeueForCertification(certification), nil
			}
			log.Info("Skipping the up-front OCI RDMA network check", "cause", err.Error())
		}
		workflowName, resolvedFabric, err = r.createWorkflowForCategory(ctx, certification, firstCategory)
	}
	if err != nil {
		if errors.Is(err, errNoNodesMatch) && r.clock().Sub(certification.CreationTimestamp.Time) < nodeDiscoveryTimeout {
			log.Info("No nodes match target yet, will retry", "domain", firstCategory.Domain, "variant", firstCategory.Variant)
			if statusErr := r.setCertificationInProgress(ctx, certification, ReasonWaitingForNodes,
				waitingForNodesMessage(certification)); statusErr != nil {
				log.Error(statusErr, "Failed to record waiting-for-nodes status")
			}
			return r.requeueForCertification(certification), nil
		}
		// A foreign Workflow holds the generated name: terminal, no retry, and
		// the collision is never recorded so cleanup cannot touch the object.
		if collision, ok := errors.AsType[*nameCollisionError](err); ok {
			log.Error(err, "Workflow name collision", "domain", firstCategory.Domain, "variant", firstCategory.Variant)
			if statusErr := r.setCertificationFailed(ctx, certification, collision.Reason, err.Error()); statusErr != nil {
				log.Error(statusErr, "Failed to update Certification status after Workflow name collision")
				// setCertificationFailed already retries conflicts, so a
				// surviving error is a real write failure. This branch is
				// terminal (no requeue): return the error so the Failed status
				// is retried rather than silently dropped.
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, nil
		}
		// An explicit spec.fabric the target nodes cannot carry (ADR-110):
		// terminal, since the spec is immutable, and no Workflow was created.
		// The Failed transition emits the Warning event with the same message.
		if fvErr, ok := errors.AsType[*fabricValidationError](err); ok {
			if statusErr := r.setCertificationFailed(ctx, certification, ReasonFabricValidationFailed, fvErr.Message); statusErr != nil {
				log.Error(statusErr, "Failed to update Certification status after fabric validation failure")
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, nil
		}
		// OCI RDMA network detection failed for a reason a retry would not
		// change (ADR-103): terminal, and no Workflow was created. The Failed
		// transition emits the Warning event with the same message.
		if snErr, ok := errors.AsType[*secondaryNetworkError](err); ok {
			if statusErr := r.setCertificationFailed(ctx, certification, ReasonSecondaryNetworkDetectionFailed, snErr.Message); statusErr != nil {
				log.Error(statusErr, "Failed to update Certification status after OCI RDMA network detection failure")
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, nil
		}
		if _, ok := errors.AsType[*retryableCreateError](err); ok {
			// The next reconcile can still succeed, so requeue and leave the
			// status alone rather than taking the terminal path below.
			log.Info("Workflow creation failed for a retryable reason, will retry",
				"domain", firstCategory.Domain, "variant", firstCategory.Variant, "cause", err.Error())
			return r.requeueForCertification(certification), nil
		}
		if _, ok := errors.AsType[*workflowCreateRejectedError](err); ok {
			return ctrl.Result{}, err
		}
		log.Error(err, "Failed to build Workflow for category", "domain", firstCategory.Domain, "variant", firstCategory.Variant)
		if statusErr := r.setCertificationFailed(ctx, certification, ReasonWorkflowValidationFailed, err.Error()); statusErr != nil {
			log.Error(statusErr, "Failed to update Certification status after Workflow build failure")
		}
		return ctrl.Result{}, err
	}

	// Seed the category list inside the status-write callback rather than
	// before it. A conflict refetches the Certification in place, so a list
	// assigned out here would be dropped and the Certification would carry a
	// "Created Workflow" condition with no categories and no workflowRef.
	// The spec is immutable, so rebuilding from it on each attempt is stable.
	initCategories := func(c *nvcrev1alpha1.Certification) bool {
		statuses := make([]nvcrev1alpha1.CertificationCategoryStatus, 0, len(c.Spec.Categories))
		for _, category := range c.Spec.Categories {
			statuses = append(statuses, nvcrev1alpha1.CertificationCategoryStatus{
				Domain:  category.Domain,
				Variant: category.Variant,
				Status:  categoryStatusPending,
			})
		}
		statuses[0].Status = categoryStatusInProgress
		statuses[0].WorkflowRef = &nvcrev1alpha1.WorkflowReference{
			Name:      workflowName,
			Namespace: c.Namespace,
		}
		// This rebuild would otherwise erase the fabric the pass that created
		// the Workflow recorded. The spec is immutable and the earlier list was
		// built from it in the same order, so index 0 is the same category.
		var recorded nvcrev1alpha1.Fabric
		if len(c.Status.CategoryStatuses) > 0 {
			recorded = c.Status.CategoryStatuses[0].ResolvedFabric
		}
		statuses[0].ResolvedFabric = recordedFabric(adopted, resolvedFabric, recorded)
		if apiequality.Semantic.DeepEqual(c.Status.CategoryStatuses, statuses) {
			return false
		}
		c.Status.CategoryStatuses = statuses
		return true
	}
	if err := r.setCertificationInProgress(ctx, certification, ReasonWorkflowCreated,
		fmt.Sprintf("Created Workflow for category %s/%s (1 of %d)",
			firstCategory.Domain, firstCategory.Variant, len(certification.Spec.Categories)),
		initCategories); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
	}

	return r.requeueForCertification(certification), nil
}

// processNextCategory finds the first non-terminal category and either checks its
// active Workflow or creates the next Workflow. When all categories are terminal,
// it finalizes the Certification.
func (r *CertificationReconciler) processNextCategory(ctx context.Context, certification *nvcrev1alpha1.Certification) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Find the first non-terminal category
	activeIdx := -1
	for i, catStatus := range certification.Status.CategoryStatuses {
		if catStatus.Status != categoryStatusSucceeded && catStatus.Status != categoryStatusFailed {
			activeIdx = i
			break
		}
	}

	// All categories are terminal — finalize
	if activeIdx == -1 {
		return r.finalizeCertification(ctx, certification)
	}

	catStatus := &certification.Status.CategoryStatuses[activeIdx]

	// If the category is InProgress, check its Workflow status
	if catStatus.Status == categoryStatusInProgress {
		return r.checkActiveWorkflow(ctx, certification, activeIdx)
	}

	// Category is Pending — create its Workflow
	if activeIdx >= len(certification.Spec.Categories) {
		return ctrl.Result{}, fmt.Errorf("category index %d out of range (spec has %d categories)", activeIdx, len(certification.Spec.Categories))
	}
	category := certification.Spec.Categories[activeIdx]
	// As for the first category: adopt a Workflow an earlier pass created
	// before its checks run again (issue #566).
	workflowName, err := r.adoptExistingWorkflow(ctx, certification, category)
	adopted := err == nil && workflowName != ""
	var resolvedFabric nvcrev1alpha1.Fabric
	if err == nil && !adopted {
		workflowName, resolvedFabric, err = r.createWorkflowForCategory(ctx, certification, category)
	}
	if err != nil {
		if errors.Is(err, errNoNodesMatch) && r.clock().Sub(certification.CreationTimestamp.Time) < nodeDiscoveryTimeout {
			log.Info("No nodes match target yet, will retry", "domain", category.Domain, "variant", category.Variant)
			if statusErr := r.setCertificationInProgress(ctx, certification, ReasonWaitingForNodes,
				waitingForNodesMessage(certification)); statusErr != nil {
				log.Error(statusErr, "Failed to record waiting-for-nodes status")
			}
			return r.requeueForCertification(certification), nil
		}
		// A foreign Workflow holds the generated name: terminal, no retry, and
		// the collision is never recorded so cleanup cannot touch the object.
		if collision, ok := errors.AsType[*nameCollisionError](err); ok {
			log.Error(err, "Workflow name collision", "domain", category.Domain, "variant", category.Variant)
			if statusErr := r.setCertificationFailed(ctx, certification, collision.Reason, err.Error()); statusErr != nil {
				log.Error(statusErr, "Failed to update Certification status after Workflow name collision")
				// setCertificationFailed already retries conflicts, so a
				// surviving error is a real write failure. This branch is
				// terminal (no requeue): return the error so the Failed status
				// is retried rather than silently dropped.
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, nil
		}
		// An explicit spec.fabric the target nodes cannot carry (ADR-110):
		// terminal, since the spec is immutable, and no Workflow was created.
		// The Failed transition emits the Warning event with the same message.
		if fvErr, ok := errors.AsType[*fabricValidationError](err); ok {
			if statusErr := r.setCertificationFailed(ctx, certification, ReasonFabricValidationFailed, fvErr.Message); statusErr != nil {
				log.Error(statusErr, "Failed to update Certification status after fabric validation failure")
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, nil
		}
		// OCI RDMA network detection failed for a reason a retry would not
		// change (ADR-103): terminal, and no Workflow was created. The Failed
		// transition emits the Warning event with the same message.
		if snErr, ok := errors.AsType[*secondaryNetworkError](err); ok {
			if statusErr := r.setCertificationFailed(ctx, certification, ReasonSecondaryNetworkDetectionFailed, snErr.Message); statusErr != nil {
				log.Error(statusErr, "Failed to update Certification status after OCI RDMA network detection failure")
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, nil
		}
		if _, ok := errors.AsType[*retryableCreateError](err); ok {
			// The next reconcile can still succeed, so requeue and leave the
			// status alone rather than taking the terminal path below.
			log.Info("Workflow creation failed for a retryable reason, will retry",
				"domain", category.Domain, "variant", category.Variant, "cause", err.Error())
			return r.requeueForCertification(certification), nil
		}
		if _, ok := errors.AsType[*workflowCreateRejectedError](err); ok {
			return ctrl.Result{}, err
		}
		log.Error(err, "Failed to build Workflow for category", "domain", category.Domain, "variant", category.Variant)
		if statusErr := r.setCertificationFailed(ctx, certification, ReasonWorkflowValidationFailed, err.Error()); statusErr != nil {
			log.Error(statusErr, "Failed to update Certification status after Workflow build failure")
		}
		return ctrl.Result{}, err
	}

	startCategory := categoryMutation(activeIdx, func(cs *nvcrev1alpha1.CertificationCategoryStatus) {
		cs.Status = categoryStatusInProgress
		cs.WorkflowRef = &nvcrev1alpha1.WorkflowReference{
			Name:      workflowName,
			Namespace: certification.Namespace,
		}
		cs.ResolvedFabric = recordedFabric(adopted, resolvedFabric, cs.ResolvedFabric)
	})
	if err := r.setCertificationInProgress(ctx, certification, ReasonWorkflowCreated,
		fmt.Sprintf("Created Workflow for category %s/%s (%d of %d)", category.Domain, category.Variant,
			activeIdx+1, len(certification.Status.CategoryStatuses)), startCategory); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
	}

	return r.requeueForCertification(certification), nil
}

// checkActiveWorkflow fetches the active Workflow and updates the category status
// based on its conditions. If the Workflow is terminal, it requeues immediately
// to advance to the next category.
func (r *CertificationReconciler) checkActiveWorkflow(ctx context.Context, certification *nvcrev1alpha1.Certification, idx int) (ctrl.Result, error) {
	catStatus := &certification.Status.CategoryStatuses[idx]

	workflow := &nvcrev1alpha1.Workflow{}
	ns := catStatus.WorkflowRef.Namespace
	if ns == "" {
		ns = certification.Namespace
	}

	// Every category edit below goes through this so a conflict retry re-applies
	// it to the refetched Certification instead of dropping it. An empty status
	// leaves the category's own status alone and mirrors the node refs only.
	writeCategory := func(status string) func(*nvcrev1alpha1.Certification) bool {
		return categoryMutation(idx, func(cs *nvcrev1alpha1.CertificationCategoryStatus) {
			if workflow.Status.SucceededNodesRef != nil {
				cs.SucceededNodesRef = workflow.Status.SucceededNodesRef.DeepCopy()
			}
			if workflow.Status.FailedNodesRef != nil {
				cs.FailedNodesRef = workflow.Status.FailedNodesRef.DeepCopy()
			}
			// Mirror the component-result totals, which are copied rather than
			// summed because one category is one Workflow. The totals only, not
			// the per-group seals: this object carries one entry per category,
			// and a thousand-group fleet's seals would be megabytes here.
			if workflow.Status.ComponentResults != nil {
				cs.ComponentResults = workflow.Status.ComponentResults.DeepCopy()
			}
			if status != "" {
				cs.Status = status
			}
		})
	}

	key := client.ObjectKey{Namespace: ns, Name: catStatus.WorkflowRef.Name}
	if err := r.Get(ctx, key, workflow); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to get Workflow %s: %w", catStatus.WorkflowRef.Name, err)
		}
		// A cache miss is not proof of deletion: the cache can observe the
		// category's workflowRef before the Workflow it names, and this branch
		// is terminal for the category. Only a live read decides (issue #384).
		// While the cache lags, the Owns watch reconciles again once the
		// Workflow arrives; the requeue is a safety net.
		if err := r.workflowReader().Get(ctx, key, workflow); err == nil {
			logf.FromContext(ctx).V(1).Info("Workflow not yet in cache; waiting",
				"workflow", key.Name, "domain", catStatus.Domain, "variant", catStatus.Variant)
			return r.requeueForCertification(certification), nil
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to confirm Workflow %s: %w", key.Name, err)
		}
		if err := r.setCertificationInProgress(ctx, certification, ReasonWorkflowRunning,
			fmt.Sprintf("Workflow for category %s/%s not found", catStatus.Domain, catStatus.Variant),
			writeCategory(categoryStatusFailed)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
		}
		return ctrl.Result{RequeueAfter: requeueImmediate}, nil
	}

	// Check for terminal Workflow conditions. The Workflow sets ValidationFailed
	// together with Failed (applyWorkflowValidationFailed), so the mirror only
	// has to look here.
	if cond := meta.FindStatusCondition(workflow.Status.Conditions, nvcrev1alpha1.WorkflowFailed); cond != nil && cond.Status == metav1.ConditionTrue {
		if cond.Reason == ReasonRunDeadlineExceeded {
			deadline, _, _ := certificationDeadline(certification)
			if err := r.setCertificationFailed(ctx, certification, ReasonRunDeadlineExceeded,
				certificationDeadlineExceededMessage(certification, deadline),
				writeCategory(categoryStatusFailed),
				failPendingCategoriesFrom(idx+1),
				mirrorWorkflowValidationFailed(workflow, validationFailedCategoryName(certification, idx))); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
			}
			return ctrl.Result{}, nil
		}
		if err := r.setCertificationInProgress(ctx, certification, ReasonWorkflowRunning,
			fmt.Sprintf("Workflow for category %s/%s failed, advancing to next category", catStatus.Domain, catStatus.Variant),
			writeCategory(categoryStatusFailed),
			mirrorWorkflowValidationFailed(workflow, validationFailedCategoryName(certification, idx))); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
		}
		return ctrl.Result{RequeueAfter: requeueImmediate}, nil
	}

	if cond := meta.FindStatusCondition(workflow.Status.Conditions, nvcrev1alpha1.WorkflowSucceeded); cond != nil && cond.Status == metav1.ConditionTrue {
		if err := r.setCertificationInProgress(ctx, certification, ReasonWorkflowRunning,
			fmt.Sprintf("Workflow for category %s/%s succeeded, advancing to next category", catStatus.Domain, catStatus.Variant),
			writeCategory(categoryStatusSucceeded)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
		}
		return ctrl.Result{RequeueAfter: requeueImmediate}, nil
	}

	// Workflow still running
	if err := r.setCertificationInProgress(ctx, certification, ReasonWorkflowRunning,
		"Certification in progress", writeCategory("")); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
	}
	return r.requeueForCertification(certification), nil
}

// finalizeCertification aggregates results when all categories are terminal and sets
// the final Certification status.
func (r *CertificationReconciler) finalizeCertification(ctx context.Context, certification *nvcrev1alpha1.Certification) (ctrl.Result, error) {
	anyFailed := false
	for _, catStatus := range certification.Status.CategoryStatuses {
		if catStatus.Status == categoryStatusFailed {
			anyFailed = true
			break
		}
	}

	if anyFailed {
		reason := ReasonWorkflowFailed
		message := "One or more certification categories failed"
		if r.anyCategoryWorkflowFailedWithReason(ctx, certification, ReasonRunDeadlineExceeded) {
			deadline, _, _ := certificationDeadline(certification)
			reason = ReasonRunDeadlineExceeded
			message = certificationDeadlineExceededMessage(certification, deadline)
		}
		if err := r.setCertificationFailed(ctx, certification, reason, message); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
		}
		return ctrl.Result{}, nil
	}

	if err := r.setCertificationSucceeded(ctx, certification, ReasonAllWorkflowsSucceeded,
		"All certification categories completed successfully"); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update Certification status: %w", err)
	}
	return ctrl.Result{}, nil
}

// anyCategoryWorkflowFailedWithReason reports whether any failed category's
// Workflow has a WorkflowFailed condition carrying reason.
func (r *CertificationReconciler) anyCategoryWorkflowFailedWithReason(
	ctx context.Context, certification *nvcrev1alpha1.Certification, reason string,
) bool {
	for _, catStatus := range certification.Status.CategoryStatuses {
		if catStatus.Status != categoryStatusFailed || catStatus.WorkflowRef == nil {
			continue
		}
		ns := catStatus.WorkflowRef.Namespace
		if ns == "" {
			ns = certification.Namespace
		}
		wf := &nvcrev1alpha1.Workflow{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: catStatus.WorkflowRef.Name}, wf); err != nil {
			continue
		}
		if cond := meta.FindStatusCondition(wf.Status.Conditions, nvcrev1alpha1.WorkflowFailed); cond != nil &&
			cond.Status == metav1.ConditionTrue && cond.Reason == reason {
			return true
		}
	}
	return false
}

// DefaultEnableMNNVL is defined in helpers.go.

// adoptExistingWorkflow returns the name of the category's Workflow when it
// is already on the API server and this Certification controls it, and ""
// when it is not.
//
// Workflow creation runs again for a category whose Workflow already exists
// when the status write after its Create is lost: the write fails, the next
// reconcile reads a cached Certification that predates it (the Create's own
// Owns(Workflow) event requeues it, so this is routine), or the controller
// restarts in between. createWorkflowForCategory adopts such a Workflow only
// once its Create reports AlreadyExists, after node discovery, GPU
// architecture detection, the capacity checks and OCI RDMA network
// detection have all run again. Any of them can fail terminally if the
// cluster changed in between, and the Certification was then marked Failed
// while its Workflow kept running, with no workflowRef for
// recoverIfWorkflowStillRunning to recover from (issue #566).
//
// The Workflow name is deterministic, so it is read here first, live: the
// cache can lag the Create by exactly this window. The existing Workflow's
// spec is not rebuilt or compared, as in the AlreadyExists branch. A holder
// this Certification does not control is left to createWorkflowForCategory,
// which reports it. A failed read is retryable.
func (r *CertificationReconciler) adoptExistingWorkflow(ctx context.Context, certification *nvcrev1alpha1.Certification, category nvcrev1alpha1.CertificateCategory) (string, error) {
	workflowName := r.getWorkflowName(certification, category)
	existing := &nvcrev1alpha1.Workflow{}
	if err := r.workflowReader().Get(ctx, client.ObjectKey{Namespace: certification.Namespace, Name: workflowName}, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", &retryableCreateError{
			err: fmt.Errorf("failed to check for an existing Workflow %s: %w", workflowName, err),
		}
	}
	if !metav1.IsControlledBy(existing, certification) {
		return "", nil
	}
	logf.FromContext(ctx).Info("Workflow already exists and is controlled by this Certification, adopting it",
		"name", workflowName, "domain", category.Domain, "variant", category.Variant)
	return workflowName, nil
}

// createWorkflowForCategory creates a single Workflow for the given category.
// It performs full resolution: discovers nodes, detects platform/GPU, resolves
// options, renders templates, applies overlays, and prunes applied overlays.
//
// resolvedFabric is the fabric to record on the category status, or "" when
// the fabric did not choose the render (ADR-110).
func (r *CertificationReconciler) createWorkflowForCategory(
	ctx context.Context, certification *nvcrev1alpha1.Certification, category nvcrev1alpha1.CertificateCategory,
) (string, nvcrev1alpha1.Fabric, error) {
	log := logf.FromContext(ctx)

	b, err := r.prepareCategoryBuild(ctx, certification, category, false)
	if err != nil {
		return "", "", err
	}
	var resolvedFabric nvcrev1alpha1.Fabric
	if b.fabric.Surface {
		resolvedFabric = nvcrev1alpha1.Fabric(b.fabric.Fabric)
	}
	opts, gkeNetworks, tcpxoPlugin, archFallbackMessage := b.opts, b.gkeNetworks, b.tcpxoPlugin, b.archFallbackMessage

	// --- 3. Render templates (entry.Build) and apply overlays ---
	// The first pass names the OCI RDMA network with a sentinel. Only a
	// Workflow that still carries it once overlays are applied attaches that
	// network, so only then are NetworkAttachmentDefinitions listed and the
	// spec built again with the detected name (ADR-103). Every other
	// category, and every other platform, keeps the first pass.
	workflowSpec, applied, ociNetwork, err := r.buildWorkflowSpecDetectingOCINetwork(
		ctx, certification, category, b.entry, b.config, b.detectedPlatform, b.gpuArch, b.nodes)
	if err != nil {
		return "", "", err
	}

	// Every post-resolve transform runs in one named stage, in the order
	// ADR-079 pins. They all belong here rather than earlier because platform
	// overrides also choose schedulers and images, and the resolved options
	// must win over all of them. The stage also persists the resolved
	// gang-scheduling intent on the Workflow and checks the effective
	// manifests against it.
	if err := platform.ApplyResolvedWorkflowTransforms(&workflowSpec, platform.ResolvedWorkflowTransforms{
		GangScheduler:      certification.Spec.GangScheduler,
		Image:              opts.Image,
		WorkloadLabels:     workload.LabelsOf(opts.WorkloadMetadata),
		Env:                opts.Env,
		NetworkAttachments: opts.NetworkAttachments,
	}); err != nil {
		return "", "", fmt.Errorf("applying resolved transforms for %s/%s: %w", category.Domain, category.Variant, err)
	}

	if len(applied) > 0 || len(workflowSpec.Overrides) > 0 {
		log.Info("Resolved overlays",
			"domain", category.Domain, "variant", category.Variant,
			"applied", len(applied), "remaining", len(workflowSpec.Overrides))
	}

	// --- 5. Create Workflow ---
	if deadline, hasDeadline, err := certificationDeadline(certification); err == nil && hasDeadline {
		workflowSpec.Orchestration.Execution.Deadline = &metav1.Time{Time: deadline}
	}
	workflowName := r.getWorkflowName(certification, category)
	workflow := &nvcrev1alpha1.Workflow{
		Name:      workflowName,
		Namespace: certification.Namespace,
		Labels: map[string]string{
			labelManagedBy:       managedByValue,
			labelCertification:   certification.Name,
			labelCategoryDomain:  category.Domain,
			labelCategoryVariant: category.Variant,
		},
		Spec: workflowSpec,
	}
	// Record what the operator asked for. The report otherwise infers the scale
	// from what was applied, and those differ: an entry whose template ignores
	// testScale still partitions one node per group, so an intra-rack request came
	// out as "intra-node" in the report.
	if opts.TestScale != "" {
		workflow.Annotations = map[string]string{
			annotationRequestedTestScale: opts.TestScale,
		}
	}

	if err := controllerutil.SetControllerReference(certification, workflow, r.Scheme); err != nil {
		return "", "", fmt.Errorf("failed to set owner reference on Workflow: %w", err)
	}

	log.Info("Creating Workflow", "name", workflowName, "domain", category.Domain, "variant", category.Variant)
	if err := r.Create(ctx, workflow); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Never adopt a pre-existing Workflow blindly. Fetch it and verify it
			// is the one this Certification created (a duplicate create caused by
			// cache lag or a crash-retry). A foreign Workflow with the generated
			// name is never recorded — the finalizer would otherwise delete it.
			//
			// Read live. AlreadyExists is proof the object is on the API server,
			// so a NotFound from the cache here is lag by definition, and it
			// would surface as an untyped error that both callers turn into a
			// terminal CertificationFailed for the whole run (issue #384).
			existing := &nvcrev1alpha1.Workflow{}
			if getErr := r.workflowReader().Get(ctx, client.ObjectKeyFromObject(workflow), existing); getErr != nil {
				// Retryable, not terminal. A 5xx or a timeout says nothing about
				// the holder, and a NotFound here means the holder was deleted
				// between the Create and this read, which leaves the name free
				// for the next attempt. Neither should burn the whole run.
				return "", "", &retryableCreateError{
					err: fmt.Errorf("failed to get existing Workflow %s: %w", workflowName, getErr),
				}
			}
			if !metav1.IsControlledBy(existing, certification) {
				// A foreign holder that is already terminating (e.g. the child of
				// a same-named Certification that was just deleted) releases the
				// name shortly: retry with backoff instead of failing terminally.
				if !existing.DeletionTimestamp.IsZero() {
					return "", "", &retryableCreateError{
						err: fmt.Errorf("existing Workflow %q in namespace %q is being deleted; retrying",
							workflowName, certification.Namespace),
					}
				}
				return "", "", &nameCollisionError{
					Reason: ReasonWorkflowNameCollision,
					Message: fmt.Sprintf("Workflow %q already exists in namespace %q and is not controlled by Certification %q; refusing to adopt it",
						workflowName, certification.Namespace, certification.Name),
				}
			}
			log.Info("Workflow already exists and is controlled by this Certification, proceeding", "name", workflowName)
		} else {
			log.Error(err, "Failed to create Workflow", "name", workflowName)
			// One event per failed Create attempt. A successful status write makes
			// the Certification terminal; a failed status write deliberately leaves
			// it non-terminal so the error-driven retry can try the Create again.
			r.warnf(certification, ReasonWorkflowCreationError,
				"Failed to create Workflow %s: %v", workflowName, err)
			createErr := fmt.Errorf("failed to create Workflow %s: %w", workflowName, err)
			statusErr := r.setCertificationFailed(ctx, certification, ReasonWorkflowFailed,
				fmt.Sprintf("Failed to create Workflow %s: %v", workflowName, err))
			if statusErr != nil {
				log.Error(statusErr, "Failed to update Certification status after Workflow creation failure")
			}
			return "", "", &workflowCreateRejectedError{err: errors.Join(createErr, statusErr)}
		}
	} else {
		// Only the reconcile whose Create succeeded warns, so a retry that finds
		// the Workflow already there does not repeat it.
		r.warnGCPH100DetectionFallbacks(certification, gkeNetworks, tcpxoPlugin)
		if len(ociNetwork.Skipped) > 0 {
			r.normalf(certification, ReasonSecondaryNetworkDetection, "%s/%s: %s",
				category.Domain, category.Variant, ociNetworkSkippedMessage(ociNetwork))
		}
		if archFallbackMessage != "" {
			r.warnf(certification, ReasonGPUArchitectureDefaults,
				"%s/%s: %s", category.Domain, category.Variant, archFallbackMessage)
		}
		if b.fabric.Notice != "" {
			r.normalf(certification, ReasonFabricDetection,
				"%s/%s: %s", category.Domain, category.Variant, b.fabric.Notice)
		}
	}

	return workflowName, resolvedFabric, nil
}

// categoryBuild is what createWorkflowForCategory resolves for a category
// before its templates render: the catalog entry, the BuildConfig, and what
// overlay matching and the post-resolve stage need.
type categoryBuild struct {
	entry               *catalog.Entry
	config              catalog.BuildConfig
	opts                nvcrev1alpha1.CategoryOptions
	detectedPlatform    string
	gpuArch             string
	nodes               []corev1.Node
	archFallbackMessage string
	gkeNetworks         gkeNetworkDetection
	tcpxoPlugin         tcpxoPluginDetection
	fabric              FabricResolution
}

// prepareCategoryBuild is steps 1 and 2 of createWorkflowForCategory: it
// discovers the target nodes, detects the platform and GPU architecture,
// resolves the options and nodesPerJob, and assembles the BuildConfig. The
// up-front OCI RDMA network check calls it with preflight true. A preflight
// build only needs the platform and the resolved first-pass spec: it emits no
// NIC detection event, which comes only from the category's own Workflow
// creation, and it resolves the fabric without reading the cluster
// (ADR-110), since it goes on only for OCI, where nothing is detected.
func (r *CertificationReconciler) prepareCategoryBuild(
	ctx context.Context, certification *nvcrev1alpha1.Certification, category nvcrev1alpha1.CertificateCategory,
	preflight bool,
) (categoryBuild, error) {
	entry := catalog.Lookup(category.Domain, category.Variant)
	if entry == nil {
		return categoryBuild{}, fmt.Errorf("unknown certification category: %s/%s", category.Domain, category.Variant)
	}

	// --- 1. Discover nodes (shared context for nodesPerJob + overlays) ---
	// Cordoned nodes are discarded here. The Workflow runs the same discovery and
	// records them on its own status, which is where the report reads coverage
	// from, so recording them twice would only risk the two disagreeing.
	nodes, _, _, err := discoverTargetNodes(ctx, r.Client, r.APIReader, &certification.Spec.Target)
	if err != nil {
		return categoryBuild{}, fmt.Errorf("discovering target nodes: %w", err)
	}
	if len(nodes) == 0 {
		return categoryBuild{}, fmt.Errorf("%s/%s: %w", category.Domain, category.Variant, errNoNodesMatch)
	}

	// Best-effort platform + GPU detection for overlay context.
	detectedPlatform := DetectPlatform(nodes)
	// Size the job against the nodes that will actually run it. The Workflow
	// filters a heterogeneous target down to one GPU architecture before it
	// partitions, so a nodesPerJob derived from the whole target can ask for more
	// nodes than survive that filter, and partitioning then fails with a shortfall
	// the operator did not cause. Apply the same filter here so the two agree.
	gpuArch, archNodes := detectGPUArchConsistent(nodes)
	if gpuArch == "" || gpuArch == gpuArchUnknown {
		// Fall back to nodeSelector-based detection
		gpuArch = catalog.GPUArchFromNodeSelector(certification.Spec.Target.NodeSelector)
		archNodes = nodes
	}
	if gpuArch == "" {
		return categoryBuild{}, fmt.Errorf(
			"cannot determine GPU architecture from target nodeSelector" +
				" (nvidia.com/gpu.product label is required)",
		)
	}

	// --- 2. Resolve options + nodesPerJob ---
	opts := ResolveOptions(&certification.Spec.CategoryOptions, category.Options)
	if err := CheckResolvedNetworkAttachments(&opts); err != nil {
		return categoryBuild{}, fmt.Errorf("%s/%s: %w", category.Domain, category.Variant, err)
	}

	nd := catalog.GPUDefaults(gpuArch, detectedPlatform)
	gpusPerNode := nd.GpusPerNode
	mlnxPerNode := nd.MlnxPerNode
	if opts.GpusPerNode != nil {
		gpusPerNode = *opts.GpusPerNode
	}
	if opts.MlnxPerNode != nil {
		mlnxPerNode = *opts.MlnxPerNode
	}
	// An architecture missing from gpu-defaults.yaml had no node shape and
	// fell back to the Go-side default unless the options set the counts; say
	// so on the Certification, with the resolved counts, instead of running
	// silently at the wrong rank count (ADR-094). Emitted below, only by the
	// reconcile whose Create succeeds, like the GCP H100 detection warnings.
	archFallbackMessage := gpuArchFallbackMessage(gpuArch, gpusPerNode, mlnxPerNode, gpuArchFieldHintCertification)
	// The NIC resource name has no architecture default: it depends on the
	// RDMA device plugin the site runs. The field always wins; when it is
	// unset on the on-prem GB200/GB300 or x86 HGX B200/B300 target the
	// overrides match, detection
	// fills the gap from node allocatable, but only when exactly one
	// candidate (rdma/* or nvidia.com/mlnxnics) is allocatable at the
	// resolved mlnxPerNode count — the amount the templates will request per
	// container — on every node the job is sized against (the same
	// arch-filtered set nodesPerJob resolution uses). Zero or multiple
	// candidates means nothing is injected and a Normal event says why;
	// detection never guesses (ADR-075).
	// An explicit networkAttachments list owns the NIC wiring (issue #400),
	// so detection is skipped rather than adding a second NIC request.
	nicResourceName := ""
	if len(opts.NetworkAttachments) == 0 {
		nicDetected := resolveNICResourceName(
			opts.NicResourceName, detectedPlatform, gpuArch, archNodes, mlnxPerNode)
		nicResourceName = nicDetected.Name
		if !preflight && nicDetected.Ran && nicResourceName == "" {
			r.normalf(certification, ReasonNICResourceDetection,
				"%s/%s: %s", category.Domain, category.Variant, nicDetectionMessage(nicDetected))
		}
	}
	capableNodes, err := dropUnderCapacityNodes(archNodes, category, gpusPerNode)
	if err != nil {
		return categoryBuild{}, err
	}

	// The fabric is resolved on the nodes the job can run on (ADR-110), the
	// capable set the GCP H100 detections below use too: a node the capacity
	// filter drops never runs the job, so it must neither fail an explicit
	// spec.fabric nor make detection inconclusive. An explicit value the
	// nodes cannot carry fails the Certification; otherwise AWS GB300 is
	// detected, and every other target takes its platform default. A
	// preflight build passes no nodes, so it reads nothing for the fabric;
	// the category's own build resolves against the cluster.
	nodesForFabric := capableNodes
	if preflight {
		nodesForFabric = nil
	}
	fabric, err := resolveFabric(
		ctx, r.workflowReader(), certification.Spec.Fabric, detectedPlatform, gpuArch, nodesForFabric)
	if err != nil {
		if _, ok := errors.AsType[*fabricValidationError](err); ok {
			return categoryBuild{}, err
		}
		return categoryBuild{}, &retryableCreateError{
			err: fmt.Errorf("%s/%s: fabric detection: %w", category.Domain, category.Variant, err),
		}
	}

	// The GCP H100 TCPXO patch attaches the pod to the node's GPU NIC networks
	// by name, and the provisioner chose those names, so they are detected from
	// the nodes the job can run on: the capable set nodesPerJob is sized from,
	// which the Workflow filters to again. An under-capacity node never runs
	// the job, so its networks must not force the fallback. When detection
	// refuses, the catalog default is rendered, and a Warning says why once
	// the Workflow is created.
	gkeNetworks := resolveGKETCPXONetworks(detectedPlatform, gpuArch, capableNodes)

	// The GCP H100 workload images and the tcpxo-daemon image follow the
	// TCPXO plugin release GKE installed, read from the installer pods on the
	// same capable nodes, since node pools can run different releases. The
	// installer pods live in kube-system and carry no NVCRE job label, so the
	// cache never holds them (ADR-102) and podread reads them from the API server.
	// When no mapped release results, the nearest safe profile is rendered,
	// and a Warning says why once the Workflow is created.
	tcpxoPlugin := resolveTCPXOPluginVersion(ctx, newPodReader(r.Client, r.APIReader), detectedPlatform, gpuArch, capableNodes)

	nodesPerJob, err := resolveNodesPerJob(capableNodes, category, opts, entry, gpusPerNode, gpuArch)
	if err != nil {
		return categoryBuild{}, err
	}

	enableMNNVL := derefBool(opts.EnableMNNVL)
	if opts.EnableMNNVL == nil {
		enableMNNVL = DefaultEnableMNNVL(gpuArch)
	}

	buildConfig := catalog.BuildConfig{
		ImagePullSecrets:           opts.ImagePullSecrets,
		StorageClassName:           opts.StorageClassName,
		NodesPerJob:                nodesPerJob,
		GpusPerNode:                gpusPerNode,
		MlnxPerNode:                mlnxPerNode,
		NicResourceName:            nicResourceName,
		Fabric:                     fabric.Fabric,
		EFAPerNode:                 fabric.EFAPerNode,
		RDMADeviceAccess:           opts.RDMADeviceAccess,
		NetworkAttachments:         opts.NetworkAttachments,
		GKETCPXONetworks:           gkeNetworks.Names,
		TCPXOPluginVersion:         tcpxoPlugin.Version,
		Resources:                  opts.Resources,
		EnableMNNVL:                enableMNNVL,
		EnableCheckpoint:           derefBool(opts.EnableCheckpoint),
		MaxSteps:                   derefInt32(opts.MaxSteps),
		ExitDurationMins:           derefInt32(opts.ExitDurationMins),
		GemmFloorTFLOPS:            derefInt32(opts.GemmFloorTFLOPS),
		StartupStallTimeoutSeconds: derefInt32(opts.StartupStallTimeoutSeconds),
		GPUArchitecture:            gpuArch,
		SaveInterval:               derefInt32(opts.SaveInterval),
		SaveRetainInterval:         derefInt32(opts.SaveRetainInterval),
		SaveTopK:                   derefInt32(opts.SaveTopK),
		StorageSize:                opts.StorageSize,
		TestScale:                  opts.TestScale,
		MaxBytes:                   opts.MaxBytes,
		NumIterations:              derefInt32(opts.NumIterations),
		NumCycles:                  derefInt32(opts.NumCycles),
		Thresholds:                 opts.Thresholds,
		MaxConcurrent:              derefInt32(opts.MaxConcurrent),
		MinGroupSize:               derefInt32(opts.MinGroupSize),
		RepeatCount:                derefInt32(opts.RepeatCount),
		MaxRestarts:                derefInt32(opts.MaxRestarts),
		TimeoutPerJob:              opts.TimeoutPerJob,
		MeasurementTimeout:         opts.MeasurementTimeout,
		SourceRepo:                 opts.SourceRepo,
		DCGMHost:                   opts.DCGMHost,
	}
	return categoryBuild{
		entry: entry, config: buildConfig, opts: opts, detectedPlatform: detectedPlatform, gpuArch: gpuArch,
		nodes: nodes, archFallbackMessage: archFallbackMessage, gkeNetworks: gkeNetworks, tcpxoPlugin: tcpxoPlugin,
		fabric: fabric,
	}, nil
}

// buildResolvedWorkflowSpec renders the catalog entry and applies and prunes
// the overlays that match the detected platform and GPU architecture. It is
// the whole of steps 3 and 4 of createWorkflowForCategory, so the second
// build that follows OCI RDMA network detection resolves exactly as the
// first one did.
func buildResolvedWorkflowSpec(
	entry *catalog.Entry, category nvcrev1alpha1.CertificateCategory, target nvcrev1alpha1.TargetSpec,
	config catalog.BuildConfig, detectedPlatform, gpuArch string, nodes []corev1.Node,
) (nvcrev1alpha1.WorkflowSpec, []nvcrev1alpha1.AppliedOverride, error) {
	spec, err := entry.Build(target, config)
	if err != nil {
		return spec, nil, fmt.Errorf("building workflow for %s/%s: %w", category.Domain, category.Variant, err)
	}
	orch := &nvcrev1alpha1.OrchestrationStatus{
		DetectedPlatform:        detectedPlatform,
		DetectedGPUArchitecture: gpuArch,
	}
	octx := BuildOverrideContext(&spec, orch, nodes, config.Fabric)
	applied, err := ApplyOverridesWithTracking(&spec, octx)
	if err != nil {
		return spec, nil, fmt.Errorf("applying overrides for %s/%s: %w", category.Domain, category.Variant, err)
	}
	pruneAppliedOverrides(&spec, applied)
	pruneUnmatchableOverrides(&spec, octx)
	return spec, applied, nil
}

// buildWorkflowSpecDetectingOCINetwork runs the first pass with the sentinel
// network, and when its resolved spec still carries it, detects the OCI RDMA
// network and runs the second pass with that name (ADR-103). The returned
// selection is empty when detection did not run.
func (r *CertificationReconciler) buildWorkflowSpecDetectingOCINetwork(
	ctx context.Context, certification *nvcrev1alpha1.Certification, category nvcrev1alpha1.CertificateCategory,
	entry *catalog.Entry, config catalog.BuildConfig, detectedPlatform, gpuArch string, nodes []corev1.Node,
) (nvcrev1alpha1.WorkflowSpec, []nvcrev1alpha1.AppliedOverride, ociNetworkSelection, error) {
	config.OCISecondaryNetwork = catalog.OCISecondaryNetworkUnresolved
	spec, applied, err := buildResolvedWorkflowSpec(entry, category, certification.Spec.Target, config, detectedPlatform, gpuArch, nodes)
	if err != nil {
		return spec, nil, ociNetworkSelection{}, err
	}
	ociNetwork, err := r.resolveOCINetworkIfAttached(ctx, certification, category, &spec)
	if err != nil {
		return spec, nil, ociNetworkSelection{}, err
	}
	if ociNetwork.Name != "" {
		config.OCISecondaryNetwork = ociNetwork.Name
		spec, applied, err = buildResolvedWorkflowSpec(entry, category, certification.Spec.Target, config, detectedPlatform, gpuArch, nodes)
		if err != nil {
			return spec, nil, ociNetworkSelection{}, err
		}
	}
	// Whichever pass is kept, never create a Workflow that names the
	// sentinel. Build is pure in its config, so this only fires on an NVCRE
	// bug.
	leftover, err := catalog.SpecReferencesNetwork(&spec, catalog.OCISecondaryNetworkUnresolved)
	if err != nil {
		return spec, nil, ociNetworkSelection{}, fmt.Errorf("%s/%s: %w", category.Domain, category.Variant, err)
	}
	if leftover {
		return spec, nil, ociNetworkSelection{}, fmt.Errorf("%s/%s: the Workflow still names %s after OCI RDMA network detection",
			category.Domain, category.Variant, catalog.OCISecondaryNetworkUnresolved)
	}
	return spec, applied, ociNetwork, nil
}

// resolveOCINetworkIfAttached detects the OCI RDMA network when the first
// pass's resolved spec still carries catalog.OCISecondaryNetworkUnresolved,
// and returns an empty selection when it does not. A terminal detection
// failure comes back as a *secondaryNetworkError, a transient list error as a
// *retryableCreateError.
//
// It lists NADs for each category's Workflow, where the CLI lists once for
// all of them. The categories run one after another, possibly hours apart,
// so a NAD can change before a later category starts; the one check that
// runs before any Workflow is preflightOCISecondaryNetwork.
func (r *CertificationReconciler) resolveOCINetworkIfAttached(
	ctx context.Context, certification *nvcrev1alpha1.Certification,
	category nvcrev1alpha1.CertificateCategory, spec *nvcrev1alpha1.WorkflowSpec,
) (ociNetworkSelection, error) {
	attaches, err := catalog.SpecReferencesNetwork(spec, catalog.OCISecondaryNetworkUnresolved)
	if err != nil {
		return ociNetworkSelection{}, fmt.Errorf("%s/%s: %w", category.Domain, category.Variant, err)
	}
	if !attaches {
		return ociNetworkSelection{}, nil
	}
	sel, err := resolveOCISecondaryNetwork(ctx, r.workflowReader(), certification.Namespace)
	if err == nil {
		return sel, nil
	}
	if snErr, ok := errors.AsType[*secondaryNetworkError](err); ok {
		return ociNetworkSelection{}, &secondaryNetworkError{
			Message:   fmt.Sprintf("%s/%s: %s", category.Domain, category.Variant, snErr.Message),
			Forbidden: snErr.Forbidden,
		}
	}
	return ociNetworkSelection{}, &retryableCreateError{
		err: fmt.Errorf("%s/%s: OCI RDMA network detection: %w", category.Domain, category.Variant, err),
	}
}

// preflightOCISecondaryNetwork detects the OCI RDMA network once, before the
// first category's Workflow exists, so a missing or ambiguous
// NetworkAttachmentDefinition fails the Certification before any workload
// runs rather than after the categories ahead of the one that attaches it
// (ADR-103). It renders each category's first pass as createWorkflowForCategory
// does and detects at the first one that attaches the network, since
// detection does not depend on the category. A category it cannot prepare is
// skipped: createWorkflowForCategory reports that error when the category's
// turn comes.
func (r *CertificationReconciler) preflightOCISecondaryNetwork(
	ctx context.Context, certification *nvcrev1alpha1.Certification,
) error {
	for _, category := range certification.Spec.Categories {
		b, err := r.prepareCategoryBuild(ctx, certification, category, true)
		if err != nil {
			continue
		}
		if b.detectedPlatform != platform.OCI {
			// Only the OCI fragment names the network, and every category
			// targets the same nodes.
			return nil
		}
		b.config.OCISecondaryNetwork = catalog.OCISecondaryNetworkUnresolved
		spec, _, err := buildResolvedWorkflowSpec(
			b.entry, category, certification.Spec.Target, b.config, b.detectedPlatform, b.gpuArch, b.nodes)
		if err != nil {
			continue
		}
		sel, err := r.resolveOCINetworkIfAttached(ctx, certification, category, &spec)
		if err != nil || sel.Name != "" {
			return err
		}
	}
	return nil
}

// warnGCPH100DetectionFallbacks emits one Warning per GCP H100 detection that
// ran without an exact result, so a fallback was rendered in its place. The
// messages carry no category: the result is the same for every category, so
// every category emits the same text. The Certification's resourceVersion
// advances between categories, so each emission lands as its own event
// rather than incrementing a series.
func (r *CertificationReconciler) warnGCPH100DetectionFallbacks(
	certification *nvcrev1alpha1.Certification, gkeNetworks gkeNetworkDetection, tcpxoPlugin tcpxoPluginDetection,
) {
	if gkeNetworks.Ran && len(gkeNetworks.Names) == 0 {
		r.warnf(certification, ReasonGKENetworkDetection, "%s", gkeNetworkDetectionMessage(gkeNetworks))
	}
	if tcpxoPlugin.Ran && !tcpxoPlugin.Exact {
		r.warnf(certification, ReasonTCPXOPluginDetection, "%s", tcpxoPluginDetectionMessage(tcpxoPlugin))
	}
}

// retryableCreateError marks a createWorkflowForCategory failure that a later
// reconcile can still get past: a live read that failed for its own reasons, or
// a foreign holder that is already on its way out. Without it both callers send
// the error to setCertificationFailed(ReasonWorkflowValidationFailed), which is
// terminal, and no category WorkflowRef was recorded on this path so
// recoverIfWorkflowStillRunning has nothing to recover from. One 503 would end
// the run (issue #384).
type retryableCreateError struct {
	err error
}

func (e *retryableCreateError) Error() string { return e.err.Error() }
func (e *retryableCreateError) Unwrap() error { return e.err }

// workflowCreateRejectedError tells createWorkflowForCategory callers that the
// Create path already attempted the specific WorkflowFailed status write. The
// callers must not overwrite it with their generic WorkflowValidationFailed
// catch-all. Its wrapped error preserves both the Create and status failures.
type workflowCreateRejectedError struct {
	err error
}

func (e *workflowCreateRejectedError) Error() string { return e.err.Error() }
func (e *workflowCreateRejectedError) Unwrap() error { return e.err }

// CheckResolvedNetworkAttachments checks the networkAttachments exclusions on
// one category's merged options. The CRD rules and readCertification each read
// one options block, so a spec-level rdmaDeviceAccess: hostPath and a
// per-category list (or the reverse) pass both and only meet here. Unlike
// nicResourceName, which a category's list replaces in ResolveOptions,
// hostPath is not cleared: it changes how every container reaches the RDMA
// devices, and dropping it silently would run a configuration nobody asked
// for. The Certification fails instead (WorkflowValidationFailed), with the
// category and the fix in the message. The nicResourceName check is
// defensive, since ResolveOptions never leaves both.
func CheckResolvedNetworkAttachments(opts *nvcrev1alpha1.CategoryOptions) error {
	if len(opts.NetworkAttachments) == 0 {
		return nil
	}
	if opts.NicResourceName != nil {
		return errors.New("networkAttachments and nicResourceName are mutually exclusive")
	}
	if opts.RDMADeviceAccess == nvcrev1alpha1.RDMADeviceAccessHostPath {
		return errors.New("networkAttachments cannot be combined with rdmaDeviceAccess: hostPath," +
			" including when one is set at the spec level and the other in the category's options;" +
			" set rdmaDeviceAccess: devicePlugin in a category that inherits hostPath with a list," +
			" or nicResourceName in a category that inherits the list and needs hostPath")
	}
	return nil
}

// ResolveOptions merges per-category overrides with global defaults.
// Returns a flat CategoryOptions with all values resolved.
func ResolveOptions(global *nvcrev1alpha1.CategoryOptions, override *nvcrev1alpha1.CategoryOptions) nvcrev1alpha1.CategoryOptions {
	resolved := *global
	// The struct copy above aliases every map, slice and pointer in global.
	// Workload labels are the one option merged rather than replaced, so they
	// have to be detached before anything writes to them — otherwise the
	// merge would edit the Certification's own global map. This runs before
	// the early return so the result is never aliased either way.
	resolved.WorkloadMetadata = resolveWorkloadMetadata(global, override)
	// Environment variables merge by name for the same reason labels merge by
	// key: two variables are independent intents, and a category that names one
	// should not silently drop a global one. Detached here, before the early
	// return, so the result never aliases the Certification's own slice.
	resolved.Env = resolveEnv(global, override)
	if override == nil {
		return resolved
	}
	if override.NodesPerJob != nil {
		resolved.NodesPerJob = override.NodesPerJob
	}
	if override.EnableCheckpoint != nil {
		resolved.EnableCheckpoint = override.EnableCheckpoint
	}
	if override.MaxSteps != nil {
		resolved.MaxSteps = override.MaxSteps
	}
	if override.ExitDurationMins != nil {
		resolved.ExitDurationMins = override.ExitDurationMins
	}
	if override.GemmFloorTFLOPS != nil {
		resolved.GemmFloorTFLOPS = override.GemmFloorTFLOPS
	}
	// A non-nil override wins, including a pointer to zero.
	resolved.StartupStallTimeoutSeconds = cmp.Or(override.StartupStallTimeoutSeconds, resolved.StartupStallTimeoutSeconds)
	if override.GpusPerNode != nil {
		resolved.GpusPerNode = override.GpusPerNode
	}
	if override.MlnxPerNode != nil {
		resolved.MlnxPerNode = override.MlnxPerNode
	}
	// networkAttachments and nicResourceName are two ways to say how the
	// workers reach the fabric, and the CRD keeps them exclusive within one
	// options block. A category that sets either replaces whichever the spec
	// level set, so a spec-level nicResourceName never leaks into a category
	// that lists its attachments, or the reverse.
	if override.NicResourceName != nil {
		resolved.NicResourceName = override.NicResourceName
		resolved.NetworkAttachments = nil
	}
	if override.NetworkAttachments != nil {
		resolved.NetworkAttachments = override.NetworkAttachments
		resolved.NicResourceName = nil
	}
	if override.RDMADeviceAccess != "" {
		resolved.RDMADeviceAccess = override.RDMADeviceAccess
	}
	if override.Resources != nil {
		resolved.Resources = override.Resources
	}
	if override.EnableMNNVL != nil {
		resolved.EnableMNNVL = override.EnableMNNVL
	}
	// String options take the override whenever it is non-empty. Written with
	// cmp.Or rather than a branch each: there are eight of them, they are
	// mutually independent, and spelled as ifs they were most of this
	// function's cyclomatic complexity for no reader benefit.
	resolved.Image = cmp.Or(override.Image, resolved.Image)
	resolved.StorageSize = cmp.Or(override.StorageSize, resolved.StorageSize)
	resolved.TestScale = cmp.Or(override.TestScale, resolved.TestScale)
	resolved.MaxBytes = cmp.Or(override.MaxBytes, resolved.MaxBytes)
	resolved.TimeoutPerJob = cmp.Or(override.TimeoutPerJob, resolved.TimeoutPerJob)
	resolved.MeasurementTimeout = cmp.Or(override.MeasurementTimeout, resolved.MeasurementTimeout)
	resolved.SourceRepo = cmp.Or(override.SourceRepo, resolved.SourceRepo)
	resolved.DCGMHost = cmp.Or(override.DCGMHost, resolved.DCGMHost)
	if len(override.ImagePullSecrets) > 0 {
		resolved.ImagePullSecrets = override.ImagePullSecrets
	}
	if override.StorageClassName != nil {
		resolved.StorageClassName = override.StorageClassName
	}
	if override.SaveInterval != nil {
		resolved.SaveInterval = override.SaveInterval
	}
	if override.SaveRetainInterval != nil {
		resolved.SaveRetainInterval = override.SaveRetainInterval
	}
	if override.SaveTopK != nil {
		resolved.SaveTopK = override.SaveTopK
	}
	if override.NumIterations != nil {
		resolved.NumIterations = override.NumIterations
	}
	if override.NumCycles != nil {
		resolved.NumCycles = override.NumCycles
	}
	if len(override.Thresholds) > 0 {
		resolved.Thresholds = override.Thresholds
	}
	if override.MaxConcurrent != nil {
		resolved.MaxConcurrent = override.MaxConcurrent
	}
	if override.MinGroupSize != nil {
		resolved.MinGroupSize = override.MinGroupSize
	}
	if override.RepeatCount != nil {
		resolved.RepeatCount = override.RepeatCount
	}
	if override.MaxRestarts != nil {
		resolved.MaxRestarts = override.MaxRestarts
	}
	return resolved
}

// resolveWorkloadMetadata merges global and per-category workload labels per
// key, with the per-category value winning.
//
// This is deliberately different from the wholesale replacement used by the
// maps, slices and pointers beside it — Thresholds, Resources,
// ImagePullSecrets. A queue label and a cost-attribution label are
// independent intents, so a category that names one should not silently drop
// the other. The consequence is that a category can change or add a key but
// cannot remove a global one; a category needing a wholly different map must
// not set those keys globally.
//
// Every returned map is freshly allocated, so no caller can reach back into
// the Certification through the result.
func resolveWorkloadMetadata(global, override *nvcrev1alpha1.CategoryOptions) *nvcrev1alpha1.WorkloadMetadata {
	var overrideLabels map[string]string
	if override != nil {
		overrideLabels = workload.LabelsOf(override.WorkloadMetadata)
	}
	return workload.MetadataFrom(workload.MergeLabels(
		workload.LabelsOf(global.WorkloadMetadata), overrideLabels))
}

// resolveEnv merges global and per-category environment variables by name,
// with the per-category value winning, and preserves the order in which they
// were declared: global variables first, in their own order, then any
// per-category name the global set did not carry.
//
// Per name rather than wholesale, for the reason resolveWorkloadMetadata
// gives: two variables are independent intents. The failure mode under
// wholesale replacement is worse here than for labels, because the dropped
// value is usually the site-wide one — a category that adds an HCA pin would
// silently lose a global NCCL_NVLS_ENABLE=0 and run with NVLS on, which shows
// up as a failed or slow run rather than as anything wrong in the spec.
//
// The returned slice is freshly allocated, so no caller can reach back into
// the Certification through the result.
func resolveEnv(global, override *nvcrev1alpha1.CategoryOptions) []corev1.EnvVar {
	var overrideEnv []corev1.EnvVar
	if override != nil {
		overrideEnv = override.Env
	}
	if len(global.Env) == 0 && len(overrideEnv) == 0 {
		return nil
	}

	merged := make([]corev1.EnvVar, 0, len(global.Env)+len(overrideEnv))
	index := make(map[string]int, len(global.Env)+len(overrideEnv))
	for _, e := range global.Env {
		if i, seen := index[e.Name]; seen {
			merged[i] = e
			continue
		}
		index[e.Name] = len(merged)
		merged = append(merged, e)
	}
	for _, e := range overrideEnv {
		if i, seen := index[e.Name]; seen {
			merged[i] = e
			continue
		}
		index[e.Name] = len(merged)
		merged = append(merged, e)
	}
	return merged
}

// dropUnderCapacityNodes removes nodes that cannot supply gpusPerNode before
// the job is sized. A node reporting fewer allocatable GPUs than the per-node
// request can never schedule the workload's pods, so counting it inflates
// nodesPerJob and the resulting groups hang Pending forever (issue #82). It
// runs after gpusPerNode is resolved, because that value derives from the GPU
// architecture of the arch-filter survivors plus any explicit option — it
// never depends on the node count, so filtering by it cannot loop back into
// its own inputs.
//
// When no node can supply the request this is a hard error naming the
// requirement and the best the fleet offers, never a quiet downsize: a job
// sized for nodes that do not exist would partition into groups that cannot
// schedule. The dropped names are discarded here for the same reason cordoned
// names are (see createWorkflowForCategory): the Workflow repeats the filter
// against the rendered spec and records them on its status, which is where the
// report reads coverage from.
//
// The two tiers deliberately read the requirement from different sources.
// This tier filters with the resolved catalog-default/option gpusPerNode; the
// Workflow filters with the post-override rendered request (see
// workloadGPUsPerNode), because overrides are only applied at that tier. An
// override that raises the request therefore surfaces as a workflow-tier
// PartitionError rather than this fail-fast — the Workflow's check is the
// authoritative one, this one exists so the job is sized against nodes that
// can run the common case.
func dropUnderCapacityNodes(nodes []corev1.Node, cat nvcrev1alpha1.CertificateCategory, gpusPerNode int32) ([]corev1.Node, error) {
	capableNodes, capacityExcluded := filterNodesByGPUCapacity(nodes, gpusPerNode)
	if len(capableNodes) == 0 {
		return nil, fmt.Errorf(
			"%s/%s: no node can supply the %d nvidia.com/gpu the workload requests per node;"+
				" best available is %d across %d matching node(s)."+
				" Lower gpusPerNode or target nodes with more GPUs",
			cat.Domain, cat.Variant, gpusPerNode,
			maxAllocatableGPUs(capacityExcluded), len(capacityExcluded))
	}
	return capableNodes, nil
}

// resolveNodesPerJob determines the nodesPerJob for a category.
//
// The number is a group size for a sweep that covers the whole target, so the
// controller is free to pick it: when explicitly set it clamps to the largest
// valid node count <= min(requested, available), and otherwise auto-selects the
// largest valid count <= available nodes. "Valid" means satisfying the entry's
// constraints (minGPUs, TP×PP divisibility). When no constraints are defined,
// it uses all available nodes.
//
// The adjustments are safe here precisely because a Certification covers every
// targeted node either way: a clamp or a snap changes how the sweep is cut into
// jobs, not which nodes it reaches. A WorkloadRun with placement Unpinned makes
// the opposite promise, which is why that mode lives there and not here. See
// ADR-089.
func resolveNodesPerJob(nodes []corev1.Node, cat nvcrev1alpha1.CertificateCategory, opts nvcrev1alpha1.CategoryOptions, entry *catalog.Entry, gpusPerNode int32, gpuArch string) (int32, error) {
	n := int32(len(nodes))
	if n == 0 {
		return 0, fmt.Errorf("no matching nodes for %s/%s", cat.Domain, cat.Variant)
	}

	ceiling := n
	if opts.NodesPerJob != nil {
		ceiling = min(*opts.NodesPerJob, n)
	}

	// Use entry constraints to find the largest valid node count.
	if entry != nil && entry.MaxValidNodes != nil {
		best := entry.MaxValidNodes(ceiling, gpusPerNode, gpuArch)
		if best == 0 {
			return 0, fmt.Errorf("%s/%s: no valid node count <= %d satisfies model constraints (gpusPerNode=%d, arch=%s)",
				cat.Domain, cat.Variant, ceiling, gpusPerNode, gpuArch)
		}
		return best, nil
	}

	// No constraints — use all available nodes up to ceiling.
	return ceiling, nil
}

// pruneAppliedOverrides removes applied overlays from the spec, keeping
// only unresolved ones for the WorkflowController to handle.
func pruneAppliedOverrides(spec *nvcrev1alpha1.WorkflowSpec, applied []nvcrev1alpha1.AppliedOverride) {
	if len(applied) == 0 {
		return
	}
	appliedSet := make(map[int]bool, len(applied))
	for _, a := range applied {
		appliedSet[a.Index] = true
	}
	remaining := make([]nvcrev1alpha1.OverrideSpec, 0, len(spec.Overrides)-len(applied))
	for i, o := range spec.Overrides {
		if !appliedSet[i] {
			remaining = append(remaining, o)
		}
	}
	spec.Overrides = remaining
}

// pruneUnmatchableOverrides removes overrides whose when conditions cannot
// match the detected platform and GPU architecture. Since these are known at
// Certification build time, non-matching overrides are noise in the Workflow.
func pruneUnmatchableOverrides(spec *nvcrev1alpha1.WorkflowSpec, octx OverrideContext) {
	remaining := make([]nvcrev1alpha1.OverrideSpec, 0, len(spec.Overrides))
	for _, o := range spec.Overrides {
		matches, err := matchesWhen(o.When, octx)
		if err != nil || matches {
			remaining = append(remaining, o)
		}
	}
	spec.Overrides = remaining
}

// derefBool returns the value pointed to by p, or false if p is nil.
func derefBool(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
}

// setCertificationInProgress sets the Certification to InProgress state.
func (r *CertificationReconciler) setCertificationInProgress(ctx context.Context, certification *nvcrev1alpha1.Certification, reason, message string, extra ...func(*nvcrev1alpha1.Certification) bool) error {
	return r.setExclusiveCondition(ctx, certification, nvcrev1alpha1.CertificationInProgress, reason, message, extra...)
}

// recordedFabric returns the fabric a category status should carry: the one
// this pass resolved, or the one already recorded when this pass adopted a
// Workflow and so resolved none (ADR-110).
//
// Only the pass that creates a category's Workflow resolves the fabric.
// Adopting one an earlier pass created (issue #566) returns the name alone, so
// its resolved value is empty for want of looking, which is not the empty a
// category whose fabric did not choose the render gets. Writing the first over
// a recorded value erases it for good: once the category list exists Reconcile
// takes processNextCategory, and once a category is InProgress that function
// checks its Workflow instead of starting one, so neither write runs again.
//
// Both write sites share this so there is one decision rather than two that can
// drift. It cannot recover a fabric that was never recorded, which is what a
// status write lost outright rather than to a lagging cache leaves behind.
func recordedFabric(adopted bool, resolved, current nvcrev1alpha1.Fabric) nvcrev1alpha1.Fabric {
	if adopted {
		return current
	}
	return resolved
}

// categoryMutation adapts a per-category edit into a status-write callback.
//
// The category is resolved by index against the object the callback is handed,
// never by a pointer taken beforehand. updateStatusWithRetry refetches the
// Certification in place on a conflict, which replaces the CategoryStatuses
// backing array; a pointer into the old array would then address a discarded
// copy and the edit would be lost with the write reported as successful.
//
// Reporting whether anything actually changed keeps a no-op category edit from
// forcing a write on its own.
func categoryMutation(idx int, apply func(*nvcrev1alpha1.CertificationCategoryStatus)) func(*nvcrev1alpha1.Certification) bool {
	return func(c *nvcrev1alpha1.Certification) bool {
		if idx < 0 || idx >= len(c.Status.CategoryStatuses) {
			return false
		}
		before := c.Status.CategoryStatuses[idx].DeepCopy()
		apply(&c.Status.CategoryStatuses[idx])
		return !apiequality.Semantic.DeepEqual(before, &c.Status.CategoryStatuses[idx])
	}
}

// validationFailedCategoriesPrefix starts the message of the Certification's
// ValidationFailed condition, which lists every category whose Workflow missed
// its performance thresholds, separated by ", ".
const validationFailedCategoriesPrefix = "Performance thresholds not met in categories: "

// validationFailedCategoryName names the category at idx in the message of
// the Certification's ValidationFailed condition: "domain/variant" plus the
// suffix categoryOptionsSuffix derives from its options, the one WorkflowName
// appends before truncating, so duplicate domain/variant entries that run as
// separate Workflows get separate names. Duplicate entries whose options yield
// the same suffix, or none, share a Workflow name, and then a name, as well.
// The name is built from the same spec category WorkflowName receives
// (Spec.Categories and Status.CategoryStatuses share their order, and the spec
// is immutable); an index past the spec, which only a hand-edited status could
// produce, falls back to the status entry.
//
// The list is split back on ", ", which no name contains: domain and variant
// are catalog entry names, and every suffix token is a number, a fixed word,
// an enum value or a hex hash. A token read from a free-form option would
// break the split, so one must not be added without changing how the list is
// stored.
func validationFailedCategoryName(certification *nvcrev1alpha1.Certification, idx int) string {
	if idx >= len(certification.Spec.Categories) {
		catStatus := certification.Status.CategoryStatuses[idx]
		return catStatus.Domain + "/" + catStatus.Variant
	}
	category := certification.Spec.Categories[idx]
	name := category.Domain + "/" + category.Variant
	if category.Options != nil {
		name += categoryOptionsSuffix(category.Options)
	}
	return name
}

// mirrorWorkflowValidationFailed returns an extra func for the Certification
// status writers that sets the Certification's ValidationFailed condition when
// a category's Workflow has ValidationFailed=True. Like the Workflow's own
// condition, it is independent of the exclusive InProgress/Succeeded/Failed
// trio: it tells "the workload ran but missed its thresholds" apart from "the
// workload broke", which the Failed reason alone (WorkflowFailed) does not.
// The condition stays once set, as on the Workflow. A later category adds its
// name (validationFailedCategoryName) to the message rather than replacing the
// earlier ones. A name already listed is not added again, so mirroring the
// same category twice (a later pass over the same Workflow before the cache
// shows the first write, or the category failing again after
// recoverIfWorkflowStillRunning reopened it) leaves the condition unchanged:
// the mutation reports no change. The message is where the list lives: an
// existing condition whose message does not start with
// validationFailedCategoriesPrefix starts the list over.
// Returns nil when the Workflow met its thresholds.
func mirrorWorkflowValidationFailed(workflow *nvcrev1alpha1.Workflow, category string) func(*nvcrev1alpha1.Certification) bool {
	if !condIsTrue(workflow.Status.Conditions, nvcrev1alpha1.WorkflowValidationFailed) {
		return nil
	}
	return func(c *nvcrev1alpha1.Certification) bool {
		categories := []string{}
		if cur := meta.FindStatusCondition(c.Status.Conditions, nvcrev1alpha1.CertificationValidationFailed); cur != nil &&
			cur.Status == metav1.ConditionTrue && strings.HasPrefix(cur.Message, validationFailedCategoriesPrefix) {
			categories = strings.Split(strings.TrimPrefix(cur.Message, validationFailedCategoriesPrefix), ", ")
		}
		if !slices.Contains(categories, category) {
			categories = append(categories, category)
		}
		return meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type:               nvcrev1alpha1.CertificationValidationFailed,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonThresholdViolation,
			Message:            validationFailedCategoriesPrefix + strings.Join(categories, ", "),
			ObservedGeneration: c.GetGeneration(),
		})
	}
}

// recoverIfWorkflowStillRunning checks child Workflows of a terminal Certification.
// If any Workflow is still running (e.g., restarted after a failed iteration with
// repeatCount), it resets the Certification and category status back to InProgress
// so reconciliation continues. Returns true if recovery occurred.
func (r *CertificationReconciler) recoverIfWorkflowStillRunning(ctx context.Context, certification *nvcrev1alpha1.Certification) bool {
	log := logf.FromContext(ctx)

	// Never reopen a Certification whose run-level deadline has fired: once
	// RunDeadlineExceeded is recorded (or the deadline has passed), no category
	// may be moved back to InProgress (issue #521).
	if cond := meta.FindStatusCondition(certification.Status.Conditions, nvcrev1alpha1.CertificationFailed); cond != nil &&
		cond.Status == metav1.ConditionTrue && cond.Reason == ReasonRunDeadlineExceeded {
		return false
	}
	if deadline, hasDeadline, err := certificationDeadline(certification); err == nil && hasDeadline && !r.clock().Before(deadline) {
		return false
	}

	for i := range certification.Status.CategoryStatuses {
		catStatus := &certification.Status.CategoryStatuses[i]
		if catStatus.WorkflowRef == nil || catStatus.Status != categoryStatusFailed {
			continue
		}

		wf := &nvcrev1alpha1.Workflow{}
		ns := catStatus.WorkflowRef.Namespace
		if ns == "" {
			ns = certification.Namespace
		}
		if err := r.Get(ctx, client.ObjectKey{Name: catStatus.WorkflowRef.Name, Namespace: ns}, wf); err != nil {
			continue
		}

		// If the Workflow is not terminal (InProgress), the Certification's Failed
		// state is stale — the Workflow restarted a new iteration.
		wfFailed := meta.FindStatusCondition(wf.Status.Conditions, nvcrev1alpha1.WorkflowFailed)
		wfSucceeded := meta.FindStatusCondition(wf.Status.Conditions, nvcrev1alpha1.WorkflowSucceeded)
		wfTerminal := (wfFailed != nil && wfFailed.Status == metav1.ConditionTrue) ||
			(wfSucceeded != nil && wfSucceeded.Status == metav1.ConditionTrue)

		if !wfTerminal {
			log.Info("Recovering Certification from stale Failed state — Workflow is still running",
				"workflow", catStatus.WorkflowRef.Name, "category", catStatus.Domain+"/"+catStatus.Variant)
			reopen := categoryMutation(i, func(cs *nvcrev1alpha1.CertificationCategoryStatus) {
				cs.Status = categoryStatusInProgress
			})
			if err := r.setCertificationInProgress(ctx, certification, ReasonWorkflowRunning,
				"Recovered: Workflow still running", reopen); err != nil {
				log.Error(err, "Failed to recover Certification to InProgress")
				return false
			}
			return true
		}
	}
	return false
}

// isTerminal returns true if the Certification is in a terminal state
// (Succeeded or Failed). Matches the pattern used by Workflow and Job controllers.
func (r *CertificationReconciler) isTerminal(certification *nvcrev1alpha1.Certification) bool {
	if cond := meta.FindStatusCondition(certification.Status.Conditions, nvcrev1alpha1.CertificationSucceeded); cond != nil && cond.Status == metav1.ConditionTrue {
		return true
	}
	if cond := meta.FindStatusCondition(certification.Status.Conditions, nvcrev1alpha1.CertificationFailed); cond != nil && cond.Status == metav1.ConditionTrue {
		return true
	}
	return false
}

// setCertificationSucceeded sets the Certification to Succeeded state.
func (r *CertificationReconciler) setCertificationSucceeded(ctx context.Context, certification *nvcrev1alpha1.Certification, reason, message string, extra ...func(*nvcrev1alpha1.Certification) bool) error {
	return r.setExclusiveCondition(ctx, certification, nvcrev1alpha1.CertificationSucceeded, reason, message, extra...)
}

// setCertificationFailed sets the Certification to Failed state.
func (r *CertificationReconciler) setCertificationFailed(ctx context.Context, certification *nvcrev1alpha1.Certification, reason, message string, extra ...func(*nvcrev1alpha1.Certification) bool) error {
	return r.setExclusiveCondition(ctx, certification, nvcrev1alpha1.CertificationFailed, reason, message, extra...)
}

// setExclusiveCondition sets one condition True and all others False (mutually
// exclusive). Any extra callbacks carry the rest of the status change, so they
// are applied inside the retry and survive a conflict refetch.
func (r *CertificationReconciler) setExclusiveCondition(ctx context.Context, certification *nvcrev1alpha1.Certification, conditionType, reason, message string, extra ...func(*nvcrev1alpha1.Certification) bool) error {
	changed, transition, err := setExclusiveStatusCondition(ctx, r.Client, certification,
		func(c *nvcrev1alpha1.Certification) *[]metav1.Condition { return &c.Status.Conditions },
		[]string{
			nvcrev1alpha1.CertificationInProgress,
			nvcrev1alpha1.CertificationSucceeded,
			nvcrev1alpha1.CertificationFailed,
		},
		conditionType, reason, message, extra...,
	)
	if err != nil {
		return err
	}
	if transition != nil {
		r.eventf(certification,
			transitionEventType(transition.NewTrueType, nvcrev1alpha1.CertificationFailed),
			transition.Condition.Reason, "%s", transition.Condition.Message)
	}
	if changed {
		logf.FromContext(ctx).Info("Certification status updated", "status", conditionType, "reason", reason)
	}
	return nil
}

// getWorkflowName returns the name for the Workflow created for a given category.
// When per-category options are set, a deterministic suffix is appended so that
// duplicate domain/variant entries with different options get unique Workflows.
func (r *CertificationReconciler) getWorkflowName(certification *nvcrev1alpha1.Certification, category nvcrev1alpha1.CertificateCategory) string {
	return WorkflowName(certification.Name, category)
}

// WorkflowName is the single naming rule for the Workflow a category creates.
// Offline `nvcrectl certification render` calls it too: when the two paths
// disagree, render previews a Workflow under a name the controller never
// creates, and two categories whose options differ render documents with the
// same metadata.name, so `render | kubectl apply -f -` keeps only the last.
func WorkflowName(certName string, category nvcrev1alpha1.CertificateCategory) string {
	raw := fmt.Sprintf("%s-%s-%s", certName, category.Domain, category.Variant)
	if opts := category.Options; opts != nil {
		raw += categoryOptionsSuffix(opts)
	}
	return naming.Truncate(raw, naming.MaxWorkflowNameLen)
}

// categoryOptionsSuffix returns a deterministic string from the category options
// that distinguishes duplicate domain/variant entries. Uses short human-readable
// tokens where possible; Truncate() hashes if the result is too long.
func categoryOptionsSuffix(opts *nvcrev1alpha1.CategoryOptions) string {
	var parts []string
	if opts.NodesPerJob != nil {
		parts = append(parts, fmt.Sprintf("n%d", *opts.NodesPerJob))
	}
	if opts.EnableMNNVL != nil {
		if *opts.EnableMNNVL {
			parts = append(parts, "mnnvl")
		} else {
			parts = append(parts, "nomnnvl")
		}
	}
	if opts.TestScale != "" {
		parts = append(parts, opts.TestScale)
	}
	if opts.EnableCheckpoint != nil && *opts.EnableCheckpoint {
		parts = append(parts, "ckpt")
	}
	if opts.MaxSteps != nil {
		parts = append(parts, fmt.Sprintf("s%d", *opts.MaxSteps))
	}
	if opts.ExitDurationMins != nil {
		parts = append(parts, fmt.Sprintf("e%d", *opts.ExitDurationMins))
	}
	if opts.GpusPerNode != nil {
		parts = append(parts, fmt.Sprintf("g%d", *opts.GpusPerNode))
	}
	// "gf", not "g": g is already GpusPerNode above, and two tokens sharing a
	// prefix would make g8 and gf8 collide on a truncating hash boundary.
	if opts.GemmFloorTFLOPS != nil {
		parts = append(parts, fmt.Sprintf("gf%d", *opts.GemmFloorTFLOPS))
	}
	// Two categories of one domain and variant differing only in
	// rdmaDeviceAccess run genuinely different pods: one privileged with
	// /dev/infiniband mounted, one not. Without a token here they would share
	// a Workflow name, and the second category would adopt the first's
	// Workflow and report its result for a configuration that never ran.
	if opts.RDMADeviceAccess != "" {
		parts = append(parts, rdmaDeviceAccessToken(opts.RDMADeviceAccess))
	}
	// Running one variant twice with a setting on and off is the obvious use of
	// env, and those two categories must not share a Workflow name: the second
	// Create would come back AlreadyExists, the holder would pass the owner
	// check, and the second category would report the first's result for a
	// configuration that never ran.
	//
	// A hash rather than readable tokens, because a variable name alone does
	// not distinguish the two categories this protects (both set NCCL_ALGO; the
	// values differ) and the names are long enough that spelling them out would
	// push every name into Truncate's own hash. Issue #430 is this problem
	// across the options the suffix still omits; when its derivation lands this
	// token should give way to it.
	if token := envToken(opts.Env); token != "" {
		parts = append(parts, token)
	}
	// Same reasoning for networkAttachments: two categories that differ only
	// in the fabric they attach to run different pods. The token is a count
	// plus a short hash, since the list itself can be 16 entries long. Issue
	// #430 is reworking how option differences reach the name; this token
	// follows whatever it settles on.
	if len(opts.NetworkAttachments) > 0 {
		parts = append(parts, networkAttachmentsToken(opts.NetworkAttachments))
	}
	// A category's nicResourceName replaces a spec-level networkAttachments
	// list in ResolveOptions, so a category with no options (which inherits
	// the list) and one that sets only nicResourceName attach to different
	// fabrics. Without a token both would get the bare name, and the second
	// would adopt the first's Workflow. Hashed like env, since a resource name
	// carries a slash and can be long.
	if opts.NicResourceName != nil {
		parts = append(parts, nicResourceNameToken(*opts.NicResourceName))
	}
	if len(parts) == 0 {
		return ""
	}
	return "-" + strings.Join(parts, "-")
}

// envToken derives a short, stable token from a category's environment
// variables. Names and values both, sorted so declaration order cannot change
// a Workflow name, and deduplicated by name because ResolveOptions has already
// collapsed duplicates before this runs.
func envToken(env []corev1.EnvVar) string {
	if len(env) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(env))
	for _, e := range env {
		// Length-prefixed, not delimited. A value may contain any byte a
		// Kubernetes string may contain, newline included, so joining on a
		// separator lets one variable impersonate two: A="x\nB=y" and the pair
		// A="x", B="y" would otherwise hash the same and collide on a name.
		pairs = append(pairs, fmt.Sprintf("%d:%s=%d:%s",
			len(e.Name), e.Name, len(e.Value), e.Value))
	}
	sort.Strings(pairs)
	sum := sha256.Sum256([]byte(strings.Join(pairs, "")))
	return "env" + hex.EncodeToString(sum[:])[:8]
}

// networkAttachmentsToken renders "net<N>-<hash8>": N is the number of
// attachments and hash8 the first eight hex digits of a SHA-256 over the
// (network, resourceName) pairs in list order. Order is hashed, not sorted
// away, because it is part of what the pods get: Multus attaches the networks
// in annotation order, so the list order decides which network becomes
// net1, net2 and so on, and two lists that differ only in order are different
// configurations.
func networkAttachmentsToken(atts []nvcrev1alpha1.NetworkAttachment) string {
	h := sha256.New()
	for _, a := range atts {
		_, _ = fmt.Fprintf(h, "%s|%s\n", a.Network, a.ResourceName)
	}
	return fmt.Sprintf("net%d-%s", len(atts), hex.EncodeToString(h.Sum(nil))[:8])
}

// nicResourceNameToken renders "nic<hash8>", the first eight hex digits of a
// SHA-256 over the resource name.
func nicResourceNameToken(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "nic" + hex.EncodeToString(sum[:])[:8]
}

// rdmaDeviceAccessToken shortens an rdmaDeviceAccess value into a name-safe
// token. Any value outside the enum is rejected before it reaches here by the
// CRD on the controller path and by readCertification on the CLI path, so the
// default arm only guards against a value added to the enum without a token.
func rdmaDeviceAccessToken(value string) string {
	switch value {
	case nvcrev1alpha1.RDMADeviceAccessHostPath:
		return "hostrdma"
	case nvcrev1alpha1.RDMADeviceAccessDevicePlugin:
		return "dprdma"
	default:
		return strings.ToLower(value)
	}
}

// getRequeueInterval returns the configured requeue interval or the default.
func (r *CertificationReconciler) getRequeueInterval() time.Duration {
	if r.WorkflowRequeueInterval > 0 {
		return r.WorkflowRequeueInterval
	}
	return defaultCertificationRequeueInterval
}

// handleDeletion handles the cleanup when a Certification is being deleted.
func (r *CertificationReconciler) handleDeletion(ctx context.Context, certification *nvcrev1alpha1.Certification) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(certification, certificationFinalizer) {
		return ctrl.Result{}, nil
	}

	log.Info("Handling deletion of Certification")

	// Delete all owned Workflows
	for _, catStatus := range certification.Status.CategoryStatuses {
		if catStatus.WorkflowRef == nil {
			continue
		}
		ns := catStatus.WorkflowRef.Namespace
		if ns == "" {
			ns = certification.Namespace
		}
		workflow := &nvcrev1alpha1.Workflow{}
		// Read live. A cache miss here would skip the delete and still drop the
		// finalizer, leaving the Workflow behind for the garbage collector to
		// pick up from the OwnerReference instead of deleting it outright.
		if err := r.workflowReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: catStatus.WorkflowRef.Name}, workflow); err == nil {
			// Only delete Workflows this Certification actually created. A
			// same-named foreign Workflow (a name collision, or a stale ref)
			// must survive the finalizer.
			if !metav1.IsControlledBy(workflow, certification) {
				log.Info("Skipping Workflow not controlled by this Certification", "name", catStatus.WorkflowRef.Name)
				continue
			}
			log.Info("Deleting owned Workflow", "name", catStatus.WorkflowRef.Name)
			// The UID precondition closes the window between the ownership check
			// above and this delete: if the owned Workflow was replaced by a
			// same-named foreign one in between, the API server rejects the
			// delete with a conflict and we leave the newcomer alone.
			if err := r.Delete(ctx, workflow, client.Preconditions{UID: new(workflow.UID)}); err != nil &&
				!apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return ctrl.Result{}, fmt.Errorf("failed to delete Workflow %s: %w", catStatus.WorkflowRef.Name, err)
			}
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to get Workflow %s for deletion: %w", catStatus.WorkflowRef.Name, err)
		}
	}

	log.Info("Removing finalizer from Certification")
	controllerutil.RemoveFinalizer(certification, certificationFinalizer)
	if err := r.Update(ctx, certification); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
	}

	return ctrl.Result{}, nil
}

// derefInt32 returns the value pointed to by p, or 0 if p is nil.
func derefInt32(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

// eventf emits an event if the Recorder is configured.
func (r *CertificationReconciler) eventf(obj runtime.Object, eventType, reason, messageFmt string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(obj, nil, eventType, reason, reason, "%s", formatEventNote(messageFmt, args...))
	}
}

// warnf emits a Warning event if the Recorder is configured.
//
// Safe to call when Recorder is nil (e.g. in unit tests, or any embedding that
// constructs CertificationReconciler directly).
func (r *CertificationReconciler) warnf(obj runtime.Object, reason, messageFmt string, args ...any) {
	r.eventf(obj, corev1.EventTypeWarning, reason, messageFmt, args...)
}

// normalf emits a Normal event if the Recorder is configured. Used for
// advisory outcomes that are not failures, like NIC resource auto-detection
// declining to pick a candidate (ReasonNICResourceDetection).
//
// Safe to call when Recorder is nil, like warnf.
func (r *CertificationReconciler) normalf(obj runtime.Object, reason, messageFmt string, args ...any) {
	r.eventf(obj, corev1.EventTypeNormal, reason, messageFmt, args...)
}

// SetupWithManager sets up the controller with the Manager.
func (r *CertificationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Falling back to the cached client would re-read the same stale cache and
	// burn the category on a Workflow that exists (issue #384).
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&nvcrev1alpha1.Certification{}).
		Owns(&nvcrev1alpha1.Workflow{}).
		Named("certification").
		WithOptions(controlleropts.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}
