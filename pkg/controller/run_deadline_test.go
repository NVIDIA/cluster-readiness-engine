// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/nodemonitor"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

// fixedDeadlineTestBase is the deterministic creationTimestamp anchor used by
// the run-deadline golden tests so output timestamps never drift with wall time.
var fixedDeadlineTestBase = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

// TestValidateRunTimeout pins validation of CertificationSpec.RunTimeout.
func TestValidateRunTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "empty unset", value: "", wantErr: false},
		{name: "seconds", value: "1s", wantErr: false},
		{name: "minutes", value: "30m", wantErr: false},
		{name: "hours", value: "2h", wantErr: false},
		{name: "compound", value: "1h30m", wantErr: false},
		{name: "milliseconds", value: "500ms", wantErr: false},
		{name: "zero seconds rejected", value: "0s", wantErr: true},
		{name: "zero minutes rejected", value: "0m", wantErr: true},
		{name: "negative rejected", value: "-5m", wantErr: true},
		{name: "unparseable rejected", value: "not-a-duration", wantErr: true},
		{name: "bare number rejected", value: "30", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRunTimeout(tc.value)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestCertificationDeadlineAcrossRestart pins that the run deadline is anchored
// solely on metadata.creationTimestamp, so two independent reconciler instances
// (modelling a controller restart) compute the identical absolute deadline.
func TestCertificationDeadlineAcrossRestart(t *testing.T) {
	cert := &nvcrev1alpha1.Certification{
		CreationTimestamp: metav1.NewTime(fixedDeadlineTestBase),
		Spec: nvcrev1alpha1.CertificationSpec{
			RunTimeout: "45m",
		},
	}
	d1, ok1, err1 := certificationDeadline(cert)
	require.NoError(t, err1)
	require.True(t, ok1)

	d2, ok2, err2 := certificationDeadline(cert.DeepCopy())
	require.NoError(t, err2)
	require.True(t, ok2)

	want := fixedDeadlineTestBase.Add(45 * time.Minute)
	require.Equal(t, want, d1)
	require.Equal(t, d1, d2)
}

// TestCertificationRunDeadline pins Certification-tier enforcement of
// spec.runTimeout (issue #521): unaffected runs without a deadline, runs that
// finish before the deadline with Execution.Deadline stamped on every child
// Workflow, expiry before the first Workflow, expiry between categories, expiry
// while a child Workflow is still running (backfilling Execution.Deadline and
// waiting for clean termination before failing remaining Pending categories),
// non-recovery of terminal RunDeadlineExceeded Certifications, requeue clamping
// to the deadline, and fail-fast rejection of non-positive runTimeout.
func TestCertificationRunDeadline(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "certification-run-deadline",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input certDeadlineCaseInput
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		elapsed, err := time.ParseDuration(input.Elapsed)
		if err != nil {
			return err
		}
		now := fixedDeadlineTestBase.Add(elapsed)

		cert, cats, objs := buildCertDeadlineFixtures(&input)
		scheme := newFallbackScheme(t)
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&nvcrev1alpha1.Certification{}, &nvcrev1alpha1.Workflow{}).
			Build()
		recorder := events.NewFakeRecorder(50)
		r := &CertificationReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  recorder,
			now:       func() time.Time { return now },
		}

		ctx := context.Background()
		key := client.ObjectKeyFromObject(cert)
		steps := input.Steps
		if len(steps) == 0 {
			steps = []certDeadlineStep{{}}
		}

		outSteps := make([]certDeadlineStepOut, 0, len(steps))
		for _, step := range steps {
			if err := applyCertDeadlineStep(ctx, c, &now, cats, step); err != nil {
				return err
			}
			res, recErr := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			snap, err := snapshotCertDeadlineStep(ctx, c, key, res, recErr)
			if err != nil {
				return err
			}
			outSteps = append(outSteps, snap)
		}

		evts := []string{}
		for len(recorder.Events) > 0 {
			evts = append(evts, <-recorder.Events)
		}

		data, err := json.MarshalIndent(struct {
			Steps  []certDeadlineStepOut `json:"steps"`
			Events []string              `json:"events"`
		}{Steps: outSteps, Events: evts}, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

type certDeadlineCaseInput struct {
	RunTimeout string                             `yaml:"runTimeout"`
	Elapsed    string                             `yaml:"elapsed"`
	Categories int                                `yaml:"categories"`
	Status     *nvcrev1alpha1.CertificationStatus `yaml:"status"`
	Workflows  []certDeadlineWorkflowInput        `yaml:"workflows"`
	Steps      []certDeadlineStep                 `yaml:"steps"`
}

type certDeadlineWorkflowInput struct {
	Name              string `yaml:"name"`
	CategoryIndex     int    `yaml:"categoryIndex"`
	ConditionType     string `yaml:"conditionType"`
	ConditionReason   string `yaml:"conditionReason"`
	SucceededNodesRef string `yaml:"succeededNodesRef"`
	FailedNodesRef    string `yaml:"failedNodesRef"`
}

type certDeadlineStep struct {
	AdvanceClock   string                     `yaml:"advanceClock"`
	UpdateWorkflow *certDeadlineWorkflowInput `yaml:"updateWorkflow"`
}

type deadlineCondSnap struct {
	Type    string `json:"type"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type certDeadlineWfSnap struct {
	Name     string `json:"name"`
	Deadline string `json:"deadline,omitempty"`
}

type certDeadlineCatSnap struct {
	Domain            string `json:"domain"`
	Variant           string `json:"variant"`
	Status            string `json:"status"`
	WorkflowRef       string `json:"workflowRef"`
	SucceededNodesRef string `json:"succeededNodesRef,omitempty"`
	FailedNodesRef    string `json:"failedNodesRef,omitempty"`
}

type certDeadlineStepOut struct {
	RequeueAfter string                `json:"requeueAfter"`
	Error        string                `json:"error,omitempty"`
	Conditions   []deadlineCondSnap    `json:"conditions"`
	Categories   []certDeadlineCatSnap `json:"categories"`
	Workflows    []certDeadlineWfSnap  `json:"workflows"`
}

func buildCertDeadlineFixtures(input *certDeadlineCaseInput) (
	*nvcrev1alpha1.Certification, []nvcrev1alpha1.CertificateCategory, []client.Object,
) {
	allCats := []nvcrev1alpha1.CertificateCategory{
		{Domain: testDomainCommunication, Variant: "nccl-all-gather"},
		{Domain: testDomainCommunication, Variant: testVariantNCCLAllReduce},
		{Domain: testDomainCommunication, Variant: "nccl-alltoall"},
	}
	numCats := input.Categories
	if numCats == 0 {
		numCats = 2
	}
	cats := allCats[:numCats]

	cert := &nvcrev1alpha1.Certification{
		Name:              testCertName,
		Namespace:         testNS,
		UID:               testCertUID,
		CreationTimestamp: metav1.NewTime(fixedDeadlineTestBase),
		Finalizers:        []string{certificationFinalizer},
		Spec: nvcrev1alpha1.CertificationSpec{
			Target: nvcrev1alpha1.TargetSpec{
				NodeSelector: map[string]string{GPUNodeLabel: present},
			},
			Categories: cats,
			RunTimeout: input.RunTimeout,
		},
	}
	if input.Status != nil {
		cert.Status = *input.Status
	}

	node := &corev1.Node{
		Name: testNodeA,
		Labels: map[string]string{
			GPUNodeLabel:        present,
			testGPUProductLabel: testGPUProductH100,
		},
		Spec: corev1.NodeSpec{ProviderID: testProviderIDAWS},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("8"),
				efaResourceName:                       resource.MustParse("32"),
			},
		},
	}

	objs := make([]client.Object, 0, 2+len(input.Workflows))
	objs = append(objs, cert, node)
	for _, w := range input.Workflows {
		wf := &nvcrev1alpha1.Workflow{
			Name:      w.Name,
			Namespace: testNS,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: nvcrev1alpha1.GroupVersion.String(),
				Kind:       testKindCertification,
				Name:       testCertName,
				UID:        testCertUID,
				Controller: new(true),
			}},
		}
		if w.ConditionType != "" {
			wf.Status.Conditions = []metav1.Condition{{
				Type:   w.ConditionType,
				Status: metav1.ConditionTrue,
				Reason: w.ConditionReason,
			}}
		}
		if w.SucceededNodesRef != "" {
			wf.Status.SucceededNodesRef = &corev1.TypedLocalObjectReference{Kind: kindConfigMap, Name: w.SucceededNodesRef}
		}
		if w.FailedNodesRef != "" {
			wf.Status.FailedNodesRef = &corev1.TypedLocalObjectReference{Kind: kindConfigMap, Name: w.FailedNodesRef}
		}
		objs = append(objs, wf)
	}
	return cert, cats, objs
}

func applyCertDeadlineStep(
	ctx context.Context, c client.Client, now *time.Time, cats []nvcrev1alpha1.CertificateCategory, step certDeadlineStep,
) error {
	if step.AdvanceClock != "" {
		adv, err := time.ParseDuration(step.AdvanceClock)
		if err != nil {
			return err
		}
		*now = now.Add(adv)
	}
	if step.UpdateWorkflow == nil {
		return nil
	}
	wfName := step.UpdateWorkflow.Name
	if wfName == "" {
		wfName = WorkflowName(testCertName, cats[step.UpdateWorkflow.CategoryIndex])
	}
	wf := &nvcrev1alpha1.Workflow{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testNS, Name: wfName}, wf); err != nil {
		return err
	}
	wf.Status.Conditions = []metav1.Condition{{
		Type:   step.UpdateWorkflow.ConditionType,
		Status: metav1.ConditionTrue,
		Reason: step.UpdateWorkflow.ConditionReason,
	}}
	if step.UpdateWorkflow.SucceededNodesRef != "" {
		wf.Status.SucceededNodesRef = &corev1.TypedLocalObjectReference{
			Kind: kindConfigMap, Name: step.UpdateWorkflow.SucceededNodesRef,
		}
	}
	if step.UpdateWorkflow.FailedNodesRef != "" {
		wf.Status.FailedNodesRef = &corev1.TypedLocalObjectReference{
			Kind: kindConfigMap, Name: step.UpdateWorkflow.FailedNodesRef,
		}
	}
	return c.Status().Update(ctx, wf)
}

func snapshotCertDeadlineStep(
	ctx context.Context, c client.Client, key client.ObjectKey, res ctrl.Result, recErr error,
) (certDeadlineStepOut, error) {
	current := &nvcrev1alpha1.Certification{}
	if err := c.Get(ctx, key, current); err != nil {
		return certDeadlineStepOut{}, err
	}
	wfs := &nvcrev1alpha1.WorkflowList{}
	if err := c.List(ctx, wfs, client.InNamespace(testNS)); err != nil {
		return certDeadlineStepOut{}, err
	}
	slices.SortFunc(wfs.Items, func(a, b nvcrev1alpha1.Workflow) int {
		return strings.Compare(a.Name, b.Name)
	})

	snap := certDeadlineStepOut{
		RequeueAfter: res.RequeueAfter.String(),
		Conditions:   snapshotTrueConditions(current.Status.Conditions),
		Categories:   []certDeadlineCatSnap{},
		Workflows:    []certDeadlineWfSnap{},
	}
	if recErr != nil {
		snap.Error = recErr.Error()
	}
	for _, cs := range current.Status.CategoryStatuses {
		row := certDeadlineCatSnap{
			Domain: cs.Domain, Variant: cs.Variant, Status: cs.Status,
			WorkflowRef: testNilRef,
		}
		if cs.WorkflowRef != nil {
			row.WorkflowRef = cs.WorkflowRef.Name
		}
		if cs.SucceededNodesRef != nil {
			row.SucceededNodesRef = cs.SucceededNodesRef.Name
		}
		if cs.FailedNodesRef != nil {
			row.FailedNodesRef = cs.FailedNodesRef.Name
		}
		snap.Categories = append(snap.Categories, row)
	}
	for i := range wfs.Items {
		ws := certDeadlineWfSnap{Name: wfs.Items[i].Name}
		if d := wfs.Items[i].Spec.Orchestration.Execution.Deadline; d != nil {
			ws.Deadline = d.UTC().Format(time.RFC3339)
		}
		snap.Workflows = append(snap.Workflows, ws)
	}
	return snap, nil
}

func snapshotTrueConditions(conds []metav1.Condition) []deadlineCondSnap {
	out := []deadlineCondSnap{}
	for _, cond := range conds {
		if cond.Status != metav1.ConditionTrue {
			continue
		}
		out = append(out, deadlineCondSnap{
			Type: cond.Type, Reason: cond.Reason, Message: cond.Message,
		})
	}
	slices.SortFunc(out, func(a, b deadlineCondSnap) int {
		return strings.Compare(a.Type, b.Type)
	})
	return out
}

// TestWorkflowRunDeadline pins Workflow-tier enforcement of
// spec.orchestration.execution.deadline (issue #521): failing running Jobs
// through the timeout/pod-drain path with ReasonRunDeadlineExceeded (never
// retrying them), skipping Pending groups without creating their Jobs, stopping
// before the next repeatCount iteration or diagnose round, failing before
// discovery when already expired, and completing normally before the deadline.
func TestWorkflowRunDeadline(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "workflow-run-deadline",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var input wfDeadlineCaseInput
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		now := fixedDeadlineTestBase
		wf, objs, err := buildWorkflowDeadlineFixtures(&input, now)
		if err != nil {
			return err
		}

		scheme := runtime.NewScheme()
		if err := nvcrev1alpha1.AddToScheme(scheme); err != nil {
			return err
		}
		if err := corev1.AddToScheme(scheme); err != nil {
			return err
		}

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&nvcrev1alpha1.Workflow{}, &nvcrev1alpha1.Job{}).
			WithIndex(&corev1.Pod{}, nodemonitor.PodNVCREJobIndexField, func(obj client.Object) []string {
				pod, ok := obj.(*corev1.Pod)
				if !ok {
					return nil
				}
				if jn, found := pod.Labels[nodemonitor.NVCREJobLabel]; found {
					return []string{jn}
				}
				return nil
			}).
			Build()
		r := &WorkflowReconciler{
			Client:    c,
			APIReader: c,
			Scheme:    scheme,
			Recorder:  events.NewFakeRecorder(50),
			now:       func() time.Time { return now },
		}

		ctx := context.Background()
		key := client.ObjectKeyFromObject(wf)
		passes := max(input.Reconciles, 1)
		var lastRes ctrl.Result
		for range passes {
			lastRes, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if err != nil {
				return err
			}
		}

		out, err := snapshotWorkflowDeadlineOutput(ctx, c, key, lastRes)
		if err != nil {
			return err
		}
		data, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(data) + "\n"
		return nil
	})
}

type wfDeadlineGroupInput struct {
	Name    string   `yaml:"name"`
	Nodes   []string `yaml:"nodes"`
	Phase   string   `yaml:"phase"`
	JobName string   `yaml:"jobName"`
	// OrphanJob creates a Workflow-owned Job for a Pending group without
	// setting JobRef, modelling a Create that landed before the group status
	// write.
	OrphanJob bool `yaml:"orphanJob"`
}

type wfDeadlineCaseInput struct {
	DeadlineOffset    string                 `yaml:"deadlineOffset"`
	MaxConcurrent     int                    `yaml:"maxConcurrent"`
	RetryFailedGroups int                    `yaml:"retryFailedGroups"`
	Iterations        int                    `yaml:"iterations"`
	Diagnose          bool                   `yaml:"diagnose"`
	TotalGroups       int                    `yaml:"totalGroups"`
	Groups            []wfDeadlineGroupInput `yaml:"groups"`
	JobWorkloadExists bool                   `yaml:"jobWorkloadExists"`
	RunningPod        bool                   `yaml:"runningPod"`
	// AwaitingThresholds marks the Running group's Job as Succeeded with
	// configured thresholds but no ValidationFailed condition yet.
	AwaitingThresholds bool `yaml:"awaitingThresholds"`
	Reconciles         int  `yaml:"reconciles"`
}

type wfDeadlineJobSnap struct {
	Name           string   `json:"name"`
	FailedReason   string   `json:"failedReason,omitempty"`
	FailedMessage  string   `json:"failedMessage,omitempty"`
	FailedNodes    []string `json:"failedNodes"`
	WorkloadExists bool     `json:"workloadExists"`
}

type wfDeadlineGroupSnap struct {
	Name    string `json:"name"`
	Phase   string `json:"phase"`
	Retries int    `json:"retries"`
}

type wfDeadlineOut struct {
	RequeueAfter        string                `json:"requeueAfter"`
	Conditions          []deadlineCondSnap    `json:"conditions"`
	CurrentIteration    int                   `json:"currentIteration"`
	CompletedIterations int                   `json:"completedIterations"`
	HasSucceededNodesCM bool                  `json:"hasSucceededNodesRef"`
	HasFailedNodesCM    bool                  `json:"hasFailedNodesRef"`
	Groups              []wfDeadlineGroupSnap `json:"groups"`
	Jobs                []wfDeadlineJobSnap   `json:"jobs"`
}

func buildWorkflowDeadlineFixtures(
	input *wfDeadlineCaseInput, now time.Time,
) (*nvcrev1alpha1.Workflow, []client.Object, error) {
	const ns = testNS
	wf := &nvcrev1alpha1.Workflow{
		Name:       "wf",
		Namespace:  ns,
		UID:        "test-wf-uid",
		Finalizers: []string{workflowFinalizer},
		Spec: nvcrev1alpha1.WorkflowSpec{
			Orchestration: nvcrev1alpha1.OrchestrationSpec{
				Iterations: input.Iterations,
				Execution: nvcrev1alpha1.ExecutionSpec{
					MaxConcurrent:     input.MaxConcurrent,
					RetryFailedGroups: input.RetryFailedGroups,
				},
			},
		},
	}
	if input.DeadlineOffset != "" {
		off, err := time.ParseDuration(input.DeadlineOffset)
		if err != nil {
			return nil, nil, err
		}
		dl := metav1.NewTime(now.Add(off))
		wf.Spec.Orchestration.Execution.Deadline = &dl
	}
	if input.Diagnose {
		wf.Spec.Orchestration.Diagnose = &nvcrev1alpha1.DiagnoseSpec{MinGroupSize: 2}
	}

	objs := []client.Object{}
	if input.TotalGroups > 0 {
		orch, groupObjs := buildWorkflowDeadlineGroups(input, now, ns)
		wf.Status.Orchestration = orch
		objs = append(objs, groupObjs...)
	}
	objs = append(objs, wf)
	return wf, objs, nil
}

func buildWorkflowDeadlineGroups(
	input *wfDeadlineCaseInput, now time.Time, ns string,
) (*nvcrev1alpha1.OrchestrationStatus, []client.Object) {
	orch := &nvcrev1alpha1.OrchestrationStatus{
		TotalNodes:       2,
		NodesPerJob:      1,
		TotalGroups:      input.TotalGroups,
		CurrentIteration: 1,
		Groups:           make([]nvcrev1alpha1.GroupStatus, 0, len(input.Groups)),
	}
	if input.Diagnose {
		orch.Diagnose = &nvcrev1alpha1.DiagnoseStatus{
			Stage: nvcrev1alpha1.DiagnoseStageIntraScreening,
		}
	}
	start := metav1.NewTime(now.Add(-5 * time.Minute))
	objs := []client.Object{}
	for _, g := range input.Groups {
		gs := nvcrev1alpha1.GroupStatus{
			Name:  g.Name,
			Nodes: g.Nodes,
			Phase: nvcrev1alpha1.GroupPhase(g.Phase),
		}
		if g.JobName != "" && !g.OrphanJob {
			gs.JobRef = &nvcrev1alpha1.WorkloadReference{
				APIVersion: nvcrev1alpha1.GroupVersion.String(),
				Kind:       kindJob,
				Name:       g.JobName,
				Namespace:  ns,
			}
			gs.StartTime = &start
		}
		if g.JobName != "" {
			objs = append(objs, buildWorkflowDeadlineJobObjects(g, input, ns)...)
		}
		orch.Groups = append(orch.Groups, gs)
	}
	return orch, objs
}

func buildWorkflowDeadlineJobObjects(g wfDeadlineGroupInput, input *wfDeadlineCaseInput, ns string) []client.Object {
	objs := []client.Object{}
	controller := true
	job := &nvcrev1alpha1.Job{
		Name:      g.JobName,
		Namespace: ns,
		Labels: map[string]string{
			labelManagedBy:              managedByValue,
			"nvcre.nvidia.com/workflow": "wf",
			"nvcre.nvidia.com/group":    g.Name,
		},
	}
	if g.OrphanJob || g.Phase == string(nvcrev1alpha1.GroupRunning) || g.Phase == string(nvcrev1alpha1.GroupSucceeded) || g.Phase == string(nvcrev1alpha1.GroupFailed) {
		// Owner reference is required for adoptOrphanedDeadlineJobs and
		// createOrAdoptJob ownership checks.
		job.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: nvcrev1alpha1.GroupVersion.String(),
			Kind:       testKindWorkflow,
			Name:       "wf",
			UID:        "test-wf-uid",
			Controller: &controller,
		}}
	}
	if input.AwaitingThresholds && g.Phase == string(nvcrev1alpha1.GroupRunning) {
		job.Spec.Thresholds = map[string]string{
			"busBandwidthGBps": "value >= 400",
		}
		job.Status.Conditions = []metav1.Condition{{
			Type:   nvcrev1alpha1.JobSucceeded,
			Status: metav1.ConditionTrue,
			Reason: ReasonWorkloadCompleted,
		}}
	}
	if input.JobWorkloadExists {
		job.Status.WorkloadRef = &nvcrev1alpha1.WorkloadReference{
			APIVersion: "v1",
			Kind:       kindConfigMap,
			Name:       "workload-" + g.JobName,
			Namespace:  ns,
		}
		objs = append(objs, &corev1.ConfigMap{Name: "workload-" + g.JobName, Namespace: ns})
	}
	if g.Phase == string(nvcrev1alpha1.GroupSucceeded) && !input.AwaitingThresholds {
		job.Status.Conditions = []metav1.Condition{{
			Type:   nvcrev1alpha1.JobSucceeded,
			Status: metav1.ConditionTrue,
			Reason: ReasonWorkloadCompleted,
		}}
	}
	if g.Phase == string(nvcrev1alpha1.GroupFailed) {
		job.Status.Conditions = []metav1.Condition{{
			Type:   nvcrev1alpha1.JobFailed,
			Status: metav1.ConditionTrue,
			Reason: ReasonRunDeadlineExceeded,
		}}
	}
	objs = append(objs, job)
	if input.RunningPod && g.Phase == string(nvcrev1alpha1.GroupRunning) {
		objs = append(objs, &corev1.Pod{
			Name:      "pod-" + g.JobName,
			Namespace: ns,
			Labels:    map[string]string{nodemonitor.NVCREJobLabel: g.JobName},
			Status:    corev1.PodStatus{Phase: corev1.PodRunning},
		})
	}
	return objs
}

func snapshotWorkflowDeadlineOutput(
	ctx context.Context, c client.Client, key client.ObjectKey, lastRes ctrl.Result,
) (wfDeadlineOut, error) {
	finalWf := &nvcrev1alpha1.Workflow{}
	if err := c.Get(ctx, key, finalWf); err != nil {
		return wfDeadlineOut{}, err
	}
	jobs := &nvcrev1alpha1.JobList{}
	if err := c.List(ctx, jobs, client.InNamespace(key.Namespace)); err != nil {
		return wfDeadlineOut{}, err
	}
	slices.SortFunc(jobs.Items, func(a, b nvcrev1alpha1.Job) int {
		return strings.Compare(a.Name, b.Name)
	})

	out := wfDeadlineOut{
		RequeueAfter:        lastRes.RequeueAfter.String(),
		Conditions:          snapshotTrueConditions(finalWf.Status.Conditions),
		HasSucceededNodesCM: finalWf.Status.SucceededNodesRef != nil,
		HasFailedNodesCM:    finalWf.Status.FailedNodesRef != nil,
		Groups:              []wfDeadlineGroupSnap{},
		Jobs:                []wfDeadlineJobSnap{},
	}
	if finalWf.Status.Orchestration != nil {
		out.CurrentIteration = finalWf.Status.Orchestration.CurrentIteration
		out.CompletedIterations = finalWf.Status.Orchestration.CompletedIterations
		for _, g := range finalWf.Status.Orchestration.Groups {
			out.Groups = append(out.Groups, wfDeadlineGroupSnap{
				Name: g.Name, Phase: string(g.Phase), Retries: g.Retries,
			})
		}
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		js := wfDeadlineJobSnap{Name: j.Name, FailedNodes: []string{}}
		for _, cond := range j.Status.Conditions {
			if cond.Type == nvcrev1alpha1.JobFailed && cond.Status == metav1.ConditionTrue {
				js.FailedReason = cond.Reason
				js.FailedMessage = cond.Message
			}
		}
		for _, fn := range j.Status.FailedNodes {
			js.FailedNodes = append(js.FailedNodes, fn.Name)
		}
		if j.Status.WorkloadRef != nil {
			cm := &corev1.ConfigMap{}
			err := c.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: j.Status.WorkloadRef.Name}, cm)
			js.WorkloadExists = err == nil && !apierrors.IsNotFound(err)
		}
		out.Jobs = append(out.Jobs, js)
	}
	return out, nil
}
