// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
)

// testMetricBusBandwidth is the bus bandwidth metric/threshold key used
// throughout this file's fixtures.
const testMetricBusBandwidth = "busBandwidthGBps"

const (
	testThresholdBusBandwidth = "value >= 900"
	testThresholdGoodputRatio = "value >= 0.9"
	testThresholdAlgBandwidth = "value >= 400"
)

func TestMissingJobThresholdKeys(t *testing.T) {
	t.Parallel()

	missing := missingJobThresholdKeys(
		map[string]string{testMetricBusBandwidth: testThresholdBusBandwidth, testMetricGoodputRatio: testThresholdGoodputRatio},
		map[string]float64{testMetricBusBandwidth: 1000},
	)
	if len(missing) != 1 || missing[0] != testMetricGoodputRatio {
		t.Fatalf("missing = %v, want [goodputRatio]", missing)
	}

	// Two simultaneously missing keys must stay sorted so MeasurementTimeout
	// messages and logs stay deterministic across map iteration order.
	missing = missingJobThresholdKeys(
		map[string]string{
			testMetricGoodputRatio: testThresholdGoodputRatio,
			testMetricBusBandwidth: testThresholdBusBandwidth,
			metricKeyAlgBandwidth:  testThresholdAlgBandwidth,
		},
		nil,
	)
	want := []string{metricKeyAlgBandwidth, testMetricBusBandwidth, testMetricGoodputRatio}
	if len(missing) != len(want) || missing[0] != want[0] || missing[1] != want[1] || missing[2] != want[2] {
		t.Fatalf("missing = %v, want %v", missing, want)
	}
}

func TestIsJobAwaitingThresholdEvaluation(t *testing.T) {
	t.Parallel()

	job := &nvcrev1alpha1.Job{
		Name: testJobName, Namespace: testNS,
		Spec: nvcrev1alpha1.JobSpec{
			Thresholds: map[string]string{testMetricBusBandwidth: testThresholdBusBandwidth},
		},
		Status: nvcrev1alpha1.JobStatus{
			Conditions: []metav1.Condition{{
				Type:   nvcrev1alpha1.JobSucceeded,
				Status: metav1.ConditionTrue,
			}},
		},
	}

	if !isJobAwaitingThresholdEvaluation(job) {
		t.Fatal("expected awaiting when ValidationFailed condition is unset")
	}

	job.Status.Conditions = append(job.Status.Conditions, metav1.Condition{
		Type:   nvcrev1alpha1.JobValidationFailed,
		Status: metav1.ConditionFalse,
	})
	if isJobAwaitingThresholdEvaluation(job) {
		t.Fatal("expected not awaiting when ValidationFailed=False (pass recorded)")
	}

	job.Status.Conditions[len(job.Status.Conditions)-1].Status = metav1.ConditionTrue
	if isJobAwaitingThresholdEvaluation(job) {
		t.Fatal("expected not awaiting when ValidationFailed=True")
	}
}

func TestBandwidthMeasurementUnavailableNilAndEmpty(t *testing.T) {
	t.Parallel()

	if msg, ok := bandwidthMeasurementUnavailable(nil); ok || msg != "" {
		t.Fatalf("nil measurement: got (%q, %v), want (\"\", false)", msg, ok)
	}

	// Complete=True with empty reason and empty message still fails closed cleanly.
	bm := &nvcrev1alpha1.BandwidthMeasurement{
		Name: testJobName + "-bandwidth",
		Status: nvcrev1alpha1.BandwidthMeasurementStatus{
			Conditions: []metav1.Condition{{
				Type:   nvcrev1alpha1.BandwidthMeasurementComplete,
				Status: metav1.ConditionTrue,
			}},
		},
	}
	msg, ok := bandwidthMeasurementUnavailable(bm)
	if !ok || msg != "BandwidthMeasurement "+testJobName+"-bandwidth completed without final results" {
		t.Fatalf("empty reason/message: got (%q, %v), want clean message and true", msg, ok)
	}

	// A measurement that did produce final results must not be treated as
	// unavailable. checkPerformanceThresholds never reaches this helper when
	// BandwidthFinal is true (the keys are already measured), so pin the
	// guard here directly.
	final := &nvcrev1alpha1.BandwidthMeasurement{
		Name: testJobName + "-bandwidth",
		Status: nvcrev1alpha1.BandwidthMeasurementStatus{
			Results: []nvcrev1alpha1.BandwidthResult{{
				SizeBytes: 1024, AlgBW: "80", BusBW: "70",
			}},
			Conditions: []metav1.Condition{{
				Type:   nvcrev1alpha1.BandwidthMeasurementComplete,
				Status: metav1.ConditionTrue,
				Reason: reasonBandwidthJobSucceeded,
			}},
		},
	}
	if msg, ok := bandwidthMeasurementUnavailable(final); ok || msg != "" {
		t.Fatalf("BandwidthFinal measurement: got (%q, %v), want (\"\", false)", msg, ok)
	}
}
