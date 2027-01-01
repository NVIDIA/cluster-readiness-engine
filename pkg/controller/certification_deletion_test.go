// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

type certificationDeletionWorkflowSpec struct {
	Name        string `yaml:"name"`
	Owned       bool   `yaml:"owned"`
	Labeled     bool   `yaml:"labeled"`
	Finalizer   bool   `yaml:"finalizer"`
	Terminating bool   `yaml:"terminating"`
	InCache     bool   `yaml:"inCache"`
	InAPI       bool   `yaml:"inAPI"`
}

type certificationDeletionInput struct {
	CertificationName string                              `yaml:"certificationName"`
	WorkflowRefs      []string                            `yaml:"workflowRefs"`
	Workflows         []certificationDeletionWorkflowSpec `yaml:"workflows"`
	APIListError      string                              `yaml:"apiListError"`
	Passes            []struct {
		RemoveWorkflows []string `yaml:"removeWorkflows"`
	} `yaml:"passes"`
}

type certificationDeletionDeleteCall struct {
	Name            string `json:"name"`
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
}

type certificationDeletionWorkflowState struct {
	Name        string `json:"name"`
	Terminating bool   `json:"terminating"`
}

type certificationDeletionPassOutput struct {
	RequeueAfter       string                               `json:"requeueAfter"`
	Error              string                               `json:"error,omitempty"`
	DeleteCalls        []certificationDeletionDeleteCall    `json:"deleteCalls"`
	APIListReads       int                                  `json:"apiListReads"`
	UpdateCalls        int                                  `json:"updateCalls"`
	PatchCalls         int                                  `json:"patchCalls"`
	FinalizerHeld      bool                                 `json:"finalizerStillHeld"`
	RemainingWorkflows []certificationDeletionWorkflowState `json:"remainingWorkflows"`
}

// TestCertificationDeletion pins CertificationReconciler.handleDeletion (issue
// #522): owned Workflows, whether discovered via label or via status
// workflowRef, and whether cached or only visible on the API server, are
// deleted and certificationFinalizer stays held with a requeue until every
// owned Workflow has finished terminating. Foreign Workflows are never
// deleted and never block deletion. Deletes carry UID and ResourceVersion
// preconditions, and finalizer removal uses Update so a concurrent write
// conflicts instead of being dropped.
func TestCertificationDeletion(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "certification-deletion",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input certificationDeletionInput
		if err := yaml.UnmarshalStrict([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}
		actual, err := runCertificationDeletionCase(t, input)
		if err != nil {
			return err
		}
		tc.Actual = actual
		return nil
	})
}

func runCertificationDeletionCase(t *testing.T, input certificationDeletionInput) (string, error) {
	t.Helper()
	ctx := context.Background()
	scheme := newFallbackScheme(t)
	now := metav1.Now()
	certName := input.CertificationName
	if certName == "" {
		certName = testCertName
	}

	cert := newDeletingCertification(certName, now, input.WorkflowRefs)
	cacheObjects, apiObjects := certificationDeletionObjects(cert, certName, now, input.Workflows)

	apiListReads := 0
	apiServer := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiObjects...).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				apiListReads++
				if input.APIListError != "" {
					return errors.New(input.APIListError)
				}
				return c.List(ctx, list, opts...)
			},
		}).
		Build()

	var deleteCalls []certificationDeletionDeleteCall
	var updateCalls, patchCalls int
	cache := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cacheObjects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if wf, ok := obj.(*nvcrev1alpha1.Workflow); ok {
					deleteCalls = append(deleteCalls, captureDeleteCall(wf, opts...))
					// Mirror Workflow deletes onto apiServer so both sides
					// reflect the Delete as a real API server would.
					_ = apiServer.Delete(ctx, wf.DeepCopy(), opts...)
				}
				return c.Delete(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCalls++
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patchCalls++
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &CertificationReconciler{Client: cache, APIReader: apiServer, Scheme: scheme}
	key := client.ObjectKeyFromObject(cert)

	passes := make([]certificationDeletionPassOutput, 0, len(input.Passes))
	for _, pass := range input.Passes {
		for _, name := range pass.RemoveWorkflows {
			if err := forceRemoveWorkflow(ctx, cache, name); err != nil {
				return "", err
			}
			if err := forceRemoveWorkflow(ctx, apiServer, name); err != nil {
				return "", err
			}
		}

		deleteCalls = nil
		listReadsBefore := apiListReads
		updatesBefore := updateCalls
		patchesBefore := patchCalls
		res, reconcileErr := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

		slices.SortFunc(deleteCalls, func(a, b certificationDeletionDeleteCall) int {
			return strings.Compare(a.Name, b.Name)
		})
		out := certificationDeletionPassOutput{
			RequeueAfter:       res.RequeueAfter.String(),
			DeleteCalls:        deleteCalls,
			APIListReads:       apiListReads - listReadsBefore,
			UpdateCalls:        updateCalls - updatesBefore,
			PatchCalls:         patchCalls - patchesBefore,
			FinalizerHeld:      stillHeld(ctx, cache, &nvcrev1alpha1.Certification{}, certName, certificationFinalizer),
			RemainingWorkflows: remainingCertificationDeletionWorkflows(ctx, apiServer, input.Workflows),
		}
		if reconcileErr != nil {
			out.Error = reconcileErr.Error()
		}
		if out.DeleteCalls == nil {
			out.DeleteCalls = []certificationDeletionDeleteCall{}
		}
		passes = append(passes, out)
	}

	data, err := json.MarshalIndent(struct {
		Passes []certificationDeletionPassOutput `json:"passes"`
	}{Passes: passes}, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data) + "\n", nil
}

func newDeletingCertification(name string, now metav1.Time, workflowRefs []string) *nvcrev1alpha1.Certification {
	cert := &nvcrev1alpha1.Certification{
		Name:              name,
		Namespace:         testNS,
		UID:               testCertUID,
		Finalizers:        []string{certificationFinalizer},
		DeletionTimestamp: &now,
	}
	for _, refName := range workflowRefs {
		cert.Status.CategoryStatuses = append(cert.Status.CategoryStatuses, nvcrev1alpha1.CertificationCategoryStatus{
			Domain:  testDomainCommunication,
			Variant: testVariantNCCLAllReduce,
			Status:  categoryStatusInProgress,
			WorkflowRef: &nvcrev1alpha1.WorkflowReference{
				Name:      refName,
				Namespace: testNS,
			},
		})
	}
	return cert
}

func certificationDeletionObjects(
	cert *nvcrev1alpha1.Certification,
	certName string,
	now metav1.Time,
	specs []certificationDeletionWorkflowSpec,
) (cacheObjects, apiObjects []client.Object) {
	cacheObjects = []client.Object{cert}
	for i, spec := range specs {
		wf := newCertificationDeletionWorkflow(certName, now, i, spec)
		if spec.InCache {
			cacheObjects = append(cacheObjects, wf.DeepCopy())
		}
		if spec.InAPI {
			apiObjects = append(apiObjects, wf.DeepCopy())
		}
	}
	return cacheObjects, apiObjects
}

func newCertificationDeletionWorkflow(
	certName string,
	now metav1.Time,
	index int,
	spec certificationDeletionWorkflowSpec,
) *nvcrev1alpha1.Workflow {
	ownerUID := types.UID("other-cert-uid")
	if spec.Owned {
		ownerUID = testCertUID
	}
	// Fake client requires a numeric ResourceVersion. Stable per-index values
	// keep the delete-precondition pin deterministic in goldens.
	wf := &nvcrev1alpha1.Workflow{
		Name:            spec.Name,
		Namespace:       testNS,
		UID:             types.UID("uid-" + spec.Name),
		ResourceVersion: fmt.Sprintf("%d", index+1),
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: nvcrev1alpha1.GroupVersion.String(),
			Kind:       testKindCertification,
			Name:       certName,
			UID:        ownerUID,
			Controller: new(true),
		}},
	}
	if spec.Labeled && len(validation.IsValidLabelValue(certName)) == 0 {
		// Only attach the certification label when the name is a valid label
		// value; an overlong Certification name cannot be stored as a label
		// and discovery must fall back to ownership.
		wf.Labels = map[string]string{labelCertification: certName}
	}
	if spec.Finalizer {
		wf.Finalizers = []string{workflowFinalizer}
	}
	if spec.Terminating {
		wf.DeletionTimestamp = &now
	}
	return wf
}

func captureDeleteCall(wf *nvcrev1alpha1.Workflow, opts ...client.DeleteOption) certificationDeletionDeleteCall {
	call := certificationDeletionDeleteCall{Name: wf.Name}
	deleteOpts := &client.DeleteOptions{}
	for _, opt := range opts {
		opt.ApplyToDelete(deleteOpts)
	}
	if deleteOpts.Preconditions != nil {
		if deleteOpts.Preconditions.UID != nil {
			call.UID = string(*deleteOpts.Preconditions.UID)
		}
		if deleteOpts.Preconditions.ResourceVersion != nil {
			call.ResourceVersion = *deleteOpts.Preconditions.ResourceVersion
		}
	}
	return call
}

func forceRemoveWorkflow(ctx context.Context, cl client.Client, name string) error {
	wf := &nvcrev1alpha1.Workflow{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: testNS, Name: name}, wf); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	wf.Finalizers = nil
	if err := cl.Update(ctx, wf); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err := cl.Delete(ctx, wf); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func remainingCertificationDeletionWorkflows(
	ctx context.Context,
	apiServer client.Client,
	specs []certificationDeletionWorkflowSpec,
) []certificationDeletionWorkflowState {
	remaining := []certificationDeletionWorkflowState{}
	for _, spec := range specs {
		wf := &nvcrev1alpha1.Workflow{}
		if err := apiServer.Get(ctx, client.ObjectKey{Namespace: testNS, Name: spec.Name}, wf); err == nil {
			remaining = append(remaining, certificationDeletionWorkflowState{
				Name:        wf.Name,
				Terminating: !wf.DeletionTimestamp.IsZero(),
			})
		}
	}
	return remaining
}

// TestCertificationDeletionInvalidLabelNameFallsBack pins the CodeRabbit case
// where a valid Kubernetes object name exceeds the label-value length limit.
// Discovery must list by namespace and filter by ownership instead of sending
// an illegal MatchingLabels selector that would error forever while no
// Workflows exist.
func TestCertificationDeletionInvalidLabelNameFallsBack(t *testing.T) {
	longName := strings.Repeat("a", 32) + "." + strings.Repeat("b", 31)
	if len(validation.IsValidLabelValue(longName)) == 0 {
		t.Fatalf("fixture name %q unexpectedly valid as a label value", longName)
	}
	if len(longName) > validation.DNS1123SubdomainMaxLength {
		t.Fatalf("fixture name longer than a Kubernetes object name allows")
	}

	ctx := context.Background()
	scheme := newFallbackScheme(t)
	now := metav1.Now()
	cert := newDeletingCertification(longName, now, nil)

	var usedMatchingLabels bool
	cache := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cert).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				for _, opt := range opts {
					if _, ok := opt.(client.MatchingLabels); ok {
						usedMatchingLabels = true
					}
				}
				return c.List(ctx, list, opts...)
			},
		}).
		Build()
	apiServer := fake.NewClientBuilder().WithScheme(scheme).Build()

	r := &CertificationReconciler{Client: cache, APIReader: apiServer, Scheme: scheme}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cert)})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("expected finalizer removal with no requeue, got RequeueAfter=%s", res.RequeueAfter)
	}
	if usedMatchingLabels {
		t.Fatal("list used MatchingLabels for an invalid label value")
	}
	if stillHeld(ctx, cache, &nvcrev1alpha1.Certification{}, longName, certificationFinalizer) {
		t.Fatal("finalizer still held with no owned Workflows")
	}
}

// TestCertificationDeletionDeletePreconditionsConflict pins that a stale cache
// entry whose ResourceVersion no longer matches cannot delete a Workflow that
// changed after the cache read. UID alone would still pass.
func TestCertificationDeletionDeletePreconditionsConflict(t *testing.T) {
	ctx := context.Background()
	scheme := newFallbackScheme(t)
	now := metav1.Now()
	cert := newDeletingCertification(testCertName, now, nil)
	cached := newCertificationDeletionWorkflow(testCertName, now, 0, certificationDeletionWorkflowSpec{
		Name:    "wf-stale",
		Owned:   true,
		Labeled: true,
	})
	live := cached.DeepCopy()
	live.ResourceVersion = "2"

	var deleteErr error
	cache := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cert, cached).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				call := captureDeleteCall(obj.(*nvcrev1alpha1.Workflow), opts...)
				if call.UID == "" || call.ResourceVersion == "" {
					return fmt.Errorf("delete missing UID/ResourceVersion preconditions")
				}
				if call.ResourceVersion != live.ResourceVersion {
					deleteErr = apierrors.NewConflict(
						nvcrev1alpha1.GroupVersion.WithResource("workflows").GroupResource(),
						obj.GetName(),
						errors.New("resourceVersion precondition failed"),
					)
					return deleteErr
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()
	apiServer := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live.DeepCopy()).Build()

	r := &CertificationReconciler{Client: cache, APIReader: apiServer, Scheme: scheme}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cert)})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if deleteErr == nil {
		t.Fatal("expected ResourceVersion precondition conflict on delete")
	}
	if res.RequeueAfter == 0 {
		t.Fatal("expected requeue while the owned Workflow remains")
	}
	if !stillHeld(ctx, cache, &nvcrev1alpha1.Certification{}, testCertName, certificationFinalizer) {
		t.Fatal("finalizer removed despite delete conflict leaving the Workflow")
	}
}
