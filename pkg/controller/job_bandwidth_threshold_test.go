// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

type bandwidthThresholdInput struct {
	Thresholds map[string]string `yaml:"thresholds"`
	// SucceededAgo sets how long ago the Job's Succeeded condition transitioned.
	// Defaults to 1s when empty.
	SucceededAgo string `yaml:"succeededAgo"`
	// BandwidthComplete sets Complete=True on the BandwidthMeasurement.
	BandwidthComplete bool   `yaml:"bandwidthComplete"`
	BandwidthReason   string `yaml:"bandwidthReason"`
	BandwidthMessage  string `yaml:"bandwidthMessage"`
	// BandwidthMeasuringReason sets Measuring=False with this reason when non-empty.
	BandwidthMeasuringReason string `yaml:"bandwidthMeasuringReason"`
	// BandwidthJobUID sets the nvcre.nvidia.com/job-uid annotation on the
	// BandwidthMeasurement. Defaults to uid-current; set BandwidthUnannotated
	// to leave it unset.
	BandwidthJobUID      string                          `yaml:"bandwidthJobUID"`
	BandwidthUnannotated bool                            `yaml:"bandwidthUnannotated"`
	Results              []nvcrev1alpha1.BandwidthResult `yaml:"results"`
	// IncludeIncompleteGoodput adds an incomplete GoodputMeasurement for the Job.
	IncludeIncompleteGoodput bool `yaml:"includeIncompleteGoodput"`
}

type bandwidthThresholdOutput struct {
	Requeue          bool          `json:"requeue"`
	ValidationFailed *conditionOut `json:"validationFailed"`
	Events           []string      `json:"events,omitempty"`
}

// TestCheckPerformanceThresholdsBandwidth pins how checkPerformanceThresholds
// handles BandwidthMeasurement states: a measurement that completes without
// final results (NoDataCollected, LogsUnavailable, etc.) fails threshold
// validation immediately with MeasurementUnavailable and the measurement's
// cause instead of waiting out measurementTimeout, while pending measurements
// and earlier Job attempts' measurements keep waiting (issue #450).
func TestCheckPerformanceThresholdsBandwidth(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "check-performance-thresholds-bandwidth",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var in bandwidthThresholdInput
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &in); err != nil {
			return err
		}

		scheme := runtime.NewScheme()
		if err := nvcrev1alpha1.AddToScheme(scheme); err != nil {
			return err
		}

		succeededAgo := time.Second
		if in.SucceededAgo != "" {
			var err error
			succeededAgo, err = time.ParseDuration(in.SucceededAgo)
			if err != nil {
				return err
			}
		}

		jobName := "j"
		jobRef := corev1.TypedLocalObjectReference{Kind: kindJob, Name: jobName}
		job := &nvcrev1alpha1.Job{
			Name: jobName, Namespace: "ns", UID: currentJobUID, Generation: 1,
			Spec: nvcrev1alpha1.JobSpec{
				Thresholds: in.Thresholds,
			},
			Status: nvcrev1alpha1.JobStatus{
				Conditions: []metav1.Condition{{
					Type:               nvcrev1alpha1.JobSucceeded,
					Status:             metav1.ConditionTrue,
					Reason:             ReasonWorkloadCompleted,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-succeededAgo)),
					ObservedGeneration: 1,
				}},
			},
		}

		bm := &nvcrev1alpha1.BandwidthMeasurement{
			Name: jobName + "-bandwidth", Namespace: "ns",
			Spec: nvcrev1alpha1.BandwidthMeasurementSpec{JobRef: jobRef},
			Status: nvcrev1alpha1.BandwidthMeasurementStatus{
				Results: in.Results,
			},
		}
		if in.BandwidthComplete {
			bm.Status.Conditions = append(bm.Status.Conditions, metav1.Condition{
				Type:               nvcrev1alpha1.BandwidthMeasurementComplete,
				Status:             metav1.ConditionTrue,
				Reason:             in.BandwidthReason,
				Message:            in.BandwidthMessage,
				LastTransitionTime: metav1.Now(),
			})
		}
		if in.BandwidthMeasuringReason != "" {
			bm.Status.Conditions = append(bm.Status.Conditions, metav1.Condition{
				Type:               nvcrev1alpha1.BandwidthMeasurementMeasuring,
				Status:             metav1.ConditionFalse,
				Reason:             in.BandwidthMeasuringReason,
				LastTransitionTime: metav1.Now(),
			})
		}
		if !in.BandwidthUnannotated {
			uid := in.BandwidthJobUID
			if uid == "" {
				uid = currentJobUID
			}
			bm.Annotations = map[string]string{annotationJobUID: uid}
		}

		objs := []client.Object{job, bm}
		if in.IncludeIncompleteGoodput {
			objs = append(objs, &nvcrev1alpha1.GoodputMeasurement{
				Name: "j-goodput", Namespace: "ns",
				Annotations: map[string]string{annotationJobUID: currentJobUID},
				Spec:        nvcrev1alpha1.GoodputMeasurementSpec{JobRef: jobRef},
			})
		}

		bmIndex := func(obj client.Object) []string {
			return []string{obj.(*nvcrev1alpha1.BandwidthMeasurement).Spec.JobRef.Name}
		}
		gmIndex := func(obj client.Object) []string {
			return []string{obj.(*nvcrev1alpha1.GoodputMeasurement).Spec.JobRef.Name}
		}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&nvcrev1alpha1.Job{}).
			WithIndex(&nvcrev1alpha1.BandwidthMeasurement{}, measurementJobRefIndexField, bmIndex).
			WithIndex(&nvcrev1alpha1.GoodputMeasurement{}, measurementJobRefIndexField, gmIndex).
			WithObjects(objs...).Build()

		ctx := context.Background()
		if err := c.Get(ctx, client.ObjectKeyFromObject(job), job); err != nil {
			return err
		}

		recorder := events.NewFakeRecorder(10)
		r := &JobReconciler{Client: c, Scheme: scheme, Recorder: recorder}
		requeue := r.checkPerformanceThresholds(ctx, job)

		got := &nvcrev1alpha1.Job{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(job), got); err != nil {
			return err
		}

		out := bandwidthThresholdOutput{Requeue: requeue}
		if cond := meta.FindStatusCondition(got.Status.Conditions, nvcrev1alpha1.JobValidationFailed); cond != nil {
			out.ValidationFailed = &conditionOut{
				Type:    cond.Type,
				Status:  string(cond.Status),
				Reason:  cond.Reason,
				Message: cond.Message,
			}
		}
		close(recorder.Events)
		for ev := range recorder.Events {
			out.Events = append(out.Events, ev)
		}

		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

// TestCheckPerformanceThresholdsBandwidthStatusWriteFailure pins that a failed
// ValidationFailed write on the MeasurementUnavailable path requeues so the
// next reconcile retries the write. Returning false would leave the Job without
// a verdict until an informer resync, because the BandwidthMeasurement Complete
// watch does not fire again.
func TestCheckPerformanceThresholdsBandwidthStatusWriteFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := nvcrev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	jobName := "j"
	jobRef := corev1.TypedLocalObjectReference{Kind: kindJob, Name: jobName}
	job := &nvcrev1alpha1.Job{
		Name: jobName, Namespace: "ns", UID: currentJobUID, Generation: 1,
		Spec: nvcrev1alpha1.JobSpec{
			Thresholds: map[string]string{metricKeyBusBandwidth: "value >= 400"},
		},
		Status: nvcrev1alpha1.JobStatus{
			Conditions: []metav1.Condition{{
				Type:               nvcrev1alpha1.JobSucceeded,
				Status:             metav1.ConditionTrue,
				Reason:             ReasonWorkloadCompleted,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Second)),
				ObservedGeneration: 1,
			}},
		},
	}
	bm := &nvcrev1alpha1.BandwidthMeasurement{
		Name: jobName + "-bandwidth", Namespace: "ns",
		Annotations: map[string]string{annotationJobUID: currentJobUID},
		Spec:        nvcrev1alpha1.BandwidthMeasurementSpec{JobRef: jobRef},
		Status: nvcrev1alpha1.BandwidthMeasurementStatus{
			Conditions: []metav1.Condition{{
				Type:               nvcrev1alpha1.BandwidthMeasurementComplete,
				Status:             metav1.ConditionTrue,
				Reason:             "NoDataCollected",
				Message:            "no rows",
				LastTransitionTime: metav1.Now(),
			}},
		},
	}

	blocked := errors.New("simulated status failure")
	bmIndex := func(obj client.Object) []string {
		return []string{obj.(*nvcrev1alpha1.BandwidthMeasurement).Spec.JobRef.Name}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&nvcrev1alpha1.Job{}).
		WithIndex(&nvcrev1alpha1.BandwidthMeasurement{}, measurementJobRefIndexField, bmIndex).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return blocked
			},
		}).
		WithObjects(job, bm).Build()

	ctx := context.Background()
	if err := c.Get(ctx, client.ObjectKeyFromObject(job), job); err != nil {
		t.Fatal(err)
	}

	r := &JobReconciler{Client: c, Scheme: scheme, Recorder: events.NewFakeRecorder(10)}
	if !r.checkPerformanceThresholds(ctx, job) {
		t.Fatal("expected requeue=true when ValidationFailed status write fails")
	}

	got := &nvcrev1alpha1.Job{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(job), got); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, nvcrev1alpha1.JobValidationFailed); cond != nil {
		t.Fatalf("ValidationFailed should remain unset after a failed write, got %+v", cond)
	}
}
