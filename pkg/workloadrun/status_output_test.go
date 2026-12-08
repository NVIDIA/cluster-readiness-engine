// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workloadrun

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

// TestWorkloadRunStatusJSON pins the exact bytes of workloadrun status -o json.
// It goes through the struct tags, so a key that is dropped when empty fails
// here; a test that marshals the failed-node slice on its own cannot see that.
func TestWorkloadRunStatusJSON(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "workloadrun-status",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		scheme := runtime.NewScheme()
		if err := nvcrev1alpha1.AddToScheme(scheme); err != nil {
			return err
		}
		if err := corev1.AddToScheme(scheme); err != nil {
			return err
		}
		objs, _, err := tc.GetObjects(scheme)
		if err != nil {
			return err
		}
		var key *client.ObjectKey
		for _, o := range objs {
			if _, isRun := o.(*nvcrev1alpha1.WorkloadRun); isRun {
				k := client.ObjectKeyFromObject(o)
				key = &k
			}
		}
		if key == nil {
			return fmt.Errorf("no WorkloadRun in the inputs")
		}
		c := newWorkloadRunFakeClient(t, objs...)

		var run nvcrev1alpha1.WorkloadRun
		if err := c.Get(context.Background(), *key, &run); err != nil {
			return err
		}
		out, err := workloadRunStatus(context.Background(), c, &run)
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := writeWorkloadRunStatusJSON(&buf, out); err != nil {
			return err
		}
		tc.Actual = buf.String()
		return nil
	})
}
