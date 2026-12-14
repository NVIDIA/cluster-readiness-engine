// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workloadrun

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	trainerv1alpha1 "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/controller"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"
)

// BuildWorkflowSpec renders the Workflow that "nvcrectl workloadrun render" and
// "--dry-run" print. The controller does not call it. The controller has its
// own copy in pkg/controller/workloadrun_controller.go (both now share
// controller.NodesPerJobForScale for scale-based sizing, issue #85), so these
// cases cover the preview only. On-cluster behaviour is covered by
// cmd/integration/testdata/reconcile/workloadrun-*.
//
// Each case records only the fields it is about, instead of the whole spec. The
// whole spec is about 1040 lines, and about 85% of it is the platform override
// block, which cmd/integration/testdata/reconcile/workloadrun-torch already
// records line for line. If these cases recorded it again, then every edit to
// pkg/platform/overrides/workloadrun.yaml or to the catalog _lib files it reads
// would fail all of them, even though none of those edits touch this package.
//
// A case with an error file in place of expected.json pins a spec the builder
// refuses before it renders anything, and the message it refuses it with, so
// that the render path turns away the same specs as the controller.
func TestBuildWorkflowSpec(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "build-workflow-spec",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		// The tags below are json, not yaml. sigs.k8s.io/yaml converts the YAML
		// to JSON and then calls encoding/json, which ignores a yaml tag and
		// leaves an unmatched field at its zero value without reporting an
		// error. With yaml tags, a typo in a key would go unnoticed and would
		// write gpusPerNode: 0 into the expected file.
		var input struct {
			Run           nvcrev1alpha1.WorkloadRun `json:"run"`
			GpusPerNode   int32                     `json:"gpusPerNode"`
			MlnxPerNode   int32                     `json:"mlnxPerNode"`
			EnableMNNVL   bool                      `json:"enableMNNVL"`
			FrameworkType string                    `json:"frameworkType"`
			// Platform and GPUArch bake platform mpirun args into the run
			// first, as "nvcrectl workloadrun render --platform" does.
			Platform string `json:"platform"`
			GPUArch  string `json:"gpuArch"`
		}
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &input); err != nil {
			return err
		}

		if input.Platform != "" {
			applyPlatformMPIArgs(&input.Run, input.Platform, input.GPUArch,
				input.GpusPerNode, input.MlnxPerNode, input.EnableMNNVL, input.FrameworkType)
		}
		got, err := BuildWorkflowSpec(&input.Run, input.GpusPerNode, input.MlnxPerNode,
			input.EnableMNNVL, input.FrameworkType)
		if err != nil {
			return err
		}

		b, err := json.MarshalIndent(project(got), "", "  ")
		if err != nil {
			return err
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

func TestBuildWorkflowSpecPreservesOnlyConflictingTrainerEnv(t *testing.T) {
	run := &nvcrev1alpha1.WorkloadRun{
		Spec: nvcrev1alpha1.WorkloadRunSpec{
			Image: "nvcr.io/nvidia/pytorch:24.01-py3",
			Env: []corev1.EnvVar{
				{Name: "NCCL_DEBUG", Value: "TRACE"},
				{Name: "FI_PROVIDER", Value: "user-provider"},
				{Name: "USER_ONLY", Value: "kept"},
				{Name: "PET_NNODES", Value: "2"},
			},
			Framework: nvcrev1alpha1.FrameworkSpec{
				Torch: &nvcrev1alpha1.TorchFramework{Script: "/workspace/train.py"},
			},
		},
	}
	run.Name = "env-precedence"

	workflow, err := BuildWorkflowSpec(run, 8, 0, false, "torch")
	require.NoError(t, err)

	// The contract is per name, not per patch: a platform patch that sets a name
	// the user also set must carry the user's value, and no patch may carry a
	// user-only name. Both are checked on every patch below.
	//
	// NCCL_DEBUG and FI_PROVIDER are both listed above so the first half cannot
	// pass vacuously. Every platform fragment used to set NCCL_DEBUG, so naming
	// it alone happened to exercise every patch; that is incidental, and the AWS
	// EFA fragment sets FI_PROVIDER and no NCCL_DEBUG. Asserting the union below
	// keeps the override path covered on both kinds of fragment.
	wantUserWins := map[string]string{"NCCL_DEBUG": "TRACE", "FI_PROVIDER": "user-provider"}

	seen := map[string]bool{}
	var checked bool
	for _, override := range workflow.Overrides {
		if override.JobTemplate == nil {
			continue
		}
		var root map[string]any
		require.NoError(t, json.Unmarshal(override.JobTemplate.Raw, &root))
		trainer, ok := nestedOverrideMap(root, "spec", "workload", "trainJob", "trainer")
		if !ok {
			continue
		}
		rawEnv, ok := trainer["env"]
		if !ok {
			continue
		}
		var env []corev1.EnvVar
		envJSON, err := json.Marshal(rawEnv)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(envJSON, &env))
		for _, e := range env {
			want, conflicts := wantUserWins[e.Name]
			if !conflicts {
				continue
			}
			require.Equal(t, want, e.Value,
				"platform patch overwrote the user's %s", e.Name)
			seen[e.Name] = true
		}
		assertNoEnvValue(t, env, "USER_ONLY")
		assertNoEnvValue(t, env, "PET_NNODES")
		checked = true
	}
	require.True(t, checked, "expected a generated platform trainer.env override")

	// Every conflicting name must have been found on some patch. Without this,
	// a fragment that stopped emitting a name would silently empty the loop
	// above and the test would still pass.
	for name := range wantUserWins {
		require.True(t, seen[name],
			"no platform trainer.env patch set %s, so user-env precedence went unchecked for it", name)
	}
}

func nestedOverrideMap(root map[string]any, path ...string) (map[string]any, bool) {
	current := root
	for _, key := range path {
		value, ok := current[key].(map[string]any)
		if !ok {
			return nil, false
		}
		current = value
	}
	return current, true
}

func assertNoEnvValue(t *testing.T, env []corev1.EnvVar, name string) {
	t.Helper()
	for _, got := range env {
		if got.Name == name {
			t.Fatalf("did not expect %s in trainer env: %#v", name, env)
		}
	}
}

// nodeJobName is the name of both the worker replicatedJob and the workload
// container inside a rendered TrainingRuntime. An MPI runtime also holds a
// "launcher" replicatedJob, whose container is likewise named "node".
const nodeJobName = "node"

// projection holds the parts of a rendered WorkflowSpec that these cases check.
type projection struct {
	Trainer         *trainerv1alpha1.Trainer `json:"trainer"`
	TimeoutPerJob   string                   `json:"timeoutPerJob"`
	Iterations      int                      `json:"iterations"`
	DependencyKinds []string                 `json:"dependencyKinds"`
	// Validation records the contents and not only whether the block is
	// present. The exact threshold key is part of it: since issue #52 was
	// fixed, a key must be a threshold-registry key — readWorkloadRun rejects
	// unknown keys and the Job controller fails validation on them — so the
	// exact string decides whether a run is accepted at all.
	Validation *nvcrev1alpha1.ValidationSpec `json:"validation"`
	// WorkerEnv holds "NAME=value" for the worker container of the runtime
	// dependency, which is the container the workload runs in. It records values
	// and not only names, so a case can tell a variable the user asked for apart
	// from a default that has the same name.
	WorkerEnv []string `json:"workerEnv"`
	// LauncherEnv holds the same for the launcher container. Only MPI runtimes
	// render a launcher, so torch and exec cases omit the field. It exists
	// because the fix for issue #68 emits env on both MPI containers, and the
	// worker projection alone cannot see the launcher half regressing.
	LauncherEnv []string `json:"launcherEnv,omitempty"`
	// WorkerVolumeMounts and RuntimeVolumes cover the two halves of an inline
	// config, which a person can remove one at a time.
	WorkerVolumeMounts []string `json:"workerVolumeMounts"`
	RuntimeVolumes     []string `json:"runtimeVolumes"`
	// OverrideCount is the number of overrides, not their contents. The count
	// is enough to catch an override that goes missing, and it does not change
	// when someone edits an override body.
	OverrideCount int `json:"overrideCount"`
	// NetworkAttachments records, per replicatedJob that carries any, the
	// Multus networks annotation and the extended resources networkAttachments
	// requested (issue #400). Omitted when no replicatedJob has an
	// annotation, so cases without attachments are unchanged.
	NetworkAttachments map[string][]string `json:"networkAttachments,omitempty"`
	// GangSchedulerName is the schedulerName injected into pod specs by
	// pkg/platform when GangScheduler is set. Omitted when empty so that cases
	// without gang scheduling do not need to carry a blank field.
	GangSchedulerName string `json:"gangSchedulerName,omitempty"`
	// GangSchedulerJobLabels and GangSchedulerPodLabels hold sorted "key=value"
	// pairs from the worker replicatedJob's Job template metadata and pod
	// template metadata. pkg/platform stamps the queue label at both levels
	// (ADR-076) under gangScheduler.queueLabelKey, kai.scheduler/queue when
	// unset, so recording whole label maps shows which key the queue landed
	// under. They are recorded only when a gang scheduler is configured and
	// omitted otherwise, so cases without gang scheduling do not churn when
	// the runtime's fixed labels change.
	GangSchedulerJobLabels []string `json:"gangSchedulerJobLabels,omitempty"`
	GangSchedulerPodLabels []string `json:"gangSchedulerPodLabels,omitempty"`
	// ImagePullSecretsByJob maps each replicated job in the TrainJob's
	// runtimePatches to the pull secret names its pod spec patch carries, in
	// order. Omitted when no job carries any, so cases without pull secrets
	// do not change.
	ImagePullSecretsByJob map[string][]string `json:"imagePullSecretsByJob,omitempty"`
}

func project(s *nvcrev1alpha1.WorkflowSpec) projection {
	out := projection{
		Iterations:    s.Orchestration.Iterations,
		Validation:    s.Validation,
		OverrideCount: len(s.Overrides),
	}
	if tj := s.JobTemplate.Spec.Workload.TrainJob; tj != nil {
		out.Trainer = tj.Trainer
	}
	if t := s.Orchestration.Execution.TimeoutPerJob; t != nil {
		out.TimeoutPerJob = t.Duration.String()
	}
	for i := range s.Dependencies {
		out.DependencyKinds = append(out.DependencyKinds, dependencyKind(&s.Dependencies[i]))
	}
	out.WorkerEnv, out.WorkerVolumeMounts, out.RuntimeVolumes, out.GangSchedulerName, out.GangSchedulerJobLabels, out.GangSchedulerPodLabels = runtimeWorker(s)
	out.LauncherEnv = runtimeLauncherEnv(s)
	out.ImagePullSecretsByJob = runtimePatchImagePullSecrets(s)
	out.NetworkAttachments = runtimeNetworkAttachments(s)
	return out
}

// runtimeNetworkAttachments projects, for each replicatedJob of the runtime
// dependency whose pod template has a Multus networks annotation, the
// annotation as "networks=<value>" followed by every container resource as
// sorted "<container>:limits/<name>=<qty>" entries.
func runtimeNetworkAttachments(s *nvcrev1alpha1.WorkflowSpec) map[string][]string {
	if len(s.Dependencies) == 0 || len(s.Dependencies[0].Raw) == 0 {
		return nil
	}
	var rt trainerv1alpha1.TrainingRuntime
	if err := json.Unmarshal(s.Dependencies[0].Raw, &rt); err != nil {
		return nil
	}
	out := map[string][]string{}
	for _, rj := range rt.Spec.Template.Spec.ReplicatedJobs {
		pod := rj.Template.Spec.Template
		networks, ok := pod.Annotations["k8s.v1.cni.cncf.io/networks"]
		if !ok {
			continue
		}
		var res []string
		for _, c := range pod.Spec.Containers {
			for name, qty := range c.Resources.Limits {
				res = append(res, c.Name+":limits/"+string(name)+"="+qty.String())
			}
			for name, qty := range c.Resources.Requests {
				res = append(res, c.Name+":requests/"+string(name)+"="+qty.String())
			}
		}
		sort.Strings(res)
		out[rj.Name] = append([]string{"networks=" + networks}, res...)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// dependencyKind reads the Kind out of a dependency's embedded raw resource.
func dependencyKind(d *nvcrev1alpha1.DependencySpec) string {
	var obj struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(d.Raw, &obj); err != nil {
		return ""
	}
	return obj.Kind
}

// runtimeWorker reads the "node" replicatedJob out of the runtime dependency
// and returns its env vars, volume mounts, pod volumes, schedulerName, and the
// gang-scheduler labels on the Job template and pod template metadata. It
// follows one named path rather than searching the document, because a search
// would also find containers the workload does not run in (e.g. an MPI
// launcher).
func runtimeWorker(s *nvcrev1alpha1.WorkflowSpec) (env, mounts, volumes []string, schedulerName string, jobLabels, podLabels []string) {
	if len(s.Dependencies) == 0 || len(s.Dependencies[0].Raw) == 0 {
		return nil, nil, nil, "", nil, nil
	}
	var rt trainerv1alpha1.TrainingRuntime
	if err := json.Unmarshal(s.Dependencies[0].Raw, &rt); err != nil {
		return nil, nil, nil, "", nil, nil
	}
	// Pick the job by name. An MPI runtime holds two jobs, "node" and
	// "launcher", and only "node" runs the worker processes.
	for _, rj := range rt.Spec.Template.Spec.ReplicatedJobs {
		if rj.Name != nodeJobName {
			continue
		}
		schedulerName = rj.Template.Spec.Template.Spec.SchedulerName
		if schedulerName != "" {
			jobLabels = sortedLabelPairs(rj.Template.Labels)
			podLabels = sortedLabelPairs(rj.Template.Spec.Template.Labels)
		}
		pod := rj.Template.Spec.Template.Spec
		for _, v := range pod.Volumes {
			volumes = append(volumes, v.Name)
		}
		for _, c := range pod.Containers {
			if c.Name != nodeJobName {
				continue
			}
			for _, e := range c.Env {
				env = append(env, e.Name+"="+e.Value)
			}
			for _, m := range c.VolumeMounts {
				mounts = append(mounts, m.Name+" at "+m.MountPath)
			}
		}
		return env, mounts, volumes, schedulerName, jobLabels, podLabels
	}
	return nil, nil, nil, "", nil, nil
}

// sortedLabelPairs renders a label map as sorted "key=value" strings, so the
// golden file is stable across map iteration order.
func sortedLabelPairs(labels map[string]string) []string {
	out := make([]string, 0, len(labels))
	for k, v := range labels {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// runtimeLauncherEnv reads the env vars of the "node" container inside the
// "launcher" replicatedJob of the runtime dependency. Only MPI runtimes render
// a launcher, so the result is nil for torch and exec cases. It follows the
// same named path as runtimeWorker rather than searching the document.
func runtimeLauncherEnv(s *nvcrev1alpha1.WorkflowSpec) []string {
	if len(s.Dependencies) == 0 || len(s.Dependencies[0].Raw) == 0 {
		return nil
	}
	var rt trainerv1alpha1.TrainingRuntime
	if err := json.Unmarshal(s.Dependencies[0].Raw, &rt); err != nil {
		return nil
	}
	var env []string
	for _, rj := range rt.Spec.Template.Spec.ReplicatedJobs {
		if rj.Name != "launcher" {
			continue
		}
		for _, c := range rj.Template.Spec.Template.Spec.Containers {
			if c.Name != nodeJobName {
				continue
			}
			for _, e := range c.Env {
				env = append(env, e.Name+"="+e.Value)
			}
		}
		return env
	}
	return nil
}

// runtimePatchImagePullSecrets reads imagePullSecrets out of every replicated
// job patch on the TrainJob's runtimePatches, keyed by job name. Pull secrets
// are applied on the TrainJob, not the runtime, so neither runtimeWorker nor
// runtimeLauncherEnv sees them. It exists because the launcher half of pull
// secrets regressed unseen: SetImagePullSecrets patched only the node job,
// and no projection looked at the launcher patch (issue #455 follow-up).
func runtimePatchImagePullSecrets(s *nvcrev1alpha1.WorkflowSpec) map[string][]string {
	tj := s.JobTemplate.Spec.Workload.TrainJob
	if tj == nil {
		return nil
	}
	var out map[string][]string
	for _, patch := range tj.RuntimePatches {
		if patch.TrainingRuntimeSpec == nil || patch.TrainingRuntimeSpec.Template == nil ||
			patch.TrainingRuntimeSpec.Template.Spec == nil {
			continue
		}
		for _, rj := range patch.TrainingRuntimeSpec.Template.Spec.ReplicatedJobs {
			if rj.Template == nil || rj.Template.Spec == nil || rj.Template.Spec.Template == nil ||
				rj.Template.Spec.Template.Spec == nil {
				continue
			}
			secrets := rj.Template.Spec.Template.Spec.ImagePullSecrets
			if len(secrets) == 0 {
				continue
			}
			if out == nil {
				out = map[string][]string{}
			}
			for _, ref := range secrets {
				out[rj.Name] = append(out[rj.Name], ref.Name)
			}
		}
	}
	return out
}

// TestValidateExecFramework drives golden-file cases for validateExecFramework.
// Each case provides a WorkloadRunSpec in input.yaml and expects a JSON object
// with a single "error" key — null on success or the error message on failure.
func TestValidateExecFramework(t *testing.T) {
	p := testutil.TestCaseParser{
		Subdir:         "validate-exec-framework",
		ExpectedSuffix: testutil.SuffixJSON,
	}
	p.TestDir(t, func(tc *testutil.TestCase) error {
		var spec nvcrev1alpha1.WorkloadRunSpec
		if err := yaml.Unmarshal([]byte(tc.Inputs["input.yaml"]), &spec); err != nil {
			return err
		}

		err := validateExecFramework(&spec, "test-wr")

		var result struct {
			Error any `json:"error"`
		}
		if err != nil {
			result.Error = err.Error()
		}

		b, marshalErr := json.MarshalIndent(result, "", "  ")
		if marshalErr != nil {
			return marshalErr
		}
		tc.Actual = string(b) + "\n"
		return nil
	})
}

// TestBuildWorkflowSpecKeepsExplicitZeroGPURequest pins that the render path
// agrees with the controller about an explicit zero on a custom GPU resource.
//
// The cases above deliberately omit the platform override block, so none of
// them sees this. It needs its own test because the render path and the
// controller each build their own OverrideConfig: they resolve the effective
// request with the same helper but wire it in separately, so one can be fixed
// and the other left behind, and the only symptom would be "nvcrectl
// workloadrun render" disagreeing with what the cluster does. The controller
// half is pinned by TestWorkloadRunOverrideKeepsExplicitZeroGPURequest.
func TestBuildWorkflowSpecKeepsExplicitZeroGPURequest(t *testing.T) {
	const customRes = "nvidia.com/mig-1g.10gb"
	zero := resource.MustParse("0")

	run := &nvcrev1alpha1.WorkloadRun{
		Name: "wr-zero-gpu", Namespace: "default",
		Spec: nvcrev1alpha1.WorkloadRunSpec{
			Image:           "nvcr.io/nvidia/pytorch:26.01-py3",
			NumNodes:        2,
			GpusPerNode:     new(int32(8)),
			GpuResourceName: ptr.To(customRes),
			Resources: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceName(customRes): zero},
				Requests: corev1.ResourceList{corev1.ResourceName(customRes): zero},
			},
			Framework: nvcrev1alpha1.FrameworkSpec{
				MPI: &nvcrev1alpha1.MPIFramework{
					MpirunPath: "/usr/local/mpi/bin/mpirun",
					Binary:     "/usr/local/bin/all_reduce_perf_mpi",
				},
			},
		},
	}

	ws, err := BuildWorkflowSpecForFabric(run, 8, 0, false, "mpi", controller.FabricResolution{})
	require.NoError(t, err)

	var deps string
	for _, o := range ws.Overrides {
		w, err := json.Marshal(o.When)
		require.NoError(t, err)
		if !strings.Contains(string(w), "rtxpro6000") || !strings.Contains(string(w), `"aws"`) {
			continue
		}
		for _, d := range o.Dependencies {
			deps += string(d.Raw)
		}
	}
	require.NotEmpty(t, deps,
		"no AWS RTX PRO 6000 override rendered; the arm or its when clause moved")

	require.Contains(t, deps, `"`+customRes+`":"0"`,
		"render must keep an explicit zero, as the controller does")
	require.NotContains(t, deps, `"`+customRes+`":"8"`,
		"the rank fallback leaked into the rendered GPU resource request")
}
