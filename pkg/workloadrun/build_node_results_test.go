// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workloadrun

import (
	"encoding/json"
	"testing"

	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/report"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

func TestBuildNodeResults(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "build-node-results",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Groups      []nvcrev1alpha1.GroupStatus `yaml:"groups"`
			FailedNodes []string                    `yaml:"failedNodes"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		wf := &nvcrev1alpha1.Workflow{
			Status: nvcrev1alpha1.WorkflowStatus{
				Orchestration: &nvcrev1alpha1.OrchestrationStatus{
					Groups: input.Groups,
				},
			},
		}
		var failedNodes []nvcrev1alpha1.FailedNode
		for _, n := range input.FailedNodes {
			failedNodes = append(failedNodes, nvcrev1alpha1.FailedNode{
				Name:   n,
				Reason: nvcrev1alpha1.NodeFailureWorkloadFailed,
			})
		}

		got := buildNodeResults(wf, failedNodes)
		if got == nil {
			got = []report.NodeResultReport{}
		}
		data, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}
