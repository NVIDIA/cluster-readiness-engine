// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package report

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/width"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/controller"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/noderesults"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/numstr"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/threshold"
)

const (
	statusSucceeded  = "Succeeded"
	statusFailed     = "Failed"
	statusRunning    = "Running"
	statusInProgress = "InProgress"
)

// CertReport.Result values.
const (
	resultPassed     = "PASSED"
	resultIncomplete = "INCOMPLETE"
	resultFailed     = "FAILED"
	resultRunning    = "RUNNING"
)

// Diagnose stage names, as returned by inferDiagnoseStage.
const (
	diagnoseStageScreening      = "screening"
	diagnoseStageScreeningNoNVL = "screening-no-nvl"
	diagnoseStageBisection      = "bisection"
	diagnoseStageConfirmation   = "confirmation"
	diagnoseStageInterScreening = "inter-screening"
)

// ---------------------------------------------------------------------------
// Report data model
// ---------------------------------------------------------------------------

// CertReport holds all data needed to render the certification report.
type CertReport struct {
	Title      string `json:"title,omitempty"` // defaults to "Certification Report"
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	GPU        string `json:"gpu"`
	TotalNodes int    `json:"totalNodes"`
	// ExcludedNodes lists nodes that matched the target but were left
	// untested, with ExclusionReason saying why. A run reports PASSED even
	// when it excludes nodes, so these keep that from being invisible.
	ExcludedNodes   []string         `json:"excludedNodes,omitempty"`
	ExclusionReason string           `json:"exclusionReason,omitempty"`
	Categories      []CategoryReport `json:"categories"`
	FailedNodes     []string         `json:"failedNodes"`
	// FailedNodeDetails carries the per-node reason and message behind the names
	// in FailedNodes. FailedNodes keeps its []string shape because promoting it
	// would break existing consumers of results.json (ADR-071); this is the
	// additive sibling that ADR left open, landed by ADR-099. A node appears once
	// per distinct (reason, message), so it can hold more than one entry when it
	// failed different ways across categories.
	FailedNodeDetails []nvcrev1alpha1.FailedNode `json:"failedNodeDetails,omitempty"`
	Result            string                     `json:"result"` // "PASSED", "INCOMPLETE", "FAILED", or "RUNNING"
	// FailureReason is the message on the Certification's own Failed
	// condition. It is the only record of why the controller failed the
	// certification itself, for a Workflow it could not create or a category
	// that found no matching nodes.
	FailureReason string             `json:"failureReason,omitempty"`
	NodeResults   []NodeResultReport `json:"nodeResults,omitempty"`
}

// NodeResultReport holds per-node pass/fail status for programmatic consumers.
type NodeResultReport struct {
	Name  string `json:"name"`
	Group string `json:"group"`
	// Rack is the node's topology domain (clique). Empty when the run had no
	// topology. UnknownRack when the node is in a multi-domain group whose
	// per-node domains were not recorded.
	Rack   string `json:"rack,omitempty"`
	Status string `json:"status"` // "Passed" or "Failed"
}

// UnknownRack is written to NodeResultReport.Rack when a multi-domain group
// does not record which clique the node belongs to. It is distinct from an
// empty rack, which means the run had no topology.
const UnknownRack = "unknown"

// DegradedComponentRow is one component the report names as having dropped
// below its floor.
type DegradedComponentRow struct {
	Node        string `json:"node"`
	ComponentID string `json:"componentID"`
	Index       int32  `json:"index"`
	// Max is what the component reached, which is what the verdict compared.
	Max string `json:"max,omitempty"`
	// Min is what it fell to.
	Min string `json:"min,omitempty"`
	// BelowSamples is how many of its samples were under the floor.
	BelowSamples int64 `json:"belowSamples,omitempty"`
}

// CategoryReport holds metrics for a single certification category.
type CategoryReport struct {
	Domain        string `json:"domain"`
	Variant       string `json:"variant"`
	Status        string `json:"status"`
	FailureReason string `json:"failureReason,omitempty"` // populated from Workflow Failed condition message
	StatusDetail  string `json:"statusDetail,omitempty"`  // why a Running category is not progressing: scheduling blocked (ADR-083) or waiting for namespace access (ADR-092)
	Runtime       string `json:"runtime,omitempty"`       // total runtime across all iterations
	// RuntimeSeconds is Runtime as a number. Runtime drops the seconds past an
	// hour, so anything that computes with the duration reads this instead.
	RuntimeSeconds int64  `json:"runtimeSeconds,omitempty"`
	TestScale      string `json:"testScale,omitempty"`
	NodesPerJob    int    `json:"nodesPerJob,omitempty"`
	Jobs           int    `json:"jobs,omitempty"`
	// Placement is the resolved placement mode, recorded only when it is not the
	// default. Under Pinned the reader can reconcile the other counts themselves,
	// since Jobs times Nodes/Job equals the target node count. Unpinned breaks
	// that identity: one job of Nodes/Job runs and the rest of the target is
	// deliberately untouched, which no other line in the box says.
	Placement string `json:"placement,omitempty"`

	// DegradedComponents names the components whose results dropped below the
	// category's floor during the run, worst first.
	//
	// Reported even when the category PASSED, which is the only reason this
	// field exists. The verdict is DCGM's and DCGM compares the maximum
	// achieved value (ADR-091), so a GPU that peaks above the floor and decays
	// through a soak passes. Without this, the report of that run says nothing
	// about it and the evidence lives only in a result bundle nobody had to
	// ask for.
	DegradedComponents []DegradedComponentRow `json:"degradedComponents,omitempty"`

	// DegradedComponentCount is the exact number of them, which can exceed the
	// rows above: the list is capped and this is not.
	DegradedComponentCount int `json:"degradedComponentCount,omitempty"`
	// TargetNodes is the number of nodes the target matched, carried alongside
	// Placement so the scope line can state both numbers rather than leaving the
	// reader to find the fleet size elsewhere in the report.
	TargetNodes int `json:"targetNodes,omitempty"`
	// ExercisedNodes is how many nodes the groups actually landed on, summed
	// from recorded group placement. Zero until the Workflow controller backfills
	// it, and zero for a job whose pods never bound, which is why the scope line
	// falls back to the requested size rather than printing nothing.
	ExercisedNodes int    `json:"exercisedNodes,omitempty"`
	MNNVL          string `json:"mnnvl,omitempty"` // "Enabled", "Disabled", or "" (unknown)
	// Env lists the names of the environment variables the category resolved
	// from spec.env and its own options.env, in resolution order. Names only:
	// a value can carry a path or a hostname, and a report is a document
	// people forward. It is here because a variable can change what the run
	// exercises — the case this field was added for disables NVLink SHARP —
	// so a reader of a passing result has to be able to see that it was tuned.
	Env []string `json:"env,omitempty"`
	// FailedGroups lists groups that failed with their reason.
	FailedGroups []FailedGroupReport `json:"failedGroups,omitempty"`
	// Cliques lists topology domains with node counts and validation status.
	Cliques []CliqueReport `json:"cliques,omitempty"`
	// Training metrics grouped by topology domain.
	Domains []DomainReport `json:"domains,omitempty"`
	// Communication bandwidth results (single-group: one row per size).
	Bandwidth []BandwidthRow `json:"bandwidth,omitempty"`
	// Transport is the distinct set of NCCL network names recorded on the
	// category's BandwidthMeasurements (for example "IB" or "Socket").
	// Omitted when the "Using network" line never appeared.
	Transport []string `json:"transport,omitempty"`
	// Per-group bandwidth results (multi-group: one row per group).
	GroupBandwidth []GroupBandwidthRow `json:"groupBandwidth,omitempty"`
	// Diagnose results from adaptive fault isolation.
	Diagnose *DiagnoseReport `json:"diagnose,omitempty"`
	// Iterations shows per-iteration timing and outcome.
	Iterations []IterationReport `json:"iterations,omitempty"`
	// Hint is a suggested next step for a failure the run could not narrow on
	// its own. Empty when there is nothing useful to suggest.
	Hint string `json:"hint,omitempty"`
}

// IterationReport holds per-iteration timing and outcome.
type IterationReport struct {
	Number   int    `json:"number"`
	Status   string `json:"status"`   // Succeeded, Failed, Running
	Duration string `json:"duration"` // e.g., "5m 30s"
}

// DiagnoseReport holds results from the adaptive fault isolation algorithm.
type DiagnoseReport struct {
	Stage                string                                         `json:"stage"`
	Rounds               int                                            `json:"rounds"`
	HealthyCount         int                                            `json:"healthyCount"`
	SuspectCount         int                                            `json:"suspectCount"`
	ConfirmedFaulty      []string                                       `json:"confirmedFaulty,omitempty"`
	InfrastructureFaults []nvcrev1alpha1.InfrastructureFault            `json:"infrastructureFaults,omitempty"`
	ScreeningResults     map[string]nvcrev1alpha1.DomainScreeningResult `json:"-"` // not serialized, used for rendering
	MaxBW                string                                         `json:"maxBW,omitempty"`
	MaxBWDomain          string                                         `json:"maxBWDomain,omitempty"`
	MaxBWNodeList        []string                                       `json:"maxBWNodes,omitempty"`
	MinBW                string                                         `json:"minBW,omitempty"`
	MinBWDomain          string                                         `json:"minBWDomain,omitempty"`
	MinBWNodeList        []string                                       `json:"minBWNodes,omitempty"`
	Tests                []DiagnoseTestRow                              `json:"tests,omitempty"`
}

// DiagnoseTestRow holds one test result from the diagnose algorithm.
type DiagnoseTestRow struct {
	Stage  string   `json:"stage"`            // screening, bisection, confirmation
	Name   string   `json:"name"`             // job name
	Nodes  []string `json:"nodes"`            // nodes in the group
	Domain string   `json:"domain,omitempty"` // clique/domain for screening tests
	BusBW  string   `json:"busBW"`            // peak bus bandwidth
	Passed bool     `json:"passed"`           // job succeeded
	// Provisional is true when BusBW comes from a measurement that is not
	// final (see controller.BandwidthFinal); ProvisionalReason is its
	// Complete condition reason, for example LogsUnavailable, or NotComplete
	// while the measurement is still running.
	//
	// The same contract holds on BandwidthRow and GroupBandwidthRow in the
	// --results-file JSON: "provisional" is true when any measurement the
	// row was built from is not final, so the row must not be read as a
	// result threshold evaluation used. "provisionalReason" is set only when
	// it describes the measurement that supplied the displayed BusBW; it is
	// empty when that value is final but another measurement in the row's
	// set is not. Both keys are omitted when every measurement is final.
	Provisional       bool   `json:"provisional,omitempty"`
	ProvisionalReason string `json:"provisionalReason,omitempty"`
}

// DomainReport holds averaged training metrics for a topology domain.
type DomainReport struct {
	Name      string `json:"name"` // e.g., "clique-0" or "" for no-topology case
	NodeCount int    `json:"nodeCount"`
	Goodput   string `json:"goodput"`  // runtime goodput ratio
	TFLOPs    string `json:"tflops"`   // avg TFLOPs per GPU
	StepTime  string `json:"stepTime"` // avg step time
}

// BandwidthRow holds bandwidth results for a single message size.
type BandwidthRow struct {
	Size    string `json:"size"` // human-readable size
	AlgBW   string `json:"algBW"`
	BusBW   string `json:"busBW"`
	Samples int    `json:"samples"`
	// Provisional is true when any measurement reaching the row's size is
	// not final; ProvisionalReason describes the measurement that supplied
	// BusBW. See DiagnoseTestRow for the full contract.
	Provisional       bool   `json:"provisional,omitempty"`
	ProvisionalReason string `json:"provisionalReason,omitempty"`
}

// CliqueReport holds per-clique validation status.
type CliqueReport struct {
	Name      string `json:"name"`
	Total     int    `json:"total"`     // total nodes in this clique
	Validated int    `json:"validated"` // nodes that passed
	Passed    bool   `json:"passed"`
}

// FailedGroupReport holds details about a failed orchestration group.
type FailedGroupReport struct {
	Name       string            `json:"name"`
	NodeCount  int               `json:"nodeCount"`
	Nodes      []string          `json:"nodes,omitempty"`
	Reason     string            `json:"reason"` // e.g., "BackoffLimitExceeded (72 pods failed)"
	FailureLog *FailureLogReport `json:"failureLog,omitempty"`
}

// FailureLogReport holds the diagnostic log captured from a failed workload pod.
type FailureLogReport struct {
	PodName  string `json:"podName"`
	NodeName string `json:"nodeName"`
	ExitCode int32  `json:"exitCode,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Tail     string `json:"tail,omitempty"`
}

// GroupBandwidthRow holds bandwidth for a single group in multi-group Workflows.
type GroupBandwidthRow struct {
	// Group is the orchestration group name (GroupStatus.Name), the key rows
	// are deduplicated on. GroupName is only a display label, and two groups
	// in one clique can share it.
	Group     string   `json:"group,omitempty"`
	GroupName string   `json:"groupName"`           // e.g., "group-0" or "clique-0 (18 nodes)"
	Nodes     []string `json:"nodes"`               // node names in the group
	BusBW     string   `json:"busBW"`               // peak BusBW at largest message size
	Transport []string `json:"transport,omitempty"` // NCCL network names for this group
	BelowMin  bool     `json:"belowMin"`            // true if BusBW is below the busBandwidthGBps minimum
	Failed    bool     `json:"failed"`              // true if the group's Job failed
	// Provisional and ProvisionalReason describe the group's one
	// measurement, including one that recorded a transport but no
	// bandwidth rows. See DiagnoseTestRow for the full contract.
	Provisional       bool   `json:"provisional,omitempty"`
	ProvisionalReason string `json:"provisionalReason,omitempty"`
}

// ---------------------------------------------------------------------------
// Report builder — fetches data from the cluster
// ---------------------------------------------------------------------------

// FailedNodesFromRef resolves a nodeResultsRef to its failed-nodes list by fetching
// the referenced ConfigMap and decoding the failed-nodes entry. It is
// best-effort: a read or decode error returns nil, the same as a nil ref. Use
// ReadFailedNodesFromRef when an unreadable ConfigMap must not pass for "no
// failed nodes".
func FailedNodesFromRef(
	ctx context.Context, c client.Client, namespace string, ref *corev1.TypedLocalObjectReference,
) []nvcrev1alpha1.FailedNode {
	nodes, _ := ReadFailedNodesFromRef(ctx, c, namespace, ref)
	return nodes
}

// ReadFailedNodesFromRef is FailedNodesFromRef with the error returned: nil
// nodes and a nil error mean the ref is unset. A failed Get or decode is an
// error, and so is a ConfigMap whose failed-nodes entry is missing or holds no
// named node: the controller sets the ref only after writing at least one, so
// such a record is lost data, not "no failed nodes".
func ReadFailedNodesFromRef(
	ctx context.Context, c client.Client, namespace string, ref *corev1.TypedLocalObjectReference,
) ([]nvcrev1alpha1.FailedNode, error) {
	if ref == nil || ref.Name == "" {
		return nil, nil
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: namespace}, cm); err != nil {
		return nil, fmt.Errorf("reading failed nodes from ConfigMap %s/%s: %w", namespace, ref.Name, err)
	}
	nodes, err := noderesults.DecodeFailedNodesFromConfigMap(cm)
	if err != nil {
		return nil, fmt.Errorf("reading failed nodes from ConfigMap %s/%s: %w", namespace, ref.Name, err)
	}
	if !slices.ContainsFunc(nodes, func(n nvcrev1alpha1.FailedNode) bool { return n.Name != "" }) {
		return nil, fmt.Errorf("reading failed nodes from ConfigMap %s/%s: no failed nodes in its %s entry",
			namespace, ref.Name, noderesults.FailedNodesConfigMapKey)
	}
	return nodes, nil
}

// CertFailedNodeDetails returns every distinct (node, reason, message) failure
// across all categories, resolved from each category's nodeResultsRef
// ConfigMap and sorted by node, reason, then message. It is the single walk
// behind both CertFailedNodes and the MCP list_failed_nodes tool, so the two
// cannot disagree on which nodes failed.
func CertFailedNodeDetails(ctx context.Context, c client.Client, cert *nvcrev1alpha1.Certification) []nvcrev1alpha1.FailedNode {
	seen := make(map[string]struct{})
	details := []nvcrev1alpha1.FailedNode{}
	for _, cat := range cert.Status.CategoryStatuses {
		for _, n := range FailedNodesFromRef(ctx, c, cert.Namespace, cat.FailedNodesRef) {
			key := n.Name + "|" + string(n.Reason) + "|" + n.Message
			if n.Name == "" {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			details = append(details, n)
		}
	}
	sort.Slice(details, func(i, j int) bool {
		a, b := details[i], details[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Reason != b.Reason {
			return a.Reason < b.Reason
		}
		return a.Message < b.Message
	})
	return details
}

// CertFailedNodes returns the deduped union of failed node names across all
// categories: the unique names from CertFailedNodeDetails.
func CertFailedNodes(ctx context.Context, c client.Client, cert *nvcrev1alpha1.Certification) []string {
	return failedNodeNameUnion(CertFailedNodeDetails(ctx, c, cert))
}

// failedNodeReasons maps each failed node to the distinct reasons recorded for
// it, joined with ", ". A node that failed different ways across categories has
// several entries, and naming only the first would describe one failure as the
// whole story. Reasons are joined rather than messages: a message can run to
// several hundred characters and the summary line is width-bounded, so the full
// text stays in failedNodeDetails and in the failed group's card.
func failedNodeReasons(details []nvcrev1alpha1.FailedNode) map[string]string {
	if len(details) == 0 {
		return nil
	}
	seen := make(map[string]map[string]struct{}, len(details))
	order := make(map[string][]string, len(details))
	for _, fn := range details {
		if fn.Name == "" || fn.Reason == "" {
			continue
		}
		reason := string(fn.Reason)
		if seen[fn.Name] == nil {
			seen[fn.Name] = make(map[string]struct{}, 2)
		}
		if _, dup := seen[fn.Name][reason]; dup {
			continue
		}
		seen[fn.Name][reason] = struct{}{}
		order[fn.Name] = append(order[fn.Name], reason)
	}
	out := make(map[string]string, len(order))
	for name, reasons := range order {
		out[name] = strings.Join(reasons, ", ")
	}
	return out
}

// failedNodeNameUnion reduces sorted FailedNode entries to their unique names.
// Callers that already hold the details use this instead of CertFailedNodes so
// the failed-nodes ConfigMaps are read once per report rather than twice.
func failedNodeNameUnion(details []nvcrev1alpha1.FailedNode) []string {
	// Non-nil so an empty result serializes as [] rather than null: null reads
	// as "unknown" to a consumer, where the truth is "no nodes failed".
	union := []string{}
	for _, n := range details {
		if len(union) == 0 || union[len(union)-1] != n.Name {
			union = append(union, n.Name)
		}
	}
	return union
}

// CategoryEnvNames returns the names of the environment variables the category
// at index i resolved, in the order ResolveOptions produces them: the global
// spec.env entries first, then any name the category added on top. Names only;
// the values stay out of the report because they can carry a path or a
// hostname and a report is a document people forward.
//
// The merge is read from the spec rather than from the Workflow, for the same
// reason CategoryMNNVL reads it there: the report has to describe the run even
// when the Workflow is gone.
func CategoryEnvNames(cert *nvcrev1alpha1.Certification, i int) []string {
	if i >= len(cert.Spec.Categories) {
		return nil
	}
	var override *nvcrev1alpha1.CategoryOptions
	if opts := cert.Spec.Categories[i].Options; opts != nil {
		override = opts
	}
	resolved := controller.ResolveOptions(&cert.Spec.CategoryOptions, override)
	if len(resolved.Env) == 0 {
		return nil
	}
	names := make([]string, 0, len(resolved.Env))
	for _, e := range resolved.Env {
		names = append(names, e.Name)
	}
	return names
}

// CategoryMNNVL returns the MNNVL label for the category at index i of the
// Certification's status: "Enabled", "Disabled", or "" when unknown.
// Per-category spec options take precedence over the global spec value.
func CategoryMNNVL(cert *nvcrev1alpha1.Certification, i int) string {
	if i >= len(cert.Spec.Categories) {
		return ""
	}
	var mnnvl *bool
	if specOpts := cert.Spec.Categories[i].Options; specOpts != nil && specOpts.EnableMNNVL != nil {
		mnnvl = specOpts.EnableMNNVL
	} else if cert.Spec.EnableMNNVL != nil {
		mnnvl = cert.Spec.EnableMNNVL
	}
	if mnnvl == nil {
		return ""
	}
	if *mnnvl {
		return "Enabled"
	}
	return "Disabled"
}

// Build fetches Workflow and measurement data for a Certification (completed or running).
func Build(ctx context.Context, c client.Client, cert *nvcrev1alpha1.Certification) *CertReport {
	result := resultRunning
	if controller.CondIsTrue(cert.Status.Conditions, nvcrev1alpha1.CertificationFailed) {
		result = resultFailed
	} else if controller.CondIsTrue(cert.Status.Conditions, nvcrev1alpha1.CertificationSucceeded) {
		result = resultPassed
	}
	failedNodeDetails := CertFailedNodeDetails(ctx, c, cert)
	// Categories starts as [] rather than null, so a Certification with no
	// category status yet reads the same here as in the MCP status tool.
	report := &CertReport{
		Name:              cert.Name,
		Categories:        []CategoryReport{},
		FailedNodes:       failedNodeNameUnion(failedNodeDetails),
		FailedNodeDetails: failedNodeDetails,
		Result:            result,
	}
	if result == resultFailed {
		if cond := meta.FindStatusCondition(cert.Status.Conditions, nvcrev1alpha1.CertificationFailed); cond != nil {
			report.FailureReason = cond.Message
		}
	}

	// Fetch metrics per category from Workflows.
	for i, cs := range cert.Status.CategoryStatuses {
		status := cs.Status
		if status == statusInProgress {
			status = statusRunning
		}
		cat := CategoryReport{
			Domain:  cs.Domain,
			Variant: cs.Variant,
			Status:  status,
		}

		// Populate MNNVL: check per-category options first, fall back to global.
		cat.MNNVL = CategoryMNNVL(cert, i)

		// And the names of any variables the category resolved, so a passing
		// result says what it was configured with (ADR-097).
		cat.Env = CategoryEnvNames(cert, i)

		if cs.WorkflowRef != nil {
			wf := &nvcrev1alpha1.Workflow{}
			ns := cs.WorkflowRef.Namespace
			if ns == "" {
				ns = cert.Namespace
			}
			if err := c.Get(ctx, client.ObjectKey{Name: cs.WorkflowRef.Name, Namespace: ns}, wf); err == nil {
				PopulateCategoryFromWorkflow(ctx, c, &cat, wf)
				if cat.Status == statusFailed {
					cat.FailureReason = failureReasonFromConditions(wf.Status.Conditions)
				}
				if cat.Status == statusRunning {
					cat.StatusDetail = runningStatusDetail(wf.Status.Conditions)
				}
			}
		}

		report.Categories = append(report.Categories, cat)
	}

	// Set platform/GPU/nodes from the first Workflow's orchestration status.
	for _, cs := range cert.Status.CategoryStatuses {
		if cs.WorkflowRef == nil {
			continue
		}
		wf := &nvcrev1alpha1.Workflow{}
		ns := cs.WorkflowRef.Namespace
		if ns == "" {
			ns = cert.Namespace
		}
		if err := c.Get(ctx, client.ObjectKey{Name: cs.WorkflowRef.Name, Namespace: ns}, wf); err != nil {
			continue
		}
		if wf.Status.Orchestration != nil {
			report.Platform = wf.Status.Orchestration.DetectedPlatform
			report.GPU = wf.Status.Orchestration.DetectedGPUArchitecture
			report.TotalNodes = wf.Status.Orchestration.TotalNodes
			report.ExcludedNodes = wf.Status.Orchestration.ExcludedNodes
			report.ExclusionReason = wf.Status.Orchestration.ExclusionReason
			break
		}
	}

	// A run that certified fewer nodes than it targeted did not do what was
	// asked. It is not a failure either: the skipped nodes were never tested, so
	// nothing is known about them, and calling that FAILED would assert a fault
	// nobody observed. The usual causes are a mixed fleet or a leftover cordon,
	// both configuration rather than hardware. So it warns — and keeps exit 0,
	// because a warning that fails the build is not a warning.
	if report.Result == resultPassed && len(report.ExcludedNodes) > 0 {
		report.Result = resultIncomplete
	}

	return report
}

// batchJobFailureReason extracts the batch/v1 Job name from the NVCRE
// Job's failure message and returns its failure reason.
func batchJobFailureReason(ctx context.Context, c client.Client, jobMsg, namespace string) string {
	// Parse "first failed job: <name>" from the message.
	const prefix = "first failed job: "
	_, after, ok := strings.Cut(jobMsg, prefix)
	if !ok {
		return ""
	}
	batchJobName := after
	// Trim trailing parenthesis or garbage.
	if i := strings.IndexByte(batchJobName, ')'); i >= 0 {
		batchJobName = batchJobName[:i]
	}
	batchJobName = strings.TrimSpace(batchJobName)
	if batchJobName == "" {
		return ""
	}

	batchJob := &batchv1.Job{}
	if err := c.Get(ctx, client.ObjectKey{Name: batchJobName, Namespace: namespace}, batchJob); err != nil {
		return ""
	}
	for _, cond := range batchJob.Status.Conditions {
		if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue {
			if batchJob.Status.Failed > 0 {
				return fmt.Sprintf("%s — %d of %d pods failed",
					cond.Reason, batchJob.Status.Failed, batchJob.Status.Failed+batchJob.Status.Succeeded)
			}
			return cond.Reason
		}
	}
	return ""
}

func failureReasonFromConditions(conditions []metav1.Condition) string {
	for _, cond := range conditions {
		if cond.Type == nvcrev1alpha1.WorkflowFailed && cond.Status == metav1.ConditionTrue {
			return cond.Message
		}
	}
	return ""
}

// blockedReasons are the Workflow InProgress reasons that mean a Running
// category is not progressing: scheduling blocked (ADR-083), or waiting for
// the controller's write access in the namespace (ADR-092).
var blockedReasons = map[string]bool{
	controller.ReasonJobSchedulingBlocked:        true,
	controller.ReasonNamespacePermissionsMissing: true,
	controller.ReasonNamespaceAccessCheckFailed:  true,
}

// runningStatusDetail returns the Workflow InProgress message when its reason
// says the category is blocked, so a stalled Running category says why.
// Returns "" otherwise.
func runningStatusDetail(conditions []metav1.Condition) string {
	for _, cond := range conditions {
		if cond.Type == nvcrev1alpha1.WorkflowInProgress && cond.Status == metav1.ConditionTrue &&
			blockedReasons[cond.Reason] {
			return cond.Message
		}
	}
	return ""
}

// buildIterationReports creates per-iteration timing from iteration history
// and the current iteration. Returns reports, the total runtime string, and
// the total runtime in seconds.
func buildIterationReports(orch *nvcrev1alpha1.OrchestrationStatus) ([]IterationReport, string, int64) {
	if orch == nil {
		return nil, "", 0
	}

	now := time.Now().Unix()
	var totalSecs int64
	var reports []IterationReport

	// Process completed iterations from history.
	for _, iter := range orch.IterationHistory {
		status, secs := iterGroupDuration(iter.Groups, now)
		totalSecs += secs
		reports = append(reports, IterationReport{
			Number:   iter.Iteration,
			Status:   status,
			Duration: fmtSecs(secs),
		})
	}

	// Add current iteration from Groups.
	if orch.CurrentIteration > 0 && len(orch.Groups) > 0 {
		status, secs := currentGroupDuration(orch.Groups, now)
		totalSecs += secs
		reports = append(reports, IterationReport{
			Number:   orch.CurrentIteration,
			Status:   status,
			Duration: fmtSecs(secs),
		})
	}

	runtime := fmtSecs(totalSecs)
	if len(reports) <= 1 {
		return nil, runtime, totalSecs // Single iteration: show runtime but not iteration list
	}
	return reports, runtime, totalSecs
}

// iterGroupDuration computes duration and status from completed iteration groups.
func iterGroupDuration(groups []nvcrev1alpha1.GroupIterationResult, now int64) (string, int64) {
	status := statusSucceeded
	var earliest, latest int64
	for _, g := range groups {
		if g.Phase == nvcrev1alpha1.GroupFailed {
			status = statusFailed
		}
		if g.StartTime != nil {
			t := g.StartTime.Unix()
			if earliest == 0 || t < earliest {
				earliest = t
			}
		}
		if g.CompletionTime != nil {
			t := g.CompletionTime.Unix()
			if t > latest {
				latest = t
			}
		}
	}
	if earliest == 0 {
		return status, 0
	}
	if latest == 0 {
		latest = now // still running
	}
	return status, latest - earliest
}

// currentGroupDuration computes duration and status from the current iteration's groups.
func currentGroupDuration(groups []nvcrev1alpha1.GroupStatus, now int64) (string, int64) {
	status := statusSucceeded
	allTerminal := true
	var earliest, latest int64
	for _, g := range groups {
		if g.Phase == nvcrev1alpha1.GroupFailed {
			status = statusFailed
		}
		if g.Phase != nvcrev1alpha1.GroupSucceeded && g.Phase != nvcrev1alpha1.GroupFailed {
			allTerminal = false
		}
		if g.StartTime != nil {
			t := g.StartTime.Unix()
			if earliest == 0 || t < earliest {
				earliest = t
			}
		}
		if g.CompletionTime != nil {
			t := g.CompletionTime.Unix()
			if t > latest {
				latest = t
			}
		}
	}
	if !allTerminal {
		status = statusRunning
	}
	if earliest == 0 {
		return status, 0
	}
	if latest == 0 {
		latest = now // still running
	}
	return status, latest - earliest
}

// fmtSecs formats seconds as human-readable duration.
func fmtSecs(secs int64) string {
	if secs <= 0 {
		return ""
	}
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm %ds", secs/60, secs%60)
	}
	return fmt.Sprintf("%dh %dm", secs/3600, (secs%3600)/60)
}

// jobFailureReason returns the failure cause recorded on a NVCRE Job's
// conditions, scanned in priority order: Failed (execution failure, enriched
// with the batch/v1 Job's reason when resolvable) → HardwareFailed →
// ValidationFailed. A threshold violation leaves the Job with Succeeded=True
// and ValidationFailed=True — no Failed condition — so scanning only Failed
// would drop the threshold detail from the report (#176). The order also
// protects existing output: an execution failure with a stale ValidationFailed
// from a prior attempt still reports the execution cause.
func jobFailureReason(ctx context.Context, c client.Client, job *nvcrev1alpha1.Job, namespace string) string {
	for _, condType := range []string{
		nvcrev1alpha1.JobFailed,
		nvcrev1alpha1.JobHardwareFailed,
		nvcrev1alpha1.JobValidationFailed,
	} {
		for _, cond := range job.Status.Conditions {
			if cond.Type != condType || cond.Status != metav1.ConditionTrue {
				continue
			}
			if condType == nvcrev1alpha1.JobFailed {
				if reason := batchJobFailureReason(ctx, c, cond.Message, namespace); reason != "" {
					return reason
				}
			}
			return cond.Message
		}
	}
	return ""
}

// failedNodeReason resolves a failed group's cause from the failed-nodes
// ConfigMap entries when the group's Job CR is unreachable (deleted by a
// group retry, or the group lives only in iteration history). It returns the
// message of the first entry whose name is in the group's node list,
// preferring ThresholdViolation entries; the merged list is sorted by name
// then reason, so selection is deterministic.
func failedNodeReason(failedNodes []nvcrev1alpha1.FailedNode, groupNodes []string) string {
	if len(failedNodes) == 0 || len(groupNodes) == 0 {
		return ""
	}
	inGroup := make(map[string]struct{}, len(groupNodes))
	for _, n := range groupNodes {
		inGroup[n] = struct{}{}
	}
	fallback := ""
	for _, fn := range failedNodes {
		if fn.Message == "" {
			continue
		}
		if _, ok := inGroup[fn.Name]; !ok {
			continue
		}
		if fn.Reason == nvcrev1alpha1.NodeFailureThresholdViolation {
			return fn.Message
		}
		if fallback == "" {
			fallback = fn.Message
		}
	}
	return fallback
}

// buildFailedGroups collects failed orchestration groups with their root
// cause. The reason comes from the group's Job conditions when the Job still
// exists (see jobFailureReason), falling back to the failed-nodes ConfigMap
// entries (see failedNodeReason) when it does not.
func buildFailedGroups(
	ctx context.Context, c client.Client, wf *nvcrev1alpha1.Workflow,
	failedNodes []nvcrev1alpha1.FailedNode,
) []FailedGroupReport {
	orch := wf.Status.Orchestration
	if orch == nil || c == nil {
		return nil
	}
	var result []FailedGroupReport
	for _, g := range orch.Groups {
		if g.Phase != nvcrev1alpha1.GroupFailed || g.JobRef == nil {
			continue
		}
		fg := FailedGroupReport{
			Name:      g.Name,
			NodeCount: len(g.Nodes),
			Nodes:     g.Nodes,
		}
		nvcreJob := &nvcrev1alpha1.Job{}
		if err := c.Get(ctx, client.ObjectKey{Name: g.JobRef.Name, Namespace: wf.Namespace}, nvcreJob); err == nil {
			fg.Reason = jobFailureReason(ctx, c, nvcreJob, wf.Namespace)
			if fl := nvcreJob.Status.FailureLog; fl != nil {
				fg.FailureLog = &FailureLogReport{
					PodName:  fl.PodName,
					NodeName: fl.NodeName,
					ExitCode: fl.ExitCode,
					Reason:   fl.Reason,
					Tail:     fl.Tail,
				}
			}
		}
		if fg.Reason == "" {
			fg.Reason = failedNodeReason(failedNodes, g.Nodes)
		}
		result = append(result, fg)
	}
	return result
}

// populateCategoryScope records how much of the target a category ran against.
// Only Unpinned carries it: under Pinned the counts reconcile on their own, so
// the scope line is omitted and these fields stay zero.
func populateCategoryScope(cat *CategoryReport, orch *nvcrev1alpha1.OrchestrationStatus) {
	if !nvcrev1alpha1.IsUnpinned(orch.Placement) {
		return
	}
	cat.Placement = orch.Placement
	cat.TargetNodes = orch.TotalNodes
	for i := range orch.Groups {
		cat.ExercisedNodes += len(orch.Groups[i].Nodes)
	}
}

// PopulateCategoryFromWorkflow fills in category metrics from a Workflow and its children.
func PopulateCategoryFromWorkflow(
	ctx context.Context, c client.Client, cat *CategoryReport, wf *nvcrev1alpha1.Workflow,
) {
	orch := wf.Status.Orchestration
	if orch != nil {
		cat.NodesPerJob = orch.NodesPerJob
		cat.Jobs = orch.TotalGroups
		populateCategoryScope(cat, orch)
	}
	cat.TestScale = detectTestScale(wf)
	populateDegradedComponents(cat, wf)

	failedNodes := FailedNodesFromRef(ctx, c, wf.Namespace, wf.Status.FailedNodesRef)
	if wf.Spec.Orchestration.Topology != nil {
		cat.Cliques = buildCliqueReport(wf, failedNodes)
	}
	cat.FailedGroups = buildFailedGroups(ctx, c, wf, failedNodes)
	cat.Iterations, cat.Runtime, cat.RuntimeSeconds = buildIterationReports(orch)
	if orch != nil && orch.Diagnose != nil {
		diag := orch.Diagnose
		stage := diag.Stage
		// If the workflow is terminal, show "complete" regardless of the stored stage
		// (older controller versions may not have set it on failure paths).
		if controller.CondIsTrue(wf.Status.Conditions, nvcrev1alpha1.WorkflowSucceeded) ||
			controller.CondIsTrue(wf.Status.Conditions, nvcrev1alpha1.WorkflowFailed) {
			stage = nvcrev1alpha1.DiagnoseStageComplete
		}
		cat.Diagnose = &DiagnoseReport{
			Stage:        stage,
			Rounds:       diag.Round,
			HealthyCount: len(diag.HealthyNodes),
			SuspectCount: len(diag.SuspectNodes),
		}
		if len(failedNodes) > 0 {
			cat.Diagnose.ConfirmedFaulty = noderesults.FailedNodeNames(failedNodes)
		}
		cat.Diagnose.InfrastructureFaults = diag.InfrastructureFaults
		cat.Diagnose.ScreeningResults = diag.ScreeningResults
	}

	// Collect Job names owned by this Workflow to filter measurements.
	workflowJobs := collectWorkflowJobs(ctx, c, wf, orch)

	// Find GoodputMeasurements owned by this Workflow's Jobs.
	var goodputList nvcrev1alpha1.GoodputMeasurementList
	if err := c.List(ctx, &goodputList, client.InNamespace(wf.Namespace)); err == nil {
		var filtered []nvcrev1alpha1.GoodputMeasurement
		for _, gm := range goodputList.Items {
			if workflowJobs[gm.Spec.JobRef.Name] {
				filtered = append(filtered, gm)
			}
		}
		if len(filtered) > 0 {
			cat.Domains = buildDomainReports(orch, filtered)
		}
	}

	// Find BandwidthMeasurements owned by this Workflow's Jobs.
	var bwList nvcrev1alpha1.BandwidthMeasurementList
	if err := c.List(ctx, &bwList, client.InNamespace(wf.Namespace)); err == nil {
		// Collect filtered BandwidthMeasurements.
		var filtered []nvcrev1alpha1.BandwidthMeasurement
		for _, bm := range bwList.Items {
			if workflowJobs[bm.Spec.JobRef.Name] {
				filtered = append(filtered, bm)
			}
		}

		// Diagnose mode: show per-job results across all stages.
		if cat.Diagnose != nil {
			if len(filtered) > 0 {
				cat.Diagnose.Tests = buildDiagnoseTests(ctx, c, wf, filtered)
				computeDiagnoseMinMax(cat.Diagnose)
			}
		} else if orch != nil && orch.TotalGroups > 1 &&
			(wf.Spec.JobTemplate.Spec.BandwidthMeasurement != nil || len(filtered) > 0) {
			// Multi-group: show per-group peak bandwidth. Chosen from the
			// orchestration state, not the measurement count, so a failed
			// group still gets its row when few or no measurements exist.
			// Only for workflows that measure bandwidth, so a category such
			// as training never shows an empty group bandwidth section.
			var bwThreshold string
			if v := wf.Spec.Validation; v != nil && v.Performance != nil &&
				v.Performance.Thresholds != nil {
				bwThreshold = v.Performance.Thresholds.Thresholds["busBandwidthGBps"]
			}
			cat.GroupBandwidth = buildGroupBandwidthRows(orch, filtered, bwThreshold)
		}

		cat.Transport = unionTransports(filtered)

		// Show aggregate bandwidth for non-diagnose modes.
		// Diagnose shows per-stage bandwidth in the diagnosis section.
		if cat.Diagnose == nil {
			if row := aggregateBandwidthRow(filtered); row != nil {
				cat.Bandwidth = append(cat.Bandwidth, *row)
			}
		}
	}

	// Set last: the hint reads the bandwidth rows populated above.
	cat.Hint = diagnoseHint(cat, wf.Spec.JobTemplate.Spec.BandwidthMeasurement != nil)
}

// diagnoseHintText points a reader at the mechanism that can narrow a
// multi-node collective failure to a node or a link.
const diagnoseHintText = "No bandwidth was recorded on a multi-node group. " +
	"Re-running this category with testScale: diagnose bisects the group to " +
	"separate a node-local fault from one on the path between nodes."

// diagnoseHint returns the next-step hint for a category where a multi-node
// group failed without moving bytes, and "" otherwise. measuresBandwidth
// reports whether the Workflow asked for a BandwidthMeasurement at all.
//
// The conditions together are that signature: the category measures bandwidth,
// it failed, and some failed group of two or more nodes recorded no bandwidth.
// The measuresBandwidth gate is load-bearing rather than defensive. Training
// categories never measure bandwidth, so for them "no bandwidth rows" is the
// normal state and not a signal; without the gate a goodput threshold violation
// on a two-node training run would be told to bisect a fabric it never
// exercised. A single-node group has nothing to bisect, and a group that
// reported bandwidth did communicate, so neither gets the hint. Categories
// already running diagnose are skipped: they are doing this.
//
// The per-group check matters on a fleet. buildGroupBandwidthRows emits a row
// for every FAILED group even when nothing was measured, so a category with
// more than one group always has a non-empty GroupBandwidth and a
// category-wide emptiness test would never fire. Judging each failed group
// against its own row means one bad pair among several healthy groups still
// gets the hint, which is the common case.
//
// The hint says what bisection can distinguish and asserts nothing about the
// fault. Naming a cause from a failed run's logs is what ADR-099 declined to do.
func diagnoseHint(cat *CategoryReport, measuresBandwidth bool) string {
	if !measuresBandwidth || cat.Status != statusFailed || cat.Diagnose != nil {
		return ""
	}
	// The aggregate row is built from every group's measurements, so on a
	// multi-group category a healthy group's bandwidth would otherwise
	// suppress the hint for a failed sibling: the one-bad-pair case this
	// exists for. Consult it only when there are no per-group rows to judge,
	// where it is the single thing that says whether bytes moved at all.
	if len(cat.GroupBandwidth) == 0 && len(cat.Bandwidth) > 0 {
		return ""
	}
	// A row counts as measured only when it carries a BusBW: groupBandwidthRow
	// emits a bare row for a failed group with no measurement.
	measured := make(map[string]bool, len(cat.GroupBandwidth))
	for _, row := range cat.GroupBandwidth {
		if row.BusBW != "" {
			measured[row.Group] = true
		}
	}
	for _, fg := range cat.FailedGroups {
		if fg.NodeCount >= 2 && !measured[fg.Name] {
			return diagnoseHintText
		}
	}
	return ""
}

// aggregateBandwidthRow returns the category's Bandwidth row: the peak result
// at the largest message size measured and, when several measurements reach
// that size, the lowest BusBW among them. Taking the minimum means one healthy
// group cannot stand in for a slow one at the same size. A measurement that
// stopped at a smaller size contributes nothing to the row; that is a
// deliberate choice (the row reports one size), pinned by the
// aggregate-bandwidth-row/unequal-size-largest-wins fixture. The clique line
// differs: it compares BusBW across groups with no size term.
//
// The row is provisional when any measurement with results is not final, so
// the flag does not depend on which measurement won. The reason is kept only
// when it describes the winner. Nil when no measurement has results.
func aggregateBandwidthRow(measurements []nvcrev1alpha1.BandwidthMeasurement) *BandwidthRow {
	var peak *nvcrev1alpha1.BandwidthResult
	var from *nvcrev1alpha1.BandwidthMeasurement
	for i := range measurements {
		r := peakBandwidthResult(measurements[i].Status.Results)
		if r == nil {
			continue
		}
		if peak == nil || r.SizeBytes > peak.SizeBytes ||
			(r.SizeBytes == peak.SizeBytes && parseFloat(r.BusBW) < parseFloat(peak.BusBW)) {
			peak, from = r, &measurements[i]
		}
	}
	if peak == nil {
		return nil
	}
	row := &BandwidthRow{
		Size:    humanSize(peak.SizeBytes),
		AlgBW:   peak.AlgBW + " GB/s",
		BusBW:   peak.BusBW + " GB/s",
		Samples: peak.Samples,
	}
	row.Provisional, row.ProvisionalReason = bandwidthProvisional(from)
	for i := range measurements {
		if row.Provisional {
			break
		}
		if len(measurements[i].Status.Results) == 0 {
			continue
		}
		// Another measurement is not final; the winner's value is, so
		// mark the row without a reason that would misdescribe it.
		row.Provisional, _ = bandwidthProvisional(&measurements[i])
	}
	return row
}

// bandwidthProvisional reports whether a measurement is not final, and the
// reason to show. It defers to controller.BandwidthFinal, so the report marks
// exactly what threshold evaluation ignores. A measurement with a transport
// but no bandwidth rows (NoDataCollected, or LogsUnavailable after a failed
// read) is not final either, so it is marked rather than shown as passing.
// Callers that only show measured values check for results themselves.
func bandwidthProvisional(bm *nvcrev1alpha1.BandwidthMeasurement) (bool, string) {
	if controller.BandwidthFinal(bm) {
		return false, ""
	}
	cond := meta.FindStatusCondition(bm.Status.Conditions, nvcrev1alpha1.BandwidthMeasurementComplete)
	if cond == nil || cond.Reason == "" {
		return true, "NotComplete"
	}
	return true, cond.Reason
}

// provisionalSuffix renders the marker appended to a provisional value.
func provisionalSuffix(provisional bool, reason string) string {
	if !provisional {
		return ""
	}
	if reason == "" {
		return " (provisional)"
	}
	return " (provisional: " + reason + ")"
}

// unionTransports returns the sorted distinct set of NCCL network names
// recorded across measurements. Empty when none recorded.
func unionTransports(measurements []nvcrev1alpha1.BandwidthMeasurement) []string {
	sets := make([][]string, 0, len(measurements))
	for _, bm := range measurements {
		sets = append(sets, bm.Status.Transport)
	}
	return unionSortedStrings(sets...)
}

// unionSortedStrings returns the sorted distinct union of string sets.
func unionSortedStrings(sets ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, set := range sets {
		for _, t := range set {
			if t == "" {
				continue
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			out = append(out, t)
		}
	}
	slices.Sort(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

// buildGroupBandwidthRows returns one peak bandwidth row per group for
// multi-group Workflows, in group order. Rows are keyed by GroupStatus.Name,
// never by the display label: groups in the same clique with the same node
// count share a label, and a failed group must appear exactly once whether or
// not it has a measurement.
func buildGroupBandwidthRows(
	orch *nvcrev1alpha1.OrchestrationStatus,
	measurements []nvcrev1alpha1.BandwidthMeasurement,
	busBWThreshold string,
) []GroupBandwidthRow {
	// Map job name → measurement. The first measurement for a Job wins.
	byJob := make(map[string]*nvcrev1alpha1.BandwidthMeasurement, len(measurements))
	for i := range measurements {
		if _, ok := byJob[measurements[i].Spec.JobRef.Name]; !ok {
			byJob[measurements[i].Spec.JobRef.Name] = &measurements[i]
		}
	}

	var rows []GroupBandwidthRow
	seen := make(map[string]bool, len(orch.Groups))
	for _, g := range orch.Groups {
		if seen[g.Name] {
			continue
		}
		var bm *nvcrev1alpha1.BandwidthMeasurement
		if g.JobRef != nil {
			bm = byJob[g.JobRef.Name]
		}
		if row, ok := groupBandwidthRow(g, bm, busBWThreshold); ok {
			seen[g.Name] = true
			rows = append(rows, row)
		}
	}
	return rows
}

// groupBandwidthRow builds the row for one group. A measurement with no
// bandwidth rows still gets a row when it recorded a transport, so the group
// and clique output keep it; its BusBW stays empty. A failed group always gets
// a row. Any other group without data is skipped (ok is false).
func groupBandwidthRow(
	g nvcrev1alpha1.GroupStatus, bm *nvcrev1alpha1.BandwidthMeasurement, busBWThreshold string,
) (GroupBandwidthRow, bool) {
	row := GroupBandwidthRow{
		Group:     g.Name,
		GroupName: groupBandwidthLabel(g),
		Nodes:     g.Nodes,
		Failed:    g.Phase == nvcrev1alpha1.GroupFailed,
	}
	var peak *nvcrev1alpha1.BandwidthResult
	if bm != nil {
		// Peak BusBW is taken at the largest message size.
		peak = peakBandwidthResult(bm.Status.Results)
		row.Transport = unionSortedStrings(bm.Status.Transport)
		// A measurement with neither results nor a transport has nothing
		// to show, so there is nothing to mark.
		if peak != nil || len(row.Transport) > 0 {
			row.Provisional, row.ProvisionalReason = bandwidthProvisional(bm)
		}
	}
	if peak == nil && len(row.Transport) == 0 && !row.Failed {
		return row, false
	}
	if peak != nil {
		// Display the largest-size BusBW, but judge LOW on the maximum
		// across message sizes, the value the threshold gate evaluates.
		// A provisional row is never judged; it shows as "?".
		row.BusBW = peak.BusBW + " GB/s"
		if !row.Provisional {
			gated := strconv.FormatFloat(controller.MaxBusBandwidth(bm.Status.Results), 'f', -1, 64)
			row.BelowMin = busBWBelowMin(gated, busBWThreshold)
		}
	}
	return row, true
}

// groupBandwidthLabel is the display label for a group's bandwidth row: the
// domain name when the group has one, else the group name with its nodes.
func groupBandwidthLabel(g nvcrev1alpha1.GroupStatus) string {
	switch {
	case len(g.Domains) > 0:
		return fmt.Sprintf("%s (%d nodes)", g.Domains[0], len(g.Nodes))
	case len(g.Nodes) > 0 && len(g.Nodes) <= 4:
		return fmt.Sprintf("%s (%s)", g.Name, strings.Join(g.Nodes, ", "))
	default:
		return fmt.Sprintf("%s (%d nodes)", g.Name, len(g.Nodes))
	}
}

// busBWBelowMin reports whether a measured BusBW is below the minimum set by
// the busBandwidthGBps threshold, a CEL expression such as "value >= 300".
// The expression is evaluated with threshold.Evaluate, as the controller does,
// so the report and the threshold gate agree. It is below the minimum when the
// expression fails for the measured value but passes for a larger one, so an
// upper bound (e.g. "value <= 500") or a range never marks a row LOW. An empty
// or invalid expression, or an unparsable BusBW, never is.
func busBWBelowMin(busBW, busBWThreshold string) bool {
	if busBWThreshold == "" {
		return false
	}
	measured, err := strconv.ParseFloat(busBW, 64)
	if err != nil {
		return false
	}
	passed, err := threshold.Evaluate(measured, busBWThreshold)
	if err != nil || passed {
		return false
	}
	passedHigher, err := threshold.Evaluate(math.MaxFloat64, busBWThreshold)
	return err == nil && passedHigher
}

// buildDomainReports groups GoodputMeasurements by topology domain.
// If no domains exist, returns a single entry with averages across all measurements.
func buildDomainReports(
	orch *nvcrev1alpha1.OrchestrationStatus, measurements []nvcrev1alpha1.GoodputMeasurement,
) []DomainReport {
	// Map job names to their group's domain info.
	type groupInfo struct {
		domains   []string
		nodeCount int
	}
	jobToDomain := map[string]groupInfo{}
	if orch != nil {
		for _, g := range orch.Groups {
			if g.JobRef != nil {
				jobToDomain[g.JobRef.Name] = groupInfo{
					domains:   g.Domains,
					nodeCount: len(g.Nodes),
				}
			}
		}
	}

	// Aggregate metrics by domain.
	type domainAgg struct {
		nodeCount int
		goodputs  []float64
		tflops    []float64
		stepTime  []float64
	}
	domains := map[string]*domainAgg{}

	for _, gm := range measurements {
		info := jobToDomain[gm.Spec.JobRef.Name]
		// Use all domains as the key so groups spanning multiple cliques
		// show all clique names in the report.
		domainName := strings.Join(info.domains, ", ")

		agg, exists := domains[domainName]
		if !exists {
			agg = &domainAgg{nodeCount: info.nodeCount}
			domains[domainName] = agg
		}

		if v := parseFloat(gm.Status.Result); v > 0 {
			agg.goodputs = append(agg.goodputs, v)
		}
		if v := parseFloat(gm.Status.AvgTFLOPSPerGPU); v > 0 {
			agg.tflops = append(agg.tflops, v)
		}
		if v := parseFloat(gm.Status.AvgStepTimeSec); v > 0 {
			agg.stepTime = append(agg.stepTime, v)
		}
	}

	reports := make([]DomainReport, 0, len(domains))
	for name, agg := range domains {
		dr := DomainReport{
			Name:      name,
			NodeCount: agg.nodeCount,
			Goodput:   fmtAvg(agg.goodputs, fmtPercent),
			TFLOPs:    fmtAvg(agg.tflops, fmtFloat1),
			StepTime:  fmtAvg(agg.stepTime, fmtFloat2),
		}
		reports = append(reports, dr)
	}

	return reports
}

// cliqueAgg accumulates per-clique totals for buildCliqueReport.
type cliqueAgg struct{ total, failed int }

func cliqueOf(cliques map[string]*cliqueAgg, domain string) *cliqueAgg {
	if cliques[domain] == nil {
		cliques[domain] = &cliqueAgg{}
	}
	return cliques[domain]
}

// accumulateDomainNodes attributes each node (and each failure) to its own
// clique. This is issue #471 option 2.
func accumulateDomainNodes(g nvcrev1alpha1.GroupStatus, failedSet, failedDomains map[string]bool, cliques map[string]*cliqueAgg) {
	for d, nodes := range g.DomainNodes {
		a := cliqueOf(cliques, d)
		a.total += len(nodes)
		for _, n := range nodes {
			if failedSet[n] {
				a.failed++
				// Node-derived failures need the pass mark even when the
				// group phase is not Failed. GroupFailed domains are already
				// in failedDomains from the pre-pass.
				failedDomains[d] = true
			}
		}
	}
}

// accumulateDomainNodeCounts is the conservative fallback when DomainNodes
// was not recorded: any failure in the group marks every participating
// clique's contribution unvalidated. Better than guessing Domains[0]; worse
// than DomainNodes. Switch by populating DomainNodes at partition time.
func accumulateDomainNodeCounts(g nvcrev1alpha1.GroupStatus, failedSet, failedDomains map[string]bool, cliques map[string]*cliqueAgg) {
	groupUnvalidated := g.Phase == nvcrev1alpha1.GroupFailed
	if !groupUnvalidated {
		for _, n := range g.Nodes {
			if failedSet[n] {
				groupUnvalidated = true
				break
			}
		}
	}
	for d, count := range g.DomainNodeCounts {
		a := cliqueOf(cliques, d)
		a.total += count
		if groupUnvalidated {
			a.failed += count
		}
	}
	if groupUnvalidated && g.Phase != nvcrev1alpha1.GroupFailed {
		// Only the node-derived case needs this; GroupFailed was handled in
		// the pre-pass. DomainNodeCounts keys are the domains that
		// contributed totals.
		for d := range g.DomainNodeCounts {
			failedDomains[d] = true
		}
	}
}

// buildCliqueReport builds per-clique validation status from orchestration
// groups and failed nodes. For single-domain groups (intra-rack), node counts
// are exact. For multi-domain groups, prefer DomainNodes (per-node lists
// recorded at partition time) so each failed node counts against its own
// clique. When DomainNodes is absent but DomainNodeCounts is present, fall
// back to conservative group-level unvalidated counting rather than blaming
// g.Domains[0]. That fallback is the switch point: populate DomainNodes to
// get precise attribution, leave it empty to keep the conservative report.
func buildCliqueReport(wf *nvcrev1alpha1.Workflow, failedNodes []nvcrev1alpha1.FailedNode) []CliqueReport {
	orch := wf.Status.Orchestration
	if orch == nil {
		return nil
	}

	failedSet := make(map[string]bool)
	for _, n := range failedNodes {
		failedSet[n.Name] = true
	}

	// Collect domains from groups with Failed phase. A group-level failure
	// marks every participating domain not passed even when some of its
	// nodes individually succeeded; per-node counts are handled below.
	failedDomains := make(map[string]bool)
	for _, g := range orch.Groups {
		if g.Phase == nvcrev1alpha1.GroupFailed {
			for _, d := range g.Domains {
				failedDomains[d] = true
			}
		}
	}

	cliques := map[string]*cliqueAgg{}
	for _, g := range orch.Groups {
		switch {
		case len(g.Domains) == 1:
			// Strict domain: all nodes belong to this one clique.
			a := cliqueOf(cliques, g.Domains[0])
			for _, n := range g.Nodes {
				a.total++
				if failedSet[n] {
					a.failed++
				}
			}
		case len(g.DomainNodes) > 0:
			accumulateDomainNodes(g, failedSet, failedDomains, cliques)
		case len(g.DomainNodeCounts) > 0:
			accumulateDomainNodeCounts(g, failedSet, failedDomains, cliques)
		case len(g.Domains) > 0:
			// Legacy fallback: no DomainNodeCounts, attribute all to first domain.
			a := cliqueOf(cliques, g.Domains[0])
			a.total += len(g.Nodes)
			for _, n := range g.Nodes {
				if failedSet[n] {
					a.failed++
				}
			}
		}
	}

	names := make([]string, 0, len(cliques))
	for name := range cliques {
		names = append(names, name)
	}
	sort.Strings(names)

	var reports []CliqueReport
	for _, name := range names {
		a := cliques[name]
		// failed never exceeds total on any path above: DomainNodes and the
		// single-domain branch count per node, and the DomainNodeCounts
		// fallback adds the same count to failed that it added to total.
		passed := a.failed == 0 && !failedDomains[name]
		reports = append(reports, CliqueReport{
			Name:      name,
			Total:     a.total,
			Validated: a.total - a.failed,
			Passed:    passed,
		})
	}
	return reports
}

// detectTestScale infers the testScale from the workflow orchestration spec.
// Returns "" when no explicit test scale was set (e.g., training workloads).
// annotationRequestedTestScale carries the testScale the operator asked for, set
// by the Certification controller when it creates the Workflow.
const annotationRequestedTestScale = "nvcre.nvidia.com/requested-test-scale"

func detectTestScale(wf *nvcrev1alpha1.Workflow) string {
	// Unpinned has no test scale, and every value this function could return
	// would be a claim about coverage that Unpinned explicitly opts out of. A
	// one-node unpinned job is one job on one node, not "every node tested
	// independently"; a larger one does not sweep the fleet either. That holds
	// even when the operator did request a scale, so this precedes the annotation
	// rather than following it: the request was not honored, and reporting it
	// would describe a run that did not happen. "" is the documented no-scale
	// answer and the Placement line carries the real information.
	//
	// Status is checked first because it is the resolved, post-override value;
	// the persisted spec does not show a placement an override introduced. Spec
	// is the fallback for a Workflow whose status is not populated yet.
	if orch := wf.Status.Orchestration; orch != nil && orch.Placement != "" {
		if nvcrev1alpha1.IsUnpinned(orch.Placement) {
			return ""
		}
	} else if nvcrev1alpha1.IsUnpinned(wf.Spec.Orchestration.Placement) {
		return ""
	}
	// What the operator asked for, when the Certification recorded it. The
	// fallback below infers the scale from what was applied, which is not the
	// same thing: an entry whose template ignores testScale still partitions one
	// node per group, so a run that asked for intra-rack was reported as
	// intra-node. Prefer the request; infer only for Workflows created before
	// this annotation existed, or created directly rather than by a Certification.
	if req := wf.GetAnnotations()[annotationRequestedTestScale]; req != "" {
		return req
	}
	o := wf.Spec.Orchestration
	if o.Topology != nil && o.Topology.StrictDomain {
		return nvcrev1alpha1.TestScaleIntraRack
	}
	if o.Diagnose != nil {
		return nvcrev1alpha1.TestScaleDiagnose
	}
	if wf.Status.Orchestration != nil && wf.Status.Orchestration.NodesPerJob == 1 {
		return nvcrev1alpha1.TestScaleIntraNode
	}
	return nvcrev1alpha1.TestScaleFullScale
}

// ---------------------------------------------------------------------------
// Report printer — box-drawing output
// ---------------------------------------------------------------------------

const (
	boxWidth   = 66
	noneString = "none"
	markPass   = "✓"
	markFail   = "✗"
	// markProvisional marks a result that is not final: neither passing
	// nor failed.
	markProvisional = "?"
)

// Print writes the formatted report to the given writer.
func Print(w io.Writer, r *CertReport) {
	PrintMulti(w, []*CertReport{r})
}

// PrintMulti writes one or more certification reports.
// A single cert uses the original layout; multiple certs get section separators.
func PrintMulti(w io.Writer, reports []*CertReport) {
	// Shared banner — use first report's title, default to "Certification Report".
	title := "Certification Report"
	if len(reports) > 0 && reports[0].Title != "" {
		title = reports[0].Title
	}
	_, _ = fmt.Fprintln(w)
	printBoxTop(w)
	printBoxCenter(w, title)
	printBoxBottom(w)
	_, _ = fmt.Fprintln(w)

	multi := len(reports) > 1
	for _, r := range reports {
		if multi {
			// Section separator: ━━ cert-name ━━━━━━━━━━━━━━━━
			label := " " + r.Name + " "
			remaining := max(boxWidth-2-utf8.RuneCountInString(label), 0)
			_, _ = fmt.Fprintf(w, "━━%s%s\n", label, strings.Repeat("━", remaining))
		} else {
			_, _ = fmt.Fprintf(w, "  Name:      %s\n", r.Name)
		}
		if r.Platform != "" {
			_, _ = fmt.Fprintf(w, "  Platform:  %s\n", r.Platform)
		}
		if r.GPU != "" {
			_, _ = fmt.Fprintf(w, "  GPU:       %s\n", r.GPU)
		}
		if r.TotalNodes > 0 {
			_, _ = fmt.Fprintf(w, "  Nodes:     %d\n", r.TotalNodes)
		}
		// A run can pass while leaving nodes untested. Say so next to the
		// node count rather than only in an event on the Workflow.
		if len(r.ExcludedNodes) > 0 {
			_, _ = fmt.Fprintf(w, "  Excluded:  %d (%s)\n",
				len(r.ExcludedNodes), strings.Join(r.ExcludedNodes, ", "))
			if r.ExclusionReason != "" {
				_, _ = fmt.Fprintf(w, "             %s\n", r.ExclusionReason)
			}
		}
		_, _ = fmt.Fprintln(w)

		// Category cards.
		passed := 0
		for _, cat := range r.Categories {
			printCategoryCard(w, &cat)
			_, _ = fmt.Fprintln(w)
			if cat.Status == statusSucceeded {
				passed++
			}
		}

		// Summary.
		printCardTop(w)
		printCardTitle(w, "Summary")
		printCardSep(w)
		_, _ = fmt.Fprintf(w, "│  Categories:   %d/%d passed%s│\n",
			passed, len(r.Categories), pad(boxWidth-26-countDigits(passed)-countDigits(len(r.Categories))))
		if len(r.FailedNodes) == 0 {
			printBoxLine(w, fmt.Sprintf("Failed Nodes: %s", noneString))
		} else {
			printBoxLine(w, fmt.Sprintf("Failed Nodes: %d", len(r.FailedNodes)))
			reasons := failedNodeReasons(r.FailedNodeDetails)
			for _, node := range r.FailedNodes {
				// Wrapped, not concatenated: printBoxLine neither wraps nor
				// truncates, and a cloud-style node name plus reasons joined
				// across categories runs past the content width and breaks the
				// right border.
				if reason := reasons[node]; reason != "" {
					printWrappedBoxText(w, "  - "+node+"  ", reason)
					continue
				}
				printBoxLine(w, "  - "+node)
			}
		}
		_, _ = fmt.Fprintf(w, "│  Result:       %s%s│\n",
			r.Result, pad(boxWidth-18-len(r.Result)))
		printCardBottom(w)
		_, _ = fmt.Fprintln(w)
	}
}

// printCategoryCard renders a single category with its metrics.
// printFailedGroups renders the failed groups section of a category card.
func printFailedGroups(w io.Writer, groups []FailedGroupReport) {
	if len(groups) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
	printBoxLine(w, "Failed Groups:")
	for _, fg := range groups {
		line := fmt.Sprintf("    ✗  %s (%d nodes)", fg.Name, fg.NodeCount)
		printBoxLine(w, line)
		if fg.Reason != "" {
			reason := fg.Reason
			maxLen := boxWidth - 12 // "       " + padding
			if len(reason) > maxLen {
				reason = reason[:maxLen-3] + "..."
			}
			printBoxLine(w, fmt.Sprintf("       %s", reason))
		}
		for _, node := range fg.Nodes {
			printBoxLine(w, fmt.Sprintf("         - %s", node))
		}
		printFailureLog(w, fg.FailureLog)
	}
}

// printFailureLog renders the captured log below its failed group. Log lines
// are wrapped to the report width, and terminal control characters are escaped
// so untrusted workload output cannot corrupt the surrounding report.
func printFailureLog(w io.Writer, fl *FailureLogReport) {
	if fl == nil {
		return
	}
	if fl.PodName != "" {
		printBoxLine(w, "       Failure Log (one captured pod):")
	} else {
		printBoxLine(w, "       Failure Log:")
	}
	if fl.PodName != "" {
		printWrappedBoxText(w, "         Pod: ", fl.PodName)
	}
	if fl.NodeName != "" {
		printWrappedBoxText(w, "         Node: ", fl.NodeName)
	}
	if fl.ExitCode != 0 {
		exit := fmt.Sprintf("%d", fl.ExitCode)
		if fl.Reason != "" {
			exit += " (" + fl.Reason + ")"
		}
		printWrappedBoxText(w, "         Exit: ", exit)
	} else if fl.Reason != "" {
		printWrappedBoxText(w, "         Reason: ", fl.Reason)
	}
	if fl.Tail != "" {
		lines, truncated := failureLogExcerpt(fl.Tail)
		if truncated {
			printBoxLine(w, fmt.Sprintf("         Tail (truncated; last %d rendered lines):", len(lines)))
		} else {
			printBoxLine(w, "         Tail:")
		}
		for _, line := range lines {
			printBoxLine(w, failureLogTailIndent+line)
		}
		if truncated {
			printWrappedBoxText(w, "         ", "Full captured excerpt: JSON report or")
			printWrappedBoxText(w, "         ", "Job.status.failureLog")
		}
	}
}

const (
	failureLogHumanMaxBytes = 4 * 1024
	failureLogHumanMaxLines = 20
	failureLogTailIndent    = "           "
	wrappedTextMaxLineBytes = 256
)

// failureLogExcerpt keeps the end of the captured tail for human output.
// The byte cap applies before sanitizing; the line cap applies after wrapping.
func failureLogExcerpt(tail string) ([]string, bool) {
	tail = strings.TrimSuffix(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(tail), "\n")
	truncated := len(tail) > failureLogHumanMaxBytes
	if truncated {
		start := len(tail) - failureLogHumanMaxBytes
		for start < len(tail) && !utf8.RuneStart(tail[start]) {
			start++
		}
		tail = tail[start:]
	}
	lines := wrappedBoxTextLines(failureLogTailIndent, tail)
	if len(lines) > failureLogHumanMaxLines {
		lines = lines[len(lines)-failureLogHumanMaxLines:]
		truncated = true
	}
	return lines, truncated
}

// printWrappedBoxText prints text inside the report card, preserving explicit
// newlines and wrapping every resulting line to the available terminal width.
func printWrappedBoxText(w io.Writer, prefix, value string) {
	continuation := pad(displayWidth(prefix))
	for i, line := range wrappedBoxTextLines(prefix, value) {
		indent := continuation
		if i == 0 {
			indent = prefix
		}
		printBoxLine(w, indent+line)
	}
}

// wrappedBoxTextLines sanitizes and wraps text using the same width as padding.
// A byte backstop bounds lines even when their runes consume no display cells.
func wrappedBoxTextLines(prefix, value string) []string {
	var result []string
	availableCells := max(boxWidth-4-displayWidth(prefix), 1)
	lines := strings.SplitSeq(strings.ReplaceAll(value, "\r\n", "\n"), "\n")
	for line := range lines {
		line = sanitizeTerminalText(line)
		if line == "" {
			result = append(result, "")
			continue
		}
		start, cells := 0, 0
		for i, r := range line {
			runeCells := runeDisplayWidth(r)
			if (cells+runeCells > availableCells || i-start+utf8.RuneLen(r) > wrappedTextMaxLineBytes) && i > start {
				result = append(result, line[start:i])
				start, cells = i, 0
			}
			cells += runeCells
		}
		result = append(result, line[start:])
	}
	return result
}

// sanitizeTerminalText expands tabs and escapes C0, DEL, C1, and bidi controls.
// Newlines are handled by the caller before sanitizing each individual line.
func sanitizeTerminalText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteString("    ")
		case r < ' ' || (r >= 0x7f && r <= 0x9f):
			_, _ = fmt.Fprintf(&b, "\\x%02x", r)
		case unicode.Is(unicode.Bidi_Control, r):
			_, _ = fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// exercisedNodeCount resolves how many nodes an unpinned category ran on, and
// whether that number is known at all.
//
// The recorded placement is the answer whenever there is one. When there is not,
// the meaning depends on whether the category is still going:
//
//   - Still running: the pods have not all bound yet and the backfill has not
//     fired. The requested size is the best estimate available, and the
//     alternative is dropping both numbers from the line while the run is in
//     exactly the state an operator is watching it for.
//   - Finished: zero is the real answer. A category that reached Succeeded or
//     Failed with nothing recorded either never bound a pod or lost the record,
//     and printing the requested size would assert coverage that is at best
//     unverified and at worst did not happen. Returning known=false drops the
//     counts and leaves the bare mode, which claims nothing.
func exercisedNodeCount(cat *CategoryReport) (exercised int, known bool) {
	if cat.ExercisedNodes > 0 {
		return cat.ExercisedNodes, true
	}
	if cat.Status != statusRunning && cat.Status != statusInProgress {
		return 0, false
	}
	requested := cat.NodesPerJob * cat.Jobs
	return requested, requested > 0
}

// printCategoryEnv prints the names of the environment variables the category
// resolved, so a reader of a passing result can see the run was tuned. Names
// only: a value can carry a path or a hostname and a report is a document
// people forward. The list wraps rather than truncating, because a reader
// deciding whether to trust the verdict needs all of it.
func printCategoryEnv(w io.Writer, cat *CategoryReport) {
	if len(cat.Env) == 0 {
		return
	}
	for _, line := range wrapList("Env:       ", cat.Env, boxWidth-4) {
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", line, pad(boxWidth-4-len(line)))
	}
}

// printCategoryScope prints the lines describing how much of the fleet the
// category ran against. A diagnose run has none of them: its groups come from
// bisection rather than a requested size, so the counts would describe
// something the operator never asked for.
func printCategoryScope(w io.Writer, cat *CategoryReport) {
	if cat.NodesPerJob > 0 {
		npjLine := fmt.Sprintf("Nodes/Job: %d", cat.NodesPerJob)
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", npjLine, pad(boxWidth-4-len(npjLine)))
	}
	if cat.Jobs > 0 {
		jobsLine := fmt.Sprintf("Jobs:      %d", cat.Jobs)
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", jobsLine, pad(boxWidth-4-len(jobsLine)))
	}
	// Only Unpinned sets Placement, and it says the one thing the two lines
	// above cannot: how much of the target was exercised. Under Pinned the
	// numbers reconcile on their own and the line would be noise.
	if cat.Placement != "" {
		placementLine := fmt.Sprintf("Placement: %s", cat.Placement)
		if exercised, known := exercisedNodeCount(cat); known && cat.TargetNodes > 0 {
			placementLine = fmt.Sprintf("Placement: %s (%d of %d target nodes exercised)",
				cat.Placement, exercised, cat.TargetNodes)
		}
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", placementLine, pad(boxWidth-4-len(placementLine)))
	}
	if cat.MNNVL != "" {
		mnnvlLine := fmt.Sprintf("MNNVL:     %s", cat.MNNVL)
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", mnnvlLine, pad(boxWidth-4-len(mnnvlLine)))
	}
}

// wrapList renders label plus a comma-separated list across as many lines as
// it takes to stay inside width, indenting continuations under the first
// item so the list reads as one block.
func wrapList(label string, items []string, maxLen int) []string {
	indent := strings.Repeat(" ", len(label))
	var lines []string
	current := label
	for i, item := range items {
		piece := item
		if i < len(items)-1 {
			piece += ","
		}
		switch {
		case current == label || current == indent:
			current += piece
		case len(current)+1+len(piece) <= maxLen:
			current += " " + piece
		default:
			lines = append(lines, current)
			current = indent + piece
		}
	}
	if current != label && current != indent {
		lines = append(lines, current)
	}
	return lines
}

func printCategoryCard(w io.Writer, cat *CategoryReport) {
	title := cat.Domain + "/" + cat.Variant
	printCardTop(w)
	printCardTitle(w, title)
	printCardSep(w)

	statusLine := fmt.Sprintf("Status:    %s", cat.Status)
	_, _ = fmt.Fprintf(w, "│  %s%s│\n", statusLine, pad(boxWidth-4-len(statusLine)))
	if cat.FailureReason != "" {
		reasonLine := fmt.Sprintf("Reason:    %s", cat.FailureReason)
		// Truncate if too wide for the box.
		if len(reasonLine) > boxWidth-4 {
			reasonLine = reasonLine[:boxWidth-7] + "..."
		}
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", reasonLine, pad(boxWidth-4-len(reasonLine)))
	}
	if cat.StatusDetail != "" {
		// Relayed scheduler diagnosis: sanitize and wrap like the failure log.
		printWrappedBoxText(w, "Blocked:   ", cat.StatusDetail)
	}
	if cat.Runtime != "" {
		label := fmt.Sprintf("Runtime:   %s", cat.Runtime)
		if len(cat.Iterations) > 0 {
			label = fmt.Sprintf("Runtime:   %s (across %d iterations)", cat.Runtime, len(cat.Iterations))
		}
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", label, pad(boxWidth-4-len(label)))
	}
	if len(cat.Iterations) > 0 {
		printIterations(w, cat.Iterations)
	}
	if cat.TestScale != "" {
		tsLine := fmt.Sprintf("Scale:     %s", cat.TestScale)
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", tsLine, pad(boxWidth-4-len(tsLine)))
	}
	if cat.Diagnose == nil {
		printCategoryScope(w, cat)
	}
	// Outside that conditional on purpose. The scope lines describe a fleet
	// size a diagnose run never requested, but what the run was configured
	// with is just as true of a diagnose category, and a bisection that
	// passed with a hardware feature disabled is exactly the result a reader
	// must not take at face value.
	printCategoryEnv(w, cat)

	// Failed groups with reasons, then the next step for this failure.
	printFailedGroups(w, cat.FailedGroups)
	if cat.Hint != "" {
		_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
		printWrappedBoxText(w, "  Next step: ", cat.Hint)
	}

	// Per-clique validation status.
	if len(cat.Cliques) > 0 {
		printCliques(w, cat.Cliques, cat.GroupBandwidth)
	}

	// Diagnose results.
	if cat.Diagnose != nil {
		printDiagnoseResults(w, cat.Diagnose)
	}

	// Training metrics by domain.
	if len(cat.Domains) > 0 {
		_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
		hasDomainNames := false
		for _, d := range cat.Domains {
			if d.Name != "" {
				hasDomainNames = true
				break
			}
		}

		if hasDomainNames && len(cat.Cliques) == 0 {
			// Show domain sub-boxes only when cliques aren't already shown above.
			for _, d := range cat.Domains {
				label := d.Name
				if d.NodeCount > 0 {
					label = fmt.Sprintf("%s (%d nodes)", d.Name, d.NodeCount)
				}
				printDomainBox(w, label, &d)
			}
		} else {
			// No topology — print metrics directly.
			for _, d := range cat.Domains {
				printMetricsFlat(w, &d)
			}
		}
	}

	// Per-group bandwidth results (multi-group Workflows).
	// Skip if cliques are already shown (they include bandwidth via merge).
	if len(cat.GroupBandwidth) > 0 && len(cat.Cliques) == 0 {
		printGroupBandwidth(w, cat.GroupBandwidth)
	}

	// NCCL transport and aggregate bandwidth results.
	printTransportAndBandwidth(w, cat.Transport, cat.Bandwidth)

	// Per-component results that dropped below the floor, whether or not the
	// category passed.
	printDegradedComponents(w, cat.DegradedComponents, cat.DegradedComponentCount)

	printCardBottom(w)
}

// populateDegradedComponents copies the Workflow's degradation summary onto
// the category report.
//
// Straight from status, with no shard read: the Job tier derived it from rows
// it already held and the Workflow aggregated it, precisely so the report of a
// run can carry it without resolving a single ConfigMap. A reader who wants
// every sample uses --results-bundle.
func populateDegradedComponents(cat *CategoryReport, wf *nvcrev1alpha1.Workflow) {
	cr := wf.Status.ComponentResults
	if cr == nil || len(cr.DegradedComponents) == 0 {
		return
	}
	cat.DegradedComponentCount = int(cr.DegradedComponentCount)
	for _, d := range cr.DegradedComponents {
		cat.DegradedComponents = append(cat.DegradedComponents, DegradedComponentRow{
			Node:         d.Node,
			ComponentID:  d.ComponentID,
			Index:        d.Index,
			Max:          d.MaxValue,
			Min:          d.MinValue,
			BelowSamples: d.BelowSamples,
		})
	}
}

// printDegradedComponents prints the components that dropped below the floor.
//
// Printed for a passing category as well as a failing one. That is the whole
// point: DCGM's comparison is on the maximum achieved value, so a GPU that
// peaks above the floor and decays through the soak passes, and this is the
// only place in the report that says so.
func printDegradedComponents(w io.Writer, rows []DegradedComponentRow, total int) {
	if len(rows) == 0 {
		return
	}
	printBoxLine(w, "")

	header := fmt.Sprintf("Per-GPU results below floor: %d", total)
	if total > len(rows) {
		header += fmt.Sprintf(" (worst %d of them)", len(rows))
	}
	printBoxLine(w, header)
	// Said explicitly, because a reader seeing this under a PASSED category
	// will otherwise take the verdict for broken.
	printBoxLine(w, "  not failures: the verdict is each GPU's best sample")

	// Two lines per component, because a GPU UUID is 40 characters and will
	// not share a 64-column card line with a node name and two values. The
	// UUID is kept whole rather than shortened: it is the identifier an
	// operator quotes to replace the card, so a truncated one is the one
	// detail here that would be useless.
	for _, r := range rows {
		line := fmt.Sprintf("  %s idx %d: fell to %s, best %s",
			r.Node, r.Index, r.Min, r.Max)
		if r.BelowSamples > 0 {
			line += fmt.Sprintf(", %d low", r.BelowSamples)
		}
		printBoxLine(w, line)
		printBoxLine(w, "    "+r.ComponentID)
	}
}

// printTransportAndBandwidth prints a category's NCCL transport line and
// aggregate bandwidth table, preceded by a blank line when either is present.
func printTransportAndBandwidth(w io.Writer, transport []string, bandwidth []BandwidthRow) {
	if len(transport) > 0 || len(bandwidth) > 0 {
		_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
	}
	if len(transport) > 0 {
		trLine := formatTransportLine(transport)
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", trLine, pad(boxWidth-4-len(trLine)))
	}
	if len(bandwidth) > 0 {
		bwHeader := "Bandwidth:"
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", bwHeader, pad(boxWidth-4-len(bwHeader)))
		colHeader := fmt.Sprintf("    %-10s %-12s %-12s %s", "Size", "AlgBW", "BusBW", "Samples")
		_, _ = fmt.Fprintf(w, "│%s%s│\n", colHeader, pad(boxWidth-2-len(colHeader)))
		for _, bw := range bandwidth {
			row := fmt.Sprintf("    %-10s %-12s %-12s %d", bw.Size, bw.AlgBW, bw.BusBW, bw.Samples)
			_, _ = fmt.Fprintf(w, "│%s%s│\n", row, pad(boxWidth-2-len(row)))
			if bw.Provisional {
				// Too wide to share the row; the marker gets its own line.
				printBoxLine(w, "  "+strings.TrimSpace(provisionalSuffix(true, bw.ProvisionalReason)))
			}
		}
	}
}

// printDomainBox prints a nested domain sub-box within a category card.
// computeDiagnoseMinMax finds the highest and lowest bandwidth tests.
func computeDiagnoseMinMax(d *DiagnoseReport) {
	type entry struct {
		bw   float64
		test *DiagnoseTestRow
	}
	var best, worst *entry
	for i := range d.Tests {
		t := &d.Tests[i]
		bw := parseFloat(strings.TrimSuffix(t.BusBW, " GB/s"))
		// Max and Min BW are stated as measured values, so provisional
		// results stay out of them; the test rows still show them, marked.
		if bw <= 0 || t.Provisional {
			continue
		}
		e := &entry{bw: bw, test: t}
		if best == nil || bw > best.bw {
			best = e
		}
		if worst == nil || bw < worst.bw {
			worst = e
		}
	}
	if best != nil {
		d.MaxBW = fmt.Sprintf("%.1f GB/s", best.bw)
		d.MaxBWDomain = best.test.Domain
		d.MaxBWNodeList = best.test.Nodes
		d.MinBW = fmt.Sprintf("%.1f GB/s", worst.bw)
		d.MinBWDomain = worst.test.Domain
		d.MinBWNodeList = worst.test.Nodes
	}
}

// printGroupBandwidth renders per-group bandwidth with pass/fail markers.
func printGroupBandwidth(w io.Writer, groups []GroupBandwidthRow) {
	_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
	printBoxLine(w, "Bandwidth by group:")
	for _, gb := range groups {
		mark := markPass
		switch {
		case gb.Failed || gb.BelowMin:
			mark = markFail
		case gb.Provisional:
			// A provisional result is never shown as passing.
			mark = markProvisional
		}
		status := ""
		if gb.BelowMin {
			status = "  LOW"
		}
		printBoxLine(w, fmt.Sprintf("    %s  %s", mark, gb.GroupName))
		if gb.BusBW != "" {
			printBoxLine(w, "       "+gb.BusBW+status+provisionalSuffix(gb.Provisional, gb.ProvisionalReason))
		} else {
			printBoxLine(w, "       no bandwidth data"+provisionalSuffix(gb.Provisional, gb.ProvisionalReason))
		}
		if len(gb.Transport) > 0 {
			printBoxLine(w, "       "+formatTransportLine(gb.Transport))
		}
		if gb.Failed || gb.BelowMin {
			for _, node := range gb.Nodes {
				printBoxLine(w, "       - "+node)
			}
		}
	}
}

// cliqueBandwidth is the bandwidth shown under one clique, aggregated over
// the groups in it.
type cliqueBandwidth struct {
	busBW             string   // lowest measured BusBW among non-failed groups
	value             float64  // busBW parsed, for comparison
	low               bool     // any group below the threshold
	provisional       bool     // any non-failed group's result not final
	provisionalReason string   // reason of the group that supplied busBW, if provisional
	transport         []string // union of the groups' transports
}

// aggregateCliqueBandwidth folds group rows into per-clique bandwidth, keyed
// by the clique name the row label starts with. The clique shows the minimum
// BusBW across its non-failed groups, LOW when any group is below the
// threshold, so neither list order nor a healthy sibling can hide a slow
// group. A failed group's partial BusBW is not a measurement of the clique and
// is never printed beside it; the clique is already marked failed and the
// group is itemized under Failed Groups. The provisional mark is an ANY over
// groups, but its reason is shown only when it belongs to the printed value.
func aggregateCliqueBandwidth(groupBW []GroupBandwidthRow) map[string]*cliqueBandwidth {
	out := make(map[string]*cliqueBandwidth)
	for _, gb := range groupBW {
		name := gb.GroupName
		if idx := strings.Index(name, " ("); idx > 0 {
			name = name[:idx]
		}
		cb := out[name]
		if cb == nil {
			cb = &cliqueBandwidth{}
			out[name] = cb
		}
		// A transport-only row has no BusBW; keep a measured value from
		// another group in the same clique.
		if gb.BusBW != "" && !gb.Failed {
			v := parseFloat(strings.TrimSuffix(gb.BusBW, " GB/s"))
			if cb.busBW == "" || v < cb.value {
				cb.busBW, cb.value = gb.BusBW, v
				cb.provisionalReason = ""
				if gb.Provisional {
					cb.provisionalReason = gb.ProvisionalReason
				}
			}
		}
		cb.low = cb.low || gb.BelowMin
		// A failed group's result is excluded from busBW, so its finality
		// says nothing about the printed value.
		cb.provisional = cb.provisional || (gb.Provisional && !gb.Failed)
		cb.transport = unionSortedStrings(cb.transport, gb.Transport)
	}
	return out
}

// printCliques renders per-clique validation status with merged bandwidth.
func printCliques(w io.Writer, cliques []CliqueReport, groupBW []GroupBandwidthRow) {
	_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
	bwByClique := aggregateCliqueBandwidth(groupBW)
	printBoxLine(w, "Cliques:")
	for _, cl := range cliques {
		cb := bwByClique[cl.Name]
		mark := markPass
		switch {
		case !cl.Passed:
			mark = markFail
		case cb != nil && cb.low:
			// A clique below the bandwidth minimum is never shown as passing.
			mark = markFail
		case cb != nil && cb.provisional:
			// A provisional result is never shown as passing.
			mark = markProvisional
		}
		printBoxLine(w, fmt.Sprintf("    %s  %s  %d/%d nodes", mark, cl.Name, cl.Validated, cl.Total))
		if cb == nil {
			continue
		}
		if cb.busBW != "" {
			status := ""
			if cb.low {
				status = "  LOW"
			}
			printBoxLine(w, "       "+cb.busBW+status+provisionalSuffix(cb.provisional, cb.provisionalReason))
		}
		if len(cb.transport) > 0 {
			printBoxLine(w, "       "+formatTransportLine(cb.transport))
		}
	}
}

// diagnoseTestMark is the mark for one diagnose test: failed when its Job
// failed, provisional when its Job passed on a result that is not final.
func diagnoseTestMark(t DiagnoseTestRow) string {
	switch {
	case !t.Passed:
		return markFail
	case t.Provisional:
		return markProvisional
	default:
		return markPass
	}
}

// printDiagnoseTestRow renders one test with nodes and bandwidth on separate lines.
func printDiagnoseTestRow(w io.Writer, mark string, t DiagnoseTestRow) {
	if t.Domain != "" {
		// Screening: show clique ID and node count on separate lines.
		printBoxLine(w, fmt.Sprintf("    %s  %s", mark, t.Domain))
		printBoxLine(w, fmt.Sprintf("       (%d nodes)", len(t.Nodes)))
	} else if t.Passed {
		// Passed non-screening: just show count.
		printBoxLine(w, fmt.Sprintf("    %s  %d nodes", mark, len(t.Nodes)))
	} else {
		// Failed non-screening: list every node for investigation.
		printBoxLine(w, fmt.Sprintf("    %s  %d nodes:", mark, len(t.Nodes)))
		for _, node := range t.Nodes {
			printBoxLine(w, "         - "+node)
		}
	}
	if t.BusBW != "" {
		printBoxLine(w, "       "+t.BusBW+provisionalSuffix(t.Provisional, t.ProvisionalReason))
	}
}

// printBoxLine prints a single line within the box, padded to boxWidth.
// printIterations renders per-iteration timing and outcome.
func printIterations(w io.Writer, iterations []IterationReport) {
	_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
	printBoxLine(w, "Iterations:")
	last := len(iterations) - 1
	for i, iter := range iterations {
		var mark, label string
		switch iter.Status {
		case statusFailed:
			if i < last {
				mark = "↻"
				label = "Restarted"
			} else {
				mark = "✗"
				label = statusFailed
			}
		case statusRunning:
			mark = "⋯"
			label = statusRunning
		default:
			mark = "✓"
			label = iter.Status
		}
		line := fmt.Sprintf("    %s  #%d  %s  %s", mark, iter.Number, label, iter.Duration)
		printBoxLine(w, line)
	}
}

func printBoxLine(w io.Writer, content string) {
	_, _ = fmt.Fprintf(w, "│  %s%s│\n", content, pad(boxWidth-4-displayWidth(content)))
}

// appendNodeLines adds node info lines. For screening (has domain), shows clique ID.
// For other stages, lists each node.
func appendNodeLines(
	lines []struct{ label, value string }, domain string, nodes []string,
) []struct{ label, value string } {
	if domain != "" {
		lines = append(lines, struct{ label, value string }{"", fmt.Sprintf("      %s (%d nodes)", domain, len(nodes))})
	} else {
		for _, node := range nodes {
			lines = append(lines, struct{ label, value string }{"", "      - " + node})
		}
	}
	return lines
}

// collectWorkflowJobs returns the set of Job names for a Workflow.
// For diagnose mode, lists Jobs by label since groups are replaced between stages.
// For other modes, reads JobRefs from the current groups.
func collectWorkflowJobs(
	ctx context.Context, c client.Client,
	wf *nvcrev1alpha1.Workflow, orch *nvcrev1alpha1.OrchestrationStatus,
) map[string]bool {
	jobs := map[string]bool{}
	if orch != nil && orch.Diagnose != nil {
		var jobList nvcrev1alpha1.JobList
		if err := c.List(ctx, &jobList, client.InNamespace(wf.Namespace),
			client.MatchingLabels{"nvcre.nvidia.com/workflow": wf.Name}); err == nil {
			for _, j := range jobList.Items {
				jobs[j.Name] = true
			}
		}
	} else if orch != nil {
		for _, g := range orch.Groups {
			if g.JobRef != nil {
				jobs[g.JobRef.Name] = true
			}
		}
	}
	return jobs
}

// buildDiagnoseTests builds per-test results by listing all Jobs for the
// Workflow and correlating with BandwidthMeasurements.
func buildDiagnoseTests(
	ctx context.Context, c client.Client,
	wf *nvcrev1alpha1.Workflow,
	measurements []nvcrev1alpha1.BandwidthMeasurement,
) []DiagnoseTestRow {
	// Build bandwidth map: job name → measurement with a peak BusBW (at the
	// largest message size).
	bwByJob := map[string]*nvcrev1alpha1.BandwidthMeasurement{}
	for i := range measurements {
		if peakBandwidthResult(measurements[i].Status.Results) != nil {
			bwByJob[measurements[i].Spec.JobRef.Name] = &measurements[i]
		}
	}

	// List all Jobs for this Workflow.
	var jobList nvcrev1alpha1.JobList
	if err := c.List(ctx, &jobList, client.InNamespace(wf.Namespace),
		client.MatchingLabels{"nvcre.nvidia.com/workflow": wf.Name}); err != nil {
		return nil
	}

	var rows []DiagnoseTestRow
	for _, j := range jobList.Items {
		groupName := j.GetLabels()["nvcre.nvidia.com/group"]
		stage := inferDiagnoseStage(groupName)
		passed := controller.CondIsTrue(j.Status.Conditions, nvcrev1alpha1.JobSucceeded)
		nodes := getJobNodes(&j)

		// Only set domain for screening tests — other stages list individual nodes.
		var domain string
		if stage == diagnoseStageScreening {
			domain = lookupScreeningDomain(wf, nodes)
		}

		row := DiagnoseTestRow{
			Stage:  stage,
			Name:   j.Name,
			Nodes:  nodes,
			Domain: domain,
			Passed: passed,
		}
		if bm, ok := bwByJob[j.Name]; ok {
			row.BusBW = peakBandwidthResult(bm.Status.Results).BusBW + " GB/s"
			row.Provisional, row.ProvisionalReason = bandwidthProvisional(bm)
		}
		rows = append(rows, row)
	}
	return rows
}

// inferDiagnoseStage infers the stage from the group name.
func inferDiagnoseStage(groupName string) string {
	if strings.Contains(groupName, "screen-no-nvl") {
		return diagnoseStageScreeningNoNVL
	}
	if strings.Contains(groupName, "screen") {
		return diagnoseStageScreening
	}
	if strings.Contains(groupName, "bisect") {
		return diagnoseStageBisection
	}
	if strings.Contains(groupName, "confirm") {
		return diagnoseStageConfirmation
	}
	if strings.Contains(groupName, "inter-domain") {
		return diagnoseStageInterScreening
	}
	return "unknown"
}

// lookupScreeningDomain finds the topology domain for a screening test's nodes.
func lookupScreeningDomain(wf *nvcrev1alpha1.Workflow, nodes []string) string {
	if len(nodes) == 0 || wf.Status.Orchestration == nil || wf.Status.Orchestration.Diagnose == nil {
		return ""
	}
	for d, sr := range wf.Status.Orchestration.Diagnose.ScreeningResults {
		if slices.Contains(sr.Nodes, nodes[0]) {
			return d
		}
	}
	return ""
}

// getJobNodes reads the group-nodes annotation set by the workflow controller.
func getJobNodes(job *nvcrev1alpha1.Job) []string {
	ann := job.GetAnnotations()["nvcre.nvidia.com/group-nodes"]
	if ann == "" {
		return nil
	}
	return strings.Split(ann, ",")
}

// groupFaultyByDomain groups faulty nodes by their screening domain.
// Returns sorted domain→nodes pairs. Nodes without a domain go under "unknown".
func groupFaultyByDomain(faulty []string, screening map[string]nvcrev1alpha1.DomainScreeningResult) []struct {
	domain string
	nodes  []string
} {
	// Build node→domain lookup.
	nodeDomain := make(map[string]string)
	for domain, sr := range screening {
		for _, n := range sr.Nodes {
			nodeDomain[n] = domain
		}
	}

	grouped := make(map[string][]string)
	for _, n := range faulty {
		d := nodeDomain[n]
		if d == "" {
			d = "unknown"
		}
		grouped[d] = append(grouped[d], n)
	}

	domains := make([]string, 0, len(grouped))
	for d := range grouped {
		domains = append(domains, d)
	}
	sort.Strings(domains)

	result := make([]struct {
		domain string
		nodes  []string
	}, 0, len(domains))
	for _, d := range domains {
		sort.Strings(grouped[d])
		result = append(result, struct {
			domain string
			nodes  []string
		}{d, grouped[d]})
	}
	return result
}

// printDiagnoseResults renders adaptive fault isolation status and bandwidth.
func printDiagnoseResults(w io.Writer, d *DiagnoseReport) {
	_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
	stageNames := map[string]string{
		"intra-screening":           "intra-rack screening",
		"intra-screening-no-nvl":    "intra-rack screening (no NVL)",
		diagnoseStageInterScreening: "inter-rack screening",
		diagnoseStageBisection:      diagnoseStageBisection,
		diagnoseStageConfirmation:   diagnoseStageConfirmation,
		"cross-boundary":            "cross-boundary probing",
		"complete":                  "complete",
	}
	stage := d.Stage
	if name, ok := stageNames[stage]; ok {
		stage = name
	}
	lines := []struct{ label, value string }{
		{"Diagnosis", ""},
		{"  Stage", stage},
		{"  Rounds", fmt.Sprintf("%d", d.Rounds)},
		{"  Healthy", fmt.Sprintf("%d nodes", d.HealthyCount)},
	}
	if d.SuspectCount > 0 {
		lines = append(lines, struct{ label, value string }{"  Suspect", fmt.Sprintf("%d nodes", d.SuspectCount)})
	}
	if len(d.ConfirmedFaulty) > 0 {
		lines = append(lines, struct{ label, value string }{"  Faulty", fmt.Sprintf("%d nodes", len(d.ConfirmedFaulty))})
		for _, g := range groupFaultyByDomain(d.ConfirmedFaulty, d.ScreeningResults) {
			lines = append(lines, struct{ label, value string }{"", fmt.Sprintf("    %s:", g.domain)})
			for _, node := range g.nodes {
				lines = append(lines, struct{ label, value string }{"", "      - " + node})
			}
		}
	}
	if len(d.InfrastructureFaults) > 0 {
		lines = append(lines, struct{ label, value string }{
			"  Infra", fmt.Sprintf("%d faults", len(d.InfrastructureFaults)),
		})
		for _, f := range d.InfrastructureFaults {
			label := f.Domain
			if label == "" {
				label = "inter-domain"
			}
			lines = append(lines, struct{ label, value string }{
				"", fmt.Sprintf("    %s: %d + %d nodes", label, len(f.GroupA), len(f.GroupB)),
			})
		}
	}
	if d.MaxBW != "" {
		lines = append(lines, struct{ label, value string }{"  Max BW", d.MaxBW})
		lines = appendNodeLines(lines, d.MaxBWDomain, d.MaxBWNodeList)
	}
	if d.MinBW != "" {
		lines = append(lines, struct{ label, value string }{"  Min BW", d.MinBW})
		lines = appendNodeLines(lines, d.MinBWDomain, d.MinBWNodeList)
	}
	for _, l := range lines {
		var line string
		if l.label == "" {
			line = l.value
		} else if l.value == "" {
			line = l.label + ":"
		} else {
			line = fmt.Sprintf("%-12s %s", l.label+":", l.value)
		}
		if len(line) > boxWidth-4 {
			line = line[:boxWidth-7] + "..."
		}
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", line, pad(boxWidth-4-len(line)))
	}

	if len(d.Tests) > 0 {
		_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
		printBoxLine(w, "Test Results:")

		stageDisplay := map[string]string{
			diagnoseStageScreening:      "intra-rack screening",
			diagnoseStageScreeningNoNVL: "intra-rack screening (no NVL)",
			diagnoseStageInterScreening: "inter-rack screening",
			diagnoseStageBisection:      diagnoseStageBisection,
			diagnoseStageConfirmation:   diagnoseStageConfirmation,
		}
		stages := []string{
			diagnoseStageScreening, diagnoseStageScreeningNoNVL, diagnoseStageInterScreening,
			diagnoseStageBisection, diagnoseStageConfirmation,
		}
		for _, stage := range stages {

			var stageTests []DiagnoseTestRow
			for _, t := range d.Tests {
				if t.Stage == stage {
					stageTests = append(stageTests, t)
				}
			}
			if len(stageTests) == 0 {
				continue
			}
			_, _ = fmt.Fprintf(w, "│%s│\n", pad(boxWidth-2))
			header := fmt.Sprintf("  %s:", stageDisplay[stage])
			_, _ = fmt.Fprintf(w, "│  %s%s│\n", header, pad(boxWidth-4-len(header)))
			for _, t := range stageTests {
				printDiagnoseTestRow(w, diagnoseTestMark(t), t)
			}
		}
	}
}

func printDomainBox(w io.Writer, label string, d *DomainReport) {
	maxLabel := boxWidth - 10

	// If the label fits, show it inline. Otherwise, list domains vertically.
	if len(label) <= maxLabel {
		_, _ = fmt.Fprintf(w, "│  ┌ %s %s┐ │\n",
			label, strings.Repeat("─", max(0, domainInnerWidth-2-len(label))))
	} else {
		// Open the box, then list each domain on its own line.
		_, _ = fmt.Fprintf(w, "│  ┌%s┐ │\n", strings.Repeat("─", domainInnerWidth))
		for domain := range strings.SplitSeq(d.Name, ", ") {
			line := fmt.Sprintf("  %s", domain)
			_, _ = fmt.Fprintf(w, "│  │%s%s│ │\n", line, pad(domainInnerWidth-len(line)))
		}
		if d.NodeCount > 0 {
			line := fmt.Sprintf("  (%d nodes)", d.NodeCount)
			_, _ = fmt.Fprintf(w, "│  │%s%s│ │\n", line, pad(domainInnerWidth-len(line)))
		}
	}
	printMetricLine(w, "Avg Runtime Goodput", d.Goodput)
	printMetricLine(w, "Avg TFLOPs/GPU", d.TFLOPs)
	printMetricLine(w, "Avg Step Time", d.StepTime)
	_, _ = fmt.Fprintf(w, "│  └%s┘ │\n", strings.Repeat("─", domainInnerWidth))
}

// printMetricsFlat prints metrics directly in the card (no domain sub-box).
func printMetricsFlat(w io.Writer, d *DomainReport) {
	metrics := []struct{ label, value string }{
		{"Avg Runtime Goodput", d.Goodput},
		{"Avg TFLOPs/GPU", d.TFLOPs},
		{"Avg Step Time", d.StepTime},
	}
	for _, m := range metrics {
		if m.value == "" {
			continue
		}
		line := fmt.Sprintf("%s:  %s", m.label, m.value)
		_, _ = fmt.Fprintf(w, "│  %s%s│\n", line, pad(boxWidth-4-len(line)))
	}
}

// domainInnerWidth is the content width between the inner │ borders of a
// domain sub-box. The overhead per line is: outer │ + 2sp + inner │ + content
// + inner │ + 1sp + outer │ = 7 chars, so inner width = boxWidth - 7.
const domainInnerWidth = boxWidth - 7

// printMetricLine prints a single metric line within a domain sub-box.
func printMetricLine(w io.Writer, label, value string) {
	if value == "" {
		return
	}
	line := fmt.Sprintf("  %s:  %s", label, value)
	_, _ = fmt.Fprintf(w, "│  │%s%s│ │\n", line, pad(domainInnerWidth-len(line)))
}

// ---------------------------------------------------------------------------
// Box drawing helpers
// ---------------------------------------------------------------------------

func printBoxTop(w io.Writer) { _, _ = fmt.Fprintf(w, "╔%s╗\n", strings.Repeat("═", boxWidth-2)) }
func printBoxBottom(w io.Writer) {
	_, _ = fmt.Fprintf(w, "╚%s╝\n", strings.Repeat("═", boxWidth-2))
}
func printBoxCenter(w io.Writer, text string) {
	padding := (boxWidth - 2 - len(text)) / 2
	right := boxWidth - 2 - len(text) - padding
	_, _ = fmt.Fprintf(w, "║%s%s%s║\n", pad(padding), text, pad(right))
}

func printCardTop(w io.Writer) {
	_, _ = fmt.Fprintf(w, "┌%s┐\n", strings.Repeat("─", boxWidth-2))
}
func printCardBottom(w io.Writer) {
	_, _ = fmt.Fprintf(w, "└%s┘\n", strings.Repeat("─", boxWidth-2))
}
func printCardSep(w io.Writer) {
	_, _ = fmt.Fprintf(w, "├%s┤\n", strings.Repeat("─", boxWidth-2))
}
func printCardTitle(w io.Writer, title string) {
	_, _ = fmt.Fprintf(w, "│  %s%s│\n", title, pad(boxWidth-4-len(title)))
}

func pad(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat(" ", n)
}

// displayWidth returns the number of terminal columns a string occupies.
// For ASCII this equals len(s); for multi-byte runes like ✓, ✗, … each
// occupies one column but len() counts 3 bytes.
func displayWidth(s string) int {
	cells := 0
	for _, r := range s {
		cells += runeDisplayWidth(r)
	}
	return cells
}

// runeDisplayWidth treats combining marks and format characters as zero cells,
// wide/fullwidth characters as two, and ambiguous-width characters as one.
func runeDisplayWidth(r rune) int {
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) || unicode.IsControl(r) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	default:
		return 1
	}
}

func countDigits(n int) int {
	if n == 0 {
		return 1
	}
	count := 0
	for n > 0 {
		n /= 10
		count++
	}
	return count
}

// ---------------------------------------------------------------------------
// Formatting helpers
// ---------------------------------------------------------------------------

func parseFloat(s string) float64 {
	return numstr.Parse(s)
}

func avg(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	return sum / float64(len(vals))
}

type fmtFunc func(float64) string

func fmtPercent(v float64) string {
	return fmt.Sprintf("%.2f (%.0f%%)", v, v*100)
}

func fmtFloat1(v float64) string {
	return fmt.Sprintf("%.1f", v)
}

func fmtFloat2(v float64) string {
	return fmt.Sprintf("%.2fs", v)
}

func fmtAvg(vals []float64, fn fmtFunc) string {
	a := avg(vals)
	if a == 0 {
		return ""
	}
	return fn(a)
}

// formatTransportLine renders the NCCL network names recorded on a
// BandwidthMeasurement (for example "Transport: IB, Socket"). Each name is
// passed through sanitizeTerminalText so control characters cannot break
// the report box.
func formatTransportLine(values []string) string {
	sanitized := make([]string, 0, len(values))
	for _, v := range values {
		sanitized = append(sanitized, sanitizeTerminalText(v))
	}
	return "Transport: " + strings.Join(sanitized, ", ")
}

// peakBandwidthResult returns a pointer to the result with the largest
// SizeBytes in results, or nil if results is empty. Use this instead of
// indexing the last entry: BandwidthMeasurement appends new sizes in the
// order they are first observed in the data points, which is not guaranteed
// to be ascending.
func peakBandwidthResult(results []nvcrev1alpha1.BandwidthResult) *nvcrev1alpha1.BandwidthResult {
	var peak *nvcrev1alpha1.BandwidthResult
	for i := range results {
		if peak == nil || results[i].SizeBytes > peak.SizeBytes {
			peak = &results[i]
		}
	}
	return peak
}

// humanSize converts bytes to a human-readable size string.
func humanSize(bytes int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case bytes >= gb:
		return fmt.Sprintf("%d GB", bytes/gb)
	case bytes >= mb:
		return fmt.Sprintf("%d MB", bytes/mb)
	case bytes >= kb:
		return fmt.Sprintf("%d KB", bytes/kb)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// WriteJSON serializes the report as JSON and writes it to the given path.
// Driven by --results-file, so programmatic consumers can read structured
// results without parsing logs.
//
// A single report is written as an object and several as an array, which is
// the shape consumers already depend on (ADR-071) and so is kept.
//
// The write is atomic: a reader never sees a half-written results file. See
// writeFileAtomic.
func WriteJSON(path string, reports []*CertReport) error {
	if len(reports) == 0 {
		return fmt.Errorf("write report file %s: %w", path, errNoReports)
	}
	var v any = reports[0]
	if len(reports) > 1 {
		v = reports
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	return writeFileAtomic(path, data)
}
