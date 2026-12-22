// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

// categoryRDMADeviceClass records, per category, the Workflow name, the NIC
// wiring that survives ResolveOptions, and any CheckResolvedRDMADeviceClass
// error.
type categoryRDMADeviceClass struct {
	Category            string   `json:"category"`
	Workflow            string   `json:"workflow"`
	RDMADeviceClassName string   `json:"rdmaDeviceClassName,omitempty"`
	RDMADeviceSelector  string   `json:"rdmaDeviceSelector,omitempty"`
	NicResourceName     string   `json:"nicResourceName,omitempty"`
	NetworkAttachments  []string `json:"networkAttachments,omitempty"`
	RDMADeviceAccess    string   `json:"rdmaDeviceAccess,omitempty"`
	Error               string   `json:"error,omitempty"`
}

// rdmaDeviceClassResult is the golden: the up-front check and its reason,
// then one row per category.
type rdmaDeviceClassResult struct {
	Platform        string                    `json:"platform"`
	GPUArchitecture string                    `json:"gpuArchitecture"`
	Error           string                    `json:"error,omitempty"`
	Reason          string                    `json:"reason,omitempty"`
	Categories      []categoryRDMADeviceClass `json:"categories"`
}

// TestRDMADeviceClassOptions covers ADR-113 on the controller path: the
// up-front check, the merge with nicResourceName and networkAttachments
// across levels, the merged hostPath conflict, and Workflow names.
func TestRDMADeviceClassOptions(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "category-rdma-device-class",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Platform        string                      `json:"platform"`
			GPUArchitecture string                      `json:"gpuArchitecture"`
			Certification   nvcrev1alpha1.Certification `json:"certification"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}
		cert := &input.Certification
		out := rdmaDeviceClassResult{
			Platform:        input.Platform,
			GPUArchitecture: input.GPUArchitecture,
			Categories:      make([]categoryRDMADeviceClass, 0, len(cert.Spec.Categories)),
		}
		if err := CheckRDMADeviceClass(&cert.Spec, input.Platform, input.GPUArchitecture); err != nil {
			out.Error = err.Error()
			out.Reason = ReasonWorkflowValidationFailed
			if reason, _, ok := specValidationFailure(err); ok {
				out.Reason = reason
			}
		}
		r := &CertificationReconciler{}
		for _, category := range cert.Spec.Categories {
			opts := ResolveOptions(&cert.Spec.CategoryOptions, category.Options)
			row := categoryRDMADeviceClass{
				Category:            category.Domain + "/" + category.Variant,
				Workflow:            r.getWorkflowName(cert, category),
				RDMADeviceClassName: derefString(opts.RDMADeviceClassName),
				RDMADeviceSelector:  derefString(opts.RDMADeviceSelector),
				NicResourceName:     derefString(opts.NicResourceName),
				RDMADeviceAccess:    opts.RDMADeviceAccess,
			}
			for _, a := range opts.NetworkAttachments {
				row.NetworkAttachments = append(row.NetworkAttachments, a.Network+"="+a.ResourceName)
			}
			if err := CheckResolvedRDMADeviceClass(&opts); err != nil {
				row.Error = err.Error()
			}
			out.Categories = append(out.Categories, row)
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

// TestResolveCategoryNICResourceName pins that rdmaDeviceClassName and a
// networkAttachments list skip ADR-075 detection, and that it runs otherwise.
func TestResolveCategoryNICResourceName(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "resolve-category-nic-resource",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Platform        string                        `json:"platform"`
			GPUArchitecture string                        `json:"gpuArchitecture"`
			MlnxPerNode     int32                         `json:"mlnxPerNode"`
			Options         nvcrev1alpha1.CategoryOptions `json:"options"`
			Nodes           []struct {
				Name        string            `json:"name"`
				Allocatable map[string]string `json:"allocatable"`
			} `json:"nodes"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}
		nodes := make([]corev1.Node, 0, len(input.Nodes))
		for _, n := range input.Nodes {
			node := corev1.Node{
				Name:   n.Name,
				Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{}},
			}
			for res, qty := range n.Allocatable {
				parsed, err := resource.ParseQuantity(qty)
				if err != nil {
					return err
				}
				node.Status.Allocatable[corev1.ResourceName(res)] = parsed
			}
			nodes = append(nodes, node)
		}

		d := resolveCategoryNICResourceName(
			&input.Options, input.Platform, input.GPUArchitecture, nodes, input.MlnxPerNode)
		out := struct {
			OwnsNICWiring bool   `json:"ownsNICWiring"`
			Name          string `json:"name"`
			DetectionRan  bool   `json:"detectionRan"`
		}{
			OwnsNICWiring: OptionsOwnNICWiring(&input.Options),
			Name:          d.Name,
			DetectionRan:  d.Ran,
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

// TestCheckResolvedRDMADeviceClass calls the merged-options check directly,
// which is the only way to reach its defensive branches.
func TestCheckResolvedRDMADeviceClass(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "check-resolved-rdma-device-class",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Options nvcrev1alpha1.CategoryOptions `json:"options"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}
		out := struct {
			Error string `json:"error"`
		}{}
		if err := CheckResolvedRDMADeviceClass(&input.Options); err != nil {
			out.Error = err.Error()
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}
