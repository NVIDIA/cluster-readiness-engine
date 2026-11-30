// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package noderesults

import (
	"encoding/json"
	"testing"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
)

// TestFailedNodeNamesEmptyIsArray pins that no failed nodes serializes as []
// and not null, so a results file says "zero failed nodes" rather than
// "unknown" (workloadrun report --results-file writes this slice as is).
func TestFailedNodeNamesEmptyIsArray(t *testing.T) {
	for name, nodes := range map[string][]nvcrev1alpha1.FailedNode{
		"nil":        nil,
		"empty":      {},
		"only blank": {{Name: ""}},
	} {
		raw, err := json.Marshal(FailedNodeNames(nodes))
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		if string(raw) != "[]" {
			t.Errorf("%s: FailedNodeNames serializes as %s, want []", name, raw)
		}
	}
}
