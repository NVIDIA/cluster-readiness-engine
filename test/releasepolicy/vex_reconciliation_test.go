// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package releasepolicy

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The reconciliation step is the only thing that notices a VEX statement which
// has stopped suppressing anything. It is shell embedded in YAML, so nothing
// type-checks it, and a weakened version does not break a build: it just stops
// rejecting things, and the first sign would be a stale statement quietly
// suppressing a finding whose reachability nobody re-checked.
//
// So these tests extract the step from the workflow and execute it, the same
// pattern TestAttestValidationRejects uses and for the same reason. A copy of
// the script here would drift, and a drifted copy would keep passing while the
// real guard rotted.
//
// Table-driven rather than golden-file: every case asserts a single exit status
// and at most one error substring, which is the shape CLAUDE.md records
// test/releasepolicy/ as being table-driven by design for.

// reconcileScript returns the body of the step that compares declared
// suppressions against the ignore rules grype actually applied.
func reconcileScript(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(vulnScanWorkflow)
	if err != nil {
		t.Fatalf("read %s: %v", vulnScanWorkflow, err)
	}

	var wf workflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse %s: %v", vulnScanWorkflow, err)
	}

	job, ok := wf.Jobs["report"]
	if !ok {
		t.Fatalf("%s has no `report` job; the reconciliation must not be removed", vulnScanWorkflow)
	}
	for _, step := range job.Steps {
		if strings.HasPrefix(step.Name, "Confirm every declared suppression") {
			return step.Run
		}
	}
	t.Fatalf("%s `report` job has no step confirming declared suppressions applied; "+
		"a statement that matches nothing would now pass unnoticed", vulnScanWorkflow)
	return ""
}

// vexFixture is one scan outcome: the document declaring suppressions, the
// resolved target set the report job is handed, and one raw grype document per
// target keyed by target name.
type vexFixture struct {
	openVEX string
	targets string
	raws    map[string]string
}

// runReconcile executes the extracted step against a fixture and returns its
// combined output and exit status.
func runReconcile(t *testing.T, f vexFixture) (string, int) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".openvex.json"), []byte(f.openVEX), 0o600); err != nil {
		t.Fatalf("write .openvex.json: %v", err)
	}
	reports := filepath.Join(dir, "reports")
	if err := os.MkdirAll(reports, 0o755); err != nil {
		t.Fatalf("mkdir reports: %v", err)
	}
	for name, body := range f.raws {
		if err := os.WriteFile(filepath.Join(reports, name+".raw"), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s.raw: %v", name, err)
		}
	}

	cmd := exec.Command("bash", "-c", reconcileScript(t))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TARGETS="+f.targets)
	out, err := cmd.CombinedOutput()

	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("run reconciliation step: %v\n%s", err, out)
		}
		code = exit.ExitCode()
	}
	return string(out), code
}

const (
	vexManagerImage = "ghcr.io/nvidia/cluster-readiness-engine/manager"
	vexGemmImage    = "ghcr.io/nvidia/cluster-readiness-engine/cutlass-gemm"

	// Named rather than repeated: goconst counts a literal across every file in
	// the package, and vuln_scan_resolve_test.go spells these out in full too.
	vexManagerTarget = "manager-release-amd64"
	vexGemmTarget    = "gemm-release-amd64"

	// A statement scoping CVE-2026-0001 in libfoo to the controller image.
	managerStatement = `{"statements":[{"vulnerability":{"name":"CVE-2026-0001"},
	  "products":[{"@id":"pkg:oci/manager","identifiers":{"purl":"pkg:oci/manager"},
	    "subcomponents":[{"identifiers":{"purl":"pkg:deb/ubuntu/libfoo@1"}}]}]}]}`

	cleanRaw = `{"matches":[],"ignoredMatches":[]}`
)

// suppressedRaw is a grype document in which one advisory and package pair was
// suppressed through the vex namespace.
func suppressedRaw(advisory, pkg string) string {
	return `{"matches":[],"ignoredMatches":[{"vulnerability":{"id":"` + advisory + `"},
	  "artifact":{"purl":"` + pkg + `"},
	  "appliedIgnoreRules":[{"namespace":"vex"}]}]}`
}

func vexTarget(name, image string) string {
	return `{"name":"` + name + `","image":"` + image + `"}`
}

func TestVexReconciliationKeysOnProduct(t *testing.T) {
	cases := map[string]struct {
		fixture  vexFixture
		wantCode int
		wantOut  string
	}{
		// The shipped document declares nothing, so the step must exit before it
		// can fail on anything. If this ever stops holding, every weekly run
		// goes red on a repository that has suppressed nothing.
		"empty document asserts nothing": {
			fixture: vexFixture{
				openVEX: `{"statements":[]}`,
				targets: `[` + vexTarget(vexManagerTarget, vexManagerImage) + `]`,
				raws:    map[string]string{vexManagerTarget: cleanRaw},
			},
			wantCode: 0,
			wantOut:  "no statements declared",
		},
		// The accept side. Without it a step that rejected unconditionally would
		// satisfy every rejection case below.
		"statement applied on its own product": {
			fixture: vexFixture{
				openVEX: managerStatement,
				targets: `[` + vexTarget(vexManagerTarget, vexManagerImage) + `]`,
				raws: map[string]string{
					vexManagerTarget: suppressedRaw("CVE-2026-0001", "pkg:deb/ubuntu/libfoo@1"),
				},
			},
			wantCode: 0,
			wantOut:  "pkg:oci/manager CVE-2026-0001 pkg:deb/ubuntu/libfoo@1",
		},
		// THE REGRESSION this test exists for. The statement is scoped to the
		// controller image and its finding is gone from that image; the same
		// advisory and the same package are suppressed only on the harness
		// image, by a separate statement. Keyed on (advisory, package) the
		// harness's applied rule answered for the controller's statement too, so
		// the stale one reported as applied and never came back for re-triage.
		// Keyed on (product, advisory, package) it must be rejected.
		"statement applied only on another product": {
			fixture: vexFixture{
				openVEX: managerStatement,
				targets: `[` + vexTarget(vexManagerTarget, vexManagerImage) + `,` +
					vexTarget(vexGemmTarget, vexGemmImage) + `]`,
				raws: map[string]string{
					vexManagerTarget: cleanRaw,
					vexGemmTarget:    suppressedRaw("CVE-2026-0001", "pkg:deb/ubuntu/libfoo@1"),
				},
			},
			wantCode: 1,
			wantOut:  "applied on no scanned target: pkg:oci/manager CVE-2026-0001 pkg:deb/ubuntu/libfoo@1",
		},
		// Adding the product must not have cost the package half of the key: an
		// advisory suppressed in a different package is still unmatched.
		"advisory matches but package does not": {
			fixture: vexFixture{
				openVEX: managerStatement,
				targets: `[` + vexTarget(vexManagerTarget, vexManagerImage) + `]`,
				raws: map[string]string{
					vexManagerTarget: suppressedRaw("CVE-2026-0001", "pkg:deb/ubuntu/libbar@2"),
				},
			},
			wantCode: 1,
			wantOut:  "applied on no scanned target",
		},
		// An ignore rule from any other namespace is not evidence that a VEX
		// statement applied. `--only-fixed` already hides wont-fix matches, so a
		// statement whose only support is a non-vex rule is suppressing nothing.
		"ignore rule outside the vex namespace does not count": {
			fixture: vexFixture{
				openVEX: managerStatement,
				targets: `[` + vexTarget(vexManagerTarget, vexManagerImage) + `]`,
				raws: map[string]string{
					vexManagerTarget: `{"matches":[],"ignoredMatches":[{"vulnerability":{"id":"CVE-2026-0001"},
					  "artifact":{"purl":"pkg:deb/ubuntu/libfoo@1"},
					  "appliedIgnoreRules":[{"namespace":""}]}]}`,
				},
			},
			wantCode: 1,
			wantOut:  "applied on no scanned target",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out, code := runReconcile(t, tc.fixture)
			if code != tc.wantCode {
				t.Errorf("exit status %d, want %d\n%s", code, tc.wantCode, out)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Errorf("output does not contain %q:\n%s", tc.wantOut, out)
			}
		})
	}
}

// TestVexReconciliationReadsTheResolvedTargets pins the input the product half
// of the key is derived from.
//
// The product is not on a grype match; it comes from the image each report was
// scanned from, which only resolve knows. Drop the env wiring and every report
// resolves to an empty product, so nothing matches and a run with a perfectly
// good statement goes red. That failure is loud, but it is also mystifying, so
// it is worth naming here.
func TestVexReconciliationReadsTheResolvedTargets(t *testing.T) {
	raw, err := os.ReadFile(vulnScanWorkflow)
	if err != nil {
		t.Fatalf("read %s: %v", vulnScanWorkflow, err)
	}

	var wf struct {
		Jobs map[string]struct {
			Needs []string `json:"needs"`
			Steps []struct {
				Name string            `json:"name"`
				Env  map[string]string `json:"env"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse %s: %v", vulnScanWorkflow, err)
	}

	report, ok := wf.Jobs["report"]
	if !ok {
		t.Fatalf("%s has no `report` job", vulnScanWorkflow)
	}
	if !slices.Contains(report.Needs, "resolve") {
		t.Errorf("%s `report` job does not need `resolve`, so needs.resolve.outputs.targets "+
			"cannot be read and the reconciliation has no product to key on; needs: %v",
			vulnScanWorkflow, report.Needs)
	}

	for _, step := range report.Steps {
		if !strings.HasPrefix(step.Name, "Confirm every declared suppression") {
			continue
		}
		if got := step.Env["TARGETS"]; !strings.Contains(got, "needs.resolve.outputs.targets") {
			t.Errorf("%s reconciliation step reads TARGETS=%q, want needs.resolve.outputs.targets; "+
				"without it every report resolves to an empty product and no statement can match",
				vulnScanWorkflow, got)
		}
		return
	}
	t.Fatalf("%s `report` job has no step confirming declared suppressions applied", vulnScanWorkflow)
}
