// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package platform

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

type workerResourcesInput struct {
	GpusPerNode     int32  `yaml:"gpusPerNode"`
	GpuResourceName string `yaml:"gpuResourceName"`
	// OmitResources models a WorkloadRun that does not set spec.resources.
	OmitResources bool                         `yaml:"omitResources"`
	Resources     *corev1.ResourceRequirements `yaml:"resources"`
}

// A WorkloadRun had no safe way to ask for a GPU off a DGX. Omitting
// spec.resources added memory: 800Gi and the pod never scheduled; setting it
// dropped nvidia.com/gpu and the pod ran with no GPU, failing inside CUDA.
// Each case renders the resources block one of those two paths produces.
func TestWorkerResources(t *testing.T) {
	p := &testutil.TestCaseParser{
		Subdir:         "worker-resources",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var in workerResourcesInput
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &in); err != nil {
			return err
		}

		gpuRes := ResolveGPUResourceName(in.GpuResourceName)
		var out any
		if in.OmitResources {
			out = defaultWorkerResources(in.GpusPerNode, gpuRes)
		} else {
			out = withGPURequest(in.Resources, in.GpusPerNode, gpuRes)
		}

		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

// Two properties cannot be expressed as input-in, JSON-out: that nil passes
// through, and that the caller's block is not edited in place. They stay as
// plain Go tests.
func TestWithGPURequestDoesNotMutateTheCaller(t *testing.T) {
	in := &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{"memory": resource.MustParse("8Gi")},
	}
	_ = withGPURequest(in, 2, DefaultGPUResourceName)

	_, ok := in.Limits[DefaultGPUResourceName]
	require.False(t, ok, "withGPURequest must copy, not edit in place")
}

func TestWithGPURequestPassesNilThrough(t *testing.T) {
	require.Nil(t, withGPURequest(nil, 8, DefaultGPUResourceName))
}

func TestEffectiveGPURequest(t *testing.T) {
	customRes := corev1.ResourceName("nvidia.com/gpu-custom")
	tests := []struct {
		name        string
		res         *corev1.ResourceRequirements
		gpusPerNode int32
		gpuRes      corev1.ResourceName
		want        int32
	}{
		{
			name:        "nil resources falls back to gpusPerNode",
			gpusPerNode: 8,
			gpuRes:      customRes,
			want:        8,
		},
		{
			name: "memory only falls back to gpusPerNode",
			res: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("16Gi")},
			},
			gpusPerNode: 4,
			gpuRes:      customRes,
			want:        4,
		},
		{
			name: "explicit custom request overrides gpusPerNode",
			res: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{customRes: resource.MustParse("1")},
				Limits:   corev1.ResourceList{customRes: resource.MustParse("1")},
			},
			gpusPerNode: 8,
			gpuRes:      customRes,
			want:        1,
		},
		{
			name: "explicit zero overrides gpusPerNode",
			res: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{customRes: resource.MustParse("0")},
			},
			gpusPerNode: 8,
			gpuRes:      customRes,
			want:        0,
		},
		{
			name: "empty gpuRes defaults to nvidia.com/gpu",
			res: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{DefaultGPUResourceName: resource.MustParse("2")},
			},
			gpusPerNode: 8,
			gpuRes:      "",
			want:        2,
		},
		{
			name: "scaled whole-number decimal quantity",
			res: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{customRes: resource.MustParse("1.0")},
			},
			gpusPerNode: 8,
			gpuRes:      customRes,
			want:        1,
		},
		{
			name: "scaled whole-number milli quantity",
			res: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{customRes: resource.MustParse("1000m")},
			},
			gpusPerNode: 8,
			gpuRes:      customRes,
			want:        1,
		},
		{
			name: "scaled zero quantity",
			res: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{customRes: resource.MustParse("0.0")},
			},
			gpusPerNode: 8,
			gpuRes:      customRes,
			want:        0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, EffectiveGPURequest(tc.res, tc.gpusPerNode, tc.gpuRes))
		})
	}
}
