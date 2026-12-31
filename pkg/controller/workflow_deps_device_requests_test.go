// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

// TestPrepareJobDependenciesKeepsDeviceRequests covers the per-job copies of
// DeviceClass, ResourceClaim and ResourceClaimTemplate dependencies whose class
// names, selectors, opaque config or keys equal a string that is renamed. Each
// golden records the cross-references found and each copy by kind and name, with
// its device fields.
func TestPrepareJobDependenciesKeepsDeviceRequests(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "prepare-job-dependencies-device-requests",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			JobSpec      string           `json:"jobSpec"`
			Dependencies []map[string]any `json:"dependencies"`
			// RawDependencies are taken byte for byte and their copies are
			// reported whole, in their own key order, for a case about a copy's
			// exact bytes, its metadata or a kind without device fields.
			RawDependencies []string `json:"rawDependencies"`
			// ShowReplicatedJobs reports the runtime copy's replicatedJobs, for
			// a case about which of the runtime's own strings are renamed.
			ShowReplicatedJobs bool `json:"showReplicatedJobs"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}
		workflow := &nvcrev1alpha1.Workflow{Name: "rail-check-89129"}
		for _, dep := range input.Dependencies {
			raw, err := json.Marshal(dep)
			if err != nil {
				return err
			}
			workflow.Spec.Dependencies = append(workflow.Spec.Dependencies, nvcrev1alpha1.DependencySpec{Raw: raw})
		}
		rawInputs := make(map[string]bool, len(input.RawDependencies))
		for _, raw := range input.RawDependencies {
			rawInputs[raw] = true
			workflow.Spec.Dependencies = append(workflow.Spec.Dependencies, nvcrev1alpha1.DependencySpec{Raw: []byte(raw)})
		}
		spec := &nvcrev1alpha1.JobSpec{}
		if err := json.Unmarshal([]byte(input.JobSpec), spec); err != nil {
			return err
		}

		prepared, err := prepareJobDependencies(
			workflow,
			&nvcrev1alpha1.GroupStatus{Name: "group-0"},
			&nvcrev1alpha1.OrchestrationStatus{TotalGroups: 1, CurrentIteration: 1},
			spec,
		)
		if err != nil {
			return err
		}

		// The cross-references detectCrossRefs finds among the job-scoped
		// dependencies, sorted: name-shaped strings two of them share, which
		// renaming suffixes everywhere. A class listed here would be rewritten
		// and put back only afterwards.
		crossRefs := make([]string, 0)
		for s := range detectCrossRefs(prepared.originals) {
			crossRefs = append(crossRefs, s)
		}
		sort.Strings(crossRefs)

		// Each copy, keyed by kind and name, with the part the case is about:
		// a DeviceClass's spec, a claim's or template's devices, the runtime's
		// replicatedJobs when the case shows them, the whole copy of a raw
		// dependency, and otherwise nothing.
		copies := make(map[string]any, len(prepared.renamed))
		for i, dep := range prepared.renamed {
			var obj struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					Selectors any `json:"selectors,omitempty"`
					Config    any `json:"config,omitempty"`
					Devices   any `json:"devices,omitempty"`
					Spec      struct {
						Devices any `json:"devices"`
					} `json:"spec,omitzero"`
					Template struct {
						Spec struct {
							ReplicatedJobs any `json:"replicatedJobs"`
						} `json:"spec"`
					} `json:"template,omitzero"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(dep.Raw, &obj); err != nil {
				return err
			}
			var shown any = struct{}{}
			switch {
			case rawInputs[string(prepared.originals[i].Raw)]:
				shown = json.RawMessage(dep.Raw)
			case obj.Kind == "DeviceClass":
				shown = obj.Spec
			case obj.Spec.Devices != nil:
				shown = obj.Spec.Devices
			case obj.Spec.Spec.Devices != nil:
				shown = obj.Spec.Spec.Devices
			case input.ShowReplicatedJobs && obj.Spec.Template.Spec.ReplicatedJobs != nil:
				shown = obj.Spec.Template.Spec.ReplicatedJobs
			}
			copies[obj.Kind+"/"+obj.Metadata.Name] = shown
		}

		b, err := json.MarshalIndent(struct {
			CrossReferences []string       `json:"crossReferences"`
			Copies          map[string]any `json:"copies"`
		}{CrossReferences: crossRefs, Copies: copies}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

// TestCreateJobDependenciesKeepsIntegers pins that an integer past 2^53, here
// in a driver's opaque parameters, is not rounded in the copy that is created.
func TestCreateJobDependenciesKeepsIntegers(t *testing.T) {
	ctx := context.Background()
	workflow := &nvcrev1alpha1.Workflow{Name: "rail-check-89129", Namespace: testNS}
	workflow.Spec.Dependencies = []nvcrev1alpha1.DependencySpec{{Raw: []byte(
		`{"apiVersion":"resource.k8s.io/v1","kind":"ResourceClaimTemplate","metadata":{"name":"rdma"},` +
			`"spec":{"spec":{"devices":{"requests":[{"name":"rdma","exactly":{"deviceClassName":"rdma"}}],` +
			`"config":[{"opaque":{"driver":"rdma.example.com","parameters":{"cookie":9007199254740993}}}]}}}}`)}}
	group := &nvcrev1alpha1.GroupStatus{Name: testGroupZero}
	orch := &nvcrev1alpha1.OrchestrationStatus{TotalGroups: 1, CurrentIteration: 1}
	spec := &nvcrev1alpha1.JobSpec{}
	require.NoError(t, json.Unmarshal([]byte(`{"workload":{"trainJob":{"runtimeRef":{"name":"rdma"}}}}`), spec))

	prepared, err := prepareJobDependencies(workflow, group, orch, spec)
	require.NoError(t, err)
	c := fake.NewClientBuilder().WithScheme(newFallbackScheme(t)).Build()
	r := &WorkflowReconciler{Client: c, Scheme: c.Scheme()}
	refs, err := r.createJobDependencies(ctx, workflow, group, orch, prepared)
	require.NoError(t, err)
	require.Len(t, refs, 1)

	created := &unstructured.Unstructured{}
	created.SetAPIVersion(refs[0].APIVersion)
	created.SetKind(refs[0].Kind)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: refs[0].Namespace, Name: refs[0].Name}, created))
	raw, err := created.MarshalJSON()
	require.NoError(t, err)
	require.Contains(t, string(raw), `"cookie":9007199254740993`)
}
