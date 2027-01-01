// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workloadrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/NVIDIA/cluster-readiness-engine/pkg/kubeconfig"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigyaml "sigs.k8s.io/yaml"

	trainerv1alpha1 "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/bundle"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/catalog"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/cluster"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/controller"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/gpu"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/noderesults"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/platform"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/render"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/report"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/setup"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/threshold"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/workload"
)

const (
	outputJSON   = "json"
	defaultNS    = "default"
	statusFailed = "Failed"

	// nvcreAPIVersion is the apiVersion string used for rendered nvcre.nvidia.com
	// resources (Job, WorkloadRun, etc.).
	nvcreAPIVersion = "nvcre.nvidia.com/v1alpha1"
)

// resolveWRTimeout turns a user-supplied timeoutPerJob into a duration, falling
// back to the WorkloadRun default. An unparseable value falls back too rather
// than leaving the Job unbounded, which is what used to happen silently.
func resolveWRTimeout(v string) *metav1.Duration {
	if v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return &metav1.Duration{Duration: d}
		}
	}
	d, err := time.ParseDuration(catalog.DefaultWorkloadRunTimeoutPerJob)
	if err != nil {
		return nil
	}
	return &metav1.Duration{Duration: d}
}

// derefString returns the pointed-to string, or "" for nil.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// NewCommand returns the "workloadrun" cobra command.
func NewCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workloadrun",
		Short: "WorkloadRun management commands",
	}
	cmd.AddCommand(newWorkloadRunRenderCommand())
	cmd.AddCommand(newWorkloadRunRunCommand())
	cmd.AddCommand(newWorkloadRunReportCommand())
	cmd.AddCommand(newWorkloadRunStatusCommand())
	cmd.AddCommand(newWorkloadRunCancelCommand())
	return cmd
}

// --- render ---

func newWorkloadRunRenderCommand() *cobra.Command {
	var outputFormat string
	var platformFlag string
	var gpuArchFlag string
	var fabricFlag string
	var dryRun bool

	configFlags := kubeconfig.NewConfigFlags(true)
	configFlags.Namespace = nil

	cmd := &cobra.Command{
		Use:   "render [flags] <workloadrun.yaml>",
		Short: "Render the Workflow that would be created from a WorkloadRun",
		Long: `Reads a WorkloadRun YAML and renders the Workflow that the controller would create,
including auto-generated TrainingRuntime, ConfigMap, platform overrides, and NCCL env vars.

Use --platform to simulate platform-specific overrides offline.
Use --gpu-arch to set the GPU architecture offline (e.g. a DRA-only GPU stack whose nodes carry no nvidia.com/gpu.product label); it wins over the nodeSelector-derived value when set and cannot be combined with --dry-run, which detects the architecture from real nodes.
Use --dry-run to discover real nodes from the cluster and apply overrides based on actual platform and GPU.
Combining --platform with --dry-run overrides the detected platform while still using real nodes.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if dryRun {
				return runWorkloadRunRenderDryRun(args[0], outputFormat, platformFlag, gpuArchFlag, fabricFlag, configFlags)
			}
			return runWorkloadRunRender(args[0], outputFormat, platformFlag, gpuArchFlag, fabricFlag)
		},
	}

	cmd.Flags().StringVar(&outputFormat, "output", "yaml", "Output format: yaml or json")
	cmd.Flags().StringVar(&platformFlag, "platform", "",
		"Simulate platform for override matching ("+platform.NamesList()+")")
	cmd.Flags().StringVar(&gpuArchFlag, "gpu-arch", "",
		"GPU architecture for offline render; wins over target.nodeSelector's nvidia.com/gpu.product label")
	cmd.Flags().StringVar(&fabricFlag, "fabric", "",
		"Network fabric to render for ("+controller.FabricNamesList()+"); wins over spec.fabric")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false,
		"Connect to cluster, discover real nodes, and render with actual platform/GPU detection")
	configFlags.AddFlags(cmd.Flags())

	return cmd
}

func runWorkloadRunRender(file, outputFormat, platformFlag, gpuArchFlag, fabricFlag string) error {
	if err := platform.ValidateFlag(platformFlag); err != nil {
		return err
	}
	gpuArch, err := catalog.ParseGPUArchFlag(gpuArchFlag)
	if err != nil {
		return err
	}
	fabricOverride, err := controller.ParseFabricFlag(fabricFlag)
	if err != nil {
		return err
	}

	run, err := readWorkloadRun(file)
	if err != nil {
		return err
	}
	if fabricOverride != "" {
		run.Spec.Fabric = fabricOverride
	}

	// --gpu-arch wins over the nodeSelector-derived value when set; a
	// DRA-only platform carries no nvidia.com/gpu.product label on real
	// nodes, so offline render has no other way to resolve architecture.
	if gpuArch == "" && run.Spec.Target != nil {
		gpuArch = gpu.ParseProduct(run.Spec.Target.NodeSelector["nvidia.com/gpu.product"])
	}
	if gpuArch == "" {
		return fmt.Errorf("cannot determine GPU architecture: pass --gpu-arch or set nvidia.com/gpu.product in target.nodeSelector")
	}
	// Offline there is no cluster to detect the fabric from: spec.fabric (or
	// --fabric) when set, otherwise the default for --platform (ADR-110).
	fabric, err := controller.OfflineFabric(run.Spec.Fabric, platformFlag, gpuArch)
	if err != nil {
		return fmt.Errorf("fabric: %w", err)
	}

	// Resolve hardware defaults from the catalog. Platform comes from --platform
	// (used later for override matching); when absent, only architecture defaults
	// apply at template-render time.
	nd := catalog.GPUDefaults(gpuArch, platformFlag)
	gpusPerNode := nd.GpusPerNode
	mlnxPerNode := nd.MlnxPerNode
	if run.Spec.GpusPerNode != nil {
		gpusPerNode = *run.Spec.GpusPerNode
	}
	if run.Spec.MlnxPerNode != nil {
		mlnxPerNode = *run.Spec.MlnxPerNode
	}
	// --gpu-arch is validated against gpu-defaults.yaml; an architecture from
	// the nodeSelector is not, so say when the catalog had no node shape for
	// it, with the resolved counts (ADR-094).
	if msg := controller.GPUArchFallbackMessage(gpuArch, gpusPerNode, mlnxPerNode,
		controller.GPUArchFieldHintWorkloadRun); msg != "" {
		_, _ = fmt.Fprintln(os.Stderr, msg)
	}

	enableMNNVL := controller.DefaultEnableMNNVL(gpuArch)
	if run.Spec.EnableMNNVL != nil {
		enableMNNVL = *run.Spec.EnableMNNVL
	}

	// Determine framework type.
	frameworkType := controller.FrameworkExec
	if run.Spec.Framework.Torch != nil {
		frameworkType = controller.FrameworkTorch
	} else if run.Spec.Framework.MPI != nil {
		frameworkType = controller.FrameworkMPI
	}
	if err := validateExecFramework(&run.Spec, run.Name); err != nil {
		return err
	}

	// Bake platform mpirun args into the spec before the job template is
	// built, exactly as the controller does at reconcile time.
	if platformFlag != "" {
		applyPlatformMPIArgsForFabric(run, platformFlag, gpuArch,
			gpusPerNode, mlnxPerNode, enableMNNVL, frameworkType, fabric)
	}

	// Build WorkflowSpec.
	workflowSpec, err := BuildWorkflowSpecForFabric(run, gpusPerNode, mlnxPerNode, enableMNNVL, frameworkType, fabric)
	if err != nil {
		return err
	}

	// If platform specified, apply overrides using synthetic nodes.
	if platformFlag != "" {
		nodes := loadSyntheticNodes(platformFlag, gpuArch)
		orch := &nvcrev1alpha1.OrchestrationStatus{
			DetectedPlatform:        platformFlag,
			DetectedGPUArchitecture: gpuArch,
		}
		octx := controller.BuildOverrideContext(workflowSpec, orch, nodes, fabric.Fabric)
		if _, overrideErr := controller.ApplyOverridesWithTracking(workflowSpec, octx); overrideErr != nil {
			return fmt.Errorf("applying overrides: %w", overrideErr)
		}
		workflowSpec.Overrides = nil

		// BuildWorkflowSpec already ran ValidateWRPlacement, but that was the
		// pre-override spec and it only sees testScale. An override can set
		// orchestration.topology.strictDomain directly, so the resolved spec
		// needs the lower-tier check too. Without --platform the overrides stay
		// conditional and the output is a template, so there is nothing resolved
		// to check and the controller performs it on the target instead.
		if err := controller.ValidatePlacement(&workflowSpec.Orchestration); err != nil {
			return err
		}

		// The construction-time merge inside BuildWorkflowSpec ran before
		// these overrides, so it is the resolved spec that has to satisfy
		// both contracts: the workload labels an override may have rewritten,
		// and the gang-scheduling intent. Offline render never reaches an API
		// server, so this is the only thing standing between an override and
		// a rendered Workflow carrying labels the cluster will reject.
		//
		// Without --platform the overrides are still conditional and the
		// output is a template, so it keeps spec.gangScheduler unchecked and
		// resolution on a target performs this check instead.
		if err := platform.ValidateResolvedJobTemplate(
			&workflowSpec.JobTemplate.Spec, workflowSpec.Dependencies, workflowSpec.GangScheduler,
			platform.WorkloadRunWorkloadLabelsPath); err != nil {
			return err
		}
	}

	// Build output Workflow.
	workflow := &nvcrev1alpha1.Workflow{
		APIVersion: nvcreAPIVersion,
		Kind:       "Workflow",
		Name:       run.Name,
		Namespace:  run.Namespace,
		Labels: map[string]string{
			"app.kubernetes.io/managed-by":  "nvcre",
			"nvcre.nvidia.com/workload-run": run.Name,
		},
		Annotations: map[string]string{
			"nvcrectl.nvidia.com/detected-gpu-architecture": gpuArch,
		},
		Spec: *workflowSpec,
	}

	if platformFlag != "" {
		workflow.Annotations["nvcrectl.nvidia.com/detected-platform"] = platformFlag
	}
	if fabric.Surface && fabric.Fabric != "" {
		workflow.Annotations[render.DetectedFabricAnnotation] = fabric.Fabric
	}

	switch outputFormat {
	case outputJSON:
		data, _ := json.MarshalIndent(workflow, "", "  ")
		fmt.Println(string(data))
	default:
		data, _ := sigyaml.Marshal(workflow)
		fmt.Print(string(data))
	}
	return nil
}

// BuildWorkflowSpec constructs a WorkflowSpec from a WorkloadRun
// (shared logic between controller and CLI).
//
// It returns an error when the workload-object labels cannot be composed —
// for example when workloadMetadata names the gang scheduler's queue key with
// a different queue than gangScheduler configures.
func BuildWorkflowSpec(
	run *nvcrev1alpha1.WorkloadRun,
	gpusPerNode, mlnxPerNode int32, enableMNNVL bool, frameworkType string,
) (*nvcrev1alpha1.WorkflowSpec, error) {
	// No fabric is resolved here, so spec.fabric, when set, is the one the
	// user's when.fabric matchers settle against.
	return BuildWorkflowSpecForFabric(run, gpusPerNode, mlnxPerNode, enableMNNVL, frameworkType,
		controller.FabricResolution{Fabric: string(run.Spec.Fabric)})
}

// BuildWorkflowSpecForFabric is BuildWorkflowSpec with the resolved fabric
// (ADR-110), whose EFA device count the platform overrides render. The
// user's when.fabric matchers are settled here when spec.fabric is set; the
// rest of override matching happens where the overrides are applied.
func BuildWorkflowSpecForFabric(
	run *nvcrev1alpha1.WorkloadRun,
	gpusPerNode, mlnxPerNode int32, enableMNNVL bool, frameworkType string, fabric controller.FabricResolution,
) (*nvcrev1alpha1.WorkflowSpec, error) {
	spec := &run.Spec

	// Same check the controller runs, so an offline render refuses the same
	// specs the cluster would rather than previewing one that cannot run.
	if err := controller.ValidateWRPlacement(spec.Orchestration); err != nil {
		return nil, err
	}
	if err := platform.ValidateWorkloadVolumes(spec.Volumes, spec.VolumeMounts, frameworkType, spec.Config != nil); err != nil {
		return nil, err
	}
	if err := platform.ValidateWorkloadInitContainers(spec.InitContainers); err != nil {
		return nil, err
	}

	// Build merged env vars.
	baseEnv := platform.BaseNCCLEnvVars(enableMNNVL)
	mergedEnv := platform.MergeEnvVars(baseEnv, spec.Env)

	// Collect volumes and mounts, injecting config volume if needed.
	volumes := append([]corev1.Volume{}, spec.Volumes...)
	volumeMounts := append([]corev1.VolumeMount{}, spec.VolumeMounts...)
	if spec.Config != nil {
		configMapName := fmt.Sprintf("%s-config", run.Name)
		if spec.Config.ConfigMapRef != nil {
			configMapName = spec.Config.ConfigMapRef.Name
		}
		defaultMode := int32(0755)
		volumes = append(volumes, corev1.Volume{
			Name: platform.ConfigVolumeName,
			ConfigMap: &corev1.ConfigMapVolumeSource{
				Name:        configMapName,
				DefaultMode: &defaultMode,
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      platform.ConfigVolumeName,
			MountPath: platform.ConfigMountPath,
		})
	}

	gpuResourceName := derefString(spec.GpuResourceName)
	gpuRes := platform.ResolveGPUResourceName(gpuResourceName)
	effectiveGPUs := platform.EffectiveGPURequest(spec.Resources, gpusPerNode, gpuRes)
	procPerNode := effectiveGPUs
	if procPerNode <= 0 {
		procPerNode = gpusPerNode
	}

	// Build runtime dependency.
	rtCfg := platform.RuntimeConfig{
		EntryName:       run.Name,
		Image:           spec.Image,
		NodesPerJob:     controller.NodesPerJobForScale(spec.Orchestration, spec.NumNodes),
		GpusPerNode:     procPerNode,
		GpuResourceName: gpuResourceName,
		Env:             mergedEnv,
		Volumes:         volumes,
		VolumeMounts:    volumeMounts,
		InitContainers:  spec.InitContainers,
		Resources:       spec.Resources,
	}
	if spec.GangScheduler != nil {
		rtCfg.GangSchedulerName = spec.GangScheduler.SchedulerName
		rtCfg.GangSchedulerQueue = spec.GangScheduler.Queue
		rtCfg.GangSchedulerQueueLabelKey = spec.GangScheduler.QueueLabelKey
	}

	var runtimeDep nvcrev1alpha1.DependencySpec
	switch frameworkType {
	case controller.FrameworkTorch:
		runtimeDep = platform.BuildTorchRuntime(rtCfg)
	case controller.FrameworkMPI:
		runtimeDep = platform.BuildMPIRuntime(rtCfg)
	default:
		runtimeDep = platform.BuildExecRuntime(rtCfg)
	}

	deps := []nvcrev1alpha1.DependencySpec{runtimeDep}

	if spec.Config != nil && len(spec.Config.Inline) > 0 {
		deps = append(deps, buildWRCLIConfigMapDep(run.Name, spec.Config.Inline))
	}

	// Build JobTemplate.
	jobTemplate := buildCLIJobTemplate(run, frameworkType, procPerNode, mergedEnv)

	// Build OrchestrationSpec.
	orch := &nvcrev1alpha1.OrchestrationSpec{
		Target:     spec.Target,
		Iterations: 1,
	}
	if spec.Orchestration != nil {
		if spec.Orchestration.RepeatCount != nil {
			orch.Iterations = int(*spec.Orchestration.RepeatCount)
		}
		orch.Placement = spec.Orchestration.Placement
		switch spec.Orchestration.TestScale {
		case "intra-rack":
			// TopologyKey is set by platform override (workloadrun.yaml)
			// to the platform's physical rack label.
			orch.Topology = &nvcrev1alpha1.TopologySpec{
				StrictDomain: true,
			}
		}
		exec := nvcrev1alpha1.ExecutionSpec{}
		if spec.Orchestration.MaxConcurrent != nil {
			exec.MaxConcurrent = int(*spec.Orchestration.MaxConcurrent)
		}
		exec.TimeoutPerJob = resolveWRTimeout(spec.Orchestration.TimeoutPerJob)
		orch.Execution = exec
	}
	// A WorkloadRun with no orchestration block still needs a bound.
	if orch.Execution.TimeoutPerJob == nil {
		orch.Execution.TimeoutPerJob = resolveWRTimeout("")
	}

	// Build platform overrides.
	overrideCfg := platform.OverrideConfig{
		EntryName:         run.Name,
		NodesPerJob:       controller.NodesPerJobForScale(spec.Orchestration, spec.NumNodes),
		GpusPerNode:       procPerNode,
		GpuRequestPerNode: effectiveGPUs,
		GpuResourceName:   gpuResourceName,
		MlnxPerNode:       mlnxPerNode,
		NicResourceName:   derefString(spec.NicResourceName),
		Fabric:            fabric.Surfaced(),
		EFAPerNode:        fabric.EFAPerNode,
		EnableMNNVL:       enableMNNVL,
		FrameworkType:     frameworkType,
		UserEnv:           spec.Env,
	}
	wrOverrides := platform.BuildOverrides(overrideCfg)

	// networkAttachments go on the runtime and into every platform override
	// patch that requests the same resource, as in the controller, so the
	// overrides applied after this (here with --platform, or by the Workflow
	// controller) add to the request instead of replacing it. The user's
	// spec.overrides are appended untouched and still win.
	if err := platform.ApplyNetworkAttachmentsToDependencies(deps, spec.NetworkAttachments); err != nil {
		return nil, err
	}
	if err := platform.ApplyNetworkAttachmentsToOverrides(wrOverrides, spec.NetworkAttachments); err != nil {
		return nil, err
	}

	overrides := make([]nvcrev1alpha1.OverrideSpec, 0, len(wrOverrides)+len(spec.Overrides))
	for _, o := range wrOverrides {
		overrides = append(overrides, o.OverrideSpec)
	}
	// The user's when.fabric matchers are settled as the controller settles
	// them (ADR-110), so a render that sets spec.fabric (or --fabric) emits a
	// Workflow the Workflow controller cannot re-decide from its nodes. No
	// nodes are passed: the offline render has none, and the dry-run applies
	// every override against its resolved fabric right after this.
	overrides = append(overrides, controller.SettleUserFabricOverrides(spec, false, fabric)...)

	workflowSpec := &nvcrev1alpha1.WorkflowSpec{
		JobTemplate:   *jobTemplate,
		Orchestration: *orch,
		Dependencies:  deps,
		Overrides:     overrides,
	}

	if len(spec.Thresholds) > 0 {
		workflowSpec.Validation = &nvcrev1alpha1.ValidationSpec{
			Performance: &nvcrev1alpha1.PerformanceValidationSpec{
				Enabled: true,
				Thresholds: &nvcrev1alpha1.ThresholdSpec{
					Thresholds: spec.Thresholds,
				},
			},
		}
	}

	if err := platform.ApplyWorkloadRunScheduling(
		workflowSpec, spec.GangScheduler, spec.WorkloadMetadata); err != nil {
		return nil, err
	}

	return workflowSpec, nil
}

// applyPlatformMPIArgs bakes platform-override mpirun args into the run spec
// before the job template is built, mirroring applyWRPreTemplateOverrides in
// the controller reconcile path. Without this the render preview would omit
// the platform transport pins (e.g. the AWS GB300 RoCE --mca args) that the
// controller prepends on a live cluster. No-op for non-MPI frameworks.
func applyPlatformMPIArgs(
	run *nvcrev1alpha1.WorkloadRun, platformName, gpuArch string,
	gpusPerNode, mlnxPerNode int32, enableMNNVL bool, frameworkType string,
) {
	// Without a resolved fabric, take the platform default, as offline
	// render does for a WorkloadRun that sets no spec.fabric.
	fabric, err := controller.OfflineFabric(run.Spec.Fabric, platformName, gpuArch)
	if err != nil {
		fabric = controller.FabricResolution{Fabric: string(run.Spec.Fabric)}
	}
	applyPlatformMPIArgsForFabric(run, platformName, gpuArch, gpusPerNode, mlnxPerNode, enableMNNVL, frameworkType, fabric)
}

// applyPlatformMPIArgsForFabric is applyPlatformMPIArgs with the resolved
// fabric (ADR-110), which picks between the AWS GB300 RoCE transport pins and
// the EFA transport env.
func applyPlatformMPIArgsForFabric(
	run *nvcrev1alpha1.WorkloadRun, platformName, gpuArch string,
	gpusPerNode, mlnxPerNode int32, enableMNNVL bool, frameworkType string, fabric controller.FabricResolution,
) {
	if run.Spec.Framework.MPI == nil {
		return
	}
	wrOverrides := platform.BuildOverrides(platform.OverrideConfig{
		EntryName:   run.Name,
		NodesPerJob: controller.NodesPerJobForScale(run.Spec.Orchestration, run.Spec.NumNodes),
		GpusPerNode: gpusPerNode,
		// This path renders mpiArgs and env only, and it reads the raw
		// per-node count rather than the effective request, so the two stay
		// equal here and the rendered resource block is unchanged.
		GpuRequestPerNode: gpusPerNode,
		GpuResourceName:   derefString(run.Spec.GpuResourceName),
		MlnxPerNode:       mlnxPerNode,
		NicResourceName:   derefString(run.Spec.NicResourceName),
		Fabric:            fabric.Surfaced(),
		EFAPerNode:        fabric.EFAPerNode,
		EnableMNNVL:       enableMNNVL,
		FrameworkType:     frameworkType,
		UserEnv:           run.Spec.Env,
	})
	octx := controller.OverrideContext{
		Platform:        platformName,
		GPUArchitecture: gpuArch,
		Fabric:          fabric.Fabric,
	}
	controller.ApplyWRPreTemplateOverrides(&run.Spec, wrOverrides, octx)
}

// validateExecFramework returns an error when the exec framework is implied
// (neither Torch nor MPI is set) but spec.Framework.Exec is nil, which would
// cause a nil-pointer dereference inside buildCLIJobTemplate.
func validateExecFramework(spec *nvcrev1alpha1.WorkloadRunSpec, name string) error {
	if spec.Framework.Torch == nil && spec.Framework.MPI == nil && spec.Framework.Exec == nil {
		return fmt.Errorf("workloadrun %s: exec framework selected but spec.framework.exec is nil", name)
	}
	return nil
}

// buildCLIJobTemplate mirrors the controller's buildJobTemplate. env is the
// merged env the runtime containers get; MPI forwards it to the ranks with -x.
func buildCLIJobTemplate(
	run *nvcrev1alpha1.WorkloadRun, frameworkType string, gpusPerNode int32, env []corev1.EnvVar,
) *nvcrev1alpha1.JobTemplateSpec {
	spec := &run.Spec

	var command []string
	var args []string

	switch frameworkType {
	case controller.FrameworkTorch:
		torch := spec.Framework.Torch
		command = []string{"torchrun"}
		if torch.Module != "" {
			args = append([]string{"-m", torch.Module}, torch.Args...)
		} else {
			args = append([]string{torch.Script}, torch.Args...)
		}
	case controller.FrameworkMPI:
		mpi := spec.Framework.MPI
		command = []string{"timeout", "3600", mpi.MpirunPath}
		args = slices.Concat(
			[]string{
				"-N", fmt.Sprintf("%d", gpusPerNode),
				"--allow-run-as-root",
				"--mca", "plm_rsh_args",
				"-o StrictHostKeyChecking=no -o ConnectionAttempts=10",
			},
			platform.MPIEnvArgs(env, mpi.MpiArgs),
			mpi.MpiArgs,
			[]string{mpi.Binary},
			mpi.Args,
		)
	default:
		exec := spec.Framework.Exec
		command = exec.Command
		args = exec.Args
	}

	trainJobSpec := &trainerv1alpha1.TrainJobSpec{
		RuntimeRef: trainerv1alpha1.RuntimeRef{
			Name: fmt.Sprintf("%s-runtime", run.Name),
			Kind: func() *string { s := "TrainingRuntime"; return &s }(),
		},
		Trainer: &trainerv1alpha1.Trainer{
			Image:          &spec.Image,
			Command:        command,
			Args:           args,
			NumNodes:       new(controller.NodesPerJobForScale(spec.Orchestration, spec.NumNodes)),
			NumProcPerNode: &gpusPerNode,
		},
	}

	// MPI runs have a launcher replicated job that must be pinned and
	// tolerated like the workers; mirrors buildJobTemplate in the
	// controller reconcile path (issue #175 UAT). Pull secrets are applied
	// to every registered job, so the launcher has to be registered before
	// SetImagePullSecrets runs.
	if frameworkType == controller.FrameworkMPI {
		workload.EnsureLauncherTarget(trainJobSpec)
	}

	workload.SetImagePullSecrets(trainJobSpec, spec.ImagePullSecrets)

	jobSpec := nvcrev1alpha1.JobSpec{
		Workload: nvcrev1alpha1.WorkloadSpec{
			TrainJob: trainJobSpec,
		},
		NodeHealthMonitor: &nvcrev1alpha1.NodeHealthMonitor{
			CEL: &nvcrev1alpha1.CELNodeHealthCheck{
				Expression: "node.spec.unschedulable == true",
			},
		},
	}

	if spec.GoodputMeasurement != nil {
		jobSpec.GoodputMeasurement = spec.GoodputMeasurement
	}
	if spec.BandwidthMeasurement != nil {
		jobSpec.BandwidthMeasurement = spec.BandwidthMeasurement
	}

	return &nvcrev1alpha1.JobTemplateSpec{Spec: jobSpec}
}

func buildWRCLIConfigMapDep(name string, data map[string]string) nvcrev1alpha1.DependencySpec {
	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":   fmt.Sprintf("%s-config", name),
			"labels": map[string]any{"app": name},
		},
		"data": data,
	}
	raw, _ := json.Marshal(cm)
	return nvcrev1alpha1.DependencySpec{
		Raw: raw,
	}
}

// runWorkloadRunRenderDryRun connects to a live cluster to discover
// real nodes, detect platform/GPU, and render with actual overrides.
//
// platformFlag (--platform) wins over node-based platform detection when set,
// so a target whose providerID detects as another platform (for example
// metal3:// resolving to mistral) can still be rendered as the intended one.
// The effective platform is used everywhere the detected one would be:
// catalog defaults, NIC resource detection, MPI override baking, override
// matching, the printed status, and the recorded annotations.
func runWorkloadRunRenderDryRun(
	file, outputFormat, platformFlag, gpuArchFlag, fabricFlag string, configFlags *kubeconfig.ConfigFlags,
) error {
	if gpuArchFlag != "" {
		return errors.New("--dry-run detects the GPU architecture from cluster nodes; cannot combine with --gpu-arch")
	}
	if err := platform.ValidateFlag(platformFlag); err != nil {
		return err
	}
	fabricOverride, err := controller.ParseFabricFlag(fabricFlag)
	if err != nil {
		return err
	}

	run, err := readWorkloadRun(file)
	if err != nil {
		return err
	}
	if fabricOverride != "" {
		run.Spec.Fabric = fabricOverride
	}

	ctx := context.Background()
	c, err := render.NewK8sClient(configFlags)
	if err != nil {
		return fmt.Errorf("build client: %w", err)
	}

	nodes, gpuProduct, nodeErr := cluster.DiscoverGPUNodes(ctx, c, run.Spec.Target)
	if nodeErr != nil {
		return nodeErr
	}

	detectedPlatform := controller.DetectPlatform(nodes)
	effectivePlatform := detectedPlatform
	if platformFlag != "" {
		effectivePlatform = platformFlag
	}
	gpuArch := controller.DetectGPUArchitecture(nodes)
	nd := catalog.GPUDefaults(gpuArch, effectivePlatform)
	gpusPerNode := nd.GpusPerNode
	mlnxPerNode := nd.MlnxPerNode
	if run.Spec.GpusPerNode != nil {
		gpusPerNode = *run.Spec.GpusPerNode
	}
	if run.Spec.MlnxPerNode != nil {
		mlnxPerNode = *run.Spec.MlnxPerNode
	}
	// The discovered architecture bypasses --gpu-arch validation, so say when
	// the catalog had no node shape for it, with the resolved counts, as the
	// controller does (ADR-094).
	if msg := controller.GPUArchFallbackMessage(gpuArch, gpusPerNode, mlnxPerNode,
		controller.GPUArchFieldHintWorkloadRun); msg != "" {
		_, _ = fmt.Fprintln(os.Stderr, msg)
	}
	enableMNNVL := controller.DefaultEnableMNNVL(gpuArch)
	if run.Spec.EnableMNNVL != nil {
		enableMNNVL = *run.Spec.EnableMNNVL
	}

	platformNote := ""
	if platformFlag != "" && platformFlag != detectedPlatform {
		platformNote = fmt.Sprintf("; --platform overrides detected %s", detectedPlatform)
	}
	_, _ = fmt.Fprintf(os.Stderr,
		"Discovered %d nodes: %s (%s on %s%s)\n",
		len(nodes), gpuProduct, gpuArch, effectivePlatform, platformNote)

	frameworkType := controller.FrameworkExec
	if run.Spec.Framework.Torch != nil {
		frameworkType = controller.FrameworkTorch
	} else if run.Spec.Framework.MPI != nil {
		frameworkType = controller.FrameworkMPI
	}
	if err := validateExecFramework(&run.Spec, run.Name); err != nil {
		return err
	}

	// NIC resource auto-detection (ADR-075), mirroring the WorkloadRun
	// controller: the field always wins; when it is unset on an on-prem
	// GB200/GB300 or x86 HGX B200/B300 target, the single candidate (rdma/* or
	// nvidia.com/mlnxnics) allocatable at the resolved mlnxPerNode count on
	// every discovered node is used. On zero or multiple candidates nothing
	// is injected and the printed note matches the controllers'
	// NICResourceDetection event. The offline render (no --dry-run) has no
	// cluster and stays field-only. An explicit networkAttachments list owns
	// the NIC wiring (issue #400), so then applyWRNICDetection does nothing.
	applyWRNICDetection(run, effectivePlatform, gpuArch, nodes, mlnxPerNode)

	// The fabric, mirroring the WorkloadRun controller (ADR-110): spec.fabric
	// (or --fabric) is validated against the discovered nodes, and AWS GB300
	// is otherwise detected from them.
	// Resolved on the nodes the Workflow runs the job on, as the WorkloadRun
	// controller resolves it.
	gpuRes := platform.ResolveGPUResourceName(derefString(run.Spec.GpuResourceName))
	effectiveGPUs := platform.EffectiveGPURequest(run.Spec.Resources, gpusPerNode, gpuRes)
	fabric, err := render.ResolveDryRunFabric(ctx, c, run.Spec.Fabric, effectivePlatform, gpuArch,
		controller.FabricNodesForResource(nodes, effectiveGPUs, gpuRes), os.Stderr)
	if err != nil {
		return err
	}

	// Bake platform mpirun args into the spec before the job template is
	// built, exactly as the controller does at reconcile time.
	applyPlatformMPIArgsForFabric(run, effectivePlatform, gpuArch,
		gpusPerNode, mlnxPerNode, enableMNNVL, frameworkType, fabric)

	workflowSpec, err := BuildWorkflowSpecForFabric(
		run, gpusPerNode, mlnxPerNode, enableMNNVL, frameworkType, fabric)
	if err != nil {
		return err
	}

	orch := &nvcrev1alpha1.OrchestrationStatus{
		DetectedPlatform:        effectivePlatform,
		DetectedGPUArchitecture: gpuArch,
	}
	octx := controller.BuildOverrideContext(workflowSpec, orch, nodes, fabric.Fabric)
	if _, overrideErr := controller.ApplyOverridesWithTracking(
		workflowSpec, octx); overrideErr != nil {
		return fmt.Errorf("applying overrides: %w", overrideErr)
	}
	workflowSpec.Overrides = nil

	// The resolved-spec half of the placement check; see the note on the same
	// call in the non-dry-run render path above.
	if err := controller.ValidatePlacement(&workflowSpec.Orchestration); err != nil {
		return err
	}

	// Fail before any dry-run API request, so a conflicting override is
	// reported as the conflict it is rather than as whatever the API server
	// makes of the inconsistent manifests.
	if err := platform.ValidateResolvedJobTemplate(
		&workflowSpec.JobTemplate.Spec, workflowSpec.Dependencies, workflowSpec.GangScheduler,
		platform.WorkloadRunWorkloadLabelsPath); err != nil {
		return err
	}

	workflow := &nvcrev1alpha1.Workflow{
		APIVersion: nvcreAPIVersion,
		Kind:       "Workflow",
		Name:       run.Name,
		Namespace:  run.Namespace,
		Labels: map[string]string{
			"app.kubernetes.io/managed-by":  "nvcre",
			"nvcre.nvidia.com/workload-run": run.Name,
		},
		Annotations: map[string]string{
			"nvcrectl.nvidia.com/detected-gpu-architecture": gpuArch,
			"nvcrectl.nvidia.com/detected-platform":         effectivePlatform,
		},
		Spec: *workflowSpec,
	}
	if fabric.Surface && fabric.Fabric != "" {
		workflow.Annotations[render.DetectedFabricAnnotation] = fabric.Fabric
	}

	switch outputFormat {
	case outputJSON:
		data, _ := json.MarshalIndent(workflow, "", "  ")
		fmt.Println(string(data))
	default:
		data, _ := sigyaml.Marshal(workflow)
		fmt.Print(string(data))
	}
	return nil
}

// --- run ---

func newWorkloadRunRunCommand() *cobra.Command {
	var doWait, doSetup, doCleanup, grantRunAccess bool
	var controllerPullSecret string
	var workloadRegistry, workloadRegistryUsername, workloadRegistryPassword string
	var controllerImage string
	var resultsFile, resultsBundle string
	var timeout time.Duration
	var nameOverride, nodeList, topologyDomain, topologyKey, testScale string

	configFlags := kubeconfig.NewConfigFlags(true)

	cmd := &cobra.Command{
		Use:   "run [flags] <workloadrun.yaml>",
		Short: "Create a WorkloadRun on the target cluster",
		Long: `Creates a WorkloadRun resource in the cluster from a YAML file.

Use --setup to install CRDs, controller, and LogProfiles before creating.
Use --wait to watch for completion and print a report.
Use --cleanup to teardown after completion.

Override flags (--name, --node-list, --topology-domain, --test-scale) modify
the WorkloadRun spec before submission. When --node-list is used and the
number of nodes is less than spec.numNodes, numNodes is automatically clamped.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Without --wait the command returns before any report exists, so
			// --results-file would exit 0 having written nothing.
			if !doWait && resultsFile != "" {
				return fmt.Errorf("--results-file requires --wait")
			}
			if err := kubeconfig.ValidateWaitTimeout(timeout, doWait); err != nil {
				return err
			}
			// Without --wait the command returns before any report exists, so
			// the flag would exit 0 having written nothing. The same guard for
			// --results-file is issue #572's; this one covers only the flag
			// added here, so the two changes do not collide.
			if !doWait && resultsBundle != "" {
				return fmt.Errorf("--results-bundle requires --wait")
			}
			// A report written inside the bundle makes it unverifiable: every
			// file in a bundle is listed in manifest.json and a reader refuses
			// one that holds anything else. Here --results-file is written
			// before the bundle, so it would fail the bundle's own self-verify
			// after everything had been written.
			if err := bundle.ValidateExportPaths(resultsBundle,
				bundle.ExportPath{Flag: "--results-file", Path: resultsFile}); err != nil {
				return err
			}
			pullSet := 0
			for _, v := range []string{workloadRegistry, workloadRegistryUsername, workloadRegistryPassword} {
				if v != "" {
					pullSet++
				}
			}
			if pullSet > 0 && pullSet < 3 {
				return fmt.Errorf("--workload-registry, --workload-registry-username, and --workload-registry-password must all be set together and non-empty")
			}
			return runWorkloadRunExecute(args[0], *configFlags.Namespace,
				workloadRegistry, workloadRegistryUsername, workloadRegistryPassword,
				controllerImage, controllerPullSecret, doWait, doSetup, doCleanup, grantRunAccess, timeout,
				resultsFile, resultsBundle, configFlags,
				nameOverride, nodeList, topologyDomain, topologyKey, testScale)
		},
	}

	cmd.Flags().BoolVar(&doWait, "wait", false, "Watch for completion")
	cmd.Flags().BoolVar(&doSetup, "setup", false, "Install CRDs, controller, LogProfiles before creating")
	cmd.Flags().BoolVar(&doCleanup, "cleanup", false,
		"Delete the WorkloadRun, the namespace (when created by this run), and installed components after completion")
	cmd.Flags().BoolVar(&grantRunAccess, "grant-run-access", false,
		"With the chart's rbac.scope: namespaced, create the RoleBinding that grants the controller write access "+
			"in a namespace that already existed, such as default (namespaces this run creates are granted automatically)")
	cmd.Flags().StringVar(&controllerPullSecret, "controller-pull-secret", "",
		"Token for controller registry authentication during --setup (e.g. GitHub PAT for ghcr.io) — separate from workload image credentials")
	cmd.Flags().StringVar(&workloadRegistry, "workload-registry", "",
		"Registry server for workload image pull (e.g. nvcr.io, ghcr.io) — required when --workload-registry-password is set")
	cmd.Flags().StringVar(&workloadRegistryUsername, "workload-registry-username", "",
		"Registry username for workload image pull (e.g. \\$oauthtoken for NGC) — required when --workload-registry-password is set")
	cmd.Flags().StringVar(&workloadRegistryPassword, "workload-registry-password", "",
		"Registry password or API key for workload image pull — creates an imagePullSecret in the WorkloadRun namespace")
	cmd.Flags().StringVar(&controllerImage, "image", "", "Override controller image")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute,
		"Timeout for --wait; ignored without --wait; must be at least 1s when --wait is set (on timeout, the WorkloadRun is left running unless --cleanup is set)")
	cmd.Flags().StringVar(&resultsFile, "results-file", "",
		"Write report as JSON to this file path (requires --wait)")
	cmd.Flags().StringVar(&resultsBundle, "results-bundle", "",
		"Write a verifiable result bundle to this directory, including per-component "+
			"result rows as NDJSON (requires --wait)")
	cmd.Flags().StringVar(&nameOverride, "name", "",
		"Override metadata.name")
	cmd.Flags().StringVar(&nodeList, "node-list", "",
		"Comma-separated node names (sets target.nodeNames)")
	cmd.Flags().StringVar(&topologyDomain, "topology-domain", "",
		"Topology domain name (sets target.matchExpressions)")
	cmd.Flags().StringVar(&topologyKey, "topology-key", "",
		"Override topology label key for --topology-domain")
	cmd.Flags().StringVar(&testScale, "test-scale", "",
		"Override testScale (intra-node, intra-rack, full-scale)")
	configFlags.AddFlags(cmd.Flags())

	return cmd
}

// wrRunConfig captures the fully-resolved intent for a workloadrun run,
// mirroring certRunConfig in pkg/certification. Built from CLI flags by
// runWorkloadRunExecute, then consumed by executeWorkloadRunRun.
type wrRunConfig struct {
	run                      *nvcrev1alpha1.WorkloadRun
	workloadRegistry         string // --workload-registry: workload registry hostname
	workloadRegistryUsername string // --workload-registry-username: workload registry username
	workloadRegistryPassword string // --workload-registry-password: workload registry password/token
	controllerImage          string // --image: controller image for --setup
	controllerPullSecret     string // --controller-pull-secret: controller registry token forwarded to setup init
	doWait                   bool   // --wait: watch + report
	doSetup                  bool   // --setup: runInit before create
	doCleanup                bool   // --cleanup: delete run/ns + runReset after
	grantRunAccess           bool   // --grant-run-access: bind the controller in a namespace that already existed
	timeout                  time.Duration
	resultsFile              string // --results-file: path to write JSON report
	resultsBundle            string // --results-bundle: directory to write the verifiable bundle
	configFlags              *kubeconfig.ConfigFlags
	nodeList                 string // --node-list: used for numNodes clamping after discovery
	topologyDomain           string // --topology-domain: used for auto topology key + numNodes
	topologyKey              string // --topology-key: explicit topology label key
	out                      io.Writer
	watchClient              client.WithWatch // optional test client; production builds one from configFlags
}

func runWorkloadRunExecute(
	file, namespace, workloadRegistry, workloadRegistryUsername, workloadRegistryPassword, controllerImage, controllerPullSecret string,
	doWait, doSetup, doCleanup, grantRunAccess bool, timeout time.Duration,
	resultsFile, resultsBundle string, configFlags *kubeconfig.ConfigFlags,
	nameOverride, nodeList, topologyDomain,
	topologyKey, testScale string,
) error {

	run, err := readWorkloadRun(file)
	if err != nil {
		return err
	}

	// Apply CLI overrides to the WorkloadRun spec.
	if err := applyRunOverrides(run, nameOverride, nodeList,
		topologyDomain, topologyKey, testScale); err != nil {
		return err
	}

	if namespace != "" {
		run.Namespace = namespace
	}
	if run.Namespace == "" {
		run.Namespace = defaultNS
	}

	return executeWorkloadRunRun(&wrRunConfig{
		run:                      run,
		workloadRegistry:         workloadRegistry,
		workloadRegistryUsername: workloadRegistryUsername,
		workloadRegistryPassword: workloadRegistryPassword,
		controllerImage:          controllerImage,
		controllerPullSecret:     controllerPullSecret,
		doWait:                   doWait,
		doSetup:                  doSetup,
		doCleanup:                doCleanup,
		grantRunAccess:           grantRunAccess,
		timeout:                  timeout,
		resultsFile:              resultsFile,
		resultsBundle:            resultsBundle,
		configFlags:              configFlags,
		nodeList:                 nodeList,
		topologyDomain:           topologyDomain,
		topologyKey:              topologyKey,
		out:                      os.Stderr,
	})
}

// executeWorkloadRunRun is the unified pipeline for workloadrun run. Setup,
// wait, and cleanup are composable phases controlled by the config flags,
// mirroring executeCertificationRun in pkg/certification.
func executeWorkloadRunRun(cfg *wrRunConfig) error {
	run := cfg.run
	out := cfg.out

	// Build client early so the cleanup defer can use it.
	wc := cfg.watchClient
	if wc == nil {
		var err error
		wc, err = render.NewK8sWatchClient(cfg.configFlags)
		if err != nil {
			return fmt.Errorf("build client: %w", err)
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// --- Cleanup defer (registered BEFORE setup so it runs on setup failures) ---
	// It runs on every exit path — success, failure, or wait timeout — matching
	// certification run --cleanup semantics.
	runCreated := false
	createdNamespace := ""
	// createdRunBinding is a RoleBinding this run created in a namespace it
	// did not create. Deleting the namespace cannot remove it, so cleanup
	// does, once the WorkloadRun is gone.
	createdRunBinding := false

	if cfg.doCleanup {
		defer func() {
			runWorkloadRunCleanup(wc, cfg, runCreated, createdNamespace, createdRunBinding)
		}()
	}

	// Setup phase.
	if cfg.doSetup {
		_, _ = fmt.Fprintln(out, "Installing NVCRE components...")
		if initErr := setup.RunInit("", cfg.controllerImage, cfg.controllerPullSecret, "",
			true, cfg.configFlags, "", "", "", "", os.Stdin, out); initErr != nil {
			return fmt.Errorf("setup: %w", initErr)
		}
		_, _ = fmt.Fprintln(out, "Setup complete.")
	}

	// Create namespace if needed, remembering whether this run created it so
	// cleanup only deletes namespaces it owns.
	wasNamespaceCreated, err := setup.EnsureNamespace(ctx, wc, run.Namespace, out)
	if err != nil {
		return err
	}
	if wasNamespaceCreated {
		createdNamespace = run.Namespace
	}

	// Create pull secret before the WorkloadRun so pods can pull immediately.
	// OwnerReference is set after creation to enable automatic GC.
	// wasCreatedByUs is false when an existing secret was only updated (concurrent
	// run) — do not delete on rollback in that case.
	wasCreatedByUs := false
	if cfg.workloadRegistryPassword != "" {
		secretName, created, secretErr := setup.CreateImagePullSecret(ctx, wc,
			run.Namespace, setup.WorkloadPullSecretName(run.Name), cfg.workloadRegistry, cfg.workloadRegistryUsername, cfg.workloadRegistryPassword)
		if secretErr != nil {
			return fmt.Errorf("create image pull secret: %w", secretErr)
		}
		wasCreatedByUs = created
		run.Spec.ImagePullSecrets = append(run.Spec.ImagePullSecrets,
			corev1.LocalObjectReference{Name: secretName})
		_, _ = fmt.Fprintf(out, "Created image pull secret %q in namespace %s.\n", secretName, run.Namespace)
	}

	// Resolve auto topology key before discovery. The __auto__ placeholder
	// can't be used for node filtering, so we do a preliminary discovery
	// without matchExpressions to detect the platform first.
	if cfg.topologyDomain != "" && cfg.topologyKey == "" {
		prelimNodes, _, _ := cluster.DiscoverGPUNodes(ctx, wc, nil)
		if len(prelimNodes) > 0 {
			detectedPlatform := controller.DetectPlatform(prelimNodes)
			resolved := cluster.DefaultTopologyKey(detectedPlatform)
			if resolved == "" {
				return fmt.Errorf(
					"--topology-domain requires --topology-key on platform %q",
					detectedPlatform)
			}
			for i := range run.Spec.Target.MatchExpressions {
				if run.Spec.Target.MatchExpressions[i].Key == "__auto__" {
					run.Spec.Target.MatchExpressions[i].Key = resolved
				}
			}
		}
	}

	// Discover and validate target nodes before submitting.
	nodes, gpuProduct, nodeErr := cluster.DiscoverGPUNodes(ctx, wc, run.Spec.Target)
	if nodeErr != nil {
		return nodeErr
	}
	_, _ = fmt.Fprintf(out, "Discovered %d GPU nodes with product: %s\n",
		len(nodes), gpuProduct)

	// Auto-infer numNodes from the discovered node count.
	// --node-list: clamp down if fewer nodes than spec.
	// --topology-domain: set to discovered count (all nodes in the domain).
	//
	// Both are skipped under Unpinned, where resizing the job is the thing the
	// mode exists to prevent. This is the discovery-time half of an adjustment
	// applyRunOverrides already made once on the spec read from the file; it
	// fires again here because the real node count is only known now.
	//
	// The guard is a skip rather than an error. --topology-domain cannot reach
	// this line under Unpinned at all, since applyRunOverrides rejects the flag
	// outright, so only the --node-list clamp is live. Reaching it means the
	// list was accepted, which means it named at least numNodes nodes; the
	// clamp would only fire if fewer of them turned out to be live GPU nodes,
	// and quietly shrinking the job for that reason is the behavior being
	// removed. Leaving numNodes alone lets the run fail on its own terms.
	if !nvcrev1alpha1.IsUnpinned(placementOf(run)) {
		if cfg.nodeList != "" && run.Spec.NumNodes > int32(len(nodes)) {
			run.Spec.NumNodes = int32(len(nodes))
		}
		if cfg.topologyDomain != "" {
			run.Spec.NumNodes = int32(len(nodes))
		}
	}

	// Grant the controller write access in the namespace (ADR-092). This is
	// the last step before the run object is created, so a failure anywhere
	// earlier (pull secret, node discovery) leaves no standing grant behind,
	// and the only later failure, the create, rolls it back below.
	bindingCreated, err := setup.EnsureRunBinding(ctx, wc, run.Namespace,
		setup.RunBindingOptions{NamespaceCreated: wasNamespaceCreated, Grant: cfg.grantRunAccess}, out)
	if err != nil {
		if wasCreatedByUs {
			_ = wc.Delete(ctx, &corev1.Secret{Name: setup.WorkloadPullSecretName(run.Name), Namespace: run.Namespace})
		}
		return err
	}
	createdRunBinding = bindingCreated && !wasNamespaceCreated

	// Create WorkloadRun.
	if err := wc.Create(ctx, run); err != nil {
		// Only delete the secret on rollback if we actually created it —
		// if we updated a pre-existing secret, deleting it would break a concurrent run.
		if wasCreatedByUs {
			pullSec := &corev1.Secret{
				Name: setup.WorkloadPullSecretName(run.Name), Namespace: run.Namespace}
			_ = wc.Delete(ctx, pullSec)
		}
		// Nothing was submitted, so a binding this run added to an existing
		// namespace has nothing to serve and must not stay as a standing grant,
		// unless another run uses or adopted it in the meantime. ReleaseRunBinding
		// keeps it then, like cleanup does, and this run no longer owns it.
		// It gets its own context: an interrupt cancels ctx, which is often why
		// the create failed. If the release could not complete, this run keeps
		// ownership so --cleanup tries again.
		if createdRunBinding {
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), setup.RunBindingRollbackTimeout)
			if _, retry := setup.ReleaseRunBinding(releaseCtx, wc, run.Namespace, true, "WorkloadRun", out); !retry {
				createdRunBinding = false
			}
			releaseCancel()
		}
		return fmt.Errorf("create WorkloadRun: %w", err)
	}
	runCreated = true
	_, _ = fmt.Fprintf(out, "WorkloadRun %s created in namespace %s.\n",
		run.Name, run.Namespace)

	// Set OwnerReference on the pull secret now that we have the WorkloadRun UID.
	// Only when wasCreatedByUs: if we only updated an existing secret we don't own
	// it and must not manage its lifecycle.
	if wasCreatedByUs {
		setPullSecretOwnerReference(ctx, wc, run, out)
	}

	if !cfg.doWait {
		_, _ = fmt.Fprintf(out, "\nTo check status:\n")
		_, _ = fmt.Fprintf(out, "  kubectl get workloadrun %s -n %s\n", run.Name, run.Namespace)
		return nil
	}

	// Wait for completion.
	_, _ = fmt.Fprintf(out, "\nWaiting for completion (timeout: %s)...\n", cfg.timeout)
	finalRun, waitErr := watchWorkloadRun(ctx, wc, run.Name, run.Namespace, cfg.timeout, out)
	return finishWorkloadRunWait(ctx, wc, cfg, finalRun, waitErr)
}

// finishWorkloadRunWait reports the best available state after the watch
// finishes. A timeout ends only the CLI watch, so retrieve the still-live
// WorkloadRun and emit a partial report — before any deferred cleanup
// destroys the evidence — instead of exiting silently. Mirrors
// finishCertificationWait on the certification side.
func finishWorkloadRunWait(
	ctx context.Context, wc client.WithWatch, cfg *wrRunConfig,
	finalRun *nvcrev1alpha1.WorkloadRun, waitErr error,
) error {
	name, namespace := cfg.run.Name, cfg.run.Namespace
	out := cfg.out
	timedOut := isWorkloadRunWaitTimeout(waitErr)
	reportCtx := ctx
	if timedOut {
		var cancel context.CancelFunc
		reportCtx, cancel = context.WithTimeout(ctx, postTimeoutReportTimeout)
		defer cancel()
	}

	var retrievalErr error
	if finalRun == nil && timedOut {
		current := &nvcrev1alpha1.WorkloadRun{}
		key := client.ObjectKey{Name: name, Namespace: namespace}
		if err := wc.Get(reportCtx, key, current); err != nil {
			retrievalErr = err
			if apierrors.IsNotFound(err) {
				_, _ = fmt.Fprintf(out,
					"WorkloadRun %q no longer exists after timeout; partial report unavailable.\n",
					name)
			} else {
				_, _ = fmt.Fprintf(out,
					"Warning: could not retrieve WorkloadRun %q after timeout; partial report unavailable: %v\n",
					name, err)
			}
		} else {
			finalRun = current
		}
	}

	var writeErr error
	if finalRun != nil {
		r := buildWorkloadRunReport(reportCtx, wc, finalRun)
		report.Print(out, r)
		if cfg.resultsFile != "" {
			if err := report.WriteJSON(cfg.resultsFile, []*report.CertReport{r}); err != nil {
				writeErr = fmt.Errorf("write results file: %w", err)
			} else {
				_, _ = fmt.Fprintf(out, "Results written to %s\n", cfg.resultsFile)
			}
		}
		if cfg.resultsBundle != "" {
			if err := writeResultsBundle(reportCtx, wc, finalRun, r, cfg.resultsBundle, out); err != nil {
				return err
			}
		}
		if timedOut && errors.Is(reportCtx.Err(), context.DeadlineExceeded) {
			_, _ = fmt.Fprintln(out,
				"Warning: timed out fetching all data for the partial report; some details may be missing.")
		}
	}

	if timedOut && !cfg.doCleanup {
		switch {
		case finalRun != nil && workloadRunIsTerminal(finalRun):
			_, _ = fmt.Fprintln(out,
				"The WorkloadRun completed while the timeout was being handled.")

		case finalRun != nil:
			_, _ = fmt.Fprintf(out, `
The WorkloadRun is still running in namespace %s.
Monitor its progress:
  kubectl get workloadrun %s -n %s --watch
Print an updated report (exits nonzero while still running):
  nvcrectl workloadrun report %s -n %s
Stop it:
  nvcrectl workloadrun cancel %s -n %s
`, namespace,
				name, namespace,
				name, namespace,
				name, namespace)

		case retrievalErr != nil && !apierrors.IsNotFound(retrievalErr):
			_, _ = fmt.Fprintf(out, `
Unable to determine whether the WorkloadRun is still running in namespace %s.
Check its status:
  kubectl get workloadrun %s -n %s
`, namespace, name, namespace)
		}
	}

	// Preserve the timeout as the command result even if the post-timeout Get
	// observes a terminal WorkloadRun. The report shows the freshest state,
	// while the nonzero exit consistently indicates that the wait deadline elapsed.
	if writeErr != nil {
		return errors.Join(waitErr, writeErr)
	}
	return waitErr
}

func workloadRunIsTerminal(run *nvcrev1alpha1.WorkloadRun) bool {
	return controller.CondIsTrue(
		run.Status.Conditions, nvcrev1alpha1.WorkloadRunSucceeded,
	) || controller.CondIsTrue(
		run.Status.Conditions, nvcrev1alpha1.WorkloadRunFailed,
	)
}

// postTimeoutReportTimeout bounds the API reads that build the partial report
// after the wait deadline elapsed, so a slow or unreachable API server cannot
// hang the command indefinitely.
const postTimeoutReportTimeout = 30 * time.Second

// runWorkloadRunCleanup tears down what this invocation created, mirroring
// the certification run cleanup defer: delete the WorkloadRun (only when this
// run created it) and wait for the cascade, delete the namespace (only when
// this run created it), then reset installed components when --setup was
// given. Failures are reported as warnings; cleanup never aborts.
func runWorkloadRunCleanup(wc client.Client, cfg *wrRunConfig, runCreated bool, createdNamespace string, createdRunBinding bool) {
	out := cfg.out
	run := cfg.run

	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cleanupCancel()

	_, _ = fmt.Fprintln(out, "[cleanup] Cleaning up...")
	warnings := false

	// Delete the WorkloadRun and wait for the cascade to finish. A WorkloadRun
	// carries no finalizer of its own; Kubernetes GC deletes the owned
	// Workflow, whose finalizer deletes Jobs, workloads, and dependencies.
	// The controller needs its RBAC and Deployment to process that cascade,
	// so we MUST wait for it to complete before running reset.
	runGone := !runCreated
	if runCreated {
		_, _ = fmt.Fprintln(out, "[cleanup] Deleting WorkloadRun...")
		if err := wc.Delete(cleanupCtx, run); err != nil && !apierrors.IsNotFound(err) {
			_, _ = fmt.Fprintf(out, "[cleanup] Warning: failed to delete WorkloadRun: %v\n", err)
			warnings = true
		} else {
			runGone = waitForWorkloadRunDeletion(cleanupCtx, wc, run.Name, run.Namespace, out)
		}
	}

	// The Workflow's finalizer writes in the namespace until the cascade is
	// done, so the binding goes only after it.
	if createdRunBinding {
		if warned, _ := setup.ReleaseRunBinding(cleanupCtx, wc, run.Namespace, runGone, "WorkloadRun", out); warned {
			warnings = true
		}
	}

	// Note: the workload pull secret is owned by the WorkloadRun and will be
	// garbage-collected automatically when the WorkloadRun is deleted above.
	// No explicit deletion needed.

	// Delete namespace if we created it, and wait for it to fully terminate
	// so the next run doesn't fail with "namespace is being terminated".
	if createdNamespace != "" {
		_, _ = fmt.Fprintf(out, "[cleanup] Deleting namespace %s...\n", createdNamespace)
		ns := &corev1.Namespace{Name: createdNamespace}
		if err := wc.Delete(cleanupCtx, ns); err != nil && !apierrors.IsNotFound(err) {
			_, _ = fmt.Fprintf(out, "[cleanup] Warning: failed to delete namespace %s: %v\n", createdNamespace, err)
			warnings = true
		} else {
			setup.WaitForNamespaceDeletion(cleanupCtx, wc, createdNamespace, out)
		}
	}

	// Reset all installed phases via runReset. SSA makes setup idempotent,
	// so we reset everything unconditionally.
	if cfg.doSetup {
		if err := setup.RunReset("", true, cfg.configFlags, nil, out); err != nil {
			_, _ = fmt.Fprintf(out, "[cleanup] Warning: reset failed: %v\n", err)
			warnings = true
		}
	}

	if warnings {
		_, _ = fmt.Fprintln(out, "[cleanup] Done (with warnings).")
	} else {
		_, _ = fmt.Fprintln(out, "[cleanup] Done.")
	}
}

// setPullSecretOwnerReference points the workload pull secret at the created
// WorkloadRun so Kubernetes GC deletes the secret whenever the WorkloadRun is
// deleted by any means. Failures only warn: the run itself is already created.
func setPullSecretOwnerReference(ctx context.Context, wc client.Client, run *nvcrev1alpha1.WorkloadRun, out io.Writer) {
	sec := &corev1.Secret{}
	if getErr := wc.Get(ctx, client.ObjectKey{Name: setup.WorkloadPullSecretName(run.Name), Namespace: run.Namespace}, sec); getErr != nil {
		_, _ = fmt.Fprintf(out, "Warning: could not retrieve pull secret %q to set OwnerReference: %v\n",
			setup.WorkloadPullSecretName(run.Name), getErr)
		return
	}
	sec.OwnerReferences = append(sec.OwnerReferences, metav1.OwnerReference{
		APIVersion: nvcreAPIVersion,
		Kind:       "WorkloadRun",
		Name:       run.Name,
		UID:        run.UID,
	})
	if updateErr := wc.Update(ctx, sec); updateErr != nil {
		_, _ = fmt.Fprintf(out, "Warning: could not set OwnerReference on pull secret %q — it will not be GC'd automatically: %v\n",
			setup.WorkloadPullSecretName(run.Name), updateErr)
	}
}

// wrDeletionPollInterval is how often cleanup polls for the deletion cascade
// to complete. A variable so tests can shorten it instead of blocking on the
// production ticker.
var wrDeletionPollInterval = 2 * time.Second

// waitForWorkloadRunDeletion waits for a deleted WorkloadRun and its child
// Workflow (same name, per the WorkloadRun controller) to be fully gone, and
// reports whether they are.
// The WorkloadRun itself has no finalizer, so it disappears quickly; the
// cascade that matters is the owned Workflow, whose finalizer deletes Jobs,
// workloads, and dependency resources. The timeout is generous because the
// controller must process that finalizer before the Workflow goes away.
//
// Because the WorkloadRun has no finalizer to serialize the cascade (unlike
// a Certification), there is a narrow window where a reconcile already in
// flight creates the Workflow after both Gets observed NotFound. The residual
// risk is sub-second against the poll interval and only matters when
// --setup --cleanup resets the controller immediately afterwards.
func waitForWorkloadRunDeletion(ctx context.Context, c client.Client, name, namespace string, out io.Writer) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	ticker := time.NewTicker(wrDeletionPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			_, _ = fmt.Fprintln(out, "[cleanup] Timed out waiting for deletion.")
			return false
		case <-ticker.C:
			run := &nvcrev1alpha1.WorkloadRun{}
			if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, run); err == nil || !apierrors.IsNotFound(err) {
				continue
			}
			workflow := &nvcrev1alpha1.Workflow{}
			if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, workflow); apierrors.IsNotFound(err) {
				return true // fully cascaded
			}
		}
	}
}

// workloadRunWaitTimeoutError identifies the CLI watch deadline, mirroring
// certificationWaitTimeoutError in pkg/certification.
type workloadRunWaitTimeoutError struct {
	name    string
	timeout time.Duration
	elapsed time.Duration
}

func (e *workloadRunWaitTimeoutError) Error() string {
	return fmt.Sprintf("WorkloadRun %s did not complete within %s (ran for %s)", e.name, e.timeout, e.elapsed)
}

func isWorkloadRunWaitTimeout(err error) bool {
	var timeoutErr *workloadRunWaitTimeoutError
	return errors.As(err, &timeoutErr)
}

// watchWorkloadRun polls until the WorkloadRun reaches a terminal state.
// It checks status once immediately, then on a 5s ticker, and prints a
// "[watch]" line on every phase change plus a periodic heartbeat (same
// format and interval as the certification watch) so long runs show
// progress instead of going silent until the terminal condition.
//
// The immediate check is required because the ticker does not fire until
// 5s: a --timeout under that (the CLI floor is 1s) would otherwise expire
// before any status was read (issue #409).
func watchWorkloadRun(
	ctx context.Context, c client.WithWatch,
	name, namespace string, timeout time.Duration, out io.Writer,
) (*nvcrev1alpha1.WorkloadRun, error) {
	start := time.Now()
	// Bound status Gets to the wait deadline so a stalled API cannot outlast --timeout.
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	lastPhase := ""
	sawStatus := false
	var current nvcrev1alpha1.WorkloadRun

	timeoutErr := func() error {
		return &workloadRunWaitTimeoutError{
			name:    name,
			timeout: timeout,
			elapsed: time.Since(start).Truncate(time.Second),
		}
	}
	// poll reads status once. terminal is true when the run has finished
	// (success or failure). A missing object or a still-running run returns
	// terminal false so the caller keeps waiting. The first successful Get
	// always prints a [watch] line (including "Waiting for status...") so a
	// short --timeout still shows that the watch looked.
	poll := func() (*nvcrev1alpha1.WorkloadRun, error, bool) {
		key := client.ObjectKey{Name: name, Namespace: namespace}
		if err := c.Get(waitCtx, key, &current); err != nil {
			return nil, nil, false
		}
		elapsed := time.Since(start).Truncate(time.Second)
		if controller.CondIsTrue(current.Status.Conditions, nvcrev1alpha1.WorkloadRunSucceeded) {
			_, _ = fmt.Fprintf(out, "[watch] WorkloadRun succeeded. (%s)\n", elapsed)
			return &current, nil, true
		}
		if controller.CondIsTrue(current.Status.Conditions, nvcrev1alpha1.WorkloadRunFailed) {
			_, _ = fmt.Fprintf(out, "[watch] WorkloadRun failed. (%s)\n", elapsed)
			msg := controller.CondMessage(current.Status.Conditions, nvcrev1alpha1.WorkloadRunFailed)
			return &current, fmt.Errorf("WorkloadRun failed: %s", msg), true
		}
		phase := workloadRunPhase(&current)
		if !sawStatus || phase != lastPhase {
			_, _ = fmt.Fprintln(out, workloadRunWatchLine(&current, name, elapsed))
			lastPhase = phase
			sawStatus = true
		}
		return nil, nil, false
	}

	if run, err, done := poll(); done {
		return run, err
	}

	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("interrupted")
		case <-timer.C:
			return nil, timeoutErr()
		case <-heartbeat.C:
			elapsed := time.Since(start).Truncate(time.Second)
			_, _ = fmt.Fprintln(out, workloadRunWatchLine(&current, name, elapsed))
		case <-ticker.C:
			if run, err, done := poll(); done {
				return run, err
			}
		}
	}
}

// workloadRunPhase returns which execution condition (InProgress, Succeeded,
// Failed) is currently true, or "" when the controller has not set one yet.
func workloadRunPhase(run *nvcrev1alpha1.WorkloadRun) string {
	for _, t := range []string{
		nvcrev1alpha1.WorkloadRunInProgress,
		nvcrev1alpha1.WorkloadRunSucceeded,
		nvcrev1alpha1.WorkloadRunFailed,
	} {
		if controller.CondIsTrue(run.Status.Conditions, t) {
			return t
		}
	}
	return ""
}

// workloadRunWatchLine formats one "[watch]" progress line, matching the
// certification watch format. It shows the current phase, its condition
// message (which carries the underlying Workflow state, e.g. "Workflow
// <name> created"), and elapsed time. Before the controller sets any
// execution condition it reports that status is still pending.
func workloadRunWatchLine(run *nvcrev1alpha1.WorkloadRun, name string, elapsed time.Duration) string {
	phase := workloadRunPhase(run)
	if phase == "" {
		return fmt.Sprintf("[watch] Waiting for status... (%s)", elapsed)
	}
	line := fmt.Sprintf("[watch] %s: %s (%s)", name, phase, elapsed)
	if msg := controller.CondMessage(run.Status.Conditions, phase); msg != "" {
		line += " — " + msg
	}
	return line
}

// --- helpers ---

func readWorkloadRun(file string) (*nvcrev1alpha1.WorkloadRun, error) {
	data, err := os.ReadFile(file) // #nosec G304 -- file is a user-provided CLI argument

	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", file, err)
	}

	var run nvcrev1alpha1.WorkloadRun
	if err := yaml.NewYAMLOrJSONDecoder(
		bytes.NewReader(data), 4096).Decode(&run); err != nil {
		return nil, fmt.Errorf("parsing WorkloadRun: %w", err)
	}

	if run.Kind != "" && run.Kind != "WorkloadRun" {
		return nil, fmt.Errorf("expected kind WorkloadRun, got %q", run.Kind)
	}

	// Reject unknown threshold keys at read time — render, dry-run, and run
	// all pass through here — so a typo'd key is reported immediately instead
	// of failing validation after the workload has already run (issue #52).
	if err := threshold.ValidateKeysError(run.Spec.Thresholds); err != nil {
		return nil, fmt.Errorf("workloadrun %s: %w", run.Name, err)
	}

	// networkAttachments: the CRD rules, mirrored for the offline path.
	if err := validateWRNetworkAttachments(&run.Spec); err != nil {
		return nil, fmt.Errorf("workloadrun %s: %w", run.Name, err)
	}

	// gpuResourceName: the CRD extended-resource rules, mirrored for the offline path.
	if run.Spec.GpuResourceName != nil {
		if err := platform.ValidateExtendedResourceName("gpuResourceName", *run.Spec.GpuResourceName); err != nil {
			return nil, fmt.Errorf("workloadrun %s: %w", run.Name, err)
		}
	}

	return &run, nil
}

// loadSyntheticNodes creates synthetic nodes for offline override matching.
// It tries the embedded templates first (via render.LoadEmbeddedNodes); if no
// template exists for the given platform+arch it falls back to a minimal
// synthetic node.
func loadSyntheticNodes(platformName, gpuArch string) []corev1.Node {
	if nodes, err := render.LoadEmbeddedNodes(platformName, gpuArch); err == nil {
		return nodes
	}
	// Fallback: create a minimal synthetic node.
	labels := map[string]string{
		"nvidia.com/gpu.present": "true",
		"nvidia.com/gpu.product": fmt.Sprintf("NVIDIA-%s", gpuArch),
	}
	if platformName == "forge" {
		labels["kubernetes.io/hostname"] = "synthetic-forge-node"
	}
	node := corev1.Node{
		Name:   "synthetic-node-0",
		Labels: labels,
		Spec: corev1.NodeSpec{
			ProviderID: render.SyntheticProviderID(platformName),
		},
	}
	return []corev1.Node{node}
}

// syntheticProviderID is in run_common.go.

// --- report ---

func newWorkloadRunReportCommand() *cobra.Command {
	var resultsFile, resultsBundle, output string

	configFlags := kubeconfig.NewConfigFlags(true)
	*configFlags.Namespace = defaultNS

	cmd := &cobra.Command{
		Use:   "report <workloadrun-name>",
		Short: "Generate a report for a WorkloadRun",
		Long: `Connects to the cluster, fetches the named WorkloadRun and its Workflow,
and generates the same report that 'nvcrectl workloadrun run --wait' prints.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWorkloadRunReport(args[0], configFlags, resultsFile, resultsBundle, output)
		},
	}

	cmd.Flags().StringVar(&resultsFile, "results-file", "",
		"Write report as JSON to this file path")
	cmd.Flags().StringVar(&resultsBundle, "results-bundle", "",
		"Write a verifiable result bundle to this directory, including per-component "+
			"result rows as NDJSON")
	cmd.Flags().StringVarP(&output, "output", "o", "text",
		"Output format: text, json")
	configFlags.AddFlags(cmd.Flags())

	return cmd
}

func runWorkloadRunReport(
	name string, configFlags *kubeconfig.ConfigFlags,
	resultsFile, resultsBundle, output string,
) error {
	ctx := context.Background()
	namespace := *configFlags.Namespace

	c, err := render.NewK8sClient(configFlags)
	if err != nil {
		return fmt.Errorf("build kubernetes client: %w", err)
	}

	var run nvcrev1alpha1.WorkloadRun
	if err := c.Get(ctx, client.ObjectKey{
		Name: name, Namespace: namespace,
	}, &run); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf(
				"workloadrun %q not found in namespace %q", name, namespace)
		}
		return fmt.Errorf("get workloadrun %q: %w", name, err)
	}

	r := buildWorkloadRunReport(ctx, c, &run)

	if output == outputJSON {
		data, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal report: %w", err)
		}
		fmt.Println(string(data))
	} else {
		report.Print(os.Stdout, r)
	}

	if resultsFile != "" {
		if err := report.WriteJSON(resultsFile, []*report.CertReport{r}); err != nil {
			return fmt.Errorf("write results file: %w", err)
		}
		_, _ = fmt.Fprintf(os.Stderr, "Results written to %s\n", resultsFile)
	}
	if resultsBundle != "" {
		if err := writeResultsBundle(ctx, c, &run, r, resultsBundle, os.Stderr); err != nil {
			return err
		}
	}

	succeeded := controller.CondIsTrue(
		run.Status.Conditions, nvcrev1alpha1.WorkloadRunSucceeded)
	failed := controller.CondIsTrue(
		run.Status.Conditions, nvcrev1alpha1.WorkloadRunFailed)
	if !succeeded && !failed {
		return fmt.Errorf("workloadrun %q is still running", name)
	}
	if failed {
		return fmt.Errorf("workloadrun %q failed", name)
	}
	return nil
}

// buildWorkloadRunReport creates a CertReport from a WorkloadRun by fetching
// its child Workflow. Reuses the same report model and PopulateCategoryFromWorkflow
// function as certification reports.
func buildWorkloadRunReport(
	ctx context.Context, c client.Client, run *nvcrev1alpha1.WorkloadRun,
) *report.CertReport {
	result := "RUNNING"
	if controller.CondIsTrue(
		run.Status.Conditions, nvcrev1alpha1.WorkloadRunFailed) {
		result = "FAILED"
	} else if controller.CondIsTrue(
		run.Status.Conditions, nvcrev1alpha1.WorkloadRunSucceeded) {
		result = "PASSED"
	}

	// Resolved once: the names and their per-node reasons come from the same
	// read, so the summary line can name a reason here exactly as a
	// Certification report does.
	failedNodeDetails := report.FailedNodesFromRef(ctx, c, run.Namespace, run.Status.FailedNodesRef)
	r := &report.CertReport{
		Title:             "WorkloadRun Report",
		Name:              run.Name,
		Platform:          run.Status.DetectedPlatform,
		GPU:               run.Status.DetectedGPUArchitecture,
		FailedNodes:       noderesults.FailedNodeNames(failedNodeDetails),
		FailedNodeDetails: failedNodeDetails,
		Result:            result,
	}

	// Build a single category from the WorkloadRun's Workflow.
	cat := report.CategoryReport{
		Domain:  "workloadrun",
		Variant: run.Name,
	}

	if run.Status.WorkflowRef != nil {
		wf := &nvcrev1alpha1.Workflow{}
		ns := run.Status.WorkflowRef.Namespace
		if ns == "" {
			ns = run.Namespace
		}
		key := client.ObjectKey{
			Name: run.Status.WorkflowRef.Name, Namespace: ns,
		}
		if err := c.Get(ctx, key, wf); err == nil {
			report.PopulateCategoryFromWorkflow(ctx, c, &cat, wf)
			// Orchestration status is nil until the controller partitions
			// nodes; partial reports after a wait timeout can observe that.
			if orch := wf.Status.Orchestration; orch != nil {
				r.TotalNodes = orch.TotalNodes
			}

			// Set category status from Workflow conditions.
			switch {
			case controller.CondIsTrue(wf.Status.Conditions, nvcrev1alpha1.WorkflowSucceeded):
				cat.Status = "Succeeded"
			case controller.CondIsTrue(wf.Status.Conditions, nvcrev1alpha1.WorkflowFailed):
				cat.Status = statusFailed
			case controller.CondIsTrue(wf.Status.Conditions, nvcrev1alpha1.WorkflowInProgress):
				cat.Status = "Running"
			}

			// Build per-node results from orchestration groups. Failed nodes are
			// resolved from the Workflow's failed-nodes ConfigMap.
			r.NodeResults = buildNodeResults(wf, report.FailedNodesFromRef(ctx, c, wf.Namespace, wf.Status.FailedNodesRef))
		}
	}

	r.Categories = []report.CategoryReport{cat}
	return r
}

// placementOf reads a WorkloadRun's placement through the optional
// orchestration block, which most runs omit entirely.
func placementOf(run *nvcrev1alpha1.WorkloadRun) string {
	if run.Spec.Orchestration == nil {
		return ""
	}
	return run.Spec.Orchestration.Placement
}

// applyRunOverrides modifies a WorkloadRun based on CLI override flags.
//
// Under Unpinned it returns an error rather than resizing the run. The two
// flags below both rewrite numNodes silently: --node-list clamps it down to the
// length of the list, and --topology-domain replaces it outright with the
// domain's node count. Either one breaks the guarantee Unpinned makes, that the
// size written is the size that runs or the run fails saying why, and it breaks
// it on the CLI where the operator never sees the object that was submitted.
//
// Pinned keeps both. There the count is a chunk size and resizing it is what
// the sweep is for.
func applyRunOverrides(
	run *nvcrev1alpha1.WorkloadRun,
	nameOverride, nodeList, topologyDomain, topologyKey, testScale string,
) error {
	if nameOverride != "" {
		run.Name = nameOverride
	}
	unpinned := nvcrev1alpha1.IsUnpinned(placementOf(run))
	if nodeList != "" {
		names := strings.Split(nodeList, ",")
		// Checked before anything is written. A rejected flag must not
		// half-apply: returning with the names on the target and numNodes
		// untouched would leave a spec matching neither the file nor the flag.
		if unpinned && int32(len(names)) < run.Spec.NumNodes {
			return fmt.Errorf(
				"--node-list names %d node(s) but numNodes is %d. Under "+
					"orchestration.placement Unpinned the requested size is not reduced to fit; "+
					"list at least %d nodes or lower numNodes to %d",
				len(names), run.Spec.NumNodes, run.Spec.NumNodes, len(names))
		}
		if run.Spec.Target == nil {
			run.Spec.Target = &nvcrev1alpha1.TargetSpec{}
		}
		run.Spec.Target.NodeNames = names
		if int32(len(names)) < run.Spec.NumNodes {
			run.Spec.NumNodes = int32(len(names))
		}
	}
	if topologyDomain != "" {
		if unpinned {
			return fmt.Errorf(
				"--topology-domain sets numNodes to the number of nodes in the domain, which "+
					"would replace the requested %d. Under orchestration.placement Unpinned the "+
					"requested size is authoritative; confine the job with "+
					"target.matchExpressions on the topology label instead, which keeps numNodes",
				run.Spec.NumNodes)
		}
		if run.Spec.Target == nil {
			run.Spec.Target = &nvcrev1alpha1.TargetSpec{}
		}
		key := topologyKey
		if key == "" {
			key = "__auto__"
		}
		run.Spec.Target.MatchExpressions = append(
			run.Spec.Target.MatchExpressions,
			corev1.NodeSelectorRequirement{
				Key:      key,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{topologyDomain},
			})
	}
	if testScale != "" {
		if run.Spec.Orchestration == nil {
			run.Spec.Orchestration = &nvcrev1alpha1.WorkloadOrchestration{}
		}
		run.Spec.Orchestration.TestScale = testScale
	}
	return nil
}

// buildNodeResults flattens orchestration groups into per-node pass/fail results.
func buildNodeResults(wf *nvcrev1alpha1.Workflow, failedNodes []nvcrev1alpha1.FailedNode) []report.NodeResultReport {
	orch := wf.Status.Orchestration
	if orch == nil {
		return nil
	}
	failedSet := make(map[string]bool)
	for _, n := range failedNodes {
		failedSet[n.Name] = true
	}

	var results []report.NodeResultReport
	for _, g := range orch.Groups {
		groupStatus := "Passed"
		if g.Phase == nvcrev1alpha1.GroupFailed {
			groupStatus = statusFailed
		}
		nodeRack := nodeRacksForGroup(g)
		for _, node := range g.Nodes {
			nodeStatus := groupStatus
			if failedSet[node] {
				nodeStatus = "Failed"
			}
			results = append(results, report.NodeResultReport{
				Name:   node,
				Group:  g.Name,
				Rack:   nodeRack[node],
				Status: nodeStatus,
			})
		}
	}
	return results
}

// nodeRacksForGroup returns each node's topology domain for a group.
// Single-domain groups use that domain for every node. Multi-domain groups
// use DomainNodes when present. Otherwise the rack is UnknownRack so a
// consumer can tell "clique unknown" from "no topology on this run".
func nodeRacksForGroup(g nvcrev1alpha1.GroupStatus) map[string]string {
	out := make(map[string]string, len(g.Nodes))
	if len(g.Domains) == 1 {
		d := g.Domains[0]
		for _, node := range g.Nodes {
			out[node] = d
		}
		return out
	}
	if len(g.DomainNodes) > 0 {
		for d, nodes := range g.DomainNodes {
			for _, node := range nodes {
				out[node] = d
			}
		}
		for _, node := range g.Nodes {
			if _, ok := out[node]; !ok {
				out[node] = report.UnknownRack
			}
		}
		return out
	}
	if len(g.Domains) > 1 {
		for _, node := range g.Nodes {
			out[node] = report.UnknownRack
		}
	}
	return out
}

// --- status ---

// WorkloadRunStatusOutput is the JSON output for nvcrectl workloadrun status.
type WorkloadRunStatusOutput struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"`
	// FailedNodes is always written, as [] when the run recorded no failed
	// node: an absent key reads as "unknown" to a caller, not "none".
	FailedNodes []string `json:"failedNodes"`
}

// workloadRunStatusPhase is the one-word status that workloadrun status prints.
// It checks Succeeded and Failed before InProgress, unlike workloadRunPhase,
// so a finished run never reads as InProgress here.
func workloadRunStatusPhase(run *nvcrev1alpha1.WorkloadRun) string {
	switch {
	case controller.CondIsTrue(run.Status.Conditions, nvcrev1alpha1.WorkloadRunSucceeded):
		return "Succeeded"
	case controller.CondIsTrue(run.Status.Conditions, nvcrev1alpha1.WorkloadRunFailed):
		return "Failed"
	case controller.CondIsTrue(run.Status.Conditions, nvcrev1alpha1.WorkloadRunInProgress):
		return "InProgress"
	}
	return "Pending"
}

// workloadRunStatus builds the JSON output of workloadrun status. It is separate
// from the command so a test can check the exact bytes the command writes. A
// failedNodesRef that cannot be read or decoded is an error, so failedNodes is
// [] only when the run recorded no failed node.
func workloadRunStatus(
	ctx context.Context, c client.Client, run *nvcrev1alpha1.WorkloadRun,
) (WorkloadRunStatusOutput, error) {
	failed, err := report.ReadFailedNodesFromRef(ctx, c, run.Namespace, run.Status.FailedNodesRef)
	if err != nil {
		return WorkloadRunStatusOutput{}, err
	}
	return WorkloadRunStatusOutput{
		Name:        run.Name,
		Namespace:   run.Namespace,
		Status:      workloadRunStatusPhase(run),
		FailedNodes: noderesults.FailedNodeNames(failed),
	}, nil
}

// writeWorkloadRunStatusJSON writes out the way workloadrun status -o json does.
func writeWorkloadRunStatusJSON(w io.Writer, out WorkloadRunStatusOutput) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func newWorkloadRunStatusCommand() *cobra.Command {
	var output string

	configFlags := kubeconfig.NewConfigFlags(true)
	*configFlags.Namespace = defaultNS

	cmd := &cobra.Command{
		Use:   "status <workloadrun-name>",
		Short: "Check the status of a WorkloadRun",
		Long:  `Lightweight status check for polling. Returns the current phase without a full report.`,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			namespace := *configFlags.Namespace
			c, err := render.NewK8sClient(configFlags)
			if err != nil {
				return err
			}

			var run nvcrev1alpha1.WorkloadRun
			if err := c.Get(ctx, client.ObjectKey{
				Name: args[0], Namespace: namespace,
			}, &run); err != nil {
				if apierrors.IsNotFound(err) {
					return fmt.Errorf("workloadrun %q not found in namespace %q", args[0], namespace)
				}
				return fmt.Errorf("get workloadrun: %w", err)
			}

			if output == outputJSON {
				out, err := workloadRunStatus(ctx, c, &run)
				if err != nil {
					return err
				}
				return writeWorkloadRunStatusJSON(os.Stdout, out)
			}

			fmt.Println(workloadRunStatusPhase(&run))
			return nil
		},
	}

	cmd.Flags().StringVarP(&output, "output", "o", "text", "Output format: text, json")
	configFlags.AddFlags(cmd.Flags())

	return cmd
}

// --- cancel ---

func newWorkloadRunCancelCommand() *cobra.Command {
	configFlags := kubeconfig.NewConfigFlags(true)
	*configFlags.Namespace = defaultNS // Gap 1 (ADR-067): preserve today's default

	cmd := &cobra.Command{
		Use:   "cancel <name> [name...]",
		Short: "Cancel one or more running WorkloadRuns",
		Long:  `Deletes WorkloadRun resources, which cascades to their Workflows, Jobs, and workloads.`,
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			namespace := *configFlags.Namespace
			c, err := render.NewK8sClient(configFlags)
			if err != nil {
				return err
			}

			var lastErr error
			for _, name := range args {
				run := &nvcrev1alpha1.WorkloadRun{
					Name:      name,
					Namespace: namespace,
				}
				if err := c.Delete(ctx, run); err != nil {
					if apierrors.IsNotFound(err) {
						fmt.Fprintf(os.Stderr, "WorkloadRun %q not found in namespace %q\n", name, namespace)
					} else {
						fmt.Fprintf(os.Stderr, "Failed to cancel %q: %v\n", name, err)
						lastErr = err
					}
					continue
				}
				fmt.Printf("Cancelled %s\n", name)
			}
			return lastErr
		},
	}

	configFlags.AddFlags(cmd.Flags())

	return cmd
}

// validateWRNetworkAttachments mirrors the CRD rules on
// WorkloadRunSpec.networkAttachments: each entry's pattern, the 16-entry cap,
// and the exclusion with nicResourceName.
func validateWRNetworkAttachments(spec *nvcrev1alpha1.WorkloadRunSpec) error {
	if spec.NetworkAttachments == nil {
		return nil
	}
	if len(spec.NetworkAttachments) == 0 {
		return fmt.Errorf("networkAttachments must not be empty when set")
	}
	if err := platform.ValidateNetworkAttachments(spec.NetworkAttachments); err != nil {
		return err
	}
	if spec.NicResourceName != nil {
		return fmt.Errorf("networkAttachments and nicResourceName are mutually exclusive")
	}
	return nil
}

// applyWRNICDetection fills run.Spec.NicResourceName from node allocatable
// on the dry-run path, printing the controllers' NICResourceDetection note
// when detection refuses. An explicit networkAttachments list owns the NIC
// wiring (issue #400), so with one set there is nothing to detect, as in the
// controller and in the Certification dry-run's applyNICDetection.
func applyWRNICDetection(
	run *nvcrev1alpha1.WorkloadRun, platformName, gpuArch string, nodes []corev1.Node, mlnxPerNode int32,
) {
	if len(run.Spec.NetworkAttachments) > 0 {
		return
	}
	name, refusalMessage, ran := controller.ResolveNICResourceName(
		run.Spec.NicResourceName, platformName, gpuArch, nodes, mlnxPerNode)
	if !ran {
		return
	}
	if name == "" {
		_, _ = fmt.Fprintln(os.Stderr, refusalMessage)
		return
	}
	_, _ = fmt.Fprintf(os.Stderr,
		"Auto-detected NIC resource %q (allocatable at the requested count on every target node)\n", name)
	run.Spec.NicResourceName = &name
}
