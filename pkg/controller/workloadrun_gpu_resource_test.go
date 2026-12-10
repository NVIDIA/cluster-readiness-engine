// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"testing"

	trainerv1alpha1 "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

// TestWorkloadRunControllerGPUResourceName covers issue #627 on the
// WorkloadRunReconciler path (buildWorkflowSpec): a custom spec.gpuResourceName
// (or MIG profile) replaces nvidia.com/gpu in the generated TrainingRuntime
// worker container without also injecting nvidia.com/gpu, and omitting the
// field keeps the nvidia.com/gpu default unchanged.
func TestWorkloadRunControllerGPUResourceName(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "workloadrun-gpu-resource",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var in struct {
			Nodes []corev1.Node             `json:"nodes"`
			Run   nvcrev1alpha1.WorkloadRun `json:"run"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &in); err != nil {
			return err
		}
		scheme := runtime.NewScheme()
		if err := clientgoscheme.AddToScheme(scheme); err != nil {
			return err
		}
		if err := nvcrev1alpha1.AddToScheme(scheme); err != nil {
			return err
		}
		objs := make([]client.Object, 0, len(in.Nodes))
		for i := range in.Nodes {
			objs = append(objs, &in.Nodes[i])
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
		r := &WorkloadRunReconciler{Client: c, Scheme: scheme}
		ws, err := r.buildWorkflowSpec(context.Background(), &in.Run)
		if err != nil {
			return err
		}

		var rt trainerv1alpha1.TrainingRuntime
		if len(ws.Dependencies) == 0 {
			return fmt.Errorf("expected TrainingRuntime dependency, got none")
		}
		if err := json.Unmarshal(ws.Dependencies[0].Raw, &rt); err != nil {
			return err
		}
		out := map[string][]string{}
		for _, rj := range rt.Spec.Template.Spec.ReplicatedJobs {
			if rj.Name != "node" {
				continue
			}
			for _, ctr := range rj.Template.Spec.Template.Spec.Containers {
				var entries []string
				for name, qty := range ctr.Resources.Limits {
					entries = append(entries, "limits/"+string(name)+"="+qty.String())
				}
				for name, qty := range ctr.Resources.Requests {
					entries = append(entries, "requests/"+string(name)+"="+qty.String())
				}
				sort.Strings(entries)
				out[ctr.Name] = entries
			}
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

func TestFabricNodesForResource(t *testing.T) {
	migNode := corev1.Node{
		Name:   "mig-mixed-node",
		Labels: map[string]string{gpuProductLabelKey: "NVIDIA-H100-80GB-HBM3"},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceName("nvidia.com/gpu"):         resource.MustParse("2"),
				corev1.ResourceName("nvidia.com/mig-1g.10gb"): resource.MustParse("7"),
			},
		},
	}

	// Asking for 4 MIG slices checks nvidia.com/mig-1g.10gb (7 >= 4), not
	// nvidia.com/gpu (2 < 4), so the mixed-mode node is kept.
	kept := fabricNodesForResource([]corev1.Node{migNode}, 4, corev1.ResourceName("nvidia.com/mig-1g.10gb"))
	require.Len(t, kept, 1)
	require.Equal(t, "mig-mixed-node", kept[0].Name)

	// Asking for 8 MIG slices excludes the node (7 < 8).
	dropped := fabricNodesForResource([]corev1.Node{migNode}, 8, corev1.ResourceName("nvidia.com/mig-1g.10gb"))
	require.Empty(t, dropped)
}
