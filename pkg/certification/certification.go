// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package certification

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/NVIDIA/cluster-readiness-engine/pkg/kubeconfig"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/bundle"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/catalog"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/cluster"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/controller"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/gpu"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/platform"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/render"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/report"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/setup"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/threshold"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/workload"
)

// NewCommand returns the "certification" cobra command.
// version is threaded through to init/setup operations.
func NewCommand(version string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "certification",
		Short: "Certification management commands",
	}
	cmd.AddCommand(newCertificationRenderCommand())
	cmd.AddCommand(newListCategoriesCommand())
	cmd.AddCommand(newRunCommand(version))
	cmd.AddCommand(newReportCommand())
	return cmd
}

func newListCategoriesCommand() *cobra.Command {
	var outputFormat string

	cmd := &cobra.Command{
		Use:   "list-categories",
		Short: "List available catalog categories",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runListCategories(outputFormat)
		},
	}

	cmd.Flags().StringVar(&outputFormat, "output", "table", "Output format: table, yaml, or json")
	return cmd
}

const outputJSON = "json"

// nvcreAPIVersion is the apiVersion string used for rendered nvcre.nvidia.com
// resources (Certification, etc.).
const nvcreAPIVersion = "nvcre.nvidia.com/v1alpha1"

func runListCategories(format string) error {
	categories := catalog.List()

	switch format {
	case outputJSON:
		data, err := json.MarshalIndent(categories, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal json: %w", err)
		}
		fmt.Println(string(data))
	case "yaml":
		data, err := yaml.Marshal(categories)
		if err != nil {
			return fmt.Errorf("marshal yaml: %w", err)
		}
		fmt.Print(string(data))
	default: // table
		fmt.Printf("%-20s %s\n", "DOMAIN", "VARIANT")
		for _, c := range categories {
			fmt.Printf("%-20s %s\n", c.Domain, c.Variant)
		}
	}
	return nil
}

func newCertificationRenderCommand() *cobra.Command {
	var outputFormat string
	var dryRun bool
	var platformFlag string
	var gpuArchFlag string
	var fabricFlag string

	configFlags := kubeconfig.NewConfigFlags(true)
	*configFlags.Namespace = defaultKubeNamespace
	cmd := &cobra.Command{
		Use:   "render [flags] <certification.yaml>",
		Short: "Render all Workflows from a Certification",
		Long: fmt.Sprintf(`Reads a Certification YAML, looks up each category in the catalog,
and renders the Workflows that the controller would create.

With --dry-run, connects to a cluster, applies overrides per Workflow,
and validates resolved resources via server-side dry-run.

Use --platform to simulate platform-specific overrides (e.g., EFA volumes
on AWS) without connecting to a cluster. Valid values: %s.

Use --gpu-arch to set the GPU architecture offline (e.g. a DRA-only GPU
stack whose nodes carry no nvidia.com/gpu.product label). It wins over the
nodeSelector-derived value when set and cannot be combined with --dry-run,
which detects the architecture from real nodes.`, platform.NamesList()),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return fmt.Errorf(
					"requires a certification YAML file as argument\n\n" +
						"Usage: nvcrectl certification render [flags] <certification.yaml>",
				)
			}
			return runCertificationRender(args[0], outputFormat, dryRun, configFlags, platformFlag, gpuArchFlag, fabricFlag)
		},
	}

	cmd.Flags().StringVar(&outputFormat, "output", "yaml", "Output format: yaml or json")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false,
		"Connect to cluster, discover real nodes, and validate via server-side dry-run")
	cmd.Flags().StringVar(&platformFlag, "platform", "",
		"Simulate platform for override matching ("+platform.NamesList()+")")
	cmd.Flags().StringVar(&gpuArchFlag, "gpu-arch", "",
		"GPU architecture for offline render; wins over the target nodeSelector's nvidia.com/gpu.product label")
	cmd.Flags().StringVar(&fabricFlag, "fabric", "",
		"Network fabric to render for ("+controller.FabricNamesList()+"); wins over spec.fabric")
	configFlags.AddFlags(cmd.Flags())

	return cmd
}

func runCertificationRender(certFile, outputFormat string, dryRun bool,
	configFlags *kubeconfig.ConfigFlags, platformFlag, gpuArchFlag, fabricFlag string) error {
	namespace := *configFlags.Namespace

	if err := platform.ValidateFlag(platformFlag); err != nil {
		return err
	}
	fabricOverride, err := controller.ParseFabricFlag(fabricFlag)
	if err != nil {
		return err
	}

	if dryRun && gpuArchFlag != "" {
		return errors.New("--dry-run detects the GPU architecture from cluster nodes; cannot combine with --gpu-arch")
	}
	gpuArchOverride, err := catalog.ParseGPUArchFlag(gpuArchFlag)
	if err != nil {
		return err
	}

	cert, err := readCertification(certFile)
	if err != nil {
		return err
	}
	// --fabric stands in for spec.fabric, so it is validated exactly as the
	// field would be (ADR-110).
	if fabricOverride != "" {
		cert.Spec.Fabric = fabricOverride
	}

	// When --dry-run, connect early so we can auto-detect GPU architecture
	// from cluster nodes if not specified in the nodeSelector. The result is
	// kept in gpuArchOverride, never written back into
	// cert.Spec.Target.NodeSelector: that is the real API-level selector
	// discoverTargetNodes uses for every future reconcile of this
	// Certification.
	var dryRunClient client.Client
	var dryRunNodes []corev1.Node
	// Names of the nodes whose nvidia.com/gpu.product label discovery synthesized
	// from ResourceSlices. The affinity build in DryRunCreate needs it, because a
	// term matching a synthesized value would match nothing on this very cluster.
	var synthesizedProducts []string
	var gkeTCPXONetworks []string
	var tcpxoPluginVersion string
	var dryRunFabric controller.FabricResolution
	if dryRun {
		var cErr error
		dryRunClient, cErr = render.NewK8sClient(configFlags)
		if cErr != nil {
			return fmt.Errorf("build kubernetes client: %w", cErr)
		}

		if catalog.GPUArchFromNodeSelector(cert.Spec.Target.NodeSelector) == "" {
			ctx := context.Background()
			_, gpuProduct, gpuErr := cluster.DiscoverGPUNodes(ctx, dryRunClient, &cert.Spec.Target)
			if gpuErr != nil {
				return gpuErr
			}
			gpuArchOverride = gpu.ParseProduct(gpuProduct)
		}

		// Discover the target nodes up front: NIC resource auto-detection
		// (ADR-075) must run before templates render (renderCertification
		// bakes the name into the TrainingRuntime dependency), and the
		// per-workflow resolve below reuses the same list. The offline path
		// (no --dry-run) has no cluster and stays field-only.
		ctx := context.Background()
		var nodesErr error
		dryRunNodes, synthesizedProducts, nodesErr = controller.DiscoverTargetNodesWithSynthesized(
			ctx, dryRunClient, &cert.Spec.Target)
		if nodesErr != nil {
			return fmt.Errorf("discover nodes: %w", nodesErr)
		}
		applyNICDetection(cert, dryRunNodes, platformFlag)
		var fabricErr error
		dryRunFabric, fabricErr = resolveDryRunFabric(ctx, dryRunClient, cert, dryRunNodes, platformFlag, os.Stderr)
		if fabricErr != nil {
			return fabricErr
		}
		gkeTCPXONetworks = detectGKETCPXONetworks(dryRunNodes, platformFlag)
		tcpxoPluginVersion = detectTCPXOPluginVersion(ctx, dryRunClient, dryRunNodes, platformFlag)
	}

	// Both paths below render twice when a Workflow attaches the OCI RDMA
	// network (ADR-103): --dry-run with the network detected as the controller
	// detects it, offline with catalog.DefaultOCISecondaryNetwork.
	var workflows []nvcrev1alpha1.Workflow

	// Collect dry-run results per workflow for summary output after YAML.
	type workflowResults struct {
		name    string
		results []render.DryRunResult
	}
	var allResults []workflowResults

	if dryRun {
		ctx := context.Background()
		nodes := dryRunNodes
		if len(nodes) == 0 {
			var nErr error
			nodes, synthesizedProducts, nErr = controller.DiscoverTargetNodesWithSynthesized(
				ctx, dryRunClient, &cert.Spec.Target)
			if nErr != nil {
				return fmt.Errorf("discover nodes: %w", nErr)
			}
		}

		workflows, err = renderDryRun(ctx, cert, nodes, platformFlag, gpuArchOverride, gkeTCPXONetworks,
			tcpxoPluginVersion, dryRunFabric, dryRunClient, namespace, os.Stderr)
		if err != nil {
			return err
		}

		for i := range workflows {
			results, dryRunErr := render.DryRunCreate(
				ctx, dryRunClient, namespace, &workflows[i].Spec, nodes, synthesizedProducts)
			if dryRunErr != nil {
				return fmt.Errorf("dry-run workflow %s: %w", workflows[i].Name, dryRunErr)
			}
			allResults = append(allResults, workflowResults{
				name:    workflows[i].Name,
				results: results,
			})
		}
	} else if workflows, err = renderOffline(cert, platformFlag, gpuArchOverride, os.Stderr); err != nil {
		return err
	}

	switch outputFormat {
	case outputJSON:
		data, err := json.MarshalIndent(workflows, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal json: %w", err)
		}
		fmt.Println(string(data))
	default: // yaml
		for i, wf := range workflows {
			if i > 0 {
				fmt.Println("---")
			}
			data, err := yaml.Marshal(wf)
			if err != nil {
				return fmt.Errorf("marshal yaml: %w", err)
			}
			fmt.Print(string(data))
		}
	}

	for _, wr := range allResults {
		render.PrintDryRunSummary("Dry-run validation: "+wr.name, wr.results)
	}

	return nil
}

// renderDryRun renders and resolves every category against the discovered
// nodes. Node defaults come from the platform the controller detects unless
// --platform names one, as for the detections that run before it:
// architecture defaults would request NICs the controller does not, such as
// eight on OCI GB200, and OCI RDMA network detection would then look for a
// network the controller never needs (ADR-103). Detection lists through
// reader and, like the controller, prefers NADs in the Certification's
// namespace; a manifest that sets none is dry-run in namespace (--namespace,
// "default" unless given). When --platform names another platform than the
// nodes', the controller would attach no OCI network there, so detection is
// skipped with a warning and the default rendered.
func renderDryRun(
	ctx context.Context, cert *nvcrev1alpha1.Certification, nodes []corev1.Node, platformFlag, gpuArchOverride string,
	gkeTCPXONetworks []string, tcpxoPluginVersion string, fabric controller.FabricResolution,
	reader client.Reader, namespace string, stderr io.Writer,
) ([]nvcrev1alpha1.Workflow, error) {
	detectedPlatform := controller.DetectPlatform(nodes)
	renderPlatform := detectedPlatform
	if platformFlag != "" {
		renderPlatform = platformFlag
	}
	// Checked for the platform and architecture the render uses (ADR-113).
	if err := controller.CheckRDMADeviceClass(&cert.Spec, renderPlatform,
		cmp.Or(gpuArchOverride, catalog.GPUArchFromNodeSelector(cert.Spec.Target.NodeSelector))); err != nil {
		return nil, err
	}
	return renderResolvedDetectingOCINetwork(
		cert, renderPlatform, gpuArchOverride, gkeTCPXONetworks, tcpxoPluginVersion, &fabric,
		func(workflows []nvcrev1alpha1.Workflow) error {
			for i := range workflows {
				// --platform wins over node-based detection for override matching
				// and the recorded annotations, matching the workloadrun dry-run.
				meta, err := render.ResolveWorkflowWithFabric(&workflows[i], nodes, platformFlag, &fabric)
				if err != nil {
					return fmt.Errorf("resolve workflow %s: %w", workflows[i].Name, err)
				}
				render.SetRenderAnnotations(&workflows[i], meta)
				if err := applyWorkflowTransforms(cert, workflows, i); err != nil {
					return err
				}
			}
			return nil
		},
		func() (string, error) {
			// On nodes of another platform the controller never attaches the
			// OCI RDMA network, so there is nothing to detect for it.
			if renderPlatform != detectedPlatform {
				_, _ = fmt.Fprintf(stderr, "Warning: --platform %s does not match %s, the platform detected on the"+
					" target nodes, where the controller attaches no OCI RDMA network. Rendering the default %s.\n",
					renderPlatform, detectedPlatform, catalog.DefaultOCISecondaryNetwork)
				return catalog.DefaultOCISecondaryNetwork, nil
			}
			return detectOCISecondaryNetwork(ctx, reader, cmp.Or(cert.Namespace, namespace), stderr)
		})
}

// renderOffline renders and resolves every category against the synthetic
// render node. It has no cluster to detect the OCI RDMA network from, so when
// a Workflow attaches it, by the same sentinel check the controller gates
// detection on, it renders catalog.DefaultOCISecondaryNetwork instead and says
// so on stderr (ADR-103). A networkAttachments list that names the default
// itself attaches nothing through the fragment, so it gets no note.
func renderOffline(
	cert *nvcrev1alpha1.Certification, platformFlag, gpuArchOverride string, stderr io.Writer,
) ([]nvcrev1alpha1.Workflow, error) {
	return renderResolvedDetectingOCINetwork(cert, platformFlag, gpuArchOverride, nil, "", nil,
		func(workflows []nvcrev1alpha1.Workflow) error {
			return resolveWorkflowsOffline(cert, workflows, platformFlag, gpuArchOverride)
		},
		func() (string, error) {
			_, _ = fmt.Fprintln(stderr, ociDefaultNetworkNote)
			return catalog.DefaultOCISecondaryNetwork, nil
		})
}

// resolveWorkflowsOffline applies overrides using a synthetic node derived from
// the Certification's nodeSelector, then runs the post-resolve transform stage.
// The synthetic node lets GPU-architecture-specific overrides (images, env
// vars) apply even without connecting to a real cluster.
//
// Each Workflow gets the same nvcrectl.nvidia.com/ render annotations as the
// --dry-run path and "nvcrectl workflow render": the platform and architecture
// detected from the synthetic node, and the overrides that matched. They
// record what override matching saw, so a render without --platform shows
// detected-platform: onprem (the synthetic node has no providerID) rather
// than silently applying the on-prem overrides. A nodeSelector carrying a
// Forge marker (nke.nvidia.com/site-name, or a forge hostname) detects as
// forge instead, and --platform onprem, whose synthetic providerID is empty,
// does not change that.
func resolveWorkflowsOffline(
	cert *nvcrev1alpha1.Certification, workflows []nvcrev1alpha1.Workflow, platformFlag, gpuArchOverride string,
) error {
	syntheticNodes := []corev1.Node{syntheticRenderNode(platformFlag, cert.Spec.Target.NodeSelector, gpuArchOverride)}
	// Checked for the platform and architecture the render uses (ADR-113).
	if err := controller.CheckRDMADeviceClass(&cert.Spec, controller.DetectPlatform(syntheticNodes),
		cmp.Or(gpuArchOverride, catalog.GPUArchFromNodeSelector(cert.Spec.Target.NodeSelector))); err != nil {
		return err
	}
	fabric, err := offlineRenderFabric(cert, platformFlag, gpuArchOverride)
	if err != nil {
		return err
	}
	for i := range workflows {
		meta, err := render.ResolveWorkflowWithFabric(&workflows[i], syntheticNodes, "", &fabric)
		if err != nil {
			return fmt.Errorf("resolve workflow %s: %w", workflows[i].Name, err)
		}
		render.SetRenderAnnotations(&workflows[i], meta)
		if err := applyWorkflowTransforms(cert, workflows, i); err != nil {
			return err
		}
	}
	return nil
}

// applyWorkflowTransforms runs the named post-resolve transform stage for
// workflow i, so both CLI render paths and the certification controller share
// one sequence rather than three copies of it. Overrides resolve first, so an
// override that sets a scheduler, an image or a workload label cannot undo
// what the Certification asked for.
//
// Options are resolved per category, per-category over spec-level, exactly
// like every other option; renderCertification emits one Workflow per category
// in declaration order, so workflows[i] pairs with cert.Spec.Categories[i].
func applyWorkflowTransforms(
	cert *nvcrev1alpha1.Certification, workflows []nvcrev1alpha1.Workflow, i int,
) error {
	if i >= len(cert.Spec.Categories) {
		return fmt.Errorf("apply transforms for %s: no category at index %d", workflows[i].Name, i)
	}
	opts := controller.ResolveOptions(&cert.Spec.CategoryOptions, cert.Spec.Categories[i].Options)
	if err := platform.ApplyResolvedWorkflowTransforms(
		&workflows[i].Spec, platform.ResolvedWorkflowTransforms{
			GangScheduler:      cert.Spec.GangScheduler,
			Image:              opts.Image,
			WorkloadLabels:     workload.LabelsOf(opts.WorkloadMetadata),
			Env:                opts.Env,
			NetworkAttachments: opts.NetworkAttachments,
		}); err != nil {
		return fmt.Errorf("apply transforms for %s: %w", workflows[i].Name, err)
	}
	return nil
}

// applyNICDetection fills spec.categoryOptions.nicResourceName from node
// allocatable for the dry-run render path, mirroring the certification
// controller: the field always wins (a per-category nicResourceName still
// overrides the injected global via controller.ResolveOptions), detection
// runs only for on-prem GB200/GB300 and x86 HGX B200/B300 targets, and only a single qualifying
// candidate (rdma/* or nvidia.com/mlnxnics, allocatable at the resolved
// mlnxPerNode count on every target node) is used. On zero or multiple
// candidates it prints the note the controllers emit as a
// NICResourceDetection event and injects nothing.
//
// platformFlag (--platform) wins over node-based detection for the gate and
// for the mlnxPerNode catalog default, matching how renderCertification uses
// the flag for template defaults and how the workloadrun dry-run derives its
// effective platform.
//
// Known divergences from the controller: the controller detects against the
// arch-filtered node set (archNodes in createWorkflowForCategory), while
// this path detects against every discovered target node and resolves the
// platform/architecture gate from that whole list (majority architecture).
// The two agree on a homogeneous fleet. On a mixed fleet the gate can close
// here while it opens in the controller, and the every-node rule over the
// larger set can only shrink the candidate list, so this preview may refuse
// where a reconcile would pick, or pick where a reconcile would refuse;
// when both pick, they pick the same name. Set nicResourceName to make a
// mixed fleet deterministic. Likewise, detection here is spec-level, so the
// count is the spec-level mlnxPerNode (field or catalog default); the
// controller re-resolves per category, so a per-category mlnxPerNode can
// make a reconcile pick where this preview refused, or vice versa.
func applyNICDetection(cert *nvcrev1alpha1.Certification, nodes []corev1.Node, platformFlag string) {
	// An explicit networkAttachments list or rdmaDeviceClassName owns the NIC
	// wiring, so there is nothing to detect.
	if len(nodes) == 0 || controller.OptionsOwnNICWiring(&cert.Spec.CategoryOptions) {
		return
	}
	platformName := controller.DetectPlatform(nodes)
	if platformFlag != "" {
		platformName = platformFlag
	}
	gpuArch := controller.DetectGPUArchitecture(nodes)
	// Resolve the spec-level mlnxPerNode the way renderCertification resolves
	// it per category: the field wins, else the catalog default for the
	// architecture and effective platform. Detection qualifies candidates
	// against this count because it is what the templates request per
	// container.
	mlnxPerNode := catalog.GPUDefaults(gpuArch, platformName).MlnxPerNode
	if cert.Spec.MlnxPerNode != nil {
		mlnxPerNode = *cert.Spec.MlnxPerNode
	}
	name, refusalMessage, ran := controller.ResolveNICResourceName(
		cert.Spec.NicResourceName, platformName, gpuArch, nodes, mlnxPerNode)
	if !ran {
		return
	}
	if name == "" {
		_, _ = fmt.Fprintln(os.Stderr, refusalMessage)
		return
	}
	_, _ = fmt.Fprintf(os.Stderr,
		"Auto-detected NIC resource %q (allocatable at the requested count on every target node)\n", name)
	cert.Spec.NicResourceName = &name
}

// offlineRenderFabric resolves the fabric for a render that reads no cluster
// (ADR-110): spec.fabric (or --fabric) when set, checked only against the
// fabrics NVCRE renders on the target, otherwise the platform default, with
// the default EFA count. The platform and architecture are the ones override
// matching sees on the synthetic render node, so the two never disagree.
func offlineRenderFabric(
	cert *nvcrev1alpha1.Certification, platformFlag, gpuArchOverride string,
) (controller.FabricResolution, error) {
	nodes := []corev1.Node{syntheticRenderNode(platformFlag, cert.Spec.Target.NodeSelector, gpuArchOverride)}
	return controller.OfflineFabric(cert.Spec.Fabric, controller.DetectPlatform(nodes), controller.DetectGPUArchitecture(nodes))
}

// resolveDryRunFabric resolves the fabric for the dry-run render path the way
// the certification controller does (ADR-110): on the nodes the job can run
// on (controller.FabricNodes, with the spec-level gpusPerNode), with --platform
// winning over node-based detection as in applyNICDetection.
// render.ResolveDryRunFabric reports what it found and handles a refused
// ResourceSlice list.
//
// The fabric is resolved once for the whole Certification, and the same
// divergence applies as for detectGKETCPXONetworks: the controller resolves
// it per category, filtering the nodes on that category's gpusPerNode, which
// options.gpusPerNode can override. A Certification that sets a per-category
// count can therefore preview a fabric, or an EFA count, decided over a
// different node set than the run uses. The two agree when no category
// overrides gpusPerNode, or on a fleet whose nodes all carry the same GPU
// count.
func resolveDryRunFabric(
	ctx context.Context, reader client.Reader, cert *nvcrev1alpha1.Certification, nodes []corev1.Node,
	platformFlag string, stderr io.Writer,
) (controller.FabricResolution, error) {
	platformName := controller.DetectPlatform(nodes)
	if platformFlag != "" {
		platformName = platformFlag
	}
	gpuArch := controller.DetectGPUArchitecture(nodes)
	gpusPerNode := catalog.GPUDefaults(gpuArch, platformName).GpusPerNode
	if cert.Spec.GpusPerNode != nil {
		gpusPerNode = *cert.Spec.GpusPerNode
	}
	return render.ResolveDryRunFabric(
		ctx, reader, cert.Spec.Fabric, platformName, gpuArch, controller.FabricNodes(nodes, gpusPerNode), stderr)
}

// detectGKETCPXONetworks resolves the GKE networks the GCP H100 TCPXO patch
// attaches for the dry-run render path, mirroring the certification
// controller: detection runs only for GCP H100 targets, and only exactly
// catalog.GKETCPXONICsPerNode networks allocatable on every target node are
// used. Otherwise it prints the note the controller emits as a
// GKENetworkDetection event and returns nil, so the catalog default renders.
//
// platformFlag (--platform) wins over node-based detection for the gate, as
// in applyNICDetection, and the same divergence applies: this path detects
// against every discovered target node with the majority architecture, the
// controller against the arch-filtered set. The two agree on a homogeneous
// fleet.
func detectGKETCPXONetworks(nodes []corev1.Node, platformFlag string) []string {
	if len(nodes) == 0 {
		return nil
	}
	platformName := controller.DetectPlatform(nodes)
	if platformFlag != "" {
		platformName = platformFlag
	}
	names, refusalMessage, ran := controller.ResolveGKETCPXONetworks(
		platformName, controller.DetectGPUArchitecture(nodes), nodes)
	if !ran {
		return nil
	}
	if len(names) == 0 {
		_, _ = fmt.Fprintln(os.Stderr, refusalMessage)
		return nil
	}
	_, _ = fmt.Fprintf(os.Stderr,
		"Auto-detected GKE TCPXO networks %s (allocatable on every target node)\n", strings.Join(names, ", "))
	return names
}

// detectTCPXOPluginVersion resolves the TCPXO plugin release that picks the
// GCP H100 workload and tcpxo-daemon images for the dry-run render path,
// mirroring the certification controller: detection runs only for GCP H100
// targets, and only one release tag on every target node's installer pod is
// used. An unmapped or missing release prints the note the controller emits
// as a TCPXOPluginDetection event; the catalog then renders the nearest safe
// profile for the returned version ("" renders the minimum).
//
// The same gate and node-set divergence as detectGKETCPXONetworks applies.
func detectTCPXOPluginVersion(ctx context.Context, reader client.Reader, nodes []corev1.Node, platformFlag string) string {
	if len(nodes) == 0 {
		return ""
	}
	platformName := controller.DetectPlatform(nodes)
	if platformFlag != "" {
		platformName = platformFlag
	}
	version, fallbackMessage, ran := controller.ResolveTCPXOPluginVersion(
		ctx, reader, platformName, controller.DetectGPUArchitecture(nodes), nodes)
	if !ran {
		return ""
	}
	if fallbackMessage != "" {
		_, _ = fmt.Fprintln(os.Stderr, fallbackMessage)
		return version
	}
	profile, release, _ := catalog.TCPXOPluginProfileFor(version)
	detected := version
	if release != version {
		detected += " (release " + release + ")"
	}
	_, _ = fmt.Fprintf(os.Stderr,
		"Auto-detected TCPXO plugin %s on every target node: NCCL image %s, training image %s, tcpxo-daemon %s\n",
		detected, profile.NCCLImage, profile.TrainingImage, profile.DaemonImage)
	return version
}

// renderResolvedDetectingOCINetwork renders and resolves every category for
// both CLI paths. It renders with the OCI RDMA network named by the sentinel
// first, and when a resolved Workflow still carries it, renders and resolves
// again with the name detect returns: the detected network under --dry-run,
// catalog.DefaultOCISecondaryNetwork offline (ADR-103). Detection does not
// depend on the category, so one lookup serves them all.
//
// fabric is the fabric resolved under --dry-run; nil takes the offline one
// (offlineRenderFabric).
func renderResolvedDetectingOCINetwork(
	cert *nvcrev1alpha1.Certification, platformName, gpuArchOverride string, gkeTCPXONetworks []string,
	tcpxoPluginVersion string, fabric *controller.FabricResolution,
	resolve func([]nvcrev1alpha1.Workflow) error, detect func() (string, error),
) ([]nvcrev1alpha1.Workflow, error) {
	workflows, err := renderCertification(
		cert, platformName, gpuArchOverride, gkeTCPXONetworks, tcpxoPluginVersion, catalog.OCISecondaryNetworkUnresolved,
		fabric)
	if err != nil {
		return nil, err
	}
	if err := resolve(workflows); err != nil {
		return nil, err
	}
	attaches, err := workflowsReferenceNetwork(workflows, catalog.OCISecondaryNetworkUnresolved)
	if err != nil || !attaches {
		return workflows, err
	}
	network, err := detect()
	if err != nil {
		return nil, err
	}
	// The first pass already printed the per-category notes.
	workflows, err = renderCertificationTo(io.Discard, cert, platformName, gpuArchOverride, gkeTCPXONetworks,
		tcpxoPluginVersion, network, fabric)
	if err != nil {
		return nil, err
	}
	if err := resolve(workflows); err != nil {
		return nil, err
	}
	leftover, err := workflowsReferenceNetwork(workflows, catalog.OCISecondaryNetworkUnresolved)
	if err != nil {
		return nil, err
	}
	if leftover {
		return nil, fmt.Errorf("a Workflow still names %s after OCI RDMA network detection picked %s",
			catalog.OCISecondaryNetworkUnresolved, network)
	}
	return workflows, nil
}

// detectOCISecondaryNetwork picks the OCI RDMA network for the dry-run render
// path, mirroring the certification controller (ADR-103). The caller runs it
// only when a resolved Workflow still carries the first pass's sentinel.
// Every failure is fatal, including a transient list error the controller
// would retry, since a dry-run runs once. The exception is a refused list:
// dry-run lists with the user's kubeconfig rather than the controller's
// service account, so it warns and renders the default instead.
func detectOCISecondaryNetwork(ctx context.Context, reader client.Reader, namespace string, stderr io.Writer) (string, error) {
	name, notice, forbidden, err := controller.ResolveOCISecondaryNetwork(ctx, reader, namespace)
	if err != nil {
		if forbidden {
			_, _ = fmt.Fprintf(stderr, "Warning: your kubeconfig may not list NetworkAttachmentDefinitions in every"+
				" namespace, so --dry-run cannot detect the OCI RDMA network. Rendering the default %s; the controller"+
				" lists with its own service account and detects the network when it reconciles.\n",
				catalog.DefaultOCISecondaryNetwork)
			return catalog.DefaultOCISecondaryNetwork, nil
		}
		return "", err
	}
	if notice != "" {
		_, _ = fmt.Fprintln(stderr, notice)
	}
	_, _ = fmt.Fprintf(stderr, "Auto-detected OCI RDMA network %s (annotated %s: %s)\n",
		name, catalog.NADResourceNameAnnotation, catalog.OCIMlnxResourceName)
	return name, nil
}

// workflowsReferenceNetwork reports whether any resolved Workflow names network.
func workflowsReferenceNetwork(workflows []nvcrev1alpha1.Workflow, network string) (bool, error) {
	for i := range workflows {
		found, err := catalog.SpecReferencesNetwork(&workflows[i].Spec, network)
		if err != nil {
			return false, fmt.Errorf("workflow %s: %w", workflows[i].Name, err)
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

// ociDefaultNetworkNote is the stderr note offline render prints when a
// resolved Workflow attaches the OCI RDMA network.
var ociDefaultNetworkNote = "Note: the OCI RDMA network is rendered as " + catalog.DefaultOCISecondaryNetwork +
	", a default. The controller detects the NetworkAttachmentDefinition annotated " +
	catalog.NADResourceNameAnnotation + ": " + catalog.OCIMlnxResourceName +
	" when it reconciles (ADR-103); run with --dry-run to see which one it picks."

// renderCertification builds all Workflows that the controller would create
// from catalog entries for the given Certification. The platform argument
// (from --platform or detected from cluster nodes) is used to resolve
// platform-specific node defaults like OCI L40s {gpusPerNode: 4, mlnxPerNode: 2}
// at template-render time. Pass "" to use architecture defaults only.
//
// gpuArchOverride, an architecture as returned by gpu.ParseProduct (from
// --gpu-arch, or detected under --dry-run), wins over the nodeSelector's
// nvidia.com/gpu.product label when set: offline render has no cluster to fall
// back to ResourceSlices, so a label-less (DRA-only) platform needs an
// explicit architecture.
//
// gkeTCPXONetworks are the GKE networks detected under --dry-run
// (detectGKETCPXONetworks), and tcpxoPluginVersion is the TCPXO plugin
// release detected there (detectTCPXOPluginVersion). Nil and "" render the
// catalog defaults, which is what an offline render without a cluster always
// gets.
//
// ociSecondaryNetwork is the NetworkAttachmentDefinition the OCI RDMA fragment
// attaches (ADR-103). Both CLI paths render through
// renderResolvedDetectingOCINetwork, which passes
// catalog.OCISecondaryNetworkUnresolved first and then the detected name or
// catalog.DefaultOCISecondaryNetwork.
//
// fabric is the fabric resolved under --dry-run; nil resolves the offline one
// from spec.fabric or the platform default (offlineRenderFabric, ADR-110).
func renderCertification(
	cert *nvcrev1alpha1.Certification, platformName, gpuArchOverride string, gkeTCPXONetworks []string,
	tcpxoPluginVersion, ociSecondaryNetwork string, fabric *controller.FabricResolution,
) ([]nvcrev1alpha1.Workflow, error) {
	return renderCertificationTo(os.Stderr, cert, platformName, gpuArchOverride, gkeTCPXONetworks,
		tcpxoPluginVersion, ociSecondaryNetwork, fabric)
}

// renderCertificationTo is renderCertification with its per-category notes
// written to stderr, so a second render of the same Certification can discard
// the notes the first one already printed.
//
// fabric is the fabric resolved under --dry-run (resolveDryRunFabric); nil
// resolves the offline one from spec.fabric or the platform default
// (offlineRenderFabric).
func renderCertificationTo(
	stderr io.Writer, cert *nvcrev1alpha1.Certification, platformName, gpuArchOverride string,
	gkeTCPXONetworks []string, tcpxoPluginVersion, ociSecondaryNetwork string, fabric *controller.FabricResolution,
) ([]nvcrev1alpha1.Workflow, error) {
	if len(cert.Spec.Categories) == 0 {
		return nil, fmt.Errorf("certification has no categories")
	}
	if fabric == nil {
		fr, err := offlineRenderFabric(cert, platformName, gpuArchOverride)
		if err != nil {
			return nil, err
		}
		fabric = &fr
	}

	gpuArch := gpuArchOverride
	if gpuArch == "" {
		gpuArch = catalog.GPUArchFromNodeSelector(cert.Spec.Target.NodeSelector)
	}
	if gpuArch == "" {
		return nil, fmt.Errorf(
			"cannot determine GPU architecture from target nodeSelector or --gpu-arch" +
				" (nvidia.com/gpu.product label is required)",
		)
	}

	var workflows []nvcrev1alpha1.Workflow
	for _, cat := range cert.Spec.Categories {
		entry := catalog.Lookup(cat.Domain, cat.Variant)
		if entry == nil {
			return nil, fmt.Errorf("unknown certification category: %s/%s", cat.Domain, cat.Variant)
		}

		opts := controller.ResolveOptions(&cert.Spec.CategoryOptions, cat.Options)
		if err := controller.CheckResolvedNetworkAttachments(&opts); err != nil {
			return nil, fmt.Errorf("category %s/%s: %w", cat.Domain, cat.Variant, err)
		}
		if err := controller.CheckResolvedRDMADeviceClass(&opts); err != nil {
			return nil, fmt.Errorf("category %s/%s: %w", cat.Domain, cat.Variant, err)
		}

		nd := catalog.GPUDefaults(gpuArch, platformName)
		gpusPerNode := nd.GpusPerNode
		mlnxPerNode := nd.MlnxPerNode
		if opts.GpusPerNode != nil {
			gpusPerNode = *opts.GpusPerNode
		}
		if opts.MlnxPerNode != nil {
			mlnxPerNode = *opts.MlnxPerNode
		}
		// --gpu-arch is validated against gpu-defaults.yaml; an architecture
		// that arrived from the nodeSelector or from dry-run discovery is not,
		// so say when the catalog had no node shape for it, once per category
		// with the resolved counts, in the text the controller emits as the
		// GPUArchitectureDefaults event (ADR-094).
		if msg := controller.GPUArchFallbackMessage(gpuArch, gpusPerNode, mlnxPerNode,
			controller.GPUArchFieldHintCertification); msg != "" {
			_, _ = fmt.Fprintf(stderr, "%s/%s: %s\n", cat.Domain, cat.Variant, msg)
		}
		// The NIC resource name has no architecture default: it depends on
		// the RDMA device plugin the site runs. Offline (no --dry-run) it is
		// only ever user-supplied; on the dry-run path applyNICDetection has
		// already written the auto-detected name into
		// cert.Spec.NicResourceName before this render runs.
		nicResourceName := ""
		if opts.NicResourceName != nil {
			nicResourceName = *opts.NicResourceName
		}

		enableMNNVL := controller.DefaultEnableMNNVL(gpuArch)
		if opts.EnableMNNVL != nil {
			enableMNNVL = *opts.EnableMNNVL
		}

		// Resolve nodesPerJob for offline render (no cluster access).
		nodesPerJob := int32(0)
		if opts.NodesPerJob != nil {
			nodesPerJob = *opts.NodesPerJob
		}
		if nodesPerJob == 0 {
			// Default to 1 node for offline render when nodesPerJob is not set.
			nodesPerJob = 1
		}

		workflowSpec, buildErr := entry.Build(cert.Spec.Target, catalog.BuildConfig{
			ImagePullSecrets:           opts.ImagePullSecrets,
			StorageClassName:           opts.StorageClassName,
			NodesPerJob:                nodesPerJob,
			GpusPerNode:                gpusPerNode,
			MlnxPerNode:                mlnxPerNode,
			NicResourceName:            nicResourceName,
			Fabric:                     fabric.Fabric,
			EFAPerNode:                 fabric.EFAPerNode,
			RDMADeviceAccess:           opts.RDMADeviceAccess,
			RDMADeviceClassName:        derefStringPtr(opts.RDMADeviceClassName),
			RDMADeviceSelector:         derefStringPtr(opts.RDMADeviceSelector),
			NetworkAttachments:         opts.NetworkAttachments,
			GKETCPXONetworks:           gkeTCPXONetworks,
			TCPXOPluginVersion:         tcpxoPluginVersion,
			OCISecondaryNetwork:        ociSecondaryNetwork,
			Resources:                  opts.Resources,
			EnableMNNVL:                enableMNNVL,
			EnableCheckpoint:           derefBoolPtr(opts.EnableCheckpoint),
			MaxSteps:                   derefInt32Ptr(opts.MaxSteps),
			ExitDurationMins:           derefInt32Ptr(opts.ExitDurationMins),
			StartupStallTimeoutSeconds: derefInt32Ptr(opts.StartupStallTimeoutSeconds),
			GPUArchitecture:            gpuArch,
			SaveInterval:               derefInt32Ptr(opts.SaveInterval),
			SaveRetainInterval:         derefInt32Ptr(opts.SaveRetainInterval),
			SaveTopK:                   derefInt32Ptr(opts.SaveTopK),
			StorageSize:                opts.StorageSize,
			TestScale:                  opts.TestScale,
			MaxBytes:                   opts.MaxBytes,
			NumIterations:              derefInt32Ptr(opts.NumIterations),
			NumCycles:                  derefInt32Ptr(opts.NumCycles),
			Thresholds:                 opts.Thresholds,
			MaxConcurrent:              derefInt32Ptr(opts.MaxConcurrent),
			GemmFloorTFLOPS:            derefInt32Ptr(opts.GemmFloorTFLOPS),
			// These five were missing, so render previewed catalog defaults
			// rather than the user's settings. certification_controller.go
			// passes all of them, which is why an applied run was correct while
			// the preview was not.
			MinGroupSize:       derefInt32Ptr(opts.MinGroupSize),
			RepeatCount:        derefInt32Ptr(opts.RepeatCount),
			MaxRestarts:        derefInt32Ptr(opts.MaxRestarts),
			TimeoutPerJob:      opts.TimeoutPerJob,
			MeasurementTimeout: opts.MeasurementTimeout,
			SourceRepo:         opts.SourceRepo,
			DCGMHost:           opts.DCGMHost,
		})
		if buildErr != nil {
			return nil, fmt.Errorf("building workflow for %s/%s: %w", cat.Domain, cat.Variant, buildErr)
		}

		// The controller's rule, not a copy of it. Rebuilding the name here
		// is how render drifted from the controller before: it dropped the
		// per-category options suffix, so a Certification with per-category
		// options previewed under a name the controller never creates, and
		// two categories differing only in options rendered two documents
		// with one metadata.name.
		workflowName := controller.WorkflowName(cert.Name, cat)

		workflow := nvcrev1alpha1.Workflow{
			APIVersion: nvcreAPIVersion,
			Kind:       "Workflow",
			Name:       workflowName,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":      "nvcre",
				"nvcre.nvidia.com/certification":    cert.Name,
				"nvcre.nvidia.com/category-domain":  cat.Domain,
				"nvcre.nvidia.com/category-variant": cat.Variant,
			},
			Spec: workflowSpec,
		}

		workflows = append(workflows, workflow)
	}

	return workflows, nil
}

// derefBoolPtr returns the value pointed to by p, or false if p is nil.
func derefBoolPtr(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
}

// derefInt32Ptr returns the value pointed to by p, or 0 if p is nil.
func derefInt32Ptr(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

// derefStringPtr returns the value pointed to by p, or "" if p is nil.
func derefStringPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// readCertification parses a Certification YAML file from disk.
func readCertification(path string) (*nvcrev1alpha1.Certification, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path is a user-provided CLI argument

	if err != nil {
		return nil, fmt.Errorf("read certification: %w", err)
	}
	var cert nvcrev1alpha1.Certification
	if err := yaml.Unmarshal(data, &cert); err != nil {
		return nil, fmt.Errorf("parse certification: %w", err)
	}

	// Reject unknown threshold keys at read time — render and run --cert-file
	// both pass through here — so a typo'd key is reported immediately instead
	// of failing validation after the workload has already run (issue #52).
	// Thresholds appear at the spec level and per category.
	if err := threshold.ValidateKeysError(cert.Spec.Thresholds); err != nil {
		return nil, fmt.Errorf("certification %s: %w", cert.Name, err)
	}
	for _, cat := range cert.Spec.Categories {
		if cat.Options == nil {
			continue
		}
		if err := threshold.ValidateKeysError(cat.Options.Thresholds); err != nil {
			return nil, fmt.Errorf("certification %s: category %s/%s: %w",
				cert.Name, cat.Domain, cat.Variant, err)
		}
	}

	// Reject an out-of-enum rdmaDeviceAccess here for the same reason. The
	// kubebuilder Enum marker only binds server-side, and offline render never
	// reaches an API server, so a wrong-case "HostPath" would otherwise render
	// cleanly with no mount and no privileged flag, handing an operator a
	// manifest that looks right and still fails with EPERM on the cluster.
	if err := validateRDMADeviceAccess(cert.Spec.RDMADeviceAccess); err != nil {
		return nil, fmt.Errorf("certification %s: %w", cert.Name, err)
	}
	for _, cat := range cert.Spec.Categories {
		if cat.Options == nil {
			continue
		}
		if err := validateRDMADeviceAccess(cat.Options.RDMADeviceAccess); err != nil {
			return nil, fmt.Errorf("certification %s: category %s/%s: %w",
				cert.Name, cat.Domain, cat.Variant, err)
		}
	}

	// And reject an env entry the CRD's own CEL rule would reject, for the
	// third time for the same reason: the markers bind server-side only. A
	// valueFrom here would render as a bare name on an mpirun command line,
	// and a PET_* or OMPI_MCA_* name would render into the launcher's own
	// settings, both of which look fine in a preview and break on the cluster.
	if err := validateCategoryEnv(cert.Spec.Env); err != nil {
		return nil, fmt.Errorf("certification %s: %w", cert.Name, err)
	}
	// networkAttachments: the per-entry rules, the list cap and the three
	// exclusions are CRD rules, which offline render never reaches.
	if err := validateCategoryNetworkAttachments(&cert.Spec.CategoryOptions); err != nil {
		return nil, fmt.Errorf("certification %s: %w", cert.Name, err)
	}
	// rdmaDeviceClassName and rdmaDeviceSelector: CRD rules too.
	if err := validateCategoryRDMADeviceClass(&cert.Spec.CategoryOptions); err != nil {
		return nil, fmt.Errorf("certification %s: %w", cert.Name, err)
	}
	if err := validateGemmFloor(cert.Spec.GemmFloorTFLOPS); err != nil {
		return nil, fmt.Errorf("certification %s: %w", cert.Name, err)
	}
	for _, cat := range cert.Spec.Categories {
		if cat.Options == nil {
			continue
		}
		if err := validateCategoryEnv(cat.Options.Env); err != nil {
			return nil, fmt.Errorf("certification %s: category %s/%s: %w",
				cert.Name, cat.Domain, cat.Variant, err)
		}
		if err := validateGemmFloor(cat.Options.GemmFloorTFLOPS); err != nil {
			return nil, fmt.Errorf("certification %s: category %s/%s: %w",
				cert.Name, cat.Domain, cat.Variant, err)
		}
		if err := validateCategoryNetworkAttachments(cat.Options); err != nil {
			return nil, fmt.Errorf("certification %s: category %s/%s: %w",
				cert.Name, cat.Domain, cat.Variant, err)
		}
		if err := validateCategoryRDMADeviceClass(cat.Options); err != nil {
			return nil, fmt.Errorf("certification %s: category %s/%s: %w",
				cert.Name, cat.Domain, cat.Variant, err)
		}
	}

	// And reject the resources the controller would fail the Certification
	// over: a negative quantity, or a request above its limit. No CEL rule
	// covers them (ADR-105), so without this a render looks fine and the
	// cluster refuses the run only after it is submitted.
	if err := controller.ValidateCertificationResources(&cert.Spec); err != nil {
		return nil, fmt.Errorf("certification %s: %w", cert.Name, err)
	}
	return &cert, nil
}

// validateGemmFloor mirrors the field's Minimum=1 marker, which binds only
// server-side.
//
// Without this, `nvcrectl certification render` accepts a zero or negative
// floor and renders a manifest that looks right: zero reads as "no floor", so
// a run an operator believed was gated would silently pass every GPU, and a
// negative value would reach the harness as a floor nothing can fall below.
// The cluster rejects both on apply, which is exactly the gap between preview
// and run that this duplication exists to close.
func validateGemmFloor(floor *int32) error {
	if floor == nil {
		return nil
	}
	if *floor < 1 {
		return fmt.Errorf(
			"invalid gemmFloorTFLOPS %d: must be at least 1 TFLOPS; omit the field to use the "+
				"catalog entry's per-architecture target instead", *floor)
	}
	return nil
}

// validateCategoryEnv rejects the env entries the CRD's CEL rule rejects, so
// an offline render fails the same way a cluster apply would. Mirrors
// validateRDMADeviceAccess: the kubebuilder markers bind server-side only.
func validateCategoryEnv(env []corev1.EnvVar) error {
	for _, e := range env {
		if e.ValueFrom != nil {
			return fmt.Errorf(
				"invalid env %q: valueFrom is not supported; a variable reaches MPI ranks "+
					"by value on a command line, which cannot carry a reference", e.Name)
		}
		if strings.HasPrefix(e.Name, "PET_") ||
			slices.Contains(nvcrev1alpha1.ReservedLauncherEnvNames, e.Name) {
			return fmt.Errorf(
				"invalid env %q: the name is owned by Kubeflow Trainer and setting it "+
					"breaks the launch rather than overriding a default", e.Name)
		}
	}
	return nil
}

// validateCategoryNetworkAttachments mirrors the CRD rules on
// CategoryOptions.networkAttachments: each entry's pattern, the 16-entry
// cap, and the exclusions with nicResourceName and rdmaDeviceAccess:
// hostPath. Like the CRD, it checks one options block at a time;
// a per-category list replacing a spec-level nicResourceName is resolution,
// not a conflict. A hostPath and a list on different levels only meet once
// the options merge, so renderCertification checks that pair per category
// with controller.CheckResolvedNetworkAttachments, as the controller does.
func validateCategoryNetworkAttachments(opts *nvcrev1alpha1.CategoryOptions) error {
	if opts.NetworkAttachments == nil {
		return nil
	}
	if len(opts.NetworkAttachments) == 0 {
		return fmt.Errorf("networkAttachments must not be empty when set")
	}
	if err := platform.ValidateNetworkAttachments(opts.NetworkAttachments); err != nil {
		return err
	}
	if opts.NicResourceName != nil {
		return fmt.Errorf("networkAttachments and nicResourceName are mutually exclusive")
	}
	if opts.RDMADeviceAccess == nvcrev1alpha1.RDMADeviceAccessHostPath {
		return fmt.Errorf("networkAttachments cannot be combined with rdmaDeviceAccess: hostPath")
	}
	return nil
}

// validateCategoryRDMADeviceClass mirrors the CRD rules on
// rdmaDeviceClassName and rdmaDeviceSelector (ADR-113) for one options block.
// A hostPath and a class on different levels are checked after the merge, by
// controller.CheckResolvedRDMADeviceClass.
func validateCategoryRDMADeviceClass(opts *nvcrev1alpha1.CategoryOptions) error {
	if opts.RDMADeviceSelector != nil {
		if opts.RDMADeviceClassName == nil {
			return errors.New("rdmaDeviceSelector requires rdmaDeviceClassName")
		}
		if *opts.RDMADeviceSelector == "" {
			return errors.New("rdmaDeviceSelector must not be empty when set")
		}
		// Characters, as the CRD counts them; CheckRDMADeviceClass checks bytes.
		if n := utf8.RuneCountInString(*opts.RDMADeviceSelector); n > nvcrev1alpha1.MaxRDMADeviceSelectorLength {
			return fmt.Errorf("rdmaDeviceSelector is %d characters; at most %d are allowed",
				n, nvcrev1alpha1.MaxRDMADeviceSelectorLength)
		}
	}
	if opts.RDMADeviceClassName == nil {
		return nil
	}
	if errs := validation.IsDNS1123Subdomain(*opts.RDMADeviceClassName); len(errs) > 0 {
		return fmt.Errorf("invalid rdmaDeviceClassName %q: %s", *opts.RDMADeviceClassName, strings.Join(errs, "; "))
	}
	if opts.NicResourceName != nil {
		return errors.New("rdmaDeviceClassName and nicResourceName are mutually exclusive")
	}
	if opts.NetworkAttachments != nil {
		return errors.New("rdmaDeviceClassName and networkAttachments are mutually exclusive")
	}
	if opts.RDMADeviceAccess == nvcrev1alpha1.RDMADeviceAccessHostPath {
		return errors.New("rdmaDeviceClassName cannot be combined with rdmaDeviceAccess: hostPath")
	}
	return nil
}

// validateRDMADeviceAccess rejects any non-empty rdmaDeviceAccess that is not
// one of the enum values. Empty means unset, which is the devicePlugin default.
func validateRDMADeviceAccess(value string) error {
	if value == "" {
		return nil
	}
	if slices.Contains(nvcrev1alpha1.ValidRDMADeviceAccessValues, value) {
		return nil
	}
	return fmt.Errorf("invalid rdmaDeviceAccess %q; valid values: [%s]",
		value, strings.Join(nvcrev1alpha1.ValidRDMADeviceAccessValues, ", "))
}

// platformToProviderID is now syntheticProviderID in run_common.go.
func platformToProviderID(platformName string) string {
	return render.SyntheticProviderID(platformName)
}

// syntheticRenderNode builds the fake node used to resolve overrides when
// rendering offline. The node carries a defensive copy of the Certification's
// nodeSelector labels — never the caller's map directly, since gpuArchOverride
// and the platform-specific branches below mutate it, and the Certification's
// real Target.NodeSelector must never be corrupted by an offline render — plus
// whatever providerID and labels platform detection needs to map the node back
// to the requested platform.
//
// gpuArchOverride, an architecture as returned by gpu.ParseProduct (from
// --gpu-arch), replaces the nodeSelector's nvidia.com/gpu.product label when
// set, matching renderCertification: offline render has no cluster to read
// ResourceSlices from, so a DRA-only platform that carries no gpu.product
// label on real nodes needs an explicit architecture to resolve gpuArchitecture
// overrides at all.
func syntheticRenderNode(platformName string, nodeSelector map[string]string, gpuArchOverride string) corev1.Node {
	labels := make(map[string]string, len(nodeSelector)+1)
	maps.Copy(labels, nodeSelector)
	if gpuArchOverride != "" {
		labels[gpu.ProductLabel] = "NVIDIA-" + gpuArchOverride
	}
	node := corev1.Node{Labels: labels}
	if platformName == "" {
		return node
	}
	node.Spec.ProviderID = platformToProviderID(platformName)
	switch platformName {
	case platform.TogetherAI:
		node.Labels["node-role.together.ai/worker"] = ""
	case platform.Forge:
		node.Labels["kubernetes.io/hostname"] = "synthetic-forge-node"
	}
	return node
}

// ---------------------------------------------------------------------------
// nvcrectl certification run
// ---------------------------------------------------------------------------

// certRunConfig captures the fully-resolved intent for a certification run.
// Built from either CLI flags (--category) or a YAML file (--cert-file),
// then consumed by the single executeCertificationRun pipeline.
type certRunConfig struct {
	version                  string // CLI version, passed to setup.RunInit
	cert                     *nvcrev1alpha1.Certification
	namespace                string
	controllerImage          string // --image: controller image for --setup
	controllerPullSecret     string // --controller-pull-secret: controller registry token forwarded to setup init
	workloadRegistry         string // --workload-registry: workload registry hostname
	workloadRegistryUsername string // --workload-registry-username: workload registry username
	workloadRegistryPassword string // --workload-registry-password: workload registry password/token
	doWait                   bool   // --wait: watch + report
	doSetup                  bool   // --setup: runInit before create
	doCleanup                bool   // --cleanup: runReset + delete cert/ns after
	grantRunAccess           bool   // --grant-run-access: bind the controller in a namespace that already existed
	resultsFile              string // --results-file: path to write JSON report
	junitFile                string // --junit-file: path to write JUnit XML report
	resultsBundle            string // --results-bundle: directory to write the verifiable bundle
	timeout                  time.Duration
	timeoutDerived           bool // timeout was derived from category timeouts, not passed via --timeout
	configFlags              *kubeconfig.ConfigFlags
	out                      io.Writer
	watchClient              client.WithWatch // optional test client; production builds one from configFlags
}

// categoryRunOpts holds the optional CategoryOptions flags for the --category path.
// Bool pointers are nil when the user did not pass the flag (use controller default).
type categoryRunOpts struct {
	networkAttachments         []nvcrev1alpha1.NetworkAttachment
	enableCheckpoint           *bool
	maxSteps                   int32
	exitDurationMins           int32
	startupStallTimeoutSeconds int32
	gpusPerNode                int32
	enableMNNVL                *bool
	storageClass               string
	repeatCount                int32
	maxRestarts                int32
}

// newRunCommand builds the certification runner and validates report flags before cluster access.
func newRunCommand(version string) *cobra.Command {
	var categories []string
	var name string
	var nodesPerJob, maxSteps, exitDurationMins, startupStallTimeoutSeconds, gpusPerNode, repeatCount, maxRestarts int32
	var enableCheckpoint, enableMNNVL bool
	var storageClass string
	var doWait, doSetup, doCleanup, grantRunAccess bool
	var certFile string
	var controllerImage string
	var controllerPullSecret string
	var workloadRegistry, workloadRegistryUsername, workloadRegistryPassword string
	var resultsFile, junitFile, resultsBundle string
	var timeout time.Duration
	var networkAttachments, multusNetworks, extendedResources []string

	configFlags := kubeconfig.NewConfigFlags(true)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run a certification on the target cluster",
		Long: `Creates a Certification resource in the cluster from the specified categories
or from a Certification YAML file.

Categories are selected from the catalog (see 'nvcrectl certification list-categories').
The default node selector targets all GPU nodes (nvidia.com/gpu.present=true).

Use --cert-file to load a Certification from YAML (mutually exclusive with --category).
Use --setup to install CRDs, controller, and LogProfiles before creating the cert.
Use --wait to watch for completion and print a report.
Use --cleanup to teardown installed components after completion.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Without --wait the command returns before any report exists, so
			// either file flag would exit 0 having written nothing.
			if !doWait {
				if junitFile != "" {
					return fmt.Errorf("--junit-file requires --wait")
				}
				if resultsFile != "" {
					return fmt.Errorf("--results-file requires --wait")
				}
				if resultsBundle != "" {
					return fmt.Errorf("--results-bundle requires --wait")
				}
			}
			if err := validateReportPaths(resultsFile, junitFile); err != nil {
				return err
			}
			if err := bundle.ValidateExportPaths(resultsBundle,
				bundle.ExportPath{Flag: "--results-file", Path: resultsFile},
				bundle.ExportPath{Flag: "--junit-file", Path: junitFile}); err != nil {
				return err
			}
			if err := kubeconfig.ValidateWaitTimeout(timeout, doWait); err != nil {
				return err
			}
			if certFile != "" && len(categories) > 0 {
				return fmt.Errorf("--cert-file and --category are mutually exclusive")
			}
			// All three workload-registry flags must be set together and non-empty.
			// Check values directly (not just Changed) so --workload-registry-password ""
			// with NGC_KEY unset is caught here rather than silently producing ImagePullBackOff.
			pullSet := 0
			for _, v := range []string{workloadRegistry, workloadRegistryUsername, workloadRegistryPassword} {
				if v != "" {
					pullSet++
				}
			}
			if pullSet > 0 && pullSet < 3 {
				return fmt.Errorf("--workload-registry, --workload-registry-username, and --workload-registry-password must all be set together and non-empty")
			}
			if certFile != "" && cmd.Flags().Changed("startup-stall-timeout-seconds") {
				return fmt.Errorf("--startup-stall-timeout-seconds cannot be used with --cert-file; " +
					"set it in the Certification YAML")
			}
			if cmd.Flags().Changed("startup-stall-timeout-seconds") && startupStallTimeoutSeconds < 0 {
				return fmt.Errorf("--startup-stall-timeout-seconds must not be negative (got %d); "+
					"use 0 for the catalog entry's default", startupStallTimeoutSeconds)
			}
			if certFile != "" && (len(networkAttachments) > 0 || len(multusNetworks) > 0 || len(extendedResources) > 0) {
				return fmt.Errorf("--network-attachments, --multus-networks and --extended-resources cannot be used" +
					" with --cert-file; set networkAttachments in the Certification YAML")
			}
			atts, err := parseNetworkAttachmentFlags(networkAttachments, multusNetworks, extendedResources)
			if err != nil {
				return err
			}
			if certFile == "" && len(categories) == 0 {
				return fmt.Errorf("either --cert-file or at least one --category is required\n\n" +
					"Use 'nvcrectl certification list-categories' to see available categories")
			}

			var cfg *certRunConfig
			if certFile != "" {
				cfg, err = buildConfigFromFile(certFile, *configFlags.Namespace, controllerImage,
					controllerPullSecret, workloadRegistry, workloadRegistryUsername, workloadRegistryPassword,
					doWait, doSetup, doCleanup, timeout, configFlags, os.Stderr)
			} else {
				opts := categoryRunOpts{
					networkAttachments:         atts,
					maxSteps:                   maxSteps,
					exitDurationMins:           exitDurationMins,
					startupStallTimeoutSeconds: startupStallTimeoutSeconds,
					gpusPerNode:                gpusPerNode,
					storageClass:               storageClass,
					repeatCount:                repeatCount,
					maxRestarts:                maxRestarts,
				}
				if cmd.Flags().Changed("enable-checkpoint") {
					opts.enableCheckpoint = &enableCheckpoint
				}
				if cmd.Flags().Changed("enable-mnnvl") {
					opts.enableMNNVL = &enableMNNVL
				}
				cfg, err = buildConfigFromFlags(categories, name, *configFlags.Namespace, nodesPerJob,
					opts, controllerImage, controllerPullSecret, workloadRegistry, workloadRegistryUsername, workloadRegistryPassword,
					doWait, doSetup, doCleanup, timeout, configFlags, os.Stderr)
			}
			if err != nil {
				return err
			}
			cfg.version = version
			cfg.resultsFile = resultsFile
			cfg.junitFile = junitFile
			cfg.resultsBundle = resultsBundle
			cfg.grantRunAccess = grantRunAccess
			cfg.timeout, cfg.timeoutDerived = resolveWaitTimeout(
				cfg.cert, timeout, cmd.Flags().Changed("timeout"))
			return executeCertificationRun(cfg)
		},
	}

	cmd.Flags().StringSliceVar(&categories, "category", nil,
		"Category to run in domain/variant format (repeatable)")
	cmd.Flags().StringVar(&certFile, "cert-file", "",
		"Certification YAML file (mutually exclusive with --category)")
	cmd.Flags().StringSliceVar(&networkAttachments, "network-attachments", nil,
		"Multus networks and the extended resource behind each, as network=resource,... in interface order"+
			" (e.g. nvcre/r0=nvidia.com/r0,nvcre/r1=nvidia.com/r1); sets networkAttachments")
	cmd.Flags().StringSliceVar(&multusNetworks, "multus-networks", nil,
		"Multus networks to attach to worker pods, in order; zipped by position with --extended-resources into entries")
	cmd.Flags().StringSliceVar(&extendedResources, "extended-resources", nil,
		"Extended resources to request on worker containers, one per --multus-networks entry, in the same order;"+
			" each must be the resource that network's NetworkAttachmentDefinition declares")
	cmd.Flags().BoolVar(&doSetup, "setup", false,
		"Install CRDs, controller, and LogProfiles before creating the certification")
	cmd.Flags().BoolVar(&doWait, "wait", false,
		"Watch for completion and print a report")
	cmd.Flags().BoolVar(&doCleanup, "cleanup", false,
		"Delete certification, namespace, and installed components after completion")
	cmd.Flags().BoolVar(&grantRunAccess, "grant-run-access", false,
		"With the chart's rbac.scope: namespaced, create the RoleBinding that grants the controller write access "+
			"in a namespace that already existed (namespaces this run creates are granted automatically)")
	cmd.Flags().StringVar(&controllerPullSecret, "controller-pull-secret", "",
		"Token for controller registry authentication during --setup (e.g. GitHub PAT for ghcr.io) — separate from workload image credentials")
	cmd.Flags().StringVar(&workloadRegistry, "workload-registry", "",
		"Registry server for workload image pull (e.g. nvcr.io, ghcr.io) — required when --workload-registry-password is set")
	cmd.Flags().StringVar(&workloadRegistryUsername, "workload-registry-username", "",
		"Registry username for workload image pull (e.g. \\$oauthtoken for NGC) — required when --workload-registry-password is set")
	cmd.Flags().StringVar(&workloadRegistryPassword, "workload-registry-password", "",
		"Registry password or API key for workload image pull — creates an workloadRegistryPassword in the certification namespace")
	cmd.Flags().StringVar(&controllerImage, "image", "",
		"Controller image for --setup (default: ghcr.io/nvidia/cluster-readiness-engine/manager:<version>)")
	cmd.Flags().StringVar(&name, "name", "",
		"Certification name (default: nvcrectl-<timestamp>)")
	cmd.Flags().Int32Var(&nodesPerJob, "nodes-per-job", 0,
		"Number of nodes per job (0 = auto-select: all nodes for non-training, largest config for training)")
	cmd.Flags().BoolVar(&enableCheckpoint, "enable-checkpoint", false,
		"Enable checkpoint storage for training workloads")
	cmd.Flags().Int32Var(&maxSteps, "max-steps", 0,
		"Max training steps for NeMo 4 workloads (0 = use catalog default)")
	cmd.Flags().Int32Var(&exitDurationMins, "exit-duration-mins", 0,
		"Training duration in minutes for NeMo 6 workloads (0 = use catalog default)")
	cmd.Flags().Int32Var(&startupStallTimeoutSeconds, "startup-stall-timeout-seconds", 0,
		"Startup-stall window in seconds for training workloads (0 = use catalog default)")
	cmd.Flags().Int32Var(&gpusPerNode, "gpus-per-node", 0,
		"GPUs per node (0 = auto-detect from GPU architecture)")
	cmd.Flags().BoolVar(&enableMNNVL, "enable-mnnvl", false,
		"Enable Multi-Node NVLink (NCCL_MNNVL_ENABLE=1)")
	cmd.Flags().Int32Var(&repeatCount, "repeat-count", 0,
		"Number of orchestration iterations to repeat tests (0 = use catalog default)")
	cmd.Flags().Int32Var(&maxRestarts, "max-restarts", 0,
		"Maximum checkpoint restarts for training workloads (0 = use catalog default)")
	cmd.Flags().StringVar(&storageClass, "storage-class", "",
		"StorageClass for PVC dependencies created by catalog entries")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute,
		"Timeout for --wait; ignored without --wait; must be at least 1s when --wait is set (when not set, derived from the selected categories' timeoutPerJob budgets, floored at 30m; on timeout, print a partial report and leave the certification running unless --cleanup is set)")
	cmd.Flags().StringVar(&resultsFile, "results-file", "",
		"Write certification report as JSON to this file path (requires --wait)")
	cmd.Flags().StringVar(&resultsBundle, "results-bundle", "",
		"Write a verifiable result bundle to this directory, including per-component "+
			"result rows as NDJSON (requires --wait)")
	cmd.Flags().StringVar(&junitFile, "junit-file", "",
		"Write certification report as JUnit XML to this file path (requires --wait)")
	configFlags.AddFlags(cmd.Flags())

	return cmd
}

// ---------------------------------------------------------------------------
// --wait timeout derivation (issue #183)
// ---------------------------------------------------------------------------

// waitTimeoutMarginNum/Den scale a category's job budget (timeoutPerJob ×
// iterations) by 1.5 to absorb time the per-job timeout does not cover: pod
// scheduling, multi-GB image pulls, post-success measurement (default 5m),
// controller requeue latency, and cleanup between iterations. The controller
// fails a job shortly after timeoutPerJob expires, so 1.5× the budget is
// enough for --wait to always outlive a legitimately slow job.
const (
	waitTimeoutMarginNum = 3
	waitTimeoutMarginDen = 2
)

// resolveWaitTimeout returns the effective --wait timeout and whether it was
// derived. An explicit --timeout always wins. Otherwise the timeout is derived
// from the selected categories' catalog timeoutPerJob values — max across
// categories of timeoutPerJob × iterations × margin — floored at the flag
// default so short categories keep today's behavior.
func resolveWaitTimeout(cert *nvcrev1alpha1.Certification, flagValue time.Duration, explicit bool) (time.Duration, bool) {
	if explicit || cert == nil {
		return flagValue, false
	}
	derived := deriveWaitTimeout(cert)
	if derived <= flagValue {
		return flagValue, false
	}
	return derived, true
}

// deriveWaitTimeout computes the wait budget implied by the certification's
// categories. Categories run as parallel Workflows, so the max (not the sum)
// across categories bounds the wall time. Unknown categories and unparsable
// durations contribute nothing — they fail with a proper error further down
// the pipeline.
func deriveWaitTimeout(cert *nvcrev1alpha1.Certification) time.Duration {
	var maxBudget time.Duration
	for _, cat := range cert.Spec.Categories {
		entry := catalog.Lookup(cat.Domain, cat.Variant)
		if entry == nil {
			continue
		}
		opts := controller.ResolveOptions(&cert.Spec.CategoryOptions, cat.Options)

		perJob, err := time.ParseDuration(entry.EffectiveTimeoutPerJob(opts.TimeoutPerJob, opts.TestScale))
		if err != nil {
			continue
		}

		iterations := entry.Iterations
		if opts.RepeatCount != nil && *opts.RepeatCount > 0 {
			iterations = int(*opts.RepeatCount)
		}
		if iterations < 1 {
			iterations = 1
		}

		if budget := perJob * time.Duration(iterations); budget > maxBudget {
			maxBudget = budget
		}
	}
	return maxBudget * waitTimeoutMarginNum / waitTimeoutMarginDen
}

// ---------------------------------------------------------------------------
// Config builders — the only place the two input modes diverge
// ---------------------------------------------------------------------------

// buildConfigFromFlags builds a certRunConfig from --category CLI flags.
// Connects to the cluster to discover GPU product.
func buildConfigFromFlags(
	categoryStrs []string, name, namespace string, nodesPerJob int32,
	opts categoryRunOpts, controllerImage, controllerPullSecret, workloadRegistry, workloadRegistryUsername, workloadRegistryPassword string,
	doWait, doSetup, doCleanup bool, timeout time.Duration,
	configFlags *kubeconfig.ConfigFlags, out io.Writer,
) (*certRunConfig, error) {
	cats, err := parseCategories(categoryStrs)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = generateCertName()
	}
	if namespace == "" {
		namespace = generateCertNamespace()
	}

	// Connect to discover GPU product.
	c, err := render.NewK8sClient(configFlags)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes client: %w", err)
	}
	ctx := context.Background()

	_, gpuProduct, err := cluster.DiscoverGPUNodes(ctx, c, nil)
	if err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintf(out, "Discovered GPU nodes with product: %s\n", gpuProduct)

	cert := &nvcrev1alpha1.Certification{
		APIVersion: nvcreAPIVersion,
		Kind:       "Certification",
		Name:       name,
		Namespace:  namespace,
		Labels: map[string]string{
			"app.kubernetes.io/managed-by": "nvcre",
			"app.kubernetes.io/created-by": "nvcrectl",
		},
		Spec: nvcrev1alpha1.CertificationSpec{
			Target: nvcrev1alpha1.TargetSpec{
				// gpu.present alone, not gpu.product: this selector is
				// persisted and drives every future reconcile's node
				// discovery, so it must not pin the value discovered at
				// creation. gpu.present is ADR-042's default target.
				NodeSelector: map[string]string{
					"nvidia.com/gpu.present": "true",
				},
			},
			Categories: cats,
		},
	}

	// Apply CategoryOptions from CLI flags.
	if len(opts.networkAttachments) > 0 {
		cert.Spec.NetworkAttachments = opts.networkAttachments
	}
	if nodesPerJob > 0 {
		cert.Spec.NodesPerJob = &nodesPerJob
	}
	if opts.enableCheckpoint != nil {
		cert.Spec.EnableCheckpoint = opts.enableCheckpoint
	}
	if opts.maxSteps > 0 {
		cert.Spec.MaxSteps = &opts.maxSteps
	}
	if opts.exitDurationMins > 0 {
		cert.Spec.ExitDurationMins = &opts.exitDurationMins
	}
	if opts.startupStallTimeoutSeconds > 0 {
		cert.Spec.StartupStallTimeoutSeconds = &opts.startupStallTimeoutSeconds
	}
	if opts.gpusPerNode > 0 {
		cert.Spec.GpusPerNode = &opts.gpusPerNode
	}
	if opts.enableMNNVL != nil {
		cert.Spec.EnableMNNVL = opts.enableMNNVL
	}
	if opts.storageClass != "" {
		cert.Spec.StorageClassName = &opts.storageClass
	}
	if opts.repeatCount > 0 {
		cert.Spec.RepeatCount = &opts.repeatCount
	}
	if opts.maxRestarts > 0 {
		cert.Spec.MaxRestarts = &opts.maxRestarts
	}

	return &certRunConfig{
		cert:                     cert,
		namespace:                namespace,
		controllerImage:          controllerImage,
		controllerPullSecret:     controllerPullSecret,
		workloadRegistry:         workloadRegistry,
		workloadRegistryUsername: workloadRegistryUsername,
		workloadRegistryPassword: workloadRegistryPassword,
		doWait:                   doWait,
		doSetup:                  doSetup,
		doCleanup:                doCleanup,
		timeout:                  timeout,
		configFlags:              configFlags,
		out:                      out,
	}, nil
}

// buildConfigFromFile builds a certRunConfig from a --cert-file YAML.
func buildConfigFromFile(
	certFile, namespace, controllerImage, controllerPullSecret, workloadRegistry, workloadRegistryUsername, workloadRegistryPassword string,
	doWait, doSetup, doCleanup bool, timeout time.Duration,
	configFlags *kubeconfig.ConfigFlags, out io.Writer,
) (*certRunConfig, error) {
	cert, err := readCertification(certFile)
	if err != nil {
		return nil, err
	}

	if cert.Namespace == "" {
		if namespace != "" {
			cert.Namespace = namespace
		} else {
			cert.Namespace = generateCertNamespace()
		}
	}

	return &certRunConfig{
		cert:                     cert,
		namespace:                cert.Namespace,
		controllerImage:          controllerImage,
		controllerPullSecret:     controllerPullSecret,
		workloadRegistry:         workloadRegistry,
		workloadRegistryUsername: workloadRegistryUsername,
		workloadRegistryPassword: workloadRegistryPassword,
		doWait:                   doWait,
		doSetup:                  doSetup,
		doCleanup:                doCleanup,
		timeout:                  timeout,
		configFlags:              configFlags,
		out:                      out,
	}, nil
}

// ---------------------------------------------------------------------------
// Single execution pipeline (ADR-050)
// ---------------------------------------------------------------------------

// executeCertificationRun is the unified pipeline for all certification run paths.
// Setup, wait, and cleanup are composable phases controlled by the config flags.
func executeCertificationRun(cfg *certRunConfig) (pipelineErr error) {
	ctx := context.Background()
	out := cfg.out

	// --- Signal handling ---
	if cfg.doSetup || cfg.doCleanup {
		var cancel context.CancelFunc
		ctx, cancel = signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
	}

	// --- Create client early so cleanup defer can use it ---
	wc := cfg.watchClient
	if wc == nil {
		var err error
		wc, err = render.NewK8sWatchClient(cfg.configFlags)
		if err != nil {
			return fmt.Errorf("build kubernetes client: %w", err)
		}
	}

	// --- Cleanup defer (registered BEFORE setup so it runs on setup failures) ---
	certCreated := false
	createdNamespace := ""
	// createdRunBinding is a RoleBinding this run created in a namespace it
	// did not create. Deleting the namespace cannot remove it, so cleanup
	// does, once the Certification is gone.
	createdRunBinding := false

	if cfg.doCleanup {
		defer func() {
			runCertificationCleanup(wc, cfg, certCreated, createdNamespace, createdRunBinding)
		}()
	}

	// --- Setup phase: install via runInit (SSA is idempotent) ---
	if cfg.doSetup {
		_, _ = fmt.Fprintln(out, "[setup] Installing dependencies...")
		initErr := setup.RunInit(cfg.version, cfg.controllerImage, cfg.controllerPullSecret, "", true,
			cfg.configFlags, "", "", "", "", nil, out)
		if initErr != nil {
			return fmt.Errorf("[setup] %w", initErr)
		}
	}

	// --- Ensure namespace ---
	wasCreated, err := setup.EnsureNamespace(ctx, wc, cfg.namespace, out)
	if err != nil {
		return err
	}
	if wasCreated {
		createdNamespace = cfg.namespace
	}

	// --- Create image pull secret before the Certification so pods can pull
	// immediately. The secret is created without an owner first; after the
	// Certification is created we set an OwnerReference so Kubernetes GC deletes
	// it automatically whenever the Certification is deleted by any means.
	// wasCreated is true only when a new secret was made (false = pre-existing
	// secret was updated). Only delete on rollback when wasCreated is true.
	wasCreatedByUs := false
	if cfg.workloadRegistryPassword != "" {
		secretName, created, secretErr := setup.CreateImagePullSecret(ctx, wc,
			cfg.namespace, setup.WorkloadPullSecretName(cfg.cert.Name),
			cfg.workloadRegistry, cfg.workloadRegistryUsername, cfg.workloadRegistryPassword)
		if secretErr != nil {
			return fmt.Errorf("create image pull secret: %w", secretErr)
		}
		wasCreatedByUs = created
		cfg.cert.Spec.ImagePullSecrets = append(cfg.cert.Spec.ImagePullSecrets,
			corev1.LocalObjectReference{Name: secretName})
		_, _ = fmt.Fprintf(out, "Created image pull secret %q in namespace %s.\n", secretName, cfg.namespace)
	}

	// Grant the controller write access in the namespace (ADR-092). This is
	// the last step before the run object is created, so a failure anywhere
	// earlier (pull secret, node discovery) leaves no standing grant behind,
	// and the only later failure, the create, rolls it back below.
	bindingCreated, err := setup.EnsureRunBinding(ctx, wc, cfg.namespace,
		setup.RunBindingOptions{NamespaceCreated: wasCreated, Grant: cfg.grantRunAccess}, out)
	if err != nil {
		if wasCreatedByUs {
			_ = wc.Delete(ctx, &corev1.Secret{Name: setup.WorkloadPullSecretName(cfg.cert.Name), Namespace: cfg.namespace})
		}
		return err
	}
	createdRunBinding = bindingCreated && !wasCreated

	// --- Create Certification ---
	if err := wc.Create(ctx, cfg.cert); err != nil {
		// Clean up only if we actually created the secret (not if we updated one
		// belonging to a concurrent run). Attempt delete unconditionally — if
		// namespace deletion will cascade later, the delete will be a no-op NotFound.
		if wasCreatedByUs {
			pullSec := &corev1.Secret{
				Name: setup.WorkloadPullSecretName(cfg.cert.Name), Namespace: cfg.namespace}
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
			if _, retry := setup.ReleaseRunBinding(releaseCtx, wc, cfg.namespace, true, "certification", out); !retry {
				createdRunBinding = false
			}
			releaseCancel()
		}
		return fmt.Errorf("create certification: %w", err)
	}
	certCreated = true

	// --- Set OwnerReference on pull secret now that we have the Certification UID ---
	// Only when wasCreatedByUs: if we only updated an existing secret we don't own
	// it and must not manage its lifecycle. Uses Update (optimistic concurrency) to
	// avoid JSON Merge Patch replacing the OwnerReferences array.
	if wasCreatedByUs {
		sec := &corev1.Secret{}
		if getErr := wc.Get(ctx, client.ObjectKey{Name: setup.WorkloadPullSecretName(cfg.cert.Name), Namespace: cfg.namespace}, sec); getErr != nil {
			_, _ = fmt.Fprintf(out, "Warning: could not retrieve pull secret %q to set OwnerReference: %v\n",
				setup.WorkloadPullSecretName(cfg.cert.Name), getErr)
		} else {
			sec.OwnerReferences = append(sec.OwnerReferences, metav1.OwnerReference{
				APIVersion: nvcreAPIVersion,
				Kind:       "Certification",
				Name:       cfg.cert.Name,
				UID:        cfg.cert.UID,
			})
			if updateErr := wc.Update(ctx, sec); updateErr != nil {
				_, _ = fmt.Fprintf(out, "Warning: could not set OwnerReference on pull secret %q — it will not be GC'd automatically: %v\n",
					setup.WorkloadPullSecretName(cfg.cert.Name), updateErr)
			}
		}
	}

	_, _ = fmt.Fprintf(out, "Certification %s created in namespace %s.\n",
		cfg.cert.Name, cfg.namespace)
	_, _ = fmt.Fprintln(out, "Categories:")
	for _, cat := range cfg.cert.Spec.Categories {
		_, _ = fmt.Fprintf(out, "  - %s/%s\n", cat.Domain, cat.Variant)
	}

	// --- Wait phase ---
	if !cfg.doWait {
		_, _ = fmt.Fprintf(out, "\nTo check status:\n")
		_, _ = fmt.Fprintf(out,
			"  kubectl get certification %s -n %s\n", cfg.cert.Name, cfg.namespace)
		return nil
	}

	_, _ = fmt.Fprintln(out)
	if cfg.timeoutDerived {
		_, _ = fmt.Fprintf(out, "Waiting up to %s (derived from category timeouts; pass --timeout to override).\n", cfg.timeout)
	}
	finalCert, waitErr := watchCertification(ctx, wc, cfg.cert.Name, cfg.namespace, cfg.timeout, out)
	pipelineErr = finishCertificationWait(ctx, wc, cfg, finalCert, waitErr)
	return pipelineErr
}

// finishCertificationWait reports the best available state after the watch
// finishes. A timeout ends only the CLI watch, so retrieve the still-live
// Certification and emit a partial report before any deferred cleanup runs.
func finishCertificationWait(
	ctx context.Context, wc client.WithWatch, cfg *certRunConfig,
	finalCert *nvcrev1alpha1.Certification, waitErr error,
) error {
	timedOut := isCertificationWaitTimeout(waitErr)
	reportCtx := ctx
	if timedOut {
		var cancel context.CancelFunc
		reportCtx, cancel = context.WithTimeout(ctx, postTimeoutReportTimeout)
		defer cancel()
	}

	var retrievalErr error
	if finalCert == nil && timedOut {
		current := &nvcrev1alpha1.Certification{}
		key := client.ObjectKey{Name: cfg.cert.Name, Namespace: cfg.namespace}
		if err := wc.Get(reportCtx, key, current); err != nil {
			retrievalErr = err
			if apierrors.IsNotFound(err) {
				_, _ = fmt.Fprintf(cfg.out,
					"Certification %q no longer exists after timeout; partial report unavailable.\n",
					cfg.cert.Name)
			} else {
				_, _ = fmt.Fprintf(cfg.out,
					"Warning: could not retrieve certification %q after timeout; partial report unavailable: %v\n",
					cfg.cert.Name, err)
			}
		} else {
			finalCert = current
		}
	}

	var reportErr error
	if finalCert != nil {
		reportErr = handleReport(reportCtx, wc, finalCert, reportTargets{
			resultsFile:   cfg.resultsFile,
			junitFile:     cfg.junitFile,
			resultsBundle: cfg.resultsBundle,
		}, waitErr, cfg.out)
		if reportErr != nil && !timedOut {
			return errors.Join(waitErr, reportErr)
		}
		if timedOut && errors.Is(reportCtx.Err(), context.DeadlineExceeded) {
			_, _ = fmt.Fprintln(cfg.out,
				"Warning: timed out fetching all data for the partial report; some details may be missing.")
		}
	}

	if timedOut && !cfg.doCleanup {
		switch {
		case finalCert != nil && certificationIsTerminal(finalCert):
			_, _ = fmt.Fprintln(cfg.out,
				"The certification completed while the timeout was being handled.")

		case finalCert != nil:
			_, _ = fmt.Fprintf(cfg.out, `
The certification is still running in namespace %s.
Monitor its progress:
  kubectl get certification %s -n %s --watch
Print an updated report (exits nonzero while still running):
  nvcrectl certification report %s -n %s
Stop it:
  kubectl delete certification %s -n %s
`, cfg.namespace,
				cfg.cert.Name, cfg.namespace,
				cfg.cert.Name, cfg.namespace,
				cfg.cert.Name, cfg.namespace)

		case retrievalErr != nil && !apierrors.IsNotFound(retrievalErr):
			_, _ = fmt.Fprintf(cfg.out, `
Unable to determine whether the certification is still running in namespace %s.
Check its status:
  kubectl get certification %s -n %s
`, cfg.namespace, cfg.cert.Name, cfg.namespace)
		}
	}

	// Preserve the timeout as the command result even if the post-timeout Get
	// observes a terminal Certification. The report shows the freshest state,
	// while the nonzero exit consistently indicates that the wait deadline elapsed.
	if reportErr != nil {
		return errors.Join(waitErr, reportErr)
	}
	return waitErr
}

func certificationIsTerminal(cert *nvcrev1alpha1.Certification) bool {
	return apimeta.IsStatusConditionTrue(
		cert.Status.Conditions, nvcrev1alpha1.CertificationSucceeded,
	) || apimeta.IsStatusConditionTrue(
		cert.Status.Conditions, nvcrev1alpha1.CertificationFailed,
	)
}

// handleReport builds and prints the certification report, optionally writing
// a JSON file, a results bundle and a JUnit file. Failing to write any of them
// fails the command, as it does for certification report, so a zero exit means
// every requested artifact is there. No export failure stops the others.
// Caller must pass a non-nil cert.
func handleReport(
	ctx context.Context, wc client.WithWatch,
	cert *nvcrev1alpha1.Certification, targets reportTargets,
	waitErr error, out io.Writer,
) error {
	resultsFile, junitFile := targets.resultsFile, targets.junitFile
	if err := validateReportPaths(resultsFile, junitFile); err != nil {
		return err
	}
	r := report.Build(ctx, wc, cert)
	var dest io.Writer = os.Stdout
	if waitErr != nil {
		dest = out
	}
	report.Print(dest, r)

	var jsonErr error
	if resultsFile != "" {
		if jsonErr = report.WriteJSON(resultsFile, []*report.CertReport{r}); jsonErr != nil {
			jsonErr = fmt.Errorf("write results file: %w", jsonErr)
		} else {
			_, _ = fmt.Fprintf(out, "Results written to %s\n", resultsFile)
		}
	}
	// A bundle failure is kept rather than returned, for the same reason the
	// JSON failure above is. The JUnit file is what a CI system reads, and
	// under --cleanup the deferred cleanup deletes the Certification whichever
	// way the export went, so returning here left the pipeline with no result
	// at all and the evidence to regenerate one from already gone. The
	// commonest trigger is a --results-bundle directory that is not empty,
	// which bundle.Write refuses, and that is only reachable after the run.
	var bundleErr error
	if targets.resultsBundle != "" {
		bundleErr = writeResultsBundle(ctx, wc, cert, r, targets.resultsBundle, out)
	}
	if junitFile != "" {
		if err := validateReportPaths(resultsFile, junitFile); err != nil {
			return errors.Join(jsonErr, bundleErr, err)
		}
		if err := report.WriteJUnit(junitFile, []*report.CertReport{r}); err != nil {
			return errors.Join(jsonErr, bundleErr, fmt.Errorf("write JUnit file: %w", err))
		}
		_, _ = fmt.Fprintf(out, "JUnit results written to %s\n", junitFile)
	}
	return errors.Join(jsonErr, bundleErr)
}

// validateReportPaths prevents JSON and JUnit output from overwriting the same path.
func validateReportPaths(resultsFile, junitFile string) error {
	if resultsFile == "" || junitFile == "" {
		return nil
	}
	resultsPath, err := filepath.Abs(resultsFile)
	if err != nil {
		return fmt.Errorf("resolve results file path: %w", err)
	}
	junitPath, err := filepath.Abs(junitFile)
	if err != nil {
		return fmt.Errorf("resolve JUnit file path: %w", err)
	}
	if resultsPath == junitPath {
		return errSameReportPaths
	}
	// Two spellings can still name one file, on a case-insensitive filesystem
	// or through a symlinked directory. That shows only once a file exists, so
	// callers check again after writing the JSON and before writing the XML.
	resultsInfo, resultsErr := os.Stat(resultsPath)
	junitInfo, junitErr := os.Stat(junitPath)
	if resultsErr == nil && junitErr == nil && os.SameFile(resultsInfo, junitInfo) {
		return errSameReportPaths
	}
	return nil
}

var errSameReportPaths = errors.New("--results-file and --junit-file must use different paths")

// discoverGPUProduct is replaced by discoverGPUNodes in run_common.go.

// parseCategories splits "domain/variant" strings, validates each against the catalog.
func parseCategories(strs []string) ([]nvcrev1alpha1.CertificateCategory, error) {
	var cats []nvcrev1alpha1.CertificateCategory
	for _, s := range strs {
		parts := strings.SplitN(s, "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf(
				"invalid category format %q: expected domain/variant", s)
		}
		domain, variant := parts[0], parts[1]
		if catalog.Lookup(domain, variant) == nil {
			available := catalog.List()
			var names []string
			for _, c := range available {
				names = append(names, c.Domain+"/"+c.Variant)
			}
			return nil, fmt.Errorf(
				"unknown category %q\n\nAvailable categories:\n  %s",
				s, strings.Join(names, "\n  "))
		}
		cats = append(cats, nvcrev1alpha1.CertificateCategory{
			Domain:  domain,
			Variant: variant,
		})
	}
	return cats, nil
}

// generateCertName creates a unique certification name with a timestamp.
func generateCertName() string {
	return fmt.Sprintf("nvcrectl-%s", time.Now().Format("20060102-150405"))
}

// generateCertNamespace creates a unique namespace for the certification run.
func generateCertNamespace() string {
	return fmt.Sprintf("nvcrectl-%s", time.Now().Format("20060102-150405"))
}

// ---------------------------------------------------------------------------
// Lifecycle helpers
// ---------------------------------------------------------------------------

const postTimeoutReportTimeout = 30 * time.Second

// certificationWaitTimeoutError identifies the CLI watch deadline without
// changing the existing user-facing error text.
type certificationWaitTimeoutError struct {
	timeout time.Duration
	elapsed time.Duration
}

func (e *certificationWaitTimeoutError) Error() string {
	return fmt.Sprintf("certification did not complete within %s (ran for %s)", e.timeout, e.elapsed)
}

func isCertificationWaitTimeout(err error) bool {
	var timeoutErr *certificationWaitTimeoutError
	return errors.As(err, &timeoutErr)
}

func certificationWaitContextError(ctx context.Context, timeout time.Duration, start time.Time) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &certificationWaitTimeoutError{
			timeout: timeout,
			elapsed: time.Since(start).Truncate(time.Second),
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return errors.New("interrupted")
	}
	return ctx.Err()
}

// watchCertification watches the Certification via K8s watch mechanism
// and returns the final Certification object on terminal condition.
// The watch is automatically reconnected when the API server closes it
// (server-side watch timeout, typically 5-10 minutes).
func watchCertification(
	ctx context.Context, wc client.WithWatch,
	name, namespace string, timeout time.Duration, out io.Writer,
) (*nvcrev1alpha1.Certification, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	_, _ = fmt.Fprintln(out, "[watch] Watching certification progress...")

	start := time.Now()
	lastStatuses := map[int]categoryWatchStatus{}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		// (Re)establish watch. The API server closes watches after a
		// server-side timeout (5-10 min). We reconnect until the client
		// timeout (--timeout) expires or a terminal condition is seen.
		certList := &nvcrev1alpha1.CertificationList{}
		watcher, err := wc.Watch(ctx, certList, client.InNamespace(namespace),
			client.MatchingFields{"metadata.name": name})
		if err != nil {
			if ctx.Err() != nil {
				return nil, certificationWaitContextError(ctx, timeout, start)
			}
			return nil, fmt.Errorf("start watch: %w", err)
		}

		cert, done, watchErr := processWatchEvents(ctx, wc, watcher, start, lastStatuses, heartbeat.C, out)
		watcher.Stop()
		if done {
			if cert == nil && ctx.Err() != nil {
				return nil, certificationWaitContextError(ctx, timeout, start)
			}
			return cert, watchErr
		}
		// Watch channel closed by API server — reconnect unless timed out.
		if ctx.Err() != nil {
			return nil, certificationWaitContextError(ctx, timeout, start)
		}
	}
}

// categoryWatchLabels returns one display label per entry in
// cert.Status.CategoryStatuses. Labels are "domain/variant"; duplicate labels
// are disambiguated with the MNNVL setting and, if needed, the category's
// one-based position in the Certification spec.
func categoryWatchLabels(cert *nvcrev1alpha1.Certification) []string {
	counts := map[string]int{}
	for _, cs := range cert.Status.CategoryStatuses {
		counts[cs.Domain+"/"+cs.Variant]++
	}
	labels := make([]string, len(cert.Status.CategoryStatuses))
	for i, cs := range cert.Status.CategoryStatuses {
		key := cs.Domain + "/" + cs.Variant
		if counts[key] > 1 {
			if mnnvl := report.CategoryMNNVL(cert, i); mnnvl != "" {
				key = fmt.Sprintf("%s (MNNVL %s)", key, mnnvl)
			}
		}
		labels[i] = key
	}

	labelCounts := map[string]int{}
	for _, label := range labels {
		labelCounts[label]++
	}
	for i, label := range labels {
		if labelCounts[label] > 1 {
			labels[i] = fmt.Sprintf("%s [category %d]", label, i+1)
		}
	}

	return labels
}

type categoryWatchStatus struct {
	label  string
	status string
}

// processWatchEvents handles events from a single watch session.
// Returns (cert, true, err) on terminal condition, or (nil, false, nil)
// when the watch channel closes and should be reconnected.
func processWatchEvents(
	ctx context.Context, c client.Client, watcher watch.Interface, start time.Time,
	lastStatuses map[int]categoryWatchStatus, heartbeat <-chan time.Time, out io.Writer,
) (*nvcrev1alpha1.Certification, bool, error) {
	events := watcher.ResultChan()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return nil, false, nil // watch closed by server, reconnect
			}
			if event.Type == watch.Error {
				if ctx.Err() != nil {
					return nil, true, nil
				}
				return nil, false, nil // transient error, reconnect
			}

			cert, isCert := event.Object.(*nvcrev1alpha1.Certification)
			if !isCert {
				continue
			}
			elapsed := time.Since(start).Truncate(time.Second)

			// Print category status changes.
			labels := categoryWatchLabels(cert)
			for i, cs := range cert.Status.CategoryStatuses {
				if current, ok := lastStatuses[i]; !ok || cs.Status != current.status {
					_, _ = fmt.Fprintf(out, "[watch] %s: %s (%s)\n",
						labels[i], cs.Status, elapsed)
					lastStatuses[i] = categoryWatchStatus{label: labels[i], status: cs.Status}
				}
			}

			// Check terminal conditions.
			if apimeta.IsStatusConditionTrue(
				cert.Status.Conditions, nvcrev1alpha1.CertificationSucceeded) {
				_, _ = fmt.Fprintf(out, "[watch] Certification succeeded. (%s)\n", elapsed)
				return cert, true, nil
			}
			if apimeta.IsStatusConditionTrue(
				cert.Status.Conditions, nvcrev1alpha1.CertificationFailed) {
				_, _ = fmt.Fprintf(out, "[watch] Certification failed. (%s)\n", elapsed)
				if nodes := certFailedNodes(ctx, c, cert); len(nodes) > 0 {
					_, _ = fmt.Fprintf(out, "Failed nodes: %s\n",
						strings.Join(nodes, ", "))
				}
				return cert, true, fmt.Errorf("certification failed")
			}

		case <-ctx.Done():
			return nil, true, ctx.Err()

		case <-heartbeat:
			elapsed := time.Since(start).Truncate(time.Second)
			for i := 0; i < len(lastStatuses); i++ {
				if status, ok := lastStatuses[i]; ok && status.status == "InProgress" {
					_, _ = fmt.Fprintf(out, "[watch] %s: %s (%s)\n",
						status.label, status.status, elapsed)
				}
			}
			if len(lastStatuses) == 0 {
				_, _ = fmt.Fprintf(out, "[watch] Waiting for status... (%s)\n", elapsed)
			}
		}
	}
}

// runCertificationCleanup is the --cleanup phase of executeCertificationRun. It
// runs on every exit path, and deletes only what this run created: the
// Certification, a RoleBinding it added to an existing namespace, the
// namespace, and with --setup the installed components.
func runCertificationCleanup(wc client.Client, cfg *certRunConfig, certCreated bool, createdNamespace string, createdRunBinding bool) {
	out := cfg.out
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cleanupCancel()

	_, _ = fmt.Fprintln(out, "[cleanup] Cleaning up...")
	warnings := false

	// Delete certification resource and wait for the controller to
	// cascade-delete all Workflows, Jobs, and workloads. The controller
	// needs its RBAC and Deployment to process this cascade, so we MUST
	// wait for the Certification to be fully gone before running reset.
	certGone := !certCreated
	if certCreated {
		_, _ = fmt.Fprintln(out, "[cleanup] Deleting certification...")
		if err := wc.Delete(cleanupCtx, cfg.cert); err != nil && !apierrors.IsNotFound(err) {
			_, _ = fmt.Fprintf(out, "[cleanup] Warning: failed to delete certification: %v\n", err)
			warnings = true
		} else {
			certGone = waitForDeletion(cleanupCtx, wc, cfg.cert.Name, cfg.cert.Namespace, out)
		}
	}

	// The controller's finalizers write in the namespace until the
	// Certification is gone, so the binding goes only after it.
	if createdRunBinding {
		if warned, _ := setup.ReleaseRunBinding(cleanupCtx, wc, cfg.namespace, certGone, "certification", out); warned {
			warnings = true
		}
	}

	// Note: the workload pull secret is owned by the Certification and
	// will be garbage-collected automatically when the Certification is
	// deleted above. No explicit deletion needed.

	// Delete namespace if we created it, and wait for it to fully
	// terminate so the next run doesn't fail with "namespace is being
	// terminated".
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

	// Reset all installed phases via runReset. SSA makes setup
	// idempotent, so we reset everything unconditionally.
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

// waitForDeletion waits for a Certification to be fully deleted and reports
// whether it is gone. The timeout is generous because the controller must
// cascade-delete all Workflows, Jobs, workloads, and dependencies before the
// Certification finalizer is removed. The controller needs its RBAC to process
// this, which is why cleanup deletes a run RoleBinding only once this is true.
func waitForDeletion(ctx context.Context, c client.Client, name, namespace string, out io.Writer) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			_, _ = fmt.Fprintln(out, "[cleanup] Timed out waiting for deletion.")
			return false
		case <-ticker.C:
			cert := &nvcrev1alpha1.Certification{}
			if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, cert); err != nil {
				if apierrors.IsNotFound(err) {
					return true // deleted
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// certification report — regenerate report from a completed certification
// ---------------------------------------------------------------------------

// newReportCommand builds the command for printing and saving certification reports.
func newReportCommand() *cobra.Command {
	var resultsFile, junitFile, resultsBundle string

	configFlags := kubeconfig.NewConfigFlags(true)
	*configFlags.Namespace = defaultKubeNamespace

	cmd := &cobra.Command{
		Use:   "report <certification-name> [<certification-name>...]",
		Short: "Generate a report for one or more certifications",
		Long: `Connects to the cluster, fetches the named Certification(s), and generates
the same report that 'nvcrectl certification run --wait' prints on completion.

Multiple certification names can be provided to combine them into a single report.
Each certification is shown in its own section with categories and summary.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := bundle.ValidateExportPaths(resultsBundle,
				bundle.ExportPath{Flag: "--results-file", Path: resultsFile},
				bundle.ExportPath{Flag: "--junit-file", Path: junitFile}); err != nil {
				return err
			}
			return runReport(args, configFlags, reportTargets{
				resultsFile:   resultsFile,
				junitFile:     junitFile,
				resultsBundle: resultsBundle,
			})
		},
	}

	cmd.Flags().StringVar(&resultsFile, "results-file", "",
		"Write certification report as JSON to this file path")
	cmd.Flags().StringVar(&resultsBundle, "results-bundle", "",
		"Write a verifiable result bundle to this directory, including per-component "+
			"result rows as NDJSON")
	cmd.Flags().StringVar(&junitFile, "junit-file", "",
		"Write certification report as JUnit XML to this file path")
	configFlags.AddFlags(cmd.Flags())

	return cmd
}

// runReport fetches certifications and writes their requested report artifacts.
func runReport(names []string, configFlags *kubeconfig.ConfigFlags, targets reportTargets) error {
	resultsFile, junitFile := targets.resultsFile, targets.junitFile
	if err := validateReportPaths(resultsFile, junitFile); err != nil {
		return err
	}
	ctx := context.Background()
	namespace := *configFlags.Namespace

	c, err := render.NewK8sClient(configFlags)
	if err != nil {
		return fmt.Errorf("build kubernetes client: %w", err)
	}

	var reports []*report.CertReport
	var comps []bundleComponents
	var errs []string
	for _, name := range names {
		cert := &nvcrev1alpha1.Certification{}
		if err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, cert); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("certification %q not found in namespace %q", name, namespace)
			}
			return fmt.Errorf("get certification %q: %w", name, err)
		}
		reports = append(reports, report.Build(ctx, c, cert))
		if targets.resultsBundle != "" {
			resolved, err := resolveBundleComponents(ctx, c, cert)
			if err != nil {
				return err
			}
			comps = append(comps, resolved...)
		}

		succeeded := apimeta.IsStatusConditionTrue(cert.Status.Conditions, nvcrev1alpha1.CertificationSucceeded)
		failed := apimeta.IsStatusConditionTrue(cert.Status.Conditions, nvcrev1alpha1.CertificationFailed)
		if !succeeded && !failed {
			errs = append(errs, fmt.Sprintf("certification %q is still running", name))
		} else if failed {
			errs = append(errs, fmt.Sprintf("certification %q failed", name))
		}
	}

	report.PrintMulti(os.Stdout, reports)

	if resultsFile != "" {
		if err := report.WriteJSON(resultsFile, reports); err != nil {
			return fmt.Errorf("write results file: %w", err)
		}
		_, _ = fmt.Fprintf(os.Stderr, "Results written to %s\n", resultsFile)
	}
	if targets.resultsBundle != "" {
		if err := writeBundleDir(targets.resultsBundle, reports, comps, os.Stderr); err != nil {
			return err
		}
	}
	if junitFile != "" {
		if err := validateReportPaths(resultsFile, junitFile); err != nil {
			return err
		}
		if err := report.WriteJUnit(junitFile, reports); err != nil {
			return fmt.Errorf("write JUnit file: %w", err)
		}
		_, _ = fmt.Fprintf(os.Stderr, "JUnit results written to %s\n", junitFile)
	}

	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// parseNetworkAttachmentFlags turns the run command's attachment flags into a
// networkAttachments list. --network-attachments takes network=resource
// entries. --multus-networks and --extended-resources are the issue #400
// spelling: two lists zipped by position, which must be the same length. The
// two forms are mutually exclusive. The result is checked against the same
// rules as the CRD, so a bad flag fails before anything is created.
func parseNetworkAttachmentFlags(attachments, networks, resources []string) ([]nvcrev1alpha1.NetworkAttachment, error) {
	if len(attachments) > 0 && (len(networks) > 0 || len(resources) > 0) {
		return nil, fmt.Errorf("--network-attachments cannot be combined with --multus-networks/--extended-resources")
	}
	var atts []nvcrev1alpha1.NetworkAttachment
	switch {
	case len(attachments) > 0:
		for _, entry := range attachments {
			a, err := parseNetworkAttachment(entry)
			if err != nil {
				return nil, err
			}
			atts = append(atts, a)
		}
	case len(networks) > 0 || len(resources) > 0:
		if len(networks) != len(resources) {
			return nil, fmt.Errorf("--multus-networks has %d entries but --extended-resources has %d;"+
				" they are paired by position and must be the same length", len(networks), len(resources))
		}
		for i := range networks {
			atts = append(atts, nvcrev1alpha1.NetworkAttachment{
				Network:      strings.TrimSpace(networks[i]),
				ResourceName: strings.TrimSpace(resources[i]),
			})
		}
	default:
		return nil, nil
	}
	if err := platform.ValidateNetworkAttachments(atts); err != nil {
		return nil, err
	}
	return atts, nil
}

// parseNetworkAttachment parses one network=resource entry. Each entry is one
// interface and requests one device; repeat an entry for a second interface
// on the same rail.
func parseNetworkAttachment(entry string) (nvcrev1alpha1.NetworkAttachment, error) {
	network, resource, ok := strings.Cut(strings.TrimSpace(entry), "=")
	if !ok || network == "" || resource == "" {
		return nvcrev1alpha1.NetworkAttachment{}, fmt.Errorf(
			"--network-attachments entry %q must be network=resource", entry)
	}
	if strings.Contains(resource, ":") {
		return nvcrev1alpha1.NetworkAttachment{}, fmt.Errorf(
			"--network-attachments entry %q: an entry takes no count; repeat it for a second interface"+
				" on the same network", entry)
	}
	return nvcrev1alpha1.NetworkAttachment{Network: network, ResourceName: resource}, nil
}
