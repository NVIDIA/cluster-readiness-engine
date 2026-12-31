// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"sort"
	"testing"

	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
)

func TestClassifyDependencies(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "classify-dependencies",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			JobSpec string `yaml:"jobSpec"`
			Deps    []struct {
				Raw string `yaml:"raw"`
			} `yaml:"deps"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		var deps []nvcrev1alpha1.DependencySpec
		for _, d := range input.Deps {
			deps = append(deps, nvcrev1alpha1.DependencySpec{
				Raw: []byte(d.Raw),
			})
		}

		var jobSpec nvcrev1alpha1.JobSpec
		if err := json.Unmarshal([]byte(input.JobSpec), &jobSpec); err != nil {
			return err
		}
		jobSpecJSON, err := marshalJobSpecForDependencyClassification(&jobSpec)
		if err != nil {
			return err
		}

		workflowDeps, jobDeps := classifyDependencies(deps, jobSpecJSON)

		var workflowNames, jobNames []string
		for _, dep := range workflowDeps {
			workflowNames = append(workflowNames, extractMetadataName(dep.Raw))
		}
		for _, dep := range jobDeps {
			jobNames = append(jobNames, extractMetadataName(dep.Raw))
		}
		if workflowNames == nil {
			workflowNames = []string{}
		}
		if jobNames == nil {
			jobNames = []string{}
		}

		data, err := json.MarshalIndent(struct {
			WorkflowScoped []string `json:"workflowScoped"`
			JobScoped      []string `json:"jobScoped"`
		}{WorkflowScoped: workflowNames, JobScoped: jobNames}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestOrderDependencies(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "order-dependencies",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Deps []struct {
				Raw string `yaml:"raw"`
			} `yaml:"deps"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		var deps []nvcrev1alpha1.DependencySpec
		for _, d := range input.Deps {
			deps = append(deps, nvcrev1alpha1.DependencySpec{
				Raw: []byte(d.Raw),
			})
		}

		ordered := orderDependencies(deps)
		var names []string
		for _, dep := range ordered {
			names = append(names, extractMetadataName(dep.Raw))
		}
		if names == nil {
			names = []string{}
		}

		data, err := json.MarshalIndent(struct {
			Order []string `json:"order"`
		}{Order: names}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestDetectCrossRefs(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "detect-cross-refs",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Deps []struct {
				Raw string `yaml:"raw"`
			} `yaml:"deps"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		var deps []nvcrev1alpha1.DependencySpec
		for _, d := range input.Deps {
			deps = append(deps, nvcrev1alpha1.DependencySpec{
				Raw: []byte(d.Raw),
			})
		}

		crossRefs := detectCrossRefs(deps)
		var refs []string
		for ref := range crossRefs {
			refs = append(refs, ref)
		}
		sort.Strings(refs)
		if refs == nil {
			refs = []string{}
		}

		data, err := json.MarshalIndent(struct {
			CrossRefs []string `json:"crossRefs"`
		}{CrossRefs: refs}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestDepJobSuffix(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "dep-job-suffix",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Groups       int    `yaml:"groups"`
			MultiIter    bool   `yaml:"multiIter"`
			GroupName    string `yaml:"groupName"`
			Iteration    int    `yaml:"iteration"`
			WorkflowName string `yaml:"workflowName"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}
		if input.WorkflowName == "" {
			input.WorkflowName = "test-workflow"
		}

		result := depJobSuffix(input.Groups, input.MultiIter, input.GroupName, input.Iteration, input.WorkflowName)

		data, err := json.MarshalIndent(struct {
			Suffix string `json:"suffix"`
		}{Suffix: result}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestBuildReplacementMap(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "build-replacement-map",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Suffix  string `yaml:"suffix"`
			JobSpec string `yaml:"jobSpec"`
			Deps    []struct {
				Raw string `yaml:"raw"`
			} `yaml:"deps"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		var deps []nvcrev1alpha1.DependencySpec
		for _, d := range input.Deps {
			dep := nvcrev1alpha1.DependencySpec{
				Raw: []byte(d.Raw),
			}
			deps = append(deps, dep)
		}

		got := buildReplacementMap(deps, input.Suffix)

		type kv struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		var sorted []kv
		for k, v := range got {
			sorted = append(sorted, kv{k, v})
		}
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Key < sorted[j].Key })
		if sorted == nil {
			sorted = []kv{}
		}

		data, err := json.MarshalIndent(struct {
			Replacements []kv `json:"replacements"`
		}{Replacements: sorted}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

// TestSuffixRaw covers the blind quoted-string substitution that renames a
// dependency for a per-job copy, decoding the result the way
// createJobDependencies does. The cases are dependency documents rather than
// bare strings because what matters is which occurrences inside a real
// manifest get rewritten: an internal reference between two dependencies must
// follow the rename, and a PVC reference must too.
func TestSuffixRaw(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "suffix-raw",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Raw          string            `yaml:"raw"`
			Replacements map[string]string `yaml:"replacements"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		obj := &unstructured.Unstructured{}
		if err := utiljson.Unmarshal(
			[]byte(suffixRaw([]byte(input.Raw), input.Replacements)), &obj.Object); err != nil {
			return err
		}

		data, err := json.MarshalIndent(obj.Object, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestSuffixJobSpec(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "suffix-job-spec",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Spec         string            `yaml:"spec"`
			Replacements map[string]string `yaml:"replacements"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		spec := &nvcrev1alpha1.JobSpec{}
		if err := json.Unmarshal([]byte(input.Spec), spec); err != nil {
			return err
		}

		result, err := suffixJobSpec(spec, input.Replacements)
		if err != nil {
			return err
		}

		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestIsResourceName(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "is-resource-name",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Input string `yaml:"input"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		result := isResourceName(input.Input)

		data, err := json.MarshalIndent(struct {
			Result bool `json:"result"`
		}{Result: result}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestExtractMetadataName(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "extract-metadata-name",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Raw string `yaml:"raw"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		result := extractMetadataName([]byte(input.Raw))

		data, err := json.MarshalIndent(struct {
			Name string `json:"name"`
		}{Name: result}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestReverseDependencyRefs(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "reverse-dependency-refs",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Refs []nvcrev1alpha1.DependencyResourceRef `yaml:"refs"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		// reverseDependencyRefs is asserted against the fully-marshaled
		// slice (not just names) so that field preservation across the
		// reversal is verified too, not just ordering.
		got := reverseDependencyRefs(input.Refs)
		if got == nil {
			got = []nvcrev1alpha1.DependencyResourceRef{}
		}

		data, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestDependencyOwnership(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "dependency-ownership",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Workflow struct {
				Name string `yaml:"name"`
				UID  string `yaml:"uid"`
			} `yaml:"workflow"`
			Object map[string]any `yaml:"object"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		workflow := &nvcrev1alpha1.Workflow{
			Name: input.Workflow.Name,
			UID:  types.UID(input.Workflow.UID),
		}
		obj := &unstructured.Unstructured{Object: input.Object}

		data, err := json.MarshalIndent(struct {
			OwnedForAdoption bool `json:"ownedForAdoption"`
			OwnedForCleanup  bool `json:"ownedForCleanup"`
		}{
			OwnedForAdoption: dependencyOwnedByWorkflow(obj, workflow),
			OwnedForCleanup:  dependencyOwnedForCleanup(obj, workflow),
		}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestCollectAllStrings(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "collect-all-strings",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Raw string `yaml:"raw"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		got := collectAllStrings([]byte(input.Raw))
		if got == nil {
			got = []string{}
		}
		sort.Strings(got)

		data, err := json.MarshalIndent(struct {
			Strings []string `json:"strings"`
		}{Strings: got}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}
