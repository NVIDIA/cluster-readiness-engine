// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"strings"
	"text/template"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
)

// Default values for template variables when not specified by the user.
const (
	DefaultMaxSteps         = 50
	DefaultExitDurationMins = 30
	// DefaultStartupStallTimeoutSeconds is the entry-level default for the
	// generated Job's startup-stall window. Templates use:
	// {{ .StartupStallTimeoutSeconds }}
	DefaultStartupStallTimeoutSeconds = 1200
	DefaultSaveInterval               = 250
	DefaultSaveRetainInterval         = 1000
	DefaultSaveTopK                   = 1
	DefaultStorageSize                = "10Ti"
	DefaultTestScale                  = nvcrev1alpha1.TestScaleFullScale
	DefaultMaxBytes                   = "16G"
	DefaultNumIterations              = 100
	DefaultNumCycles                  = 10
	DefaultMinGroupSize               = 2

	// Training container resource defaults (DGX-class sizing). Overridable
	// per value via CategoryOptions.resources (issue #83).
	DefaultTrainingCPULimit      = "128"
	DefaultTrainingMemoryLimit   = "800Gi"
	DefaultTrainingCPURequest    = "64"
	DefaultTrainingMemoryRequest = "500Gi"

	// Diagnose mode uses fewer iterations for faster fault detection.
	DiagnoseNumIterations = 5
	DiagnoseNumCycles     = 1
	DiagnoseTimeoutPerJob = "15m"

	// DefaultWorkloadRunTimeoutPerJob bounds a WorkloadRun Job when the user
	// sets no timeoutPerJob. Without it Execution.TimeoutPerJob stays nil,
	// isJobTimedOut always returns false, and a Job whose pods can never
	// schedule runs until someone notices: one such run sat InProgress for
	// 4h10m against a node with no allocatable GPUs.
	//
	// This is a backstop against never finishing, not a performance bound. It
	// is deliberately far longer than the catalog's 1h, because a WorkloadRun
	// is arbitrary user work and cutting a legitimate long training run short
	// would be worse than the hang. Set spec.orchestration.timeoutPerJob for
	// anything tighter.
	DefaultWorkloadRunTimeoutPerJob = "24h"

	// DefaultTimeoutPerJob is the default timeout for communication jobs.
	// Prevents pods from running indefinitely on launcher restarts.
	DefaultTimeoutPerJob = "1h"

	// GKETCPXONICsPerNode is the GPU NIC count TCPXO uses on an
	// a3-megagpu-8g node, one per GPU. It matches --num_nics and
	// NCCL_FASTRAK_IFNAME in the GCP H100 TCPXO templates.
	GKETCPXONICsPerNode = 8

	// DefaultOCISecondaryNetwork is the NetworkAttachmentDefinition offline
	// render attaches on OCI, the name the catalog hardcoded before
	// detection existed (ADR-103). The controller never renders it.
	DefaultOCISecondaryNetwork = "network-operator/sriov-net"

	// OCISecondaryNetworkUnresolved is the sentinel the controller and
	// nvcrectl render build with first. It is not a valid <namespace>/<name>,
	// so a Workflow that still carries it after overlay application attaches
	// the OCI network and needs detection, and one that does not, does not
	// attach it (ADR-103).
	OCISecondaryNetworkUnresolved = "nvcre.unresolved/oci-secondary-network"

	// OCIMlnxResourceName is the extended resource the OCI RDMA fragment
	// requests, and the k8s.v1.cni.cncf.io/resourceName a NAD must carry to
	// be detected as its network.
	OCIMlnxResourceName = "nvidia.com/mlnxnics"

	// NADResourceNameAnnotation is the NetworkAttachmentDefinition annotation
	// Multus reads to pair an attachment with a device allocated for that
	// extended resource. OCI RDMA network detection keys on it.
	NADResourceNameAnnotation = "k8s.v1.cni.cncf.io/resourceName"
)

// DefaultGKETCPXONetworks returns the GKE Network names the GCP H100 TCPXO
// patch renders when none were detected: gpu-nic0 through gpu-nic7, the names
// the catalog hardcoded before detection existed (issue #432).
func DefaultGKETCPXONetworks() []string {
	names := make([]string, GKETCPXONICsPerNode)
	for i := range names {
		names[i] = fmt.Sprintf("gpu-nic%d", i)
	}
	return names
}

// SpecReferencesNetwork reports whether name appears anywhere in spec,
// overrides included. Callers pass OCISecondaryNetworkUnresolved after overlay
// application to learn whether the resolved Workflow attaches the OCI RDMA
// network (ADR-103), so the render, not its inputs, decides whether detection
// runs.
func SpecReferencesNetwork(spec *nvcrev1alpha1.WorkflowSpec, name string) (bool, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return false, fmt.Errorf("marshaling workflow spec: %w", err)
	}
	return bytes.Contains(raw, []byte(name)), nil
}

//go:embed all:entries
var entriesFS embed.FS

// EntriesFS returns the embedded catalog entries filesystem.
// Used by internal/platform to load shared _lib/ templates.
func EntriesFS() embed.FS { return entriesFS }

// TemplateData holds the data passed to catalog YAML templates at Build time.
// Fields are populated from BuildConfig. Add new fields here for future
// template variables — no loader changes required.
type TemplateData struct {
	// ImagePullSecrets are references to secrets for pulling container images.
	// Templates use: {{- if .ImagePullSecrets }} ... {{- range .ImagePullSecrets }}
	ImagePullSecrets []corev1.LocalObjectReference

	// StorageClassName is the StorageClass for PVC dependencies.
	// Empty string means omit (use cluster default).
	// Templates use: {{- if .StorageClassName }}
	StorageClassName string

	// NodesPerJob is the number of nodes per job for multi-node workloads.
	// Templates use: {{ .NodesPerJob }}
	NodesPerJob int32

	// GpusPerNode is the resolved number of GPUs per node (always non-zero at Build time).
	// Templates use: {{ .GpusPerNode }}
	GpusPerNode int32

	// GpuRequestPerNode is the per-node quantity written into the GPU extended
	// resource, as distinct from GpusPerNode, which is the rank count. A
	// Certification has no per-run resource overrides, so the two are always
	// equal here; the field exists because _lib/ fragments are shared with the
	// WorkloadRun path, where a spec.resources entry can set the request
	// independently of the ranks (including to zero).
	// Templates use: {{ .GpuRequestPerNode }}
	GpuRequestPerNode int32

	// GpuResourceName is the Kubernetes extended resource name for GPU devices.
	// Empty for catalog entries, so shared _lib/ fragments default to "nvidia.com/gpu".
	GpuResourceName string

	// MlnxPerNode is the Mellanox NIC count per node for IB/RoCE platforms.
	// 0 means omit nvidia.com/mlnxnics: templates use
	// {{- if gt (int .MlnxPerNode) 0 }} around the request (and, on OCI, the
	// network attachment annotation). Templates use: {{ .MlnxPerNode }}
	MlnxPerNode int32

	// NicResourceName is the extended resource name of the RDMA NIC devices
	// for the on-prem GB200/GB300 and HGX B200/B300 templates. Empty means omit the NIC resource
	// block. Templates use: {{- if .NicResourceName }} ... {{ .NicResourceName }}
	// The Azure, Forge and TogetherAI templates use it in place of their
	// nvidia.com/mlnxnics default:
	// {{ or .NicResourceName "nvidia.com/mlnxnics" }}
	NicResourceName string

	// Fabric is the resolved network fabric (ADR-110). Templates use: {{ .Fabric }}
	Fabric string

	// EFAPerNode is the vpc.amazonaws.com/efa device count per worker on AWS
	// GB300 EFA, read from node allocatable; at least 1.
	// Templates use: {{ .EFAPerNode }}
	EFAPerNode int32

	// RDMADeviceAccess selects how workload containers reach the host's RDMA
	// devices. "hostPath" mounts /dev/infiniband and runs the workload
	// container privileged; "devicePlugin" and empty render nothing extra.
	// Templates use: {{- if eq .RDMADeviceAccess "hostPath" }}
	RDMADeviceAccess string

	// RDMADeviceClassName is the DRA DeviceClass of the on-prem RDMA claim
	// (ADR-113). Empty renders no claim.
	// Templates use: {{- if and .RDMADeviceClassName (gt (int .MlnxPerNode) 0) }}
	RDMADeviceClassName string

	// RDMADeviceSelector is that claim's CEL selector, as the user wrote it.
	// Templates quote it: {{ printf "%q" .RDMADeviceSelector }}
	RDMADeviceSelector string

	// HasNetworkAttachments is true when the options list networkAttachments
	// explicitly. Fragments that render a default NIC wiring the list
	// replaces wrap it in {{- if not .HasNetworkAttachments }}.
	HasNetworkAttachments bool

	// OCISecondaryNetwork is the <namespace>/<name> the OCI RDMA fragment
	// attaches once per NIC (ADR-103), copied from BuildConfig as is.
	// Templates use: {{ repeat (int .MlnxPerNode) (printf "%s," .OCISecondaryNetwork) }}
	OCISecondaryNetwork string

	// GKETCPXONetworks are the GKE Network names the GCP H100 TCPXO patch
	// attaches to the pod as eth1..eth8, in that order (always
	// GKETCPXONICsPerNode entries at Build time: detected, or
	// DefaultGKETCPXONetworks). Templates use:
	// {{ range $i, $n := .GKETCPXONetworks }} ... eth{{ add $i 1 }} ... {{ $n }}
	GKETCPXONetworks []string

	// GCPH100NCCLImage, GCPH100TrainingImage and TCPXODaemonImage are the
	// images the GCP H100 TCPXO overrides render, selected by the detected
	// TCPXO plugin version (always non-empty at Build time: from
	// TCPXOPluginProfileFor, which falls back for unmapped versions). Templates use:
	// {{ .GCPH100NCCLImage }}, {{ .GCPH100TrainingImage }}, {{ .TCPXODaemonImage }}.
	// TCPXODaemonArgs are the daemon entrypoint flags for that daemon
	// release: {{ .TCPXODaemonArgs }}
	GCPH100NCCLImage     string
	GCPH100TrainingImage string
	TCPXODaemonImage     string
	TCPXODaemonArgs      string

	// TrainingCPULimit is the CPU limit for training containers
	// (always non-empty after defaults). Templates use: {{ .TrainingCPULimit }}
	TrainingCPULimit string

	// TrainingMemoryLimit is the memory limit for training containers
	// (always non-empty after defaults). Templates use: {{ .TrainingMemoryLimit }}
	TrainingMemoryLimit string

	// TrainingCPURequest is the CPU request for training containers
	// (always non-empty after defaults). Templates use: {{ .TrainingCPURequest }}
	TrainingCPURequest string

	// TrainingMemoryRequest is the memory request for training containers
	// (always non-empty after defaults). Templates use: {{ .TrainingMemoryRequest }}
	TrainingMemoryRequest string

	// EnableMNNVL controls the NCCL_MNNVL_ENABLE env var.
	// Templates use: {{ if .EnableMNNVL }}1{{ else }}0{{ end }}
	EnableMNNVL bool

	// EnableCheckpoint enables checkpointing for training workloads.
	// Templates use: {{ .EnableCheckpoint }}
	EnableCheckpoint bool

	// MaxSteps is the maximum training steps (always non-zero after defaults).
	// Templates use: {{ .MaxSteps }}
	MaxSteps int32

	// GemmFloorTFLOPS is an operator-set absolute per-GPU floor in whole
	// TFLOPS, which overrides the target-times-ratio product when set. Zero
	// means the product applies.
	// Templates use: {{ .GemmFloorTFLOPS }}
	GemmFloorTFLOPS int32

	// HarnessImageTag is the tag of a harness image this repository publishes
	// for itself, derived from the rendering binary's own version so that no
	// entry carries a literal version to bump.
	// Templates use: {{ .HarnessImageTag }}
	HarnessImageTag string

	// GemmTargetGFLOPS is the per-architecture reference target, DCGM's
	// target_stress. Zero means the entry declares none for this
	// architecture, which leaves the harness reporting without a verdict.
	// Templates use: {{ .GemmTargetGFLOPS }}
	GemmTargetGFLOPS int32

	// GemmMinRatioPercent is the minimum fraction of the target a GPU must
	// sustain, DCGM's target_perf_min_ratio expressed as whole percent.
	//
	// Percent rather than a float: a float64 here renders through Go's %v,
	// which switches to scientific notation at some magnitudes, and this value
	// lands in a shell environment variable. An integer cannot do that.
	// Templates use: {{ .GemmMinRatioPercent }}
	GemmMinRatioPercent int32

	// ExitDurationMins is the training duration in minutes (always non-zero after defaults).
	// Templates use: {{ .ExitDurationMins }}
	ExitDurationMins int32

	// StartupStallTimeoutSeconds is the startup-stall window in seconds for the
	// generated Job (always non-zero after defaults).
	// Templates use: {{ .StartupStallTimeoutSeconds }}
	StartupStallTimeoutSeconds int32

	// GPUArchitecture is the GPU architecture string (e.g., "h100", "gb200").
	// Templates use: {{ .GPUArchitecture }}
	GPUArchitecture string

	// ConfigArch is the GPU architecture used for config file lookups.
	// GB300 and GB200 use identical configs, so this maps gb300 → gb200.
	// Templates use: {{ .ConfigArch }} in includeTemplate/includeFile paths.
	ConfigArch string

	// EntryName is the variant name of the catalog entry (e.g., "nccl-all-gather").
	// Auto-populated by the loader from the entry's filesystem path.
	// Shared library templates use this to construct entry-specific resource names
	// like {{ .EntryName }}-runtime or {{ .EntryName }}-compute-domain.
	EntryName string

	// SaveInterval is the checkpoint save frequency in training steps.
	// Templates use: {{ .SaveInterval }}
	SaveInterval int32

	// SaveRetainInterval retains checkpoints at multiples of this value (NeMo 6).
	// Templates use: {{ .SaveRetainInterval }}
	SaveRetainInterval int32

	// SaveTopK keeps only the top K checkpoints by metric (NeMo 4).
	// Templates use: {{ .SaveTopK }}
	SaveTopK int32

	// StorageSize is the PVC size for checkpoint storage.
	// Templates use: {{ .StorageSize }}
	StorageSize string

	// TestScale controls orchestration strategy for NCCL tests.
	// Templates use: {{ .TestScale }}
	TestScale string

	// MaxBytes is the max message size for NCCL tests.
	// Templates use: {{ .MaxBytes }}
	MaxBytes string

	// NumIterations is the NCCL -n flag.
	// Templates use: {{ .NumIterations }}
	NumIterations int32

	// NumCycles is the NCCL -N flag.
	// Templates use: {{ .NumCycles }}
	NumCycles int32

	// MaxConcurrent limits simultaneous jobs.
	// Templates use: {{ .MaxConcurrent }}
	MaxConcurrent int32

	// MinGroupSize is the smallest group at which bisection stops.
	// Templates use: {{ .MinGroupSize }}
	MinGroupSize int32

	// TimeoutPerJob is the max duration per job for diagnose mode.
	// Templates use: {{ .TimeoutPerJob }}
	TimeoutPerJob string

	// MeasurementTimeout is the max duration to wait for measurement data after Job success.
	// Templates use: {{ .MeasurementTimeout }}
	MeasurementTimeout string

	// Thresholds maps metric names to CEL expressions.
	// Templates use: {{- range $k, $v := .Thresholds }}
	Thresholds map[string]string

	// SourceRepo is the Git repository URL overriding the default upstream of
	// the source checkout an entry clones at pod start. Stays empty when the
	// user sets nothing; each entry supplies its own canonical fallback.
	// Templates use: {{ if .SourceRepo }}{{ .SourceRepo }}{{ else }}<entry default>{{ end }}
	SourceRepo string

	// DCGMHost is the DCGM hostengine address overriding the default
	// `dcgmi diag --host` value. Stays empty when the user sets nothing; the
	// entry supplies its own default, and platform overrides that repoint the
	// default skip their patch when it is set.
	// Templates use: {{ if .DCGMHost }}{{ .DCGMHost }}{{ else }}<entry default>{{ end }}
	DCGMHost string

	// TP is tensor-model-parallel size from meta.yaml for the resolved architecture.
	// Templates use: {{ .TP }}
	TP int32

	// PP is pipeline-model-parallel size from meta.yaml for the resolved architecture.
	// Templates use: {{ .PP }}
	PP int32

	// EP is expert-model-parallel size from meta.yaml for the resolved architecture.
	// Templates use: {{ .EP }}
	EP int32
}

func init() {
	if err := loadAndRegisterEntries(); err != nil {
		panic("catalog: " + err.Error())
	}
}

// TemplateFuncs returns the function map available to catalog entry templates
// and to the shared fragments under entries/_lib/.
//
// Anything that renders those fragments must use this map. pkg/platform renders
// _lib fragments too (for WorkloadRun overrides) and previously defined its own
// reduced map containing only lib and indent. Because a template that calls an
// unregistered function fails to parse, and both render paths panic on parse
// failure, a fragment using repeat or trimSuffix rendered fine through the
// catalog and would have crashed the process through pkg/platform. One map
// removes that class of divergence.
//
// Implement only the helpers used by the embedded templates, avoiding a full
// sprig dependency.
func TemplateFuncs() template.FuncMap {
	return template.FuncMap{
		"indent": func(spaces int, s string) string {
			pad := strings.Repeat(" ", spaces)
			return pad + strings.ReplaceAll(s, "\n", "\n"+pad)
		},
		"trimSuffix": func(suffix, s string) string {
			return strings.TrimSuffix(s, suffix)
		},
		"repeat": func(count int, s string) string {
			return strings.Repeat(s, count)
		},
		"int": func(v any) int {
			switch n := v.(type) {
			case int:
				return n
			case int32:
				return int(n)
			case int64:
				return int(n)
			case float64:
				return int(n)
			default:
				return 0
			}
		},
		"add":       func(a, b int) int { return a + b },
		"mul":       func(a, b int) int { return a * b },
		"div":       func(a, b int) int { return a / b },
		"toYaml":    toYaml,
		"toMpiArgs": toMpiArgs,
	}
}

// toMpiArgs converts a rendered YAML env-format list (- name: VAR / value: V)
// to OpenMPI -x argument format (- -x / - "VAR=VALUE"). Values are always
// double-quoted to handle special characters uniformly.
// Usage: {{ lib "nccl/platform-env.yaml" . | toMpiArgs | indent 12 }}
func toMpiArgs(envYAML string) (string, error) {
	type envEntry struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	var entries []envEntry
	if err := yaml.Unmarshal([]byte(envYAML), &entries); err != nil {
		return "", fmt.Errorf("toMpiArgs: %w", err)
	}
	var lines []string
	for _, e := range entries {
		combined := e.Name + "=" + e.Value
		lines = append(lines, "- -x")
		lines = append(lines, `- "`+strings.ReplaceAll(combined, `"`, `\"`)+`"`)
	}
	return strings.Join(lines, "\n"), nil
}

// toYaml marshals a value to a YAML string, trimming the trailing newline.
func toYaml(v any) string {
	data, err := yaml.Marshal(v)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(data), "\n")
}

// loadAndRegisterEntries discovers all YAML templates under entries/*/*.yaml,
// compiles them at init time, and registers entries whose Build closures
// execute the template with runtime data before unmarshaling.
func loadAndRegisterEntries() error {
	funcs := TemplateFuncs()

	return fs.WalkDir(entriesFS, "entries", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(path) != ".yaml" {
			return nil
		}

		// Only register top-level entry files (entries/{domain}/{variant}.yaml).
		// Skip config data files in subdirectories (e.g., entries/training/nemotron5-8b/configs/train.sh)
		// and shared library files (entries/_lib/).
		rel := strings.TrimPrefix(path, "entries/")
		if strings.HasPrefix(rel, "_lib/") || strings.Count(rel, "/") != 1 {
			return nil
		}

		domain, variant, parseErr := parsePath(path)
		if parseErr != nil {
			return parseErr
		}

		data, readErr := entriesFS.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("reading %s: %w", path, readErr)
		}

		// Build per-entry function map with includeFile closure.
		dir := filepath.Dir(path) // e.g., "entries/training"
		entryFuncs := template.FuncMap{}
		maps.Copy(entryFuncs, funcs)
		entryFuncs["includeFile"] = makeIncludeFile(dir, variant)
		entryFuncs["includeTemplate"] = makeIncludeTemplate(dir, variant, entryFuncs)
		entryFuncs["lib"] = makeLibTemplate(entryFuncs)

		// Compile template at init time — fail fast on syntax errors.
		tmpl, tmplErr := template.New(path).Funcs(entryFuncs).Parse(string(data))
		if tmplErr != nil {
			return fmt.Errorf("compiling template %s: %w", path, tmplErr)
		}

		// Validate the template renders with empty data (catches missing keys early).
		var buf bytes.Buffer
		if execErr := tmpl.Execute(&buf, TemplateData{}); execErr != nil {
			return fmt.Errorf("validating template %s: %w", path, execErr)
		}

		// Read optional metadata (e.g., minGPUs) from meta.yaml.
		meta := discoverEntryMeta(dir, variant)

		Register(domain, variant, Entry{
			MinGPUs:       meta.MinGPUs,
			TimeoutPerJob: meta.TimeoutPerJob,
			Iterations:    defaultIterations(buf.Bytes()),
			MaxValidNodes: func(availableNodes, gpusPerNode int32, gpuArch string) int32 {
				for n := availableNodes; n >= 1; n-- {
					totalGPUs := n * gpusPerNode
					if meta.MinGPUs > 0 && totalGPUs < meta.MinGPUs {
						continue
					}
					tp, pp, ep := meta.getParallel(ConfigArch(gpuArch))
					if tp > 0 && pp > 0 && totalGPUs%(tp*pp) != 0 {
						continue
					}
					// EP requires DP to be divisible by EP.
					if ep > 0 && tp > 0 && pp > 0 {
						dp := totalGPUs / (tp * pp)
						if dp%ep != 0 {
							continue
						}
					}
					return n
				}
				return 0
			},
			Build: func(target nvcrev1alpha1.TargetSpec, config BuildConfig) (nvcrev1alpha1.WorkflowSpec, error) {
				if config.GPUArchitecture == "" {
					return nvcrev1alpha1.WorkflowSpec{}, fmt.Errorf(
						"%s/%s: GPUArchitecture is required but was not provided",
						domain, variant)
				}
				// The OCI RDMA fragment renders on every target, so a caller
				// that forgot to name its network would otherwise attach an
				// empty name (ADR-103).
				if config.MlnxPerNode > 0 && config.OCISecondaryNetwork == "" {
					return nvcrev1alpha1.WorkflowSpec{}, fmt.Errorf(
						"%s/%s: OCISecondaryNetwork is required when MlnxPerNode is above 0",
						domain, variant)
				}

				configArch := ConfigArch(config.GPUArchitecture)

				// Validate GPU count against entry constraints.
				if err := validateParallelism(domain, variant, meta, configArch, config.NodesPerJob, config.GpusPerNode); err != nil {
					return nvcrev1alpha1.WorkflowSpec{}, err
				}

				td := buildTemplateData(config, configArch, variant, meta)

				var rendered bytes.Buffer
				if err := tmpl.Execute(&rendered, td); err != nil {
					return nvcrev1alpha1.WorkflowSpec{}, fmt.Errorf("executing template %s/%s: %w", domain, variant, err)
				}

				var spec nvcrev1alpha1.WorkflowSpec
				if err := yaml.Unmarshal(rendered.Bytes(), &spec); err != nil {
					return nvcrev1alpha1.WorkflowSpec{}, fmt.Errorf("parsing rendered %s/%s: %w", domain, variant, err)
				}

				spec.Orchestration.Target = &target

				// Override repeat count (orchestration iterations) if specified.
				if config.RepeatCount > 0 {
					spec.Orchestration.Iterations = int(config.RepeatCount)
				}

				// Override maxRestarts if specified and checkpoint is configured.
				if config.MaxRestarts > 0 && spec.JobTemplate.Spec.Checkpoint != nil {
					restarts := config.MaxRestarts
					spec.JobTemplate.Spec.Checkpoint.MaxRestarts = &restarts
				}

				return spec, nil
			},
		})
		return nil
	})
}

// buildTemplateData creates a TemplateData from BuildConfig, applying defaults for unset fields.
func buildTemplateData(config BuildConfig, configArch, variant string, meta entryMeta) TemplateData {
	td := TemplateData{
		ImagePullSecrets:           config.ImagePullSecrets,
		NodesPerJob:                config.NodesPerJob,
		GpusPerNode:                config.GpusPerNode,
		GpuRequestPerNode:          config.GpusPerNode,
		MlnxPerNode:                config.MlnxPerNode,
		NicResourceName:            config.NicResourceName,
		Fabric:                     config.Fabric,
		EFAPerNode:                 max(config.EFAPerNode, 1),
		RDMADeviceAccess:           config.RDMADeviceAccess,
		RDMADeviceClassName:        config.RDMADeviceClassName,
		RDMADeviceSelector:         config.RDMADeviceSelector,
		HasNetworkAttachments:      len(config.NetworkAttachments) > 0,
		OCISecondaryNetwork:        config.OCISecondaryNetwork,
		GKETCPXONetworks:           config.GKETCPXONetworks,
		EnableMNNVL:                config.EnableMNNVL,
		EnableCheckpoint:           config.EnableCheckpoint,
		MaxSteps:                   config.MaxSteps,
		GemmFloorTFLOPS:            config.GemmFloorTFLOPS,
		ExitDurationMins:           config.ExitDurationMins,
		StartupStallTimeoutSeconds: config.StartupStallTimeoutSeconds,
		GPUArchitecture:            config.GPUArchitecture,
		ConfigArch:                 configArch,
		EntryName:                  variant,
		SaveInterval:               config.SaveInterval,
		SaveRetainInterval:         config.SaveRetainInterval,
		SaveTopK:                   config.SaveTopK,
		TestScale:                  config.TestScale,
		MaxBytes:                   config.MaxBytes,
		NumIterations:              config.NumIterations,
		NumCycles:                  config.NumCycles,
		MaxConcurrent:              config.MaxConcurrent,
		MinGroupSize:               config.MinGroupSize,
		TimeoutPerJob:              config.TimeoutPerJob,
		MeasurementTimeout:         config.MeasurementTimeout,
		Thresholds:                 config.Thresholds,
		SourceRepo:                 config.SourceRepo,
		DCGMHost:                   config.DCGMHost,
	}
	if len(td.GKETCPXONetworks) == 0 {
		td.GKETCPXONetworks = DefaultGKETCPXONetworks()
	}
	tcpxo, _, _ := TCPXOPluginProfileFor(config.TCPXOPluginVersion)
	td.GCPH100NCCLImage = tcpxo.NCCLImage
	td.GCPH100TrainingImage = tcpxo.TrainingImage
	td.TCPXODaemonImage = tcpxo.DaemonImage
	td.TCPXODaemonArgs = tcpxo.DaemonArgs
	if td.MaxSteps == 0 {
		td.MaxSteps = DefaultMaxSteps
	}
	// DCGM's two knobs, resolved per architecture from the entry's own meta.
	// Resolved here rather than in the template because the table belongs with
	// the entry, and a chain of template conditionals over every known
	// architecture would be unreadable and would silently fall through for an
	// architecture nobody added a branch for.
	//
	// An operator's gemmFloorTFLOPS is left exactly as given: it is an
	// absolute override of the product, not an input to it.
	// The RAW architecture, not configArch. ConfigArch collapses gb300 into
	// gb200, which is right for parallelism, where the two share a GPU count
	// and therefore a tp/pp/ep shape, and wrong here: GB300 is materially
	// faster than GB200, DCGM's table gives them different targets, and under
	// the collapse a "gb300" key would be dead while looking armed. The lookup
	// below is the only consumer that needs them distinguished, so the
	// collapse stays where it belongs rather than being widened.
	td.GemmTargetGFLOPS = meta.getGemmTarget(config.GPUArchitecture)
	td.GemmMinRatioPercent = meta.GemmMinRatioPercent
	td.HarnessImageTag = HarnessImageTag(buildVersion)
	if td.ExitDurationMins == 0 {
		td.ExitDurationMins = DefaultExitDurationMins
	}
	if td.StartupStallTimeoutSeconds == 0 {
		td.StartupStallTimeoutSeconds = DefaultStartupStallTimeoutSeconds
	}
	if td.SaveInterval == 0 {
		td.SaveInterval = DefaultSaveInterval
	}
	if td.SaveRetainInterval == 0 {
		td.SaveRetainInterval = DefaultSaveRetainInterval
	}
	if td.SaveTopK == 0 {
		td.SaveTopK = DefaultSaveTopK
	}
	td.StorageSize = config.StorageSize
	if td.StorageSize == "" {
		td.StorageSize = DefaultStorageSize
	}
	if config.StorageClassName != nil {
		td.StorageClassName = *config.StorageClassName
	}
	if td.TestScale == "" {
		td.TestScale = DefaultTestScale
	}
	// intra-node means each node is tested on its own, which is one node per
	// Job. Partitioning reads the workload's numNodes, so this is the knob that
	// makes the setting do anything; without it the template rendered the full
	// node count and the scale was a no-op.
	if td.TestScale == nvcrev1alpha1.TestScaleIntraNode {
		td.NodesPerJob = 1
	}
	if td.MaxBytes == "" {
		td.MaxBytes = DefaultMaxBytes
	}
	if td.NumIterations == 0 {
		if td.TestScale == nvcrev1alpha1.TestScaleDiagnose {
			td.NumIterations = DiagnoseNumIterations
		} else {
			td.NumIterations = DefaultNumIterations
		}
	}
	if td.NumCycles == 0 {
		if td.TestScale == nvcrev1alpha1.TestScaleDiagnose {
			td.NumCycles = DiagnoseNumCycles
		} else {
			td.NumCycles = DefaultNumCycles
		}
	}
	if td.MinGroupSize == 0 {
		td.MinGroupSize = DefaultMinGroupSize
	}
	td.TrainingCPULimit, td.TrainingMemoryLimit,
		td.TrainingCPURequest, td.TrainingMemoryRequest = resolveTrainingResources(config.Resources)
	td.TimeoutPerJob = resolveTimeoutPerJob(td.TimeoutPerJob, meta.TimeoutPerJob, td.TestScale)
	tp, pp, ep := meta.getParallel(configArch)
	if tp > 0 {
		td.TP = tp
	}
	if pp > 0 {
		td.PP = pp
	}
	if ep > 0 {
		td.EP = ep
	}
	return td
}

// defaultIterations extracts orchestration.iterations from an entry template
// rendered with empty data. The iteration count is a static literal in every
// entry (no template variables), so the empty render carries it faithfully.
// Best effort: any parse failure falls back to 1, the catalog-wide value.
func defaultIterations(emptyRender []byte) int {
	var spec nvcrev1alpha1.WorkflowSpec
	if err := yaml.Unmarshal(emptyRender, &spec); err != nil {
		return 1
	}
	if spec.Orchestration.Iterations < 1 {
		return 1
	}
	return spec.Orchestration.Iterations
}

// resolveTrainingResources resolves the CPU/memory values that training
// entries template into their container resources. Each value falls back to
// its DGX-class default independently, so a user who overrides only the
// memory keeps the default CPU sizing (and vice versa). When a request and
// its matching limit are both set, an inverted pair never reaches here: the
// controller fails the Certification with InvalidResources before it creates
// any Workflow, and nvcrectl refuses the file (ValidateCertificationResources
// in pkg/controller/resources_validation.go; the CRD cannot check it, see
// ADR-105). A partial override that inverts against a default (e.g. a
// request raised above the default limit) still fails loudly at pod
// admission rather than silently here.
func resolveTrainingResources(res *nvcrev1alpha1.CategoryResources) (cpuLimit, memLimit, cpuRequest, memRequest string) {
	cpuLimit = DefaultTrainingCPULimit
	memLimit = DefaultTrainingMemoryLimit
	cpuRequest = DefaultTrainingCPURequest
	memRequest = DefaultTrainingMemoryRequest
	if res == nil {
		return cpuLimit, memLimit, cpuRequest, memRequest
	}
	if res.Limits != nil {
		if res.Limits.CPU != nil {
			cpuLimit = res.Limits.CPU.String()
		}
		if res.Limits.Memory != nil {
			memLimit = res.Limits.Memory.String()
		}
	}
	if res.Requests != nil {
		if res.Requests.CPU != nil {
			cpuRequest = res.Requests.CPU.String()
		}
		if res.Requests.Memory != nil {
			memRequest = res.Requests.Memory.String()
		}
	}
	return cpuLimit, memLimit, cpuRequest, memRequest
}

// resolveTimeoutPerJob resolves the effective timeoutPerJob for an entry.
// Precedence: explicit user value > entry meta.yaml default > test-scale
// global default. Used by buildTemplateData at render time and by
// Entry.EffectiveTimeoutPerJob for offline derivation (nvcrectl --wait).
func resolveTimeoutPerJob(userTimeout, entryDefault, testScale string) string {
	if userTimeout != "" {
		return userTimeout
	}
	if entryDefault != "" {
		return entryDefault
	}
	if testScale == nvcrev1alpha1.TestScaleDiagnose {
		return DiagnoseTimeoutPerJob
	}
	return DefaultTimeoutPerJob
}

// makeIncludeFile returns a template function that reads files relative to the
// entry's sibling directory. For example, for entry "entries/training/nemotron5-8b.yaml",
// includeFile("configs/gb200_4_node.yaml") reads "entries/training/nemotron5-8b/configs/train.sh".
// Returns empty string if the file doesn't exist — override sections may reference
// files that only exist for certain numNodes values, and those overrides are resolved
// after template rendering. Post-render validation catches truly missing configs.
func makeIncludeFile(dir, variant string) func(string) string {
	return func(relPath string) string {
		fullPath := filepath.Join(dir, variant, relPath)
		data, err := entriesFS.ReadFile(fullPath)
		if err != nil {
			return ""
		}
		return strings.TrimSuffix(string(data), "\n")
	}
}

// makeIncludeTemplate returns a template function that reads files relative to the
// entry's sibling directory and processes the content as a Go template with the
// provided data. This allows config files (e.g., NeMo YAML configs) to use
// template variables like {{ .MaxSteps }} and {{ .EnableCheckpoint }}.
func makeIncludeTemplate(dir, variant string, funcs template.FuncMap) func(string, any) (string, error) {
	return func(relPath string, data any) (string, error) {
		fullPath := filepath.Join(dir, variant, relPath)
		content, err := entriesFS.ReadFile(fullPath)
		if err != nil {
			return "", nil
		}
		tmpl, err := template.New(relPath).Funcs(funcs).Parse(string(content))
		if err != nil {
			return "", fmt.Errorf("parsing %s: %w", fullPath, err)
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, data); err != nil {
			return "", fmt.Errorf("executing %s: %w", fullPath, err)
		}
		return strings.TrimSuffix(buf.String(), "\n"), nil
	}
}

// TemplateFuncsWithLib returns TemplateFuncs with the "lib" function wired in,
// for renderers outside this package that pull in entries/_lib/ fragments but
// have no catalog entry directory of their own (see pkg/platform).
//
// lib is registered into the same map it renders with, so a fragment may call
// lib recursively.
func TemplateFuncsWithLib() template.FuncMap {
	funcs := TemplateFuncs()
	funcs["lib"] = makeLibTemplate(funcs)
	return funcs
}

// makeLibTemplate returns a template function that reads shared template fragments
// from entries/_lib/. Unlike includeFile/includeTemplate (which return empty string
// for missing files), lib returns an error — shared library files must exist.
func makeLibTemplate(funcs template.FuncMap) func(string, any) (string, error) {
	return func(relPath string, data any) (string, error) {
		fullPath := filepath.Join("entries/_lib", relPath)
		content, err := entriesFS.ReadFile(fullPath)
		if err != nil {
			return "", fmt.Errorf("lib %s: %w", relPath, err)
		}
		tmpl, err := template.New(relPath).Funcs(funcs).Parse(string(content))
		if err != nil {
			return "", fmt.Errorf("parsing lib %s: %w", fullPath, err)
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, data); err != nil {
			return "", fmt.Errorf("executing lib %s: %w", fullPath, err)
		}
		return strings.TrimSuffix(buf.String(), "\n"), nil
	}
}

// entryMeta holds optional metadata from a variant's meta.yaml file.
type entryMeta struct {
	MinGPUs     int32                   `yaml:"minGPUs"`
	Parallelism map[string]archParallel `yaml:"parallelism"`

	// GemmTargetGFLOPS and GemmMinRatioPercent are DCGM's two Targeted Stress
	// knobs, carried over unchanged: a per-architecture reference target and a
	// minimum ratio of it. The effective floor is their product, exactly as
	// DCGM computes target_perf_min_ratio * target_stress.
	//
	// GemmTargetGFLOPS is keyed by GPU architecture with a "default" fallback,
	// as Parallelism is, and is DCGM's per-SKU target_stress table in this
	// catalog's idiom. GFLOPS rather than TFLOPS because that is the unit
	// DCGM's table uses, so the numbers transfer without conversion and a
	// reviewer can compare them to their source.
	//
	// The statistic is DCGM's as well: the maximum achieved value. A GPU that
	// peaks above the floor and degrades through the soak passes, as it does
	// under DCGM, and the per-GPU rows are what report the decay (ADR-091).
	//
	// An architecture absent from the table with no "default" resolves to 0,
	// which leaves the harness reporting rows without a verdict. That is a
	// deliberate fail-open: a target guessed for hardware nobody measured
	// would fail healthy nodes, and a burn-in that rejects good hardware is
	// worse than one that only reports.
	GemmTargetGFLOPS    map[string]int32 `yaml:"gemmTargetGFLOPS"`
	GemmMinRatioPercent int32            `yaml:"gemmMinRatioPercent"`

	// TimeoutPerJob is the entry's default job timeout (e.g., "2h"). It wins
	// over the global defaults (DefaultTimeoutPerJob / DiagnoseTimeoutPerJob)
	// in every test scale — an entry that declares its runtime knows it better
	// than the scale heuristic — but an explicit user timeoutPerJob still wins.
	TimeoutPerJob string `yaml:"timeoutPerJob"`
}

// archParallel defines the parallelism config for a GPU architecture.
type archParallel struct {
	TP int32 `yaml:"tp"`
	PP int32 `yaml:"pp"`
	EP int32 `yaml:"ep"`
}

// validateParallelism checks GPU count against min, TP×PP divisibility, and DP%EP.
func validateParallelism(domain, variant string, meta entryMeta, arch string, nodesPerJob, gpusPerNode int32) error {
	if nodesPerJob <= 0 || gpusPerNode <= 0 {
		return nil
	}
	totalGPUs := nodesPerJob * gpusPerNode

	if meta.MinGPUs > 0 && totalGPUs < meta.MinGPUs {
		minNodes := (meta.MinGPUs + gpusPerNode - 1) / gpusPerNode
		return fmt.Errorf(
			"%s/%s: requires at least %d GPUs (%d nodes × %d GPUs/node), got %d GPUs (%d nodes); set nodesPerJob to %d or higher",
			domain, variant, meta.MinGPUs, minNodes, gpusPerNode, totalGPUs, nodesPerJob, minNodes)
	}

	tp, pp, ep := meta.getParallel(arch)
	if tp <= 0 || pp <= 0 {
		return nil
	}
	tppp := tp * pp
	if totalGPUs%tppp != 0 {
		return fmt.Errorf(
			"%s/%s: totalGPUs=%d (%d nodes × %d GPUs/node) must be divisible by TP×PP=%d (TP=%d, PP=%d); try nodesPerJob=%d or %d",
			domain, variant, totalGPUs, nodesPerJob, gpusPerNode, tppp, tp, pp,
			maxNodesBelow(totalGPUs, gpusPerNode, tppp),
			minNodesAbove(totalGPUs, gpusPerNode, tppp))
	}
	if ep > 0 {
		dp := totalGPUs / tppp
		if dp%ep != 0 {
			required := tppp * ep
			return fmt.Errorf(
				"%s/%s: totalGPUs=%d, DP=%d must be divisible by EP=%d; totalGPUs must be a multiple of %d (TP×PP×EP=%d×%d×%d)",
				domain, variant, totalGPUs, dp, ep, required, tp, pp, ep)
		}
	}
	return nil
}

// getParallel returns TP, PP, and EP for the given architecture, falling back
// to the "default" key if the arch isn't explicitly listed. Returns (0,0,0) if
// no parallelism metadata exists.
func (m entryMeta) getParallel(arch string) (tp, pp, ep int32) {
	if m.Parallelism == nil {
		return 0, 0, 0
	}
	if p, ok := m.Parallelism[arch]; ok {
		return p.TP, p.PP, p.EP
	}
	if p, ok := m.Parallelism["default"]; ok {
		return p.TP, p.PP, p.EP
	}
	return 0, 0, 0
}

// getGemmTarget returns the per-GPU reference target in GFLOPS for the given
// architecture, falling back to the "default" key, then to 0 when the entry
// declares no table.
func (m entryMeta) getGemmTarget(arch string) int32 {
	if m.GemmTargetGFLOPS == nil {
		return 0
	}
	if v, ok := m.GemmTargetGFLOPS[arch]; ok {
		return v
	}
	return m.GemmTargetGFLOPS["default"]
}

// maxNodesBelow returns the largest node count <= current where totalGPUs is divisible by tppp.
func maxNodesBelow(totalGPUs, gpusPerNode, tppp int32) int32 {
	for n := totalGPUs / gpusPerNode; n > 0; n-- {
		if (n*gpusPerNode)%tppp == 0 {
			return n
		}
	}
	return 0
}

// minNodesAbove returns the smallest node count >= current where totalGPUs is divisible by tppp.
func minNodesAbove(totalGPUs, gpusPerNode, tppp int32) int32 {
	for n := totalGPUs/gpusPerNode + 1; n <= totalGPUs; n++ {
		if (n*gpusPerNode)%tppp == 0 {
			return n
		}
	}
	return 0
}

// discoverEntryMeta reads meta.yaml from entries/{domain}/{variant}/ if it exists.
func discoverEntryMeta(dir, variant string) entryMeta {
	data, err := entriesFS.ReadFile(filepath.Join(dir, variant, "meta.yaml"))
	if err != nil {
		return entryMeta{}
	}
	var meta entryMeta
	if err := yaml.Unmarshal(data, &meta); err != nil {
		return entryMeta{}
	}
	return meta
}

// parsePath extracts domain and variant from "entries/{domain}/{variant}.yaml".
func parsePath(path string) (domain, variant string, err error) {
	rel := strings.TrimPrefix(path, "entries/")
	parts := strings.SplitN(rel, "/", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("unexpected path format: %s", path)
	}
	domain = parts[0]
	variant = strings.TrimSuffix(parts[1], ".yaml")
	if domain == "" || variant == "" {
		return "", "", fmt.Errorf("empty domain or variant in path: %s", path)
	}
	return domain, variant, nil
}
