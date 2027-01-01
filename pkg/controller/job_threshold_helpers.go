// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"sort"

	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
)

const (
	metricKeyBusBandwidth = "busBandwidthGBps"
	metricKeyAlgBandwidth = "algBandwidthGBps"
)

// missingJobThresholdKeys returns threshold keys that have no corresponding
// measured value, sorted for deterministic log and condition messages.
func missingJobThresholdKeys(thresholds map[string]string, measured map[string]float64) []string {
	var missing []string
	for key := range thresholds {
		if _, ok := measured[key]; !ok {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	return missing
}

// hasBandwidthThresholdKey reports whether any key in keys is measured by a
// BandwidthMeasurement.
func hasBandwidthThresholdKey(keys []string) bool {
	for _, key := range keys {
		if key == metricKeyBusBandwidth || key == metricKeyAlgBandwidth {
			return true
		}
	}
	return false
}

// findJobGoodputMeasurement returns the first GoodputMeasurement in the namespace
// that measures this Job, or nil if none exists. A measurement created for an
// earlier Job with the same name (see ensureBandwidthMeasurement) is skipped.
func findJobGoodputMeasurement(ctx context.Context, c client.Reader, job *nvcrev1alpha1.Job) *nvcrev1alpha1.GoodputMeasurement {
	var measurements nvcrev1alpha1.GoodputMeasurementList
	if err := c.List(ctx, &measurements, matchingJobRef(job.Namespace, job.Name)...); err != nil {
		return nil
	}
	for i := range measurements.Items {
		if measuresJob(&measurements.Items[i], job) {
			return &measurements.Items[i]
		}
	}
	return nil
}

// findJobBandwidthMeasurement returns the first BandwidthMeasurement in the namespace
// that measures this Job, or nil if none exists.
func findJobBandwidthMeasurement(ctx context.Context, c client.Reader, job *nvcrev1alpha1.Job) *nvcrev1alpha1.BandwidthMeasurement {
	var measurements nvcrev1alpha1.BandwidthMeasurementList
	if err := c.List(ctx, &measurements, matchingJobRef(job.Namespace, job.Name)...); err != nil {
		return nil
	}
	for i := range measurements.Items {
		if measuresJob(&measurements.Items[i], job) {
			return &measurements.Items[i]
		}
	}
	return nil
}

// annotationJobUID records the UID of the Job a BandwidthMeasurement or
// GoodputMeasurement was created for. The Job is referenced by name, and a Job
// can be replaced under its name (see ensureBandwidthMeasurement).
const annotationJobUID = "nvcre.nvidia.com/job-uid"

// measuresJob reports whether a measurement was created for this instance of
// job. A measurement without the annotation predates it and is taken at its
// name.
func measuresJob(measurement metav1.Object, job *nvcrev1alpha1.Job) bool {
	uid, ok := measurement.GetAnnotations()[annotationJobUID]
	return !ok || uid == string(job.UID)
}

// collectJobMeasuredValues gathers metric values from BandwidthMeasurement and
// GoodputMeasurement status fields. Keys match the threshold registry.
func collectJobMeasuredValues(ctx context.Context, c client.Reader, job *nvcrev1alpha1.Job) map[string]float64 {
	values := make(map[string]float64)

	// Bandwidth values are equally provisional until the BandwidthMeasurement
	// completes from the Job's full log: a live sample can stop short of the
	// largest message sizes, where the peak is measured (issue #404).
	if bm := findJobBandwidthMeasurement(ctx, c, job); bm != nil && BandwidthFinal(bm) {
		values[metricKeyBusBandwidth] = MaxBusBandwidth(bm.Status.Results)
		values[metricKeyAlgBandwidth] = maxAlgBandwidth(bm.Status.Results)
	}

	// Goodput-derived values are provisional until the measurement's Complete
	// condition is True: the GoodputMeasurement controller freezes the status
	// in a single terminal write anchored to the Job's terminal transition
	// (ADR-072). Evaluating earlier would make pass/fail depend on when this
	// controller happened to read. The missing-key requeue and the
	// measurementTimeout machinery in checkPerformanceThresholds handle the
	// wait for Complete.
	if gm := findJobGoodputMeasurement(ctx, c, job); gm != nil &&
		meta.IsStatusConditionTrue(gm.Status.Conditions, nvcrev1alpha1.GoodputMeasurementComplete) {
		if v := parseStallFloat(gm.Status.Result); v > 0 {
			values["goodputRatio"] = v
		}
		if v := parseStallFloat(gm.Status.AvgTFLOPSPerGPU); v > 0 {
			values["avgTFLOPsPerGPU"] = v
		}
		if v := parseStallFloat(gm.Status.AvgStepTimeSec); v > 0 {
			values["avgStepTimeSec"] = v
		}
	}
	return values
}

// BandwidthFinal reports whether a BandwidthMeasurement holds final results:
// Complete from its Job's full log after the Job succeeded. Any other complete
// measurement (no data, log unreadable, Job failed) is unmeasured for threshold
// evaluation. Exported so the report marks the same results as provisional.
func BandwidthFinal(bm *nvcrev1alpha1.BandwidthMeasurement) bool {
	cond := meta.FindStatusCondition(bm.Status.Conditions, nvcrev1alpha1.BandwidthMeasurementComplete)
	return cond != nil && cond.Status == metav1.ConditionTrue &&
		cond.Reason == reasonBandwidthJobSucceeded && len(bm.Status.Results) > 0
}

// bandwidthMeasurementUnavailable reports whether bm has already reached
// Complete=True without final results (such as NoDataCollected or
// LogsUnavailable). When true, no final results will ever arrive, so threshold
// validation can fail immediately with the returned message instead of waiting
// for measurementTimeout (issue #450).
func bandwidthMeasurementUnavailable(bm *nvcrev1alpha1.BandwidthMeasurement) (string, bool) {
	if bm == nil || BandwidthFinal(bm) {
		return "", false
	}
	cond := meta.FindStatusCondition(bm.Status.Conditions, nvcrev1alpha1.BandwidthMeasurementComplete)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return "", false
	}
	msg := fmt.Sprintf("BandwidthMeasurement %s completed without final results", bm.Name)
	if cond.Reason != "" {
		msg = fmt.Sprintf("%s (%s)", msg, cond.Reason)
	}
	if cond.Message != "" {
		msg = fmt.Sprintf("%s: %s", msg, cond.Message)
	}
	return msg, true
}

// isJobAwaitingThresholdEvaluation returns true when a succeeded Job has performance
// thresholds configured but the Job controller has not yet recorded the outcome.
// The Job controller sets ValidationFailed=True on violation or ValidationFailed=False
// when all thresholds pass. Workflow should keep groups running until one is set.
func isJobAwaitingThresholdEvaluation(job *nvcrev1alpha1.Job) bool {
	if len(job.Spec.Thresholds) == 0 {
		return false
	}
	succeededCond := meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobSucceeded)
	if succeededCond == nil || succeededCond.Status != metav1.ConditionTrue {
		return false
	}
	return meta.FindStatusCondition(job.Status.Conditions, nvcrev1alpha1.JobValidationFailed) == nil
}
