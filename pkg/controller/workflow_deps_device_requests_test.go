// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"sort"
	"testing"

	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

// TestPrepareJobDependenciesKeepsDeviceRequests covers the per-job copies of
// a ResourceClaimTemplate whose DeviceClass name, CEL selector or opaque
// config driver equals a string another dependency carries, as a
// hand-written Workflow can declare.
// Job-scoped dependencies are renamed by blind substitution of every quoted
// string equal to a renamed name, and a string shared by two dependencies
// counts as a cross-reference.
// Each golden records the cross-references detectCrossRefs found and each
// renamed copy by kind and name, with a template's device claim.
// They pin that the class and the selector reach the copy verbatim, in the
// exactly, firstAvailable and v1beta1 request shapes, when they equal a
// renamed string (preserveDeviceRequests); that a class equal to a
// structural name in the runtime ("node"), or a class, a selector or a
// driver shared with another dependency, is not a cross-reference
// (referenceStrings); that a class naming a job-scoped DeviceClass still
// follows that dependency's rename; that a copy with nothing to put back
// keeps its bytes, and one that is re-encoded its number tokens; and that a
// config's requests still follow the rename.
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
			// reported whole, in their own key order, for a case about a copy
			// keeping its bytes.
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
		// a template's device claim, the runtime's replicatedJobs when the case
		// shows them, the whole copy of a raw dependency, and otherwise nothing.
		copies := make(map[string]any, len(prepared.renamed))
		for i, dep := range prepared.renamed {
			var obj struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					Spec struct {
						Devices any `json:"devices"`
					} `json:"spec"`
					Template struct {
						Spec struct {
							ReplicatedJobs any `json:"replicatedJobs"`
						} `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(dep.Raw, &obj); err != nil {
				return err
			}
			var shown any = struct{}{}
			switch {
			case rawInputs[string(prepared.originals[i].Raw)]:
				shown = json.RawMessage(dep.Raw)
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
