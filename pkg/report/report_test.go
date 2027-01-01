// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/cluster-readiness-engine/pkg/controller"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
)

const testAPIGroup = "nvcre.nvidia.com"

// testBusBW1_0 is the "1.0" BusBW value shared by several bandwidth
// measurement fixtures below.
const testBusBW1_0 = "1.0"

// testBusBW350_0 is the "350.0" BusBW value shared by several bandwidth
// measurement fixtures below.
const testBusBW350_0 = "350.0"

// Fixture names shared by several test cases below.
const (
	testGroup0  = "group-0"
	testNode0   = "node-0"
	testNode1   = "node-1"
	testClique0 = "clique-0"
	testJob0    = "job-0"
	testNode2   = "node-2"
	testJob1    = "job-1"
	testKindJob = "Job"

	testDomainTraining       = "training"
	testVariantNemotron      = "nemotron"
	testDomainCommunication  = "communication"
	testVariantNCCLAllReduce = "nccl-all-reduce"

	testTFLOPs800_5 = "800.5"

	testTransportSocket = "Socket"
)

func TestHumanSize(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "human-size",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var in struct {
			Bytes int64 `yaml:"bytes"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &in); err != nil {
			return err
		}

		got := humanSize(in.Bytes)

		b, err := json.MarshalIndent(struct {
			Bytes     int64  `json:"bytes"`
			HumanSize string `json:"humanSize"`
		}{in.Bytes, got}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

func TestParseFloat(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "parse-float",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var in struct {
			Input string `yaml:"input"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &in); err != nil {
			return err
		}

		got := parseFloat(in.Input)

		b, err := json.MarshalIndent(struct {
			Input  string  `json:"input"`
			Parsed float64 `json:"parsed"`
		}{in.Input, got}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

func TestAvg(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "avg",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var in struct {
			Vals []float64 `yaml:"vals"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &in); err != nil {
			return err
		}

		got := avg(in.Vals)

		b, err := json.MarshalIndent(struct {
			Vals []float64 `json:"vals"`
			Avg  float64   `json:"avg"`
		}{in.Vals, got}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

func TestFmtPercent(t *testing.T) {
	assert.Equal(t, "0.92 (92%)", fmtPercent(0.92))
	assert.Equal(t, "1.00 (100%)", fmtPercent(1.0))
	assert.Equal(t, "0.50 (50%)", fmtPercent(0.5))
}

func TestFmtDuration(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "fmt-duration",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var in struct {
			Secs float64 `yaml:"secs"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &in); err != nil {
			return err
		}

		got := fmtDuration(in.Secs)

		b, err := json.MarshalIndent(struct {
			Secs      float64 `json:"secs"`
			Formatted string  `json:"formatted"`
		}{in.Secs, got}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

func TestFmtAvg(t *testing.T) {
	t.Run("empty returns empty", func(t *testing.T) {
		assert.Equal(t, "", fmtAvg(nil, fmtPercent))
	})

	t.Run("non-empty formats", func(t *testing.T) {
		result := fmtAvg([]float64{0.9, 0.95}, fmtPercent)
		assert.Contains(t, result, "92")
	})

	t.Run("all zeros returns empty", func(t *testing.T) {
		assert.Equal(t, "", fmtAvg([]float64{0, 0}, fmtPercent))
	})
}

func TestHasCondition(t *testing.T) {
	conditions := []metav1.Condition{
		{Type: statusSucceeded, Status: metav1.ConditionTrue},
		{Type: statusFailed, Status: metav1.ConditionFalse},
	}

	t.Run("match true", func(t *testing.T) {
		assert.True(t, controller.CondIsTrue(conditions, statusSucceeded))
	})

	t.Run("exists but false", func(t *testing.T) {
		assert.False(t, controller.CondIsTrue(conditions, statusFailed))
	})

	t.Run("no match", func(t *testing.T) {
		assert.False(t, controller.CondIsTrue(conditions, "InProgress"))
	})

	t.Run("empty list", func(t *testing.T) {
		assert.False(t, controller.CondIsTrue(nil, statusSucceeded))
	})
}

func TestBuildDomainReports(t *testing.T) {
	apiGroup := testAPIGroup

	t.Run("multi-domain grouping", func(t *testing.T) {
		orch := &nvcrev1alpha1.OrchestrationStatus{
			Groups: []nvcrev1alpha1.GroupStatus{
				{
					Name:    testGroup0,
					Nodes:   []string{testNode0, testNode1},
					Domains: []string{testClique0},
					JobRef:  &nvcrev1alpha1.WorkloadReference{Name: testJob0},
				},
				{
					Name:    "group-1",
					Nodes:   []string{testNode2, "node-3"},
					Domains: []string{"clique-1"},
					JobRef:  &nvcrev1alpha1.WorkloadReference{Name: testJob1},
				},
			},
		}

		measurements := []nvcrev1alpha1.GoodputMeasurement{
			{
				Spec: nvcrev1alpha1.GoodputMeasurementSpec{
					JobRef: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     testKindJob,
						Name:     testJob0,
					},
				},
				Status: nvcrev1alpha1.GoodputMeasurementStatus{
					Result:          "0.95",
					AvgTFLOPSPerGPU: testTFLOPs800_5,
					TrainingTimeSec: "120",
					AvgStepTimeSec:  "1.25",
				},
			},
			{
				Spec: nvcrev1alpha1.GoodputMeasurementSpec{
					JobRef: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     testKindJob,
						Name:     testJob1,
					},
				},
				Status: nvcrev1alpha1.GoodputMeasurementStatus{
					Result:          "0.90",
					AvgTFLOPSPerGPU: "750.0",
					TrainingTimeSec: "130",
					AvgStepTimeSec:  "1.30",
				},
			},
		}

		reports := buildDomainReports(orch, measurements)
		require.Len(t, reports, 2)

		byDomain := map[string]DomainReport{}
		for _, r := range reports {
			byDomain[r.Name] = r
		}

		clique0 := byDomain[testClique0]
		assert.Equal(t, 2, clique0.NodeCount)
		assert.Contains(t, clique0.Goodput, "0.95")
		assert.Contains(t, clique0.TFLOPs, testTFLOPs800_5)

		clique1 := byDomain["clique-1"]
		assert.Equal(t, 2, clique1.NodeCount)
		assert.Contains(t, clique1.Goodput, "0.90")
	})

	t.Run("no-domain fallback", func(t *testing.T) {
		measurements := []nvcrev1alpha1.GoodputMeasurement{
			{
				Spec: nvcrev1alpha1.GoodputMeasurementSpec{
					JobRef: corev1.TypedLocalObjectReference{
						APIGroup: &apiGroup,
						Kind:     testKindJob,
						Name:     "job-x",
					},
				},
				Status: nvcrev1alpha1.GoodputMeasurementStatus{
					Result:          "0.88",
					AvgTFLOPSPerGPU: "600",
				},
			},
		}

		reports := buildDomainReports(nil, measurements)
		require.Len(t, reports, 1)
		assert.Equal(t, "", reports[0].Name)
		assert.Contains(t, reports[0].Goodput, "0.88")
	})

	t.Run("empty measurements", func(t *testing.T) {
		orch := &nvcrev1alpha1.OrchestrationStatus{
			Groups: []nvcrev1alpha1.GroupStatus{
				{
					Name:    testGroup0,
					Domains: []string{testClique0},
					JobRef:  &nvcrev1alpha1.WorkloadReference{Name: testJob0},
				},
			},
		}
		reports := buildDomainReports(orch, nil)
		assert.Empty(t, reports)
	})
}

func TestPrintReport(t *testing.T) {
	report := &CertReport{
		Name:       "test-cert",
		Platform:   "gcp",
		GPU:        "H100",
		TotalNodes: 8,
		Categories: []CategoryReport{
			{
				Domain:  testDomainTraining,
				Variant: testVariantNemotron,
				Status:  statusSucceeded,
				Runtime: "2m 30s",
				Domains: []DomainReport{
					{
						Name:      testClique0,
						NodeCount: 4,
						Goodput:   "0.95 (95%)",
						TFLOPs:    testTFLOPs800_5,

						StepTime: "1.25s",
					},
				},
			},
			{
				Domain:    testDomainCommunication,
				Variant:   testVariantNCCLAllReduce,
				Status:    statusSucceeded,
				Transport: []string{testTransportSocket},
				Bandwidth: []BandwidthRow{
					{Size: "1 MB", AlgBW: "10.5 GB/s", BusBW: "9.8 GB/s", Samples: 100},
				},
			},
		},
		Result: resultPassed,
	}

	var buf bytes.Buffer
	Print(&buf, report)
	output := buf.String()

	// Check header box.
	assert.Contains(t, output, "Certification Report")
	assert.Contains(t, output, "╔")
	assert.Contains(t, output, "╗")

	// Check metadata.
	assert.Contains(t, output, "test-cert")
	assert.Contains(t, output, "gcp")
	assert.Contains(t, output, "H100")
	assert.Contains(t, output, "8")

	// Check category cards.
	assert.Contains(t, output, "training/nemotron")
	assert.Contains(t, output, "communication/nccl-all-reduce")
	assert.Contains(t, output, statusSucceeded)

	// Check training metrics.
	assert.Contains(t, output, "Avg Runtime Goodput")
	assert.Contains(t, output, "0.95 (95%)")
	assert.Contains(t, output, testClique0)

	// Check bandwidth table.
	assert.Contains(t, output, "Bandwidth:")
	assert.Contains(t, output, "Transport: "+testTransportSocket)
	assert.Contains(t, output, "1 MB")
	assert.Contains(t, output, "10.5 GB/s")

	// Check summary.
	assert.Contains(t, output, "Summary")
	assert.Contains(t, output, "2/2 passed")
	assert.Contains(t, output, "PASSED")
}

func TestPrintReportFailed(t *testing.T) {
	report := &CertReport{
		Name: "fail-cert",
		Categories: []CategoryReport{
			{Domain: testDomainTraining, Variant: "v1", Status: statusFailed},
		},
		FailedNodes: []string{testNode1, testNode2},
		Result:      "FAILED",
	}

	var buf bytes.Buffer
	Print(&buf, report)
	output := buf.String()

	assert.Contains(t, output, "FAILED")
	assert.Contains(t, output, "- node-1")
	assert.Contains(t, output, "- node-2")
	assert.Contains(t, output, "0/1 passed")
}

// TestPrintReportBlockedDetail pins that relayed scheduler text on a Running
// category is sanitized and wrapped to the card width (ADR-083): any principal
// that can create Events in the namespace controls that text.
func TestPrintReportBlockedDetail(t *testing.T) {
	report := &CertReport{
		Name: "blocked-cert",
		Categories: []CategoryReport{{
			Domain: testDomainTraining, Variant: "v1", Status: statusRunning,
			StatusDetail: "job j scheduling blocked: 0/3 nodes are available:\n\x1b[31m" +
				strings.Repeat("Insufficient nvidia.com/gpu ", 6),
		}},
		Result: "RUNNING",
	}

	var buf bytes.Buffer
	Print(&buf, report)
	output := buf.String()

	assert.Contains(t, output, "Blocked:   job j scheduling blocked")
	assert.Contains(t, output, `\x1b[31m`)
	assert.NotContains(t, output, "\x1b[31m")
	for line := range strings.SplitSeq(strings.TrimSuffix(output, "\n"), "\n") {
		assert.LessOrEqual(t, displayWidth(line), boxWidth)
	}
}

// TestPrintFailureLog covers captured diagnostics and timeout-only reasons.
func TestPrintFailureLog(t *testing.T) {
	t.Run("renders and sanitizes captured log", func(t *testing.T) {
		fl := &FailureLogReport{
			PodName:  "failed-pod",
			NodeName: "node-1",
			ExitCode: 137,
			Reason:   "OOMKilled",
			Tail:     "first\tline\r\n\x1b[31m" + strings.Repeat("x", 80),
		}

		var buf bytes.Buffer
		printFailureLog(&buf, fl)
		output := buf.String()

		assert.Contains(t, output, "Failure Log (one captured pod):")
		assert.Contains(t, output, "Pod: failed-pod")
		assert.Contains(t, output, "Node: node-1")
		assert.Contains(t, output, "Exit: 137 (OOMKilled)")
		assert.Contains(t, output, "first    line")
		assert.Contains(t, output, `\x1b[31m`)
		assert.NotContains(t, output, "\x1b[31m")
		for line := range strings.SplitSeq(strings.TrimSuffix(output, "\n"), "\n") {
			assert.LessOrEqual(t, displayWidth(line), boxWidth)
		}
	})

	t.Run("shows timeout reason without a false exit code", func(t *testing.T) {
		fl := &FailureLogReport{
			PodName:  "timed-out-pod",
			NodeName: "node-1",
			Reason:   "Timeout",
			Tail:     "workload was still running",
		}

		var buf bytes.Buffer
		printFailureLog(&buf, fl)
		output := buf.String()

		assert.Contains(t, output, "Pod: timed-out-pod")
		assert.Contains(t, output, "Node: node-1")
		assert.Contains(t, output, "Reason: Timeout")
		assert.NotContains(t, output, "Exit: 0")
	})
}

// TestPrintWrappedBoxText pins wrapping and padding independently of displayWidth.
func TestPrintWrappedBoxText(t *testing.T) {
	p := testutil.TestCaseParser{Subdir: "print-wrapped-box-text", ExpectedSuffix: testutil.SuffixTXT}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Text   string `yaml:"text"`
			Prefix string `yaml:"prefix"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}
		var buf bytes.Buffer
		prefix := input.Prefix
		if prefix == "" {
			prefix = failureLogTailIndent
		}
		printWrappedBoxText(&buf, prefix, input.Text)
		tc.Actual = buf.String()
		return nil
	})
}

// TestFailureLogCaptureShapes pins explanatory captures in human and JSON output.
func TestFailureLogCaptureShapes(t *testing.T) {
	p := testutil.TestCaseParser{Subdir: "failure-log-capture-shapes", ExpectedSuffix: testutil.SuffixTXT}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var fl FailureLogReport
		if err := json.Unmarshal([]byte(tc.Inputs["input.json"]), &fl); err != nil {
			return err
		}
		var buf bytes.Buffer
		printFailureLog(&buf, &fl)
		encoded, err := json.Marshal(fl)
		if err != nil {
			return err
		}
		tc.Actual = buf.String() + string(encoded) + "\n"
		return nil
	})
}

// TestFailureLogExcerptLimits checks boundary budgets and preservation of JSON.
// assertExcerptInvariants checks the properties failureLogExcerpt must hold for
// every input: the line cap, valid UTF-8, the per-line byte backstop, and the
// sanitizer guarantee that no control or bidi rune reaches an operator's
// terminal.
//
// TestFailureLogExcerptLimits and FuzzFailureLogExcerpt share it so the two
// cannot drift. The golden test pins exact output for inputs someone chose; the
// fuzz target pins these same properties for inputs nobody chose. Held
// separately, the two copies had already diverged -- only the fuzz target
// checked the control and bidi runes.
func assertExcerptInvariants(t testing.TB, lines []string) {
	t.Helper()
	require.LessOrEqual(t, len(lines), failureLogHumanMaxLines)
	for _, line := range lines {
		require.Truef(t, utf8.ValidString(line), "line is not valid UTF-8: %q", line)
		require.LessOrEqualf(t, len(line), wrappedTextMaxLineBytes,
			"line exceeds byte backstop: %q", line)
		for _, r := range line {
			require.Falsef(t,
				r < ' ' || (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Bidi_Control, r),
				"unsanitized rune %U survived into %q", r, line)
		}
	}
}

func TestFailureLogExcerptLimits(t *testing.T) {
	p := testutil.TestCaseParser{Subdir: "failure-log-excerpt-limits", ExpectedSuffix: testutil.SuffixJSON}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Prefix string `yaml:"prefix"`
			Repeat string `yaml:"repeat"`
			Count  int    `yaml:"count"`
			Suffix string `yaml:"suffix"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}
		tail := input.Prefix + strings.Repeat(input.Repeat, input.Count) + input.Suffix
		lines, truncated := failureLogExcerpt(tail)
		// tc.T is this case's subtest, so a failure names the case that
		// produced it rather than the parent test.
		assertExcerptInvariants(tc.T, lines)
		assert.True(t, strings.HasSuffix(strings.Join(lines, ""), "END"))
		fl := FailureLogReport{Tail: tail}
		var buf bytes.Buffer
		printFailureLog(&buf, &fl)
		assert.Equal(t, truncated, strings.Contains(buf.String(), "Tail (truncated;"))
		assert.Equal(t, truncated, strings.Contains(buf.String(), "Full captured excerpt: JSON report or"))
		encoded, err := json.Marshal(fl)
		require.NoError(t, err)
		var decoded FailureLogReport
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.Equal(t, tail, decoded.Tail)
		lengths := make([]int, len(lines))
		for i, line := range lines {
			lengths[i] = len(line)
		}
		actual, err := json.MarshalIndent(struct {
			Truncated bool  `json:"truncated"`
			LineBytes []int `json:"lineBytes"`
		}{truncated, lengths}, "", "  ")
		tc.Actual = string(actual) + "\n"
		return err
	})
}

// TestFailureLogBidiControls checks visible escapes without changing JSON data.
func TestFailureLogBidiControls(t *testing.T) {
	for _, r := range []rune{0x061c, 0x200e, 0x200f, 0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069} {
		assert.Equal(t, fmt.Sprintf("\\u%04x", r), sanitizeTerminalText(string(r)))
	}
	// Preserve joiners and normal RTL letters; only direction controls escape.
	assert.Equal(t, "مرحبا\u200c\u200d", sanitizeTerminalText("مرحبا\u200c\u200d"))
	fl := FailureLogReport{Tail: "before\u202eafter\u2069"}
	var buf bytes.Buffer
	printFailureLog(&buf, &fl)
	assert.Contains(t, buf.String(), `before\u202eafter\u2069`)
	assert.NotContains(t, buf.String(), "\u202e")
	encoded, err := json.Marshal(fl)
	require.NoError(t, err)
	var decoded FailureLogReport
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, fl.Tail, decoded.Tail)
}

// TestSanitizeTerminalTextC1 checks every C1 code point, including CSI and OSC.
func TestSanitizeTerminalTextC1(t *testing.T) {
	for r := rune(0x80); r <= 0x9f; r++ {
		assert.Equal(t, fmt.Sprintf("\\x%02x", r), sanitizeTerminalText(string(r)))
	}
	assert.Equal(t, "界e\u0301", sanitizeTerminalText("界e\u0301"))
}

func TestPrintCategoryCardTraining(t *testing.T) {
	cat := &CategoryReport{
		Domain:  testDomainTraining,
		Variant: testVariantNemotron,
		Status:  statusSucceeded,
		Runtime: "5m 0s",
		Domains: []DomainReport{
			{
				Name:      testClique0,
				NodeCount: 4,
				Goodput:   "0.92 (92%)",
				TFLOPs:    "750.0",
				StepTime:  "1.10s",
			},
			{
				Name:      "clique-1",
				NodeCount: 4,
				Goodput:   "0.91 (91%)",
				TFLOPs:    "745.0",
				StepTime:  "1.12s",
			},
		},
	}

	var buf bytes.Buffer
	printCategoryCard(&buf, cat)
	output := buf.String()

	// Card structure.
	assert.Contains(t, output, "training/nemotron")
	assert.Contains(t, output, "Status:    Succeeded")
	assert.Contains(t, output, "Runtime:   5m 0s")

	// Domain sub-boxes.
	assert.Contains(t, output, "clique-0 (4 nodes)")
	assert.Contains(t, output, "clique-1 (4 nodes)")
	assert.Contains(t, output, "Avg Runtime Goodput")
	assert.Contains(t, output, "Avg TFLOPs/GPU")
	assert.NotContains(t, output, "Avg Train Time")
	assert.Contains(t, output, "Avg Step Time")
	assert.Contains(t, output, "┌")
	assert.Contains(t, output, "└")
}

func TestPrintCategoryCardCommunication(t *testing.T) {
	cat := &CategoryReport{
		Domain:    testDomainCommunication,
		Variant:   testVariantNCCLAllReduce,
		Status:    statusSucceeded,
		Transport: []string{testTransportSocket},
		Bandwidth: []BandwidthRow{
			{Size: "1 KB", AlgBW: "0.5 GB/s", BusBW: "0.4 GB/s", Samples: 50},
			{Size: "1 MB", AlgBW: "10.5 GB/s", BusBW: "9.8 GB/s", Samples: 100},
		},
	}

	var buf bytes.Buffer
	printCategoryCard(&buf, cat)
	output := buf.String()

	assert.Contains(t, output, "communication/nccl-all-reduce")
	assert.Contains(t, output, "Transport: "+testTransportSocket)
	assert.Contains(t, output, "Bandwidth:")
	assert.Contains(t, output, "Size")
	assert.Contains(t, output, "AlgBW")
	assert.Contains(t, output, "BusBW")
	assert.Contains(t, output, "Samples")
	assert.Contains(t, output, "1 KB")
	assert.Contains(t, output, "1 MB")
}

func TestPrintCategoryCardNoTopology(t *testing.T) {
	cat := &CategoryReport{
		Domain:  testDomainTraining,
		Variant: "v1",
		Status:  statusSucceeded,
		Domains: []DomainReport{
			{
				Name:    "", // no topology
				Goodput: "0.90 (90%)",
				TFLOPs:  "700.0",
			},
		},
	}

	var buf bytes.Buffer
	printCategoryCard(&buf, cat)
	output := buf.String()

	// Flat metrics (no domain sub-box).
	assert.Contains(t, output, "Avg Runtime Goodput")
	assert.Contains(t, output, "0.90 (90%)")
	assert.NotContains(t, output, "┌ ")
}

// ---------------------------------------------------------------------------
// Tests for formatting helpers
// ---------------------------------------------------------------------------

func TestFmtFloat1(t *testing.T) {
	assert.Equal(t, "3.1", fmtFloat1(3.14))
	assert.Equal(t, "0.0", fmtFloat1(0.0))
	assert.Equal(t, "100.0", fmtFloat1(100.0))
	assert.Equal(t, "99.9", fmtFloat1(99.94))
}

func TestFmtFloat2(t *testing.T) {
	assert.Equal(t, "1.25s", fmtFloat2(1.25))
	assert.Equal(t, "0.00s", fmtFloat2(0.0))
	assert.Equal(t, "10.50s", fmtFloat2(10.5))
}

func TestCountDigits(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "count-digits",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var in struct {
			N int `yaml:"n"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &in); err != nil {
			return err
		}

		got := countDigits(in.N)

		b, err := json.MarshalIndent(struct {
			N      int `json:"n"`
			Digits int `json:"digits"`
		}{in.N, got}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

func TestPad(t *testing.T) {
	assert.Equal(t, "", pad(0))
	assert.Equal(t, "", pad(-1))
	assert.Equal(t, " ", pad(1))
	assert.Equal(t, "   ", pad(3))
}

func TestFailureReason(t *testing.T) {
	t.Run("has failed condition", func(t *testing.T) {
		conditions := []metav1.Condition{
			{Type: "InProgress", Status: metav1.ConditionFalse},
			{Type: statusFailed, Status: metav1.ConditionTrue, Message: "workload timeout"},
		}
		assert.Equal(t, "workload timeout", failureReasonFromConditions(conditions))
	})

	t.Run("no failed condition", func(t *testing.T) {
		conditions := []metav1.Condition{
			{Type: statusSucceeded, Status: metav1.ConditionTrue},
		}
		assert.Equal(t, "", failureReasonFromConditions(conditions))
	})

	t.Run("failed condition false", func(t *testing.T) {
		conditions := []metav1.Condition{
			{Type: statusFailed, Status: metav1.ConditionFalse, Message: "old error"},
		}
		assert.Equal(t, "", failureReasonFromConditions(conditions))
	})

	t.Run("empty conditions", func(t *testing.T) {
		assert.Equal(t, "", failureReasonFromConditions(nil))
	})
}

// ---------------------------------------------------------------------------
// Tests for print helpers
// ---------------------------------------------------------------------------

func TestPrintDomainBox(t *testing.T) {
	d := &DomainReport{
		Name:      testClique0,
		NodeCount: 4,
		Goodput:   "0.95 (95%)",
		TFLOPs:    testTFLOPs800_5,
		StepTime:  "1.25s",
	}

	var buf bytes.Buffer
	printDomainBox(&buf, "clique-0 (4 nodes)", d)
	output := buf.String()

	assert.Contains(t, output, "clique-0 (4 nodes)")
	assert.Contains(t, output, "Avg Runtime Goodput")
	assert.Contains(t, output, "0.95 (95%)")
	assert.Contains(t, output, "Avg TFLOPs/GPU")
	assert.Contains(t, output, testTFLOPs800_5)
	assert.NotContains(t, output, "Avg Train Time")
	assert.Contains(t, output, "Avg Step Time")
	assert.Contains(t, output, "1.25s")
	// Sub-box borders.
	assert.Contains(t, output, "┌")
	assert.Contains(t, output, "└")
}

func TestPrintDomainBoxEmptyMetrics(t *testing.T) {
	d := &DomainReport{
		Name: testClique0,
		// All metrics empty — lines should be omitted.
	}

	var buf bytes.Buffer
	printDomainBox(&buf, testClique0, d)
	output := buf.String()

	assert.Contains(t, output, testClique0)
	assert.NotContains(t, output, "Avg Runtime Goodput")
	assert.NotContains(t, output, "Avg TFLOPs/GPU")
}

func TestPrintMetricsFlat(t *testing.T) {
	d := &DomainReport{
		Goodput: "0.90 (90%)",
		TFLOPs:  "700.0",
		// StepTime empty — omitted.
	}

	var buf bytes.Buffer
	printMetricsFlat(&buf, d)
	output := buf.String()

	assert.Contains(t, output, "Avg Runtime Goodput")
	assert.Contains(t, output, "0.90 (90%)")
	assert.Contains(t, output, "Avg TFLOPs/GPU")
	assert.Contains(t, output, "700.0")
	assert.NotContains(t, output, "Avg Train Time")
	assert.NotContains(t, output, "Avg Step Time")
}

func TestPrintMetricLine(t *testing.T) {
	t.Run("non-empty value", func(t *testing.T) {
		var buf bytes.Buffer
		printMetricLine(&buf, "Goodput", "0.95")
		output := buf.String()
		assert.Contains(t, output, "Goodput")
		assert.Contains(t, output, "0.95")
		assert.Contains(t, output, "│")
	})

	t.Run("empty value is omitted", func(t *testing.T) {
		var buf bytes.Buffer
		printMetricLine(&buf, "Goodput", "")
		assert.Empty(t, buf.String())
	})
}

func TestPrintCategoryCardWithFailureReason(t *testing.T) {
	cat := &CategoryReport{
		Domain:        testDomainTraining,
		Variant:       testVariantNemotron,
		Status:        statusFailed,
		FailureReason: "workload timed out after 30m",
		Runtime:       "30m 0s",
	}

	var buf bytes.Buffer
	printCategoryCard(&buf, cat)
	output := buf.String()

	assert.Contains(t, output, "training/nemotron")
	assert.Contains(t, output, "Status:    Failed")
	assert.Contains(t, output, "Reason:    workload timed out after 30m")
	assert.Contains(t, output, "Runtime:   30m 0s")
}

func TestPrintCategoryCardLongReasonTruncated(t *testing.T) {
	longReason := strings.Repeat("x", 100)
	cat := &CategoryReport{
		Domain:        testDomainTraining,
		Variant:       "v1",
		Status:        statusFailed,
		FailureReason: longReason,
	}

	var buf bytes.Buffer
	printCategoryCard(&buf, cat)
	output := buf.String()

	// The long reason should be truncated with "..."
	assert.Contains(t, output, "...")
	// The reason line specifically should not contain the full 100-char string.
	assert.NotContains(t, output, longReason)
}

func TestPrintReportMinimal(t *testing.T) {
	// No platform, GPU, or nodes — just the bare minimum.
	report := &CertReport{
		Name: "minimal-cert",
		Categories: []CategoryReport{
			{Domain: testDomainCommunication, Variant: "nccl-loopback", Status: statusSucceeded},
		},
		Result: resultPassed,
	}

	var buf bytes.Buffer
	Print(&buf, report)
	output := buf.String()

	assert.Contains(t, output, "Certification Report")
	assert.Contains(t, output, "minimal-cert")
	// Metadata lines should be absent when fields are empty.
	assert.NotContains(t, output, "Platform:")
	assert.NotContains(t, output, "GPU:")
	// "Nodes:" as a metadata header (not "Failed Nodes:" in summary).
	assert.NotContains(t, output, "  Nodes:")
	assert.Contains(t, output, "communication/nccl-loopback")
	assert.Contains(t, output, "1/1 passed")
	assert.Contains(t, output, "PASSED")
}

func TestPrintReportMultipleCategoriesMixed(t *testing.T) {
	report := &CertReport{
		Name:       "mixed-cert",
		Platform:   "aws",
		GPU:        "gb200",
		TotalNodes: 16,
		Categories: []CategoryReport{
			{Domain: testDomainCommunication, Variant: testVariantNCCLAllReduce, Status: statusSucceeded},
			{Domain: testDomainTraining, Variant: "nemotron5-8b", Status: statusFailed,
				FailureReason: "hardware failure detected"},
			{Domain: testDomainCommunication, Variant: "nccl-loopback", Status: statusSucceeded},
		},
		FailedNodes: []string{"node-5"},
		Result:      "FAILED",
	}

	var buf bytes.Buffer
	Print(&buf, report)
	output := buf.String()

	assert.Contains(t, output, "mixed-cert")
	assert.Contains(t, output, "aws")
	assert.Contains(t, output, "gb200")
	assert.Contains(t, output, "16")
	assert.Contains(t, output, "communication/nccl-all-reduce")
	assert.Contains(t, output, "training/nemotron5-8b")
	assert.Contains(t, output, "communication/nccl-loopback")
	assert.Contains(t, output, "hardware failure detected")
	assert.Contains(t, output, "2/3 passed")
	assert.Contains(t, output, "node-5")
	assert.Contains(t, output, "FAILED")
}

// ---------------------------------------------------------------------------
// Box drawing helper tests
// ---------------------------------------------------------------------------

func TestBoxDrawingHelpers(t *testing.T) {
	t.Run("printBoxTop", func(t *testing.T) {
		var buf bytes.Buffer
		printBoxTop(&buf)
		assert.Contains(t, buf.String(), "╔")
		assert.Contains(t, buf.String(), "╗")
	})

	t.Run("printBoxBottom", func(t *testing.T) {
		var buf bytes.Buffer
		printBoxBottom(&buf)
		assert.Contains(t, buf.String(), "╚")
		assert.Contains(t, buf.String(), "╝")
	})

	t.Run("printBoxCenter", func(t *testing.T) {
		var buf bytes.Buffer
		printBoxCenter(&buf, "Test")
		output := buf.String()
		assert.Contains(t, output, "║")
		assert.Contains(t, output, "Test")
	})

	t.Run("printCardTop", func(t *testing.T) {
		var buf bytes.Buffer
		printCardTop(&buf)
		assert.Contains(t, buf.String(), "┌")
		assert.Contains(t, buf.String(), "┐")
	})

	t.Run("printCardBottom", func(t *testing.T) {
		var buf bytes.Buffer
		printCardBottom(&buf)
		assert.Contains(t, buf.String(), "└")
		assert.Contains(t, buf.String(), "┘")
	})

	t.Run("printCardSep", func(t *testing.T) {
		var buf bytes.Buffer
		printCardSep(&buf)
		assert.Contains(t, buf.String(), "├")
		assert.Contains(t, buf.String(), "┤")
	})

	t.Run("printCardTitle", func(t *testing.T) {
		var buf bytes.Buffer
		printCardTitle(&buf, "MyTitle")
		output := buf.String()
		assert.Contains(t, output, "MyTitle")
		assert.Contains(t, output, "│")
	})
}

func TestBuildDomainReportsPartialMetrics(t *testing.T) {
	apiGroup := testAPIGroup

	// Only goodput set, other metrics are empty.
	measurements := []nvcrev1alpha1.GoodputMeasurement{
		{
			Spec: nvcrev1alpha1.GoodputMeasurementSpec{
				JobRef: corev1.TypedLocalObjectReference{
					APIGroup: &apiGroup,
					Kind:     testKindJob,
					Name:     testJob0,
				},
			},
			Status: nvcrev1alpha1.GoodputMeasurementStatus{
				Result: "0.85",
				// All other fields empty.
			},
		},
	}

	reports := buildDomainReports(nil, measurements)
	require.Len(t, reports, 1)
	assert.Contains(t, reports[0].Goodput, "0.85")
	assert.Equal(t, "", reports[0].TFLOPs)
	assert.Equal(t, "", reports[0].StepTime)
}

func TestBuildCliqueReport(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "build-clique-report",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Groups []struct {
				Name             string                   `yaml:"name"`
				Nodes            []string                 `yaml:"nodes"`
				Domains          []string                 `yaml:"domains"`
				DomainNodeCounts map[string]int           `yaml:"domainNodeCounts"`
				DomainNodes      map[string][]string      `yaml:"domainNodes"`
				Phase            nvcrev1alpha1.GroupPhase `yaml:"phase"`
			} `yaml:"groups"`
			FailedNodes      []string `yaml:"failedNodes"`
			NilOrchestration bool     `yaml:"nilOrchestration"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		wf := &nvcrev1alpha1.Workflow{}
		if !input.NilOrchestration {
			orch := &nvcrev1alpha1.OrchestrationStatus{}
			for _, g := range input.Groups {
				orch.Groups = append(orch.Groups, nvcrev1alpha1.GroupStatus{
					Name:             g.Name,
					Nodes:            g.Nodes,
					Domains:          g.Domains,
					DomainNodeCounts: g.DomainNodeCounts,
					DomainNodes:      g.DomainNodes,
					Phase:            g.Phase,
				})
			}
			wf.Status.Orchestration = orch
		}
		var failedNodes []nvcrev1alpha1.FailedNode
		for _, n := range input.FailedNodes {
			failedNodes = append(failedNodes,
				nvcrev1alpha1.FailedNode{Name: n, Reason: "WorkloadFailed"})
		}

		reports := buildCliqueReport(wf, failedNodes)
		if reports == nil {
			reports = []CliqueReport{}
		}

		data, err := json.MarshalIndent(reports, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestDetectTestScale(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "detect-test-scale",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input struct {
			Topology *struct {
				TopologyKey  string `yaml:"topologyKey"`
				StrictDomain bool   `yaml:"strictDomain"`
			} `yaml:"topology"`
			NodesPerJob        int    `yaml:"nodesPerJob"`
			RequestedTestScale string `yaml:"requestedTestScale"`
			// Placement goes on the status, which is where the resolved
			// post-override value lives and what the function prefers.
			Placement string `yaml:"placement"`
			// SpecPlacement goes on the spec instead, which is the only thing a
			// report generated before the first reconcile has to go on. Kept as
			// a separate input so a case can exercise one arm without the other.
			SpecPlacement string `yaml:"specPlacement"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		wf := &nvcrev1alpha1.Workflow{}
		if input.RequestedTestScale != "" {
			wf.Annotations = map[string]string{
				annotationRequestedTestScale: input.RequestedTestScale,
			}
		}
		if input.Topology != nil {
			wf.Spec.Orchestration.Topology = &nvcrev1alpha1.TopologySpec{
				TopologyKey:  input.Topology.TopologyKey,
				StrictDomain: input.Topology.StrictDomain,
			}
		}
		wf.Spec.Orchestration.Placement = input.SpecPlacement
		if input.NodesPerJob > 0 || input.Placement != "" {
			wf.Status.Orchestration = &nvcrev1alpha1.OrchestrationStatus{
				NodesPerJob: input.NodesPerJob,
				Placement:   input.Placement,
			}
		}

		result := detectTestScale(wf)

		data, err := json.MarshalIndent(struct {
			TestScale string `json:"testScale"`
		}{TestScale: result}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

func TestBuildDomainReportsMultipleMeasurementsSameDomain(t *testing.T) {
	apiGroup := testAPIGroup

	orch := &nvcrev1alpha1.OrchestrationStatus{
		Groups: []nvcrev1alpha1.GroupStatus{
			{
				Name:    testGroup0,
				Nodes:   []string{testNode0, testNode1},
				Domains: []string{"rack-a"},
				JobRef:  &nvcrev1alpha1.WorkloadReference{Name: testJob0},
			},
			{
				Name:    "group-1",
				Nodes:   []string{testNode2, "node-3"},
				Domains: []string{"rack-a"}, // Same domain.
				JobRef:  &nvcrev1alpha1.WorkloadReference{Name: testJob1},
			},
		},
	}

	measurements := []nvcrev1alpha1.GoodputMeasurement{
		{
			Spec: nvcrev1alpha1.GoodputMeasurementSpec{
				JobRef: corev1.TypedLocalObjectReference{
					APIGroup: &apiGroup, Kind: testKindJob, Name: testJob0,
				},
			},
			Status: nvcrev1alpha1.GoodputMeasurementStatus{
				Result: "0.90", AvgTFLOPSPerGPU: "800",
			},
		},
		{
			Spec: nvcrev1alpha1.GoodputMeasurementSpec{
				JobRef: corev1.TypedLocalObjectReference{
					APIGroup: &apiGroup, Kind: testKindJob, Name: testJob1,
				},
			},
			Status: nvcrev1alpha1.GoodputMeasurementStatus{
				Result: "0.80", AvgTFLOPSPerGPU: "700",
			},
		},
	}

	reports := buildDomainReports(orch, measurements)
	// Both measurements map to "rack-a" → one report with averaged values.
	require.Len(t, reports, 1)
	assert.Equal(t, "rack-a", reports[0].Name)
	// Avg goodput: (0.90+0.80)/2 = 0.85.
	assert.Contains(t, reports[0].Goodput, "0.85")
	// Avg TFLOPs: (800+700)/2 = 750.
	assert.Contains(t, reports[0].TFLOPs, "750")
}

func TestPeakBandwidthResult(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		assert.Nil(t, peakBandwidthResult(nil))
		assert.Nil(t, peakBandwidthResult([]nvcrev1alpha1.BandwidthResult{}))
	})

	t.Run("ascending — last is peak", func(t *testing.T) {
		results := []nvcrev1alpha1.BandwidthResult{
			{SizeBytes: 1024, BusBW: testBusBW1_0},
			{SizeBytes: 1048576, BusBW: "100.0"},
			{SizeBytes: 17179869184, BusBW: testBusBW350_0},
		}
		peak := peakBandwidthResult(results)
		require.NotNil(t, peak)
		assert.Equal(t, int64(17179869184), peak.SizeBytes)
		assert.Equal(t, testBusBW350_0, peak.BusBW)
	})

	t.Run("unsorted — picks largest size, not last", func(t *testing.T) {
		results := []nvcrev1alpha1.BandwidthResult{
			{SizeBytes: 17179869184, BusBW: testBusBW350_0},
			{SizeBytes: 1024, BusBW: testBusBW1_0},
			{SizeBytes: 1048576, BusBW: "100.0"},
		}
		peak := peakBandwidthResult(results)
		require.NotNil(t, peak)
		assert.Equal(t, int64(17179869184), peak.SizeBytes)
		assert.Equal(t, testBusBW350_0, peak.BusBW)
	})

	t.Run("single entry", func(t *testing.T) {
		results := []nvcrev1alpha1.BandwidthResult{{SizeBytes: 8, BusBW: "0.1"}}
		peak := peakBandwidthResult(results)
		require.NotNil(t, peak)
		assert.Equal(t, int64(8), peak.SizeBytes)
	})
}

func TestBuildGroupBandwidthRowsUnsorted(t *testing.T) {
	apiGroup := testAPIGroup
	orch := &nvcrev1alpha1.OrchestrationStatus{
		Groups: []nvcrev1alpha1.GroupStatus{
			{
				Name:    testGroup0,
				Nodes:   []string{testNode0, testNode1},
				Domains: []string{testClique0},
				JobRef:  &nvcrev1alpha1.WorkloadReference{Name: testJob0},
			},
		},
	}
	measurements := []nvcrev1alpha1.BandwidthMeasurement{
		{
			Spec: nvcrev1alpha1.BandwidthMeasurementSpec{
				JobRef: corev1.TypedLocalObjectReference{
					APIGroup: &apiGroup, Kind: testKindJob, Name: testJob0,
				},
			},
			Status: nvcrev1alpha1.BandwidthMeasurementStatus{
				Transport: []string{testTransportSocket},
				Results: []nvcrev1alpha1.BandwidthResult{
					// Largest size first — last entry is NOT the peak.
					{SizeBytes: 17179869184, BusBW: testBusBW350_0},
					{SizeBytes: 1024, BusBW: testBusBW1_0},
				},
			},
		},
	}

	rows := buildGroupBandwidthRows(orch, measurements, "")
	require.Len(t, rows, 1)
	assert.Equal(t, "350.0 GB/s", rows[0].BusBW)
	assert.Equal(t, []string{testTransportSocket}, rows[0].Transport)
}

// fmtDuration formats seconds as "Xm Xs" or "Xs".
func fmtDuration(v float64) string {
	secs := int64(v)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm %ds", secs/60, secs%60)
}
