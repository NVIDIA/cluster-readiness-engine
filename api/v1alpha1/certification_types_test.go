// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRunDeadlineDeepCopy(t *testing.T) {
	deadline := metav1.NewTime(time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC))

	cert := &Certification{
		Spec: CertificationSpec{
			RunTimeout: "45m",
		},
	}
	certCopy := cert.DeepCopy()
	if certCopy.Spec.RunTimeout != "45m" {
		t.Fatalf("Certification.DeepCopy().Spec.RunTimeout = %q, want %q", certCopy.Spec.RunTimeout, "45m")
	}

	wf := &Workflow{
		Spec: WorkflowSpec{
			Orchestration: OrchestrationSpec{
				Execution: ExecutionSpec{
					Deadline: &deadline,
				},
			},
		},
	}
	wfCopy := wf.DeepCopy()
	if wfCopy.Spec.Orchestration.Execution.Deadline == nil {
		t.Fatal("Workflow.DeepCopy() lost Execution.Deadline")
	}
	if wfCopy.Spec.Orchestration.Execution.Deadline == wf.Spec.Orchestration.Execution.Deadline {
		t.Fatal("Workflow.DeepCopy() aliased Execution.Deadline pointer")
	}
	if !wfCopy.Spec.Orchestration.Execution.Deadline.Equal(&deadline) {
		t.Fatalf("Workflow.DeepCopy().Spec.Orchestration.Execution.Deadline = %v, want %v",
			wfCopy.Spec.Orchestration.Execution.Deadline.Time, deadline.Time)
	}
}
