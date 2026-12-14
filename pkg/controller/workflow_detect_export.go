// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/platform"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/podread"
)

// Exported field hints for GPUArchFallbackMessage, one per CLI surface.
const (
	GPUArchFieldHintCertification = gpuArchFieldHintCertification
	GPUArchFieldHintWorkloadRun   = gpuArchFieldHintWorkloadRun
	GPUArchFieldHintClusterInfo   = "gpusPerNode and mlnxPerNode on the Certification or WorkloadRun"
)

// GPUArchFallbackMessage is the exported version of gpuArchFallbackMessage
// for the CLI render and cluster-info paths, so every surface that sizes a
// workflow on an architecture missing from gpu-defaults.yaml prints the same
// text the controllers emit as the GPUArchitectureDefaults event (ADR-094).
// gpusPerNode and mlnxPerNode are the caller's resolved counts (field or
// catalog default). It returns "" for an empty, unknown, or listed architecture.
func GPUArchFallbackMessage(gpuArch string, gpusPerNode, mlnxPerNode int32, fieldHint string) string {
	return gpuArchFallbackMessage(gpuArch, gpusPerNode, mlnxPerNode, fieldHint)
}

// DetectPlatform is the exported version of detectPlatform for use by CLI tools.
func DetectPlatform(nodes []corev1.Node) string {
	return detectPlatform(nodes)
}

// DetectGPUArchitecture is the exported version of detectGPUArchitecture for
// use by CLI tools. Like the controllers, it reports the architecture that
// the most labeled nodes carry (gpu.MajorityArchitecture), so render, cluster
// info, and workloadrun previews agree with what a reconcile of the same
// target would detect.
func DetectGPUArchitecture(nodes []corev1.Node) string {
	return detectGPUArchitecture(nodes)
}

// ResolveNICResourceName is the exported version of resolveNICResourceName
// for use by the CLI dry-run paths, so "certification render --dry-run" and
// "workloadrun render --dry-run" resolve the NIC resource exactly as a
// reconcile of the same target would: field wins, detection only for on-prem
// GB200/GB300 and x86 HGX B200/B300, and only a single candidate allocatable at the resolved
// mlnxPerNode count on every node is used. mlnxPerNode must be the caller's
// fully resolved value (field or catalog default).
//
// refusalMessage is non-empty exactly when detection ran and refused to pick
// (name == ""); it is the same text the controllers emit as the
// NICResourceDetection event, for the CLI to print to stderr.
func ResolveNICResourceName(
	field *string, platformName, gpuArch string, nodes []corev1.Node, mlnxPerNode int32,
) (name, refusalMessage string, detectionRan bool) {
	d := resolveNICResourceName(field, platformName, gpuArch, nodes, mlnxPerNode)
	if d.Ran && d.Name == "" {
		refusalMessage = nicDetectionMessage(d)
	}
	return d.Name, refusalMessage, d.Ran
}

// ResolveGKETCPXONetworks is the exported version of resolveGKETCPXONetworks
// for use by the CLI dry-run path, so "certification render --dry-run"
// attaches the same GKE networks a reconcile of the same target would:
// detection only for GCP H100, and only exactly GKETCPXONICsPerNode networks
// allocatable on every node are used.
//
// names is empty when detection did not run or refused, and the catalog
// default is rendered. refusalMessage is non-empty exactly when detection ran
// and refused; it is the same text the controller emits as the
// GKENetworkDetection event, for the CLI to print to stderr.
func ResolveGKETCPXONetworks(
	platformName, gpuArch string, nodes []corev1.Node,
) (names []string, refusalMessage string, detectionRan bool) {
	d := resolveGKETCPXONetworks(platformName, gpuArch, nodes)
	if d.Ran && len(d.Names) == 0 {
		refusalMessage = gkeNetworkDetectionMessage(d)
	}
	return d.Names, refusalMessage, d.Ran
}

// ResolveTCPXOPluginVersion is the exported version of
// resolveTCPXOPluginVersion for use by the CLI dry-run path, so
// "certification render --dry-run" renders the same GCP H100 images a
// reconcile of the same target would: detection only for GCP H100, and only
// one plugin release tag on every node is used. reader must be able to list
// kube-system pods.
//
// version is the release every target node runs, mapped or not, for
// catalog.BuildConfig.TCPXOPluginVersion; empty when detection did not run or
// found none. fallbackMessage is non-empty exactly when detection ran and
// found no mapped release, so a fallback profile renders; it is the same text
// the controller emits as the TCPXOPluginDetection event, for the CLI to
// print to stderr.
func ResolveTCPXOPluginVersion(
	ctx context.Context, reader client.Reader, platformName, gpuArch string, nodes []corev1.Node,
) (version, fallbackMessage string, detectionRan bool) {
	d := resolveTCPXOPluginVersion(ctx, podread.New(reader, reader), platformName, gpuArch, nodes)
	if d.Ran && !d.Exact {
		fallbackMessage = tcpxoPluginDetectionMessage(d)
	}
	return d.Version, fallbackMessage, d.Ran
}

// BuildOverrideContext is the exported version of buildOverrideContext for use
// by CLI tools. fabric is the resolved fabric (ResolveFabric, or DefaultFabric
// offline).
func BuildOverrideContext(
	spec *nvcrev1alpha1.WorkflowSpec, orch *nvcrev1alpha1.OrchestrationStatus, nodes []corev1.Node, fabric string,
) OverrideContext {
	return buildOverrideContext(spec, orch, nodes, fabric)
}

// ResolveFabric is the exported version of resolveFabric for the CLI dry-run
// paths, so "certification render --dry-run" and "workloadrun render
// --dry-run" resolve the fabric exactly as a reconcile of the same target
// would. An explicit value the cluster cannot carry returns the error the
// controllers record as FabricValidationFailed.
func ResolveFabric(
	ctx context.Context, reader client.Reader, field nvcrev1alpha1.Fabric,
	platformName, gpuArch string, nodes []corev1.Node,
) (FabricResolution, error) {
	return resolveFabric(ctx, reader, field, platformName, gpuArch, nodes)
}

// IsFabricListRefused reports whether err is a fabric validation that could
// not run because the ResourceSlice list was refused. The CLI dry-run lists
// with the user's kubeconfig, so it warns on this one and keeps the explicit
// value, as it does for a refused OCI network list.
func IsFabricListRefused(err error) bool {
	fvErr, ok := errors.AsType[*fabricValidationError](err)
	return ok && fvErr.ListRefused
}

// OfflineFabric resolves the fabric for an offline render, which reads no
// cluster: field when set (checked only against the fabrics NVCRE renders on
// the target), otherwise the platform default, with the default EFA count.
func OfflineFabric(field nvcrev1alpha1.Fabric, platformName, gpuArch string) (FabricResolution, error) {
	return ResolveFabric(context.Background(), nil, field, platformName, gpuArch, nil)
}

// SettleUserFabricOverrides is the exported version of
// settleUserFabricOverrides for the workloadrun render path, which hands the
// user's spec.overrides to a Workflow the same way the WorkloadRun controller
// does: with every when.fabric matcher settled against an explicit
// spec.fabric, or against the fabric resolved from discovered nodes.
func SettleUserFabricOverrides(
	spec *nvcrev1alpha1.WorkloadRunSpec, nodesFound bool, fabric FabricResolution,
) []nvcrev1alpha1.OverrideSpec {
	return settleUserFabricOverrides(spec, nodesFound, fabric)
}

// ApplyOverridesWithTracking is the exported version of applyOverridesWithTracking for use by CLI tools.
func ApplyOverridesWithTracking(spec *nvcrev1alpha1.WorkflowSpec, octx OverrideContext) ([]nvcrev1alpha1.AppliedOverride, error) {
	return applyOverridesWithTracking(spec, octx)
}

// ApplyWRPreTemplateOverrides is the exported version of
// applyWRPreTemplateOverrides for use by CLI tools, so the "workloadrun
// render" preview bakes the same platform mpirun args into the spec that the
// controller bakes at reconcile time.
func ApplyWRPreTemplateOverrides(spec *nvcrev1alpha1.WorkloadRunSpec, overrides []platform.WorkloadRunOverride, octx OverrideContext) {
	applyWRPreTemplateOverrides(spec, overrides, octx)
}

// DiscoverTargetNodes is the exported version of discoverTargetNodes for use by CLI tools.
//
// It drops the cordoned-node list that discoverTargetNodes also returns. Only
// the Workflow reconciler records coverage on status; CLI callers want the
// nodes a run would actually use. Widen this if a CLI ever needs to report what
// was skipped.
//
// reader also serves the ResourceSlice fallback List, which is safe because CLI
// clients are uncached client.New clients.
func DiscoverTargetNodes(ctx context.Context, reader client.Reader, target *nvcrev1alpha1.TargetSpec) ([]corev1.Node, error) {
	nodes, _, _, err := discoverTargetNodes(ctx, reader, reader, target)
	return nodes, err
}

// DiscoverTargetNodesWithSynthesized is DiscoverTargetNodes plus the names of
// the nodes whose nvidia.com/gpu.product label was synthesized from
// ResourceSlice attributes rather than read off the stored Node.
//
// render needs the distinction for the same reason the reconciler does: a
// synthesized label exists only on the returned copies, so an affinity term
// built from it matches nothing on a real API server.
func DiscoverTargetNodesWithSynthesized(
	ctx context.Context, reader client.Reader, target *nvcrev1alpha1.TargetSpec,
) (nodes []corev1.Node, synthesizedProducts []string, err error) {
	nodes, _, synthesizedProducts, err = discoverTargetNodes(ctx, reader, reader, target)
	return nodes, synthesizedProducts, err
}

// ResolveOCISecondaryNetwork is the exported version of
// resolveOCISecondaryNetwork for the CLI dry-run path, so "certification
// render --dry-run" picks the OCI RDMA network exactly as a reconcile of the
// same Certification would (ADR-103). notice is the SecondaryNetworkDetection
// event text when several equivalent candidates were found, and empty
// otherwise. On failure, err carries the controller's message, and forbidden
// is true when the list itself was refused, which dry-run turns into a
// warning because it lists with the user's kubeconfig.
func ResolveOCISecondaryNetwork(
	ctx context.Context, reader client.Reader, namespace string,
) (name, notice string, forbidden bool, err error) {
	sel, err := resolveOCISecondaryNetwork(ctx, reader, namespace)
	if err != nil {
		if snErr, ok := errors.AsType[*secondaryNetworkError](err); ok {
			return "", "", snErr.Forbidden, snErr
		}
		return "", "", false, err
	}
	if len(sel.Skipped) > 0 {
		notice = ociNetworkSkippedMessage(sel)
	}
	return sel.Name, notice, false, nil
}

// FabricNames lists the values spec.fabric and --fabric accept (ADR-110).
func FabricNames() []string {
	return []string{
		string(nvcrev1alpha1.FabricEFA), string(nvcrev1alpha1.FabricIB),
		string(nvcrev1alpha1.FabricRoCE), string(nvcrev1alpha1.FabricTCPXO),
	}
}

// FabricNamesList is FabricNames joined for flag help text.
func FabricNamesList() string {
	return strings.Join(FabricNames(), ", ")
}

// ParseFabricFlag validates a --fabric value. "" is accepted and means the
// flag was not given.
func ParseFabricFlag(value string) (nvcrev1alpha1.Fabric, error) {
	if value == "" || slices.Contains(FabricNames(), value) {
		return nvcrev1alpha1.Fabric(value), nil
	}
	return "", fmt.Errorf("invalid --fabric %q: must be one of %s", value, FabricNamesList())
}

// DefaultFabric is the exported version of defaultFabric: the fabric NVCRE
// renders for a platform and GPU architecture when spec.fabric is unset and
// nothing is detected (ADR-110).
func DefaultFabric(platformName, gpuArch string) string {
	return defaultFabric(platformName, gpuArch)
}

// FabricNodes is the exported version of fabricNodes for the CLI dry-run
// paths. The certification controller applies the capacity filter per
// category; "certification render --dry-run" passes the spec-level count, so
// a category with its own gpusPerNode can see a different set.
func FabricNodes(nodes []corev1.Node, gpusPerNode int32) []corev1.Node {
	return fabricNodes(nodes, gpusPerNode)
}

// FabricNodesForResource is the exported version of fabricNodesForResource for
// the WorkloadRun CLI dry-run path when spec.gpuResourceName is set.
func FabricNodesForResource(nodes []corev1.Node, gpusPerNode int32, gpuResource corev1.ResourceName) []corev1.Node {
	return fabricNodesForResource(nodes, gpusPerNode, gpuResource)
}

// OverridesUseFabric is the exported version of overridesUseFabric, so
// "workflow render --dry-run" decides whether to resolve the fabric exactly as
// the Workflow controller does.
func OverridesUseFabric(overrides []nvcrev1alpha1.OverrideSpec) bool {
	return overridesUseFabric(overrides)
}
