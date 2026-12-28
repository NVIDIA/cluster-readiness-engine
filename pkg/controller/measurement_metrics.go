// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"reflect"
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
)

type finalBandwidthMetricSnapshot struct {
	completeStatus metav1.ConditionStatus
	completeReason string
	jobName        string
	workflow       string
	testType       string
	results        []nvcrev1alpha1.BandwidthResult
}

var finalBandwidthMetricSnapshots = struct {
	sync.Mutex
	byMeasurement map[string]finalBandwidthMetricSnapshot
}{byMeasurement: make(map[string]finalBandwidthMetricSnapshot)}

// Match the measurement identity, not mutable labels or the latest result sizes.
// This also removes provisional-only series and works after the Job is deleted.
func cleanupMeasurementBandwidthMetrics(namespace, measurement string) {
	finalBandwidthMetricSnapshots.Lock()
	defer finalBandwidthMetricSnapshots.Unlock()
	delete(finalBandwidthMetricSnapshots.byMeasurement, measurementMetricKey(namespace, measurement))
	deleteMeasurementBandwidthMetricSeries(namespace, measurement)
}

func deleteMeasurementBandwidthMetricSeries(namespace, measurement string) {
	labels := prometheus.Labels{labelNamespace: namespace, labelMeasurement: measurement}
	for _, g := range ncclBandwidthGaugeSets {
		g.algBW.DeletePartialMatch(labels)
		g.busBW.DeletePartialMatch(labels)
	}
}

// syncFinalBandwidthMetrics publishes final results only after a successful
// terminal read. Failed or unavailable reads can leave provisional status
// behind, but those samples must not be retained as final measurements. The
// cache avoids deleting and republishing unchanged terminal series on every
// reconcile; after a process restart, the empty cache lets reconciliation
// restore metrics from the persisted object.
func syncFinalBandwidthMetrics(m *nvcrev1alpha1.BandwidthMeasurement) bool {
	complete := meta.FindStatusCondition(m.Status.Conditions, nvcrev1alpha1.BandwidthMeasurementComplete)
	snapshot := finalBandwidthMetricSnapshot{
		jobName:  m.Spec.JobRef.Name,
		workflow: m.Labels[labelWorkflowTracking],
		testType: m.Spec.TestType,
	}
	if complete != nil {
		snapshot.completeStatus = complete.Status
		snapshot.completeReason = complete.Reason
	}
	publish := snapshot.completeStatus == metav1.ConditionTrue && snapshot.completeReason == reasonBandwidthJobSucceeded
	if publish {
		snapshot.results = append([]nvcrev1alpha1.BandwidthResult(nil), m.Status.Results...)
	}

	finalBandwidthMetricSnapshots.Lock()
	defer finalBandwidthMetricSnapshots.Unlock()
	key := measurementMetricKey(m.Namespace, m.Name)
	if previous, ok := finalBandwidthMetricSnapshots.byMeasurement[key]; ok && reflect.DeepEqual(previous, snapshot) {
		return false
	}

	deleteMeasurementBandwidthMetricSeries(m.Namespace, m.Name)
	if publish {
		for _, result := range snapshot.results {
			recordNCCLBandwidthMetrics(m.Namespace, m.Name, snapshot.jobName,
				snapshot.workflow, snapshot.testType, strconv.FormatInt(result.SizeBytes, 10),
				parseFloat(result.AlgBW), parseFloat(result.BusBW))
		}
	}
	finalBandwidthMetricSnapshots.byMeasurement[key] = snapshot
	return true
}

func measurementMetricKey(namespace, measurement string) string {
	return namespace + "/" + measurement
}
