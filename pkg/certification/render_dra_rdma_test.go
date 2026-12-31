// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package certification

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"

	trainerv1alpha1 "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/catalog"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/controller"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/render"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

// draRDMAClaimTemplate records the one DeviceRequest a ResourceClaimTemplate
// dependency carries.
type draRDMAClaimTemplate struct {
	Name            string   `json:"name"`
	Request         string   `json:"request"`
	DeviceClassName string   `json:"deviceClassName"`
	Count           int64    `json:"count"`
	Selectors       []string `json:"selectors"`
}

type draRDMAContainer struct {
	Name string `json:"name"`
	// Resources is sorted "limits/<name>=<qty>" and "requests/<name>=<qty>".
	Resources []string `json:"resources"`
	// Claims is resources.claims in declaration order.
	Claims []string `json:"claims"`
}

type draRDMAReplicatedJob struct {
	Dependency    string `json:"dependency"`
	ReplicatedJob string `json:"replicatedJob"`
	// ResourceClaims is pod-level "name=resourceClaimTemplateName", in
	// declaration order.
	ResourceClaims []string           `json:"resourceClaims"`
	Containers     []draRDMAContainer `json:"containers"`
}

// draRDMAWorkflow is the per-Workflow projection written to the golden file.
type draRDMAWorkflow struct {
	Workflow string `json:"workflow"`
	// AppliedOverrides is the render annotation as "<index> <when>".
	AppliedOverrides []string `json:"appliedOverrides"`
	// DetectedFabric is the detected-fabric render annotation.
	DetectedFabric string `json:"detectedFabric,omitempty"`
	// Dependencies is every dependency's kind/name, in declaration order.
	Dependencies   []string               `json:"dependencies"`
	ClaimTemplates []draRDMAClaimTemplate `json:"claimTemplates"`
	ReplicatedJobs []draRDMAReplicatedJob `json:"replicatedJobs"`
}

// draRDMARender is the golden: the projected Workflows, or the error the
// render stopped on.
type draRDMARender struct {
	Error     string            `json:"error,omitempty"`
	Workflows []draRDMAWorkflow `json:"workflows,omitempty"`
}

// TestCertificationRenderDRARDMA covers rdmaDeviceClassName and
// rdmaDeviceSelector (ADR-113) through offline "nvcrectl certification
// render" and, for the dryRun cases, renderDryRun after NIC detection: the
// claim each entry renders, the selector and class quoted intact, and the
// refusals. How options merge across levels is covered in pkg/controller's
// TestRDMADeviceClassOptions.
func TestCertificationRenderDRARDMA(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "certification-render-dra-rdma",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var cfg draRDMARenderConfig
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &cfg); err != nil {
			return err
		}

		certPath := filepath.Join(tc.T.TempDir(), "certification.yaml")
		if err := os.WriteFile(certPath, []byte(tc.Inputs["input_certification.yaml"]), 0o644); err != nil {
			return err
		}

		var out draRDMARender
		workflows, err := renderDRARDMA(certPath, cfg)
		if err != nil {
			out.Error = err.Error()
		}
		for i := range workflows {
			projected, projectErr := projectDRARDMA(&workflows[i])
			if projectErr != nil {
				return projectErr
			}
			out.Workflows = append(out.Workflows, projected)
		}

		data, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

// draRDMARenderConfig is a case's input.yaml.
type draRDMARenderConfig struct {
	Platform string `json:"platform"`
	GPUArch  string `json:"gpuArch"`
	// DryRun renders through renderDryRun against Nodes instead of offline.
	DryRun bool          `json:"dryRun"`
	Nodes  []corev1.Node `json:"nodes"`
}

// renderDRARDMA renders a Certification as offline render, or the --dry-run
// path, does.
func renderDRARDMA(certPath string, cfg draRDMARenderConfig) ([]nvcrev1alpha1.Workflow, error) {
	cert, err := readCertification(certPath)
	if err != nil {
		return nil, err
	}
	gpuArch, err := catalog.ParseGPUArchFlag(cfg.GPUArch)
	if err != nil {
		return nil, err
	}
	if cfg.DryRun {
		applyNICDetection(cert, cfg.Nodes, cfg.Platform)
		// No reader: no case attaches the OCI RDMA network.
		return renderDryRun(context.Background(), cert, cfg.Nodes, cfg.Platform, gpuArch, nil, "",
			controller.FabricResolution{}, nil, "default", io.Discard)
	}
	workflows, err := renderCertification(cert, cfg.Platform, gpuArch, nil, "", catalog.DefaultOCISecondaryNetwork, nil)
	if err != nil {
		return nil, err
	}
	if err := resolveWorkflowsOffline(cert, workflows, cfg.Platform, gpuArch); err != nil {
		return nil, err
	}
	return workflows, nil
}

// projectDRARDMA walks a resolved Workflow in declaration order; only the
// resource strings are sorted.
func projectDRARDMA(wf *nvcrev1alpha1.Workflow) (draRDMAWorkflow, error) {
	out := draRDMAWorkflow{
		Workflow:         wf.Name,
		AppliedOverrides: []string{},
		Dependencies:     []string{},
		ClaimTemplates:   []draRDMAClaimTemplate{},
		ReplicatedJobs:   []draRDMAReplicatedJob{},
	}

	out.DetectedFabric = wf.Annotations[render.DetectedFabricAnnotation]
	if raw := wf.Annotations[appliedOverridesAnnoKey]; raw != "" {
		var applied []nvcrev1alpha1.AppliedOverride
		if err := json.Unmarshal([]byte(raw), &applied); err != nil {
			return out, err
		}
		for _, a := range applied {
			out.AppliedOverrides = append(out.AppliedOverrides, fmt.Sprintf("%d %s", a.Index, a.When))
		}
	}

	for i := range wf.Spec.Dependencies {
		raw := wf.Spec.Dependencies[i].Raw
		var typeMeta struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &typeMeta); err != nil {
			return out, err
		}
		out.Dependencies = append(out.Dependencies, typeMeta.Kind+"/"+typeMeta.Metadata.Name)

		switch typeMeta.Kind {
		case "ResourceClaimTemplate":
			var rct resourcev1.ResourceClaimTemplate
			if err := json.Unmarshal(raw, &rct); err != nil {
				return out, err
			}
			for _, req := range rct.Spec.Spec.Devices.Requests {
				if req.Exactly == nil {
					continue
				}
				ct := draRDMAClaimTemplate{
					Name:            rct.Name,
					Request:         req.Name,
					DeviceClassName: req.Exactly.DeviceClassName,
					Count:           req.Exactly.Count,
					Selectors:       []string{},
				}
				for _, sel := range req.Exactly.Selectors {
					if sel.CEL != nil {
						ct.Selectors = append(ct.Selectors, sel.CEL.Expression)
					}
				}
				out.ClaimTemplates = append(out.ClaimTemplates, ct)
			}
		case trainerv1alpha1.TrainingRuntimeKind:
			var rt trainerv1alpha1.TrainingRuntime
			if err := json.Unmarshal(raw, &rt); err != nil {
				return out, err
			}
			for _, rj := range rt.Spec.Template.Spec.ReplicatedJobs {
				podSpec := rj.Template.Spec.Template.Spec
				projected := draRDMAReplicatedJob{
					Dependency:     rt.Name,
					ReplicatedJob:  rj.Name,
					ResourceClaims: []string{},
					Containers:     []draRDMAContainer{},
				}
				for _, rc := range podSpec.ResourceClaims {
					templateName := ""
					if rc.ResourceClaimTemplateName != nil {
						templateName = *rc.ResourceClaimTemplateName
					}
					projected.ResourceClaims = append(projected.ResourceClaims, rc.Name+"="+templateName)
				}
				for _, c := range podSpec.Containers {
					pc := draRDMAContainer{Name: c.Name, Resources: []string{}, Claims: []string{}}
					for name, qty := range c.Resources.Limits {
						pc.Resources = append(pc.Resources, fmt.Sprintf("limits/%s=%s", name, qty.String()))
					}
					for name, qty := range c.Resources.Requests {
						pc.Resources = append(pc.Resources, fmt.Sprintf("requests/%s=%s", name, qty.String()))
					}
					sort.Strings(pc.Resources)
					for _, claim := range c.Resources.Claims {
						pc.Claims = append(pc.Claims, claim.Name)
					}
					projected.Containers = append(projected.Containers, pc)
				}
				out.ReplicatedJobs = append(out.ReplicatedJobs, projected)
			}
		}
	}
	return out, nil
}
