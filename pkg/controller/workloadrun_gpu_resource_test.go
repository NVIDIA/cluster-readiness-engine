// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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

const (
	testCustomMIGResource = "nvidia.com/mig-1g.10gb"
	testCustomWRImage     = "nvcr.io/nvidia/pytorch:26.01-py3"
	testCustomMPIRunPath  = "/usr/local/mpi/bin/mpirun"
	testCustomMPIBinary   = "/usr/local/bin/all_reduce_perf_mpi"
	testCustomSmallNode   = "mig-small"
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
			if rj.Name != labelNode {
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
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceName("nvidia.com/gpu"):      resource.MustParse("2"),
				corev1.ResourceName(testCustomMIGResource): resource.MustParse("7"),
			},
		},

		Name:   "mig-mixed-node",
		Labels: map[string]string{gpuProductLabelKey: testGPUProductH100}}

	// Asking for 4 MIG slices checks nvidia.com/mig-1g.10gb (7 >= 4), not
	// nvidia.com/gpu (2 < 4), so the mixed-mode node is kept.
	kept := fabricNodesForResource([]corev1.Node{migNode}, 4, corev1.ResourceName(testCustomMIGResource))
	require.Len(t, kept, 1)
	require.Equal(t, "mig-mixed-node", kept[0].Name)

	// Asking for 8 MIG slices excludes the node (7 < 8).
	dropped := fabricNodesForResource([]corev1.Node{migNode}, 8, corev1.ResourceName(testCustomMIGResource))
	require.Empty(t, dropped)
}

func TestWorkloadRunCustomGPUOverridesAndCapacity(t *testing.T) {
	newScheme := func(t *testing.T) *runtime.Scheme {
		t.Helper()
		s := runtime.NewScheme()
		require.NoError(t, clientgoscheme.AddToScheme(s))
		require.NoError(t, nvcrev1alpha1.AddToScheme(s))
		return s
	}

	t.Run("aws rtxpro6000 override uses custom gpuResourceName", func(t *testing.T) {
		migRes := testCustomMIGResource
		gpus := int32(7)
		node := &corev1.Node{
			Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-1234567890abcdef0"},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{
					corev1.ResourceName(migRes): resource.MustParse("7"),
				},
			},
		}
		node.Name = "aws-rtx-node"
		node.Labels = map[string]string{gpuProductLabelKey: "NVIDIA-RTX-PRO-6000-Blackwell-Server-Edition"}
		run := &nvcrev1alpha1.WorkloadRun{
			Spec: nvcrev1alpha1.WorkloadRunSpec{
				Image:           testCustomWRImage,
				NumNodes:        1,
				GpusPerNode:     &gpus,
				GpuResourceName: &migRes,
				Framework: nvcrev1alpha1.FrameworkSpec{
					MPI: &nvcrev1alpha1.MPIFramework{
						MpirunPath: testCustomMPIRunPath,
						Binary:     testCustomMPIBinary,
					},
				},
			},
		}
		run.Name = "wr-aws-rtx-mig"
		run.Namespace = FabricSourceDefault
		s := newScheme(t)
		r := &WorkloadRunReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(node).Build(), Scheme: s}
		ws, err := r.buildWorkflowSpec(context.Background(), run)
		require.NoError(t, err)
		_, err = applyOverridesWithTracking(ws, OverrideContext{Platform: "aws", GPUArchitecture: "rtxpro6000"})
		require.NoError(t, err)

		var rt trainerv1alpha1.TrainingRuntime
		require.NoError(t, json.Unmarshal(ws.Dependencies[0].Raw, &rt))
		for _, rj := range rt.Spec.Template.Spec.ReplicatedJobs {
			if rj.Name != labelNode {
				continue
			}
			ctr := rj.Template.Spec.Template.Spec.Containers[0]
			require.NotContains(t, ctr.Resources.Limits, corev1.ResourceName("nvidia.com/gpu"))
			require.NotContains(t, ctr.Resources.Requests, corev1.ResourceName("nvidia.com/gpu"))
			require.Equal(t, resource.MustParse("7"), ctr.Resources.Limits[corev1.ResourceName(migRes)])
			require.Equal(t, resource.MustParse("4"), ctr.Resources.Limits[corev1.ResourceName("vpc.amazonaws.com/efa")])
		}
	})

	t.Run("effectiveGPUs propagates to NumProcPerNode and mpirun -N", func(t *testing.T) {
		migRes := testCustomMIGResource
		gpus := int32(8)
		run := &nvcrev1alpha1.WorkloadRun{
			Spec: nvcrev1alpha1.WorkloadRunSpec{
				Image:           testCustomWRImage,
				NumNodes:        1,
				GpusPerNode:     &gpus,
				GpuResourceName: &migRes,
				Resources: &corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{corev1.ResourceName(migRes): resource.MustParse("4")},
					Requests: corev1.ResourceList{corev1.ResourceName(migRes): resource.MustParse("4")},
				},
				Framework: nvcrev1alpha1.FrameworkSpec{
					MPI: &nvcrev1alpha1.MPIFramework{
						MpirunPath: testCustomMPIRunPath,
						Binary:     testCustomMPIBinary,
					},
				},
			},
		}
		run.Name = "wr-eff-ranks"
		run.Namespace = FabricSourceDefault
		s := newScheme(t)
		r := &WorkloadRunReconciler{Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s}
		ws, err := r.buildWorkflowSpec(context.Background(), run)
		require.NoError(t, err)
		trainer := ws.JobTemplate.Spec.Workload.TrainJob.Trainer
		require.NotNil(t, trainer.NumProcPerNode)
		require.Equal(t, int32(4), *trainer.NumProcPerNode)
		require.Equal(t, []string{"-N", "4"}, trainer.Args[:2])
	})

	t.Run("custom GPU capacity filter excludes under-capacity node", func(t *testing.T) {
		migRes := testCustomMIGResource
		gpus := int32(4)
		bigNode := &corev1.Node{
			Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceName(migRes): resource.MustParse("7")}},
		}
		bigNode.Name = "mig-big"
		bigNode.Labels = map[string]string{GPUNodeLabel: present, gpuProductLabelKey: testGPUProductH100, corev1.LabelHostname: "mig-big"}
		smallNode := &corev1.Node{
			Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceName(migRes): resource.MustParse("1")}},
		}
		smallNode.Name = testCustomSmallNode
		smallNode.Labels = map[string]string{GPUNodeLabel: present, gpuProductLabelKey: testGPUProductH100, corev1.LabelHostname: testCustomSmallNode}
		run := &nvcrev1alpha1.WorkloadRun{
			Spec: nvcrev1alpha1.WorkloadRunSpec{
				Image:           testCustomWRImage,
				NumNodes:        1,
				GpusPerNode:     &gpus,
				GpuResourceName: &migRes,
				Framework: nvcrev1alpha1.FrameworkSpec{
					Exec: &nvcrev1alpha1.ExecFramework{Command: []string{"/bin/true"}},
				},
			},
		}
		run.Name = "wr-mig-cap"
		run.Namespace = FabricSourceDefault
		s := newScheme(t)
		r := &WorkloadRunReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(bigNode, smallNode).Build(), Scheme: s}
		ws, notes, err := r.buildWorkflowSpecWithWarning(context.Background(), run)
		require.NoError(t, err)
		require.Contains(t, notes.capacityExclusionMessage, testCustomSmallNode)
		require.NotNil(t, ws.Orchestration.Target)
		require.Contains(t, ws.Orchestration.Target.MatchExpressions, corev1.NodeSelectorRequirement{
			Key:      corev1.LabelHostname,
			Operator: corev1.NodeSelectorOpNotIn,
			Values:   []string{testCustomSmallNode},
		})
	})

	t.Run("custom GPU capacity filter fails when all nodes are under-capacity", func(t *testing.T) {
		migRes := testCustomMIGResource
		gpus := int32(4)
		smallNode := &corev1.Node{
			Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceName(migRes): resource.MustParse("1")}},
		}
		smallNode.Name = testCustomSmallNode
		smallNode.Labels = map[string]string{GPUNodeLabel: present, gpuProductLabelKey: testGPUProductH100, corev1.LabelHostname: testCustomSmallNode}
		run := &nvcrev1alpha1.WorkloadRun{
			Spec: nvcrev1alpha1.WorkloadRunSpec{
				Image:           testCustomWRImage,
				NumNodes:        1,
				GpusPerNode:     &gpus,
				GpuResourceName: &migRes,
				Framework: nvcrev1alpha1.FrameworkSpec{
					Exec: &nvcrev1alpha1.ExecFramework{Command: []string{"/bin/true"}},
				},
			},
		}
		run.Name = "wr-mig-fail"
		run.Namespace = FabricSourceDefault
		s := newScheme(t)
		r := &WorkloadRunReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(smallNode).Build(), Scheme: s}
		_, _, err := r.buildWorkflowSpecWithWarning(context.Background(), run)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no node can supply the 4 nvidia.com/mig-1g.10gb")
		require.Contains(t, err.Error(), "best available is 1")
	})
}

// TestWorkloadRunOverrideKeepsExplicitZeroGPURequest pins the controller half
// of the explicit-zero contract: buildWorkflowSpec must hand the platform
// overrides the effective per-node request, not the rank count.
//
// TestWorkloadRunControllerGPUResourceName above reads only the TrainingRuntime
// dependency, so it cannot see this. The AWS RTX PRO 6000 override is a
// separate dependency carried in spec.overrides, and it was the one place where
// the rank fallback turned a request for none of the selected resource into a
// request for eight (reviewed on #660). pkg/platform pins the template side;
// this pins the value the controller feeds it, which is the half an integration
// golden would otherwise be the only witness to.
func TestWorkloadRunOverrideKeepsExplicitZeroGPURequest(t *testing.T) {
	zero := resource.MustParse("0")
	run := &nvcrev1alpha1.WorkloadRun{
		Name: "wr-zero-gpu", Namespace: testNS,
		Spec: nvcrev1alpha1.WorkloadRunSpec{
			Image:           testCustomWRImage,
			NumNodes:        2,
			GpusPerNode:     new(int32(8)),
			GpuResourceName: new(testCustomMIGResource),
			Resources: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceName(testCustomMIGResource): zero},
				Requests: corev1.ResourceList{corev1.ResourceName(testCustomMIGResource): zero},
			},
			Framework: nvcrev1alpha1.FrameworkSpec{
				MPI: &nvcrev1alpha1.MPIFramework{
					MpirunPath: testCustomMPIRunPath,
					Binary:     testCustomMPIBinary,
				},
			},
		},
	}

	nodes := make([]client.Object, 0, 2)
	for _, n := range []string{"rtx-node-01", "rtx-node-02"} {
		nodes = append(nodes, &corev1.Node{
			Name: n,
			Labels: map[string]string{
				GPUNodeLabel:       present,
				gpuProductLabelKey: "NVIDIA-RTX-PRO-6000-Blackwell-Server-Edition",
			},
			Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-" + n},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{
					corev1.ResourceName(testCustomMIGResource): resource.MustParse("8"),
				},
			},
		})
	}

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, nvcrev1alpha1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodes...).Build()
	r := &WorkloadRunReconciler{Client: c, Scheme: scheme}

	ws, err := r.buildWorkflowSpec(context.Background(), run)
	require.NoError(t, err)

	var deps string
	for _, o := range ws.Overrides {
		w, err := json.Marshal(o.When)
		require.NoError(t, err)
		if !strings.Contains(string(w), "rtxpro6000") || !strings.Contains(string(w), `"aws"`) {
			continue
		}
		for _, d := range o.Dependencies {
			deps += string(d.Raw)
		}
	}
	require.NotEmpty(t, deps,
		"no AWS RTX PRO 6000 override reached spec.overrides; the arm or its when clause moved")

	require.Contains(t, deps, `"`+testCustomMIGResource+`":"0"`,
		"an explicit zero must survive into the override's resource request")
	require.NotContains(t, deps, `"`+testCustomMIGResource+`":"8"`,
		"the rank fallback leaked into the override's GPU resource request")
}
