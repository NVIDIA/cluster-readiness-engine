// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package integration_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	trainerv1alpha1 "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	"github.com/stretchr/testify/require"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/NVIDIA/cluster-readiness-engine/pkg/testutil"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	_ "github.com/NVIDIA/cluster-readiness-engine/pkg/catalog"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/controller"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/podlogs"
)

const metricLabelNamespace = "namespace"

const nvcreCRDDirectory = "../../helm/cluster-readiness-engine/charts/crds/crds"

const eventCaseTimeout = 3 * time.Minute

const kindJob = "Job"

func init() {
	_ = nvcrev1alpha1.AddToScheme(scheme.Scheme)
	_ = trainerv1alpha1.AddToScheme(scheme.Scheme)
}

func TestIntegration(t *testing.T) {
	logf.SetLogger(zap.New(zap.WriteTo(testWriter{t}), zap.UseDevMode(true)))

	suite := &testutil.IntegrationTestSuite{}
	suite.Environment.CRDDirectoryPaths = []string{
		nvcreCRDDirectory,
		"../../hack/crds",
	}
	suite.Environment.ErrorIfCRDPathMissing = true
	// Enable the resource.k8s.io API group so ResourceClaimTemplate is available.
	suite.Environment.ControlPlane.GetAPIServer().Configure().Append("runtime-config", "resource.k8s.io/v1=true")
	suite.SetupTestSuite(t)
	defer suite.TearDownTestSuite(t)

	parser := &testutil.TestCaseParser{
		Subdir:         "reconcile",
		ExpectedSuffix: ".json",
	}

	parser.TestDir(t, func(tc *testutil.TestCase) error {
		tt := tc.T.(*testing.T)
		// The cache refuses a Pod read it cannot answer completely (ADR-102).
		// Several callers treat a read error as "not found yet", so a refusal
		// fails the case here rather than relying on its golden to show it.
		refusedBefore := controller.UnscopedCacheReads()

		// Install any per-test-case CRDs from input_crd_*.yaml files.
		installTestCRDs(tt, suite.Config, tc)

		cfg := parseWaitConfig(tc)

		// Generate GPU nodes programmatically if configured.
		if cfg.GenerateNodes != nil {
			generateTestNodes(tt, suite.Client, cfg.GenerateNodes)
		}

		// Create objects manually (SetupTest has a bug with status updates).
		objs := createTestObjects(tt, suite.Client, tc)

		fakeFetcher := buildFakeLogFetcher(tc)
		deadline := eventCaseDeadline(cfg)
		checkpoint := newCheckpointObservation(tt, suite.Client, cfg)
		var nodePollRecorder *phaseCountingRecorder
		var nodePollUID types.UID
		if cfg.VerifyNodePollEvents {
			nodePollRecorder = &phaseCountingRecorder{inProgress: make(map[types.UID]int)}
		}
		var nadFailures *nadListFailingReader
		if cfg.FailFirstNADLists > 0 {
			nadFailures = &nadListFailingReader{remaining: cfg.FailFirstNADLists}
		}
		mgr, cancel, stopped := startManager(tt, suite.Config, fakeFetcher, deadline,
			cfg.RejectWorkflowCreates, checkpoint, nodePollRecorder, nadFailures, cfg)

		// Ensure cleanup always runs, even on test failure/timeout.
		// Without this, a timed-out test leaks objects (e.g., cluster-scoped
		// LogProfiles) into subsequent subtests, causing cascade failures.
		//
		// The refused-read check runs here, after the manager has stopped,
		// so reads made while the case winds down, such as the drain
		// barrier's, are charged to this case rather than lost or charged
		// to the next one (ADR-102).
		defer func() {
			cancel()
			select {
			case <-stopped:
			case <-time.After(30 * time.Second):
				tt.Errorf("manager did not stop within 30s")
			}
			deleteTestObjects(tt, suite.Client, objs)
			if got := controller.UnscopedCacheReads(); got != refusedBefore {
				tt.Errorf("the cache refused %d read(s) during this case; its log names the caller (ADR-102)",
					got-refusedBefore)
			}
		}()

		for _, step := range cfg.Steps {
			stepConfig := cfg
			stepConfig.WaitFor = step.WaitFor
			waitForCondition(tt, mgr.GetClient(), stepConfig, deadline)
			if nodePollRecorder != nil {
				nodePollUID = waitForNodePollMessages(tt, suite.Client, cfg, deadline)
			}
			if checkpoint != nil {
				checkpoint.waitForInitialEvent(tt, deadline)
			}
			for _, patch := range step.Patches {
				ctx, cancelPatch := contextForDeadline(deadline)
				obj := getObject(ctx, tt, suite.Client, patch.Target)
				require.NotNil(tt, obj)
				p := client.RawPatch(types.MergePatchType, patch.Patch)
				if patch.Status {
					require.NoError(tt, suite.Client.Status().Patch(ctx, obj, p))
				} else {
					require.NoError(tt, suite.Client.Patch(ctx, obj, p))
				}
				cancelPatch()
			}
			for _, del := range step.Deletes {
				ctx, cancelDelete := contextForDeadline(deadline)
				obj := getObject(ctx, tt, suite.Client, del)
				require.NotNil(tt, obj, "step delete: %s/%s not found", del.Kind, del.Name)
				require.NoError(tt, suite.Client.Delete(ctx, obj),
					"step delete: failed to delete %s/%s", del.Kind, del.Name)
				cancelDelete()
			}
		}
		waitForCondition(tt, mgr.GetClient(), cfg, deadline)

		// Verify a Complete GoodputMeasurement stays frozen across a terminal
		// re-entry (ADR-072). Runs before collection so the golden pins it.
		var frozenGoodput map[string]any
		if cfg.VerifyFrozenGoodput != nil {
			frozenGoodput = verifyFrozenGoodput(tt, suite.Client, mgr.GetClient(), cfg, deadline)
		}

		// Verify post-launch spec edits are rejected by the CRD transition
		// rule (issue #215). Runs before collection so the golden pins both
		// the rejections and the unchanged spec.
		var specImmutability map[string]any
		if len(cfg.VerifySpecImmutable) > 0 {
			specImmutability = verifySpecImmutable(tt, suite.Client, cfg.VerifySpecImmutable, deadline)
		}

		// Delete resources after the initial wait (e.g., to test deletion cascade).
		if len(cfg.DeleteAfterWait) > 0 {
			deleteAfterWait(tt, mgr.GetClient(), cfg.DeleteAfterWait, deadline)
		}
		// Wait for specified resources to be fully deleted.
		if len(cfg.WaitForDeletion) > 0 {
			waitForDeletion(tt, mgr.GetClient(), cfg, deadline)
		}

		waitForEvents(tt, suite.Client, cfg, deadline)
		if checkpoint != nil {
			checkpoint.verifyReplacementReconcile(tt, suite.Client, mgr.GetClient(), cfg, deadline)
		}
		if checkpoint != nil || nodePollRecorder != nil {
			cancel()
			select {
			case <-stopped:
			case <-time.After(boundedWaitTimeout(tt, 10*time.Second, deadline)):
				tt.Fatal("manager did not stop before Event assertion")
			}
		}
		if nodePollRecorder != nil {
			require.NotEmpty(tt, nodePollUID, "node-poll assertion requires a staged wait before releasing nodes")
			require.Equal(tt, 1, nodePollRecorder.count(nodePollUID),
				"poll messages or later reasons emitted another InProgress Event")
		}
		if checkpoint != nil {
			require.Equal(tt, 1, checkpoint.recorder.count(checkpoint.jobUID), "restart emitted another InProgress Event")
		}
		if nadFailures != nil {
			require.Zero(tt, nadFailures.left(),
				"the injected NetworkAttachmentDefinition list failures were never served, so the case did not retry")
		}
		tc.Actual = collectAndSerialize(tt, mgr.GetClient(), suite.Client, cfg, deadline, frozenGoodput, specImmutability)
		return nil
	})
}

// testWriter adapts *testing.T to io.Writer for zap logger.
type testWriter struct {
	t *testing.T
}

func (tw testWriter) Write(p []byte) (n int, err error) {
	tw.t.Log(string(p))
	return len(p), nil
}

// installTestCRDs detects input_crd_*.yaml files in the test case, writes them
// to a temp directory, and installs them into the envtest API server.
func installTestCRDs(t *testing.T, cfg *rest.Config, tc *testutil.TestCase) {
	t.Helper()

	var crdFiles []string
	for name, content := range tc.Inputs {
		if strings.HasPrefix(name, "input_crd_") && strings.HasSuffix(name, ".yaml") {
			tmpDir := filepath.Join(os.TempDir(), "cre-integration-crds", tc.Name)
			require.NoError(t, os.MkdirAll(tmpDir, 0o755))
			path := filepath.Join(tmpDir, name)
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			crdFiles = append(crdFiles, tmpDir)
			t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
		}
	}
	if len(crdFiles) == 0 {
		return
	}

	// Deduplicate directory paths.
	seen := make(map[string]bool)
	var dirs []string
	for _, d := range crdFiles {
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}

	_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
		Paths: dirs,
	})
	require.NoError(t, err)

	// Brief pause for API server to register new resources.
	time.Sleep(500 * time.Millisecond)
}

// generateTestNodes creates N GPU nodes with the specified labels.
// Node names are prefixed with "gen-" and a hash of the test name to avoid
// collisions with nodes defined in other test cases' input_client_objects.yaml.
func generateTestNodes(t *testing.T, c client.Client, spec *generateNodesSpec) {
	t.Helper()
	ctx := context.Background()
	// Use a short hash of the test name as prefix for uniqueness.
	h := fmt.Sprintf("%x", sha256.Sum256([]byte(t.Name())))[:6]
	for i := range spec.Count {
		labels := map[string]string{
			"nvidia.com/gpu.present": "true",
		}
		name := fmt.Sprintf("gen-%s-node-%02d", h, i+1)
		labels["kubernetes.io/hostname"] = name
		maps.Copy(labels, spec.Labels)
		node := &corev1.Node{
			Name:   name,
			Labels: labels,
			Spec: corev1.NodeSpec{
				ProviderID: spec.ProviderID,
			},
		}
		require.NoError(t, c.Create(ctx, node), "failed to create generated node %s", name)
		t.Cleanup(func() {
			_ = c.Delete(ctx, node)
		})
	}
}

// networkAttachmentDefinitions returns the NetworkAttachmentDefinitions among
// the documents the scheme could not decode, as unstructured objects, so a
// case can give OCI RDMA network detection a NAD to find (ADR-103). Every
// other undecodable document (config structs, per-case CRDs) stays ignored.
func networkAttachmentDefinitions(t *testing.T, raws []runtime.RawExtension) []client.Object {
	t.Helper()
	var nads []client.Object
	for _, raw := range raws {
		u := &unstructured.Unstructured{}
		if err := sigyaml.Unmarshal(raw.Raw, &u.Object); err != nil {
			continue
		}
		if u.GroupVersionKind() != (schema.GroupVersionKind{
			Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition",
		}) {
			continue
		}
		nads = append(nads, u)
	}
	return nads
}

// createTestObjects parses and creates objects from test case input files,
// properly handling status subresource updates.
func createTestObjects(t *testing.T, c client.Client, tc *testutil.TestCase) []client.Object {
	t.Helper()
	ctx := context.Background()

	objs, raws, err := tc.GetObjects(scheme.Scheme)
	require.NoError(t, err)
	objs = append(objs, networkAttachmentDefinitions(t, raws)...)

	created := make([]client.Object, 0, len(objs))
	for _, obj := range objs {
		// Save a deep copy with the original status before creating.
		statusCopy := obj.DeepCopyObject().(client.Object)

		// Create the object (this clears the status field).
		kind := obj.GetObjectKind().GroupVersionKind().Kind
		require.NoError(t, c.Create(ctx, obj),
			"failed to create %s/%s", kind, obj.GetName())
		created = append(created, obj)

		// Re-fetch the created object to get the resourceVersion, then update status.
		// This is necessary because the apiserver clears status on create.
		freshObj := obj.DeepCopyObject().(client.Object)
		err := c.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, freshObj)
		require.NoError(t, err)

		// Copy status from the original into the fresh object that has resourceVersion.
		if copyStatus(freshObj, statusCopy) {
			err := c.Status().Update(ctx, freshObj)
			if err != nil && !strings.Contains(err.Error(), "not found") &&
				!strings.Contains(err.Error(), "the server could not find the requested resource") {
				// Ignore errors for resources without status subresource.
				t.Logf("Warning: status update failed for %s/%s: %v",
					freshObj.GetObjectKind().GroupVersionKind().Kind, freshObj.GetName(), err)
			}
		}
	}
	return created
}

// copyStatus copies status from src to dst. Returns true if status was non-empty.
func copyStatus(dst, src client.Object) bool { //nolint:gocyclo
	switch d := dst.(type) {
	case *nvcrev1alpha1.Job:
		s := src.(*nvcrev1alpha1.Job)
		hasStatus := len(s.Status.Conditions) > 0 || s.Status.WorkloadRef != nil ||
			len(s.Status.FailedNodes) > 0 || s.Status.RestartCount > 0
		if hasStatus {
			d.Status = s.Status
			return true
		}
	case *nvcrev1alpha1.Workflow:
		s := src.(*nvcrev1alpha1.Workflow)
		if len(s.Status.Conditions) > 0 || s.Status.Orchestration != nil ||
			s.Status.SucceededNodesRef != nil || s.Status.FailedNodesRef != nil ||
			len(s.Status.DependencyRefs) > 0 {
			d.Status = s.Status
			return true
		}
	case *nvcrev1alpha1.Certification:
		s := src.(*nvcrev1alpha1.Certification)
		if len(s.Status.Conditions) > 0 || len(s.Status.CategoryStatuses) > 0 {
			d.Status = s.Status
			return true
		}
	case *nvcrev1alpha1.WorkloadRun:
		s := src.(*nvcrev1alpha1.WorkloadRun)
		if len(s.Status.Conditions) > 0 || s.Status.WorkflowRef != nil {
			d.Status = s.Status
			return true
		}
	case *nvcrev1alpha1.GoodputMeasurement:
		s := src.(*nvcrev1alpha1.GoodputMeasurement)
		if len(s.Status.Conditions) > 0 || s.Status.Result != "" ||
			s.Status.CurrentStep > 0 || s.Status.PendingInterruption != nil ||
			s.Status.StartTime != nil || s.Status.InterruptionCount > 0 ||
			s.Status.LastCheckpointStep > 0 || s.Status.HighestStep > 0 ||
			s.Status.LastStepTimestamp != nil || s.Status.AvgStepTimeSec != "" ||
			s.Status.ApplicationStartTime != nil {
			d.Status = s.Status
			return true
		}
	case *nvcrev1alpha1.BandwidthMeasurement:
		s := src.(*nvcrev1alpha1.BandwidthMeasurement)
		if len(s.Status.Conditions) > 0 || len(s.Status.Results) > 0 ||
			s.Status.StartTime != nil || s.Status.CompletionTime != nil {
			d.Status = s.Status
			return true
		}
	case *corev1.Pod:
		s := src.(*corev1.Pod)
		if s.Status.Phase != "" {
			d.Status = s.Status
			return true
		}
	case *corev1.Node:
		// Node fixtures carry status.allocatable so tests can model differing
		// GPU capacity (issue #82). The API server allows status on Node
		// create, but re-applying it here keeps fixtures working even where
		// that changes.
		s := src.(*corev1.Node)
		if len(s.Status.Allocatable) > 0 || len(s.Status.Capacity) > 0 {
			d.Status = s.Status
			return true
		}
	case *trainerv1alpha1.TrainJob:
		s := src.(*trainerv1alpha1.TrainJob)
		if len(s.Status.Conditions) > 0 {
			d.Status = s.Status
			return true
		}
	case *batchv1.Job:
		s := src.(*batchv1.Job)
		if len(s.Status.Conditions) > 0 || s.Status.Active > 0 ||
			s.Status.Succeeded > 0 || s.Status.Failed > 0 {
			d.Status = s.Status
			return true
		}
	}
	return false
}

// deleteTestObjects cleans up created objects.
func deleteTestObjects(t *testing.T, c client.Client, objs []client.Object) {
	t.Helper()
	ctx := context.Background()
	// Delete in reverse order.
	for _, v := range slices.Backward(objs) {
		obj := v
		// Re-fetch to get latest resourceVersion.
		fresh := obj.DeepCopyObject().(client.Object)
		key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
		if err := c.Get(ctx, key, fresh); err != nil {
			continue // Already deleted.
		}
		// Remove finalizers to avoid blocking deletion.
		if len(fresh.GetFinalizers()) > 0 {
			fresh.SetFinalizers(nil)
			if err := c.Update(ctx, fresh); err != nil {
				t.Logf("Warning: failed to remove finalizers from %s/%s: %v",
					fresh.GetObjectKind().GroupVersionKind().Kind, fresh.GetName(), err)
			}
		}
		_ = c.Delete(ctx, fresh)
	}
}

// startManager creates and starts a controller manager in-process.
func startManager(
	t *testing.T, cfg *rest.Config, fetcher podlogs.PodLogFetcher, deadline time.Time, rejectWorkflowCreates bool,
	checkpoint *checkpointObservation,
	nodePollRecorder *phaseCountingRecorder,
	nadFailures *nadListFailingReader,
	caseCfg waitConfig,
) (ctrl.Manager, context.CancelFunc, <-chan struct{}) {
	t.Helper()

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
		// Strictly shorter than the harness's own wait for the manager to
		// stop, which is the point.
		//
		// controller-runtime defaults this to 30s and the wait below is also
		// 30s, so the two raced: under full-suite load a drain that would have
		// finished was reported by the harness as "manager did not stop within
		// 30s" at the same instant the manager was still inside its own grace
		// period. The case that hit it reconciles a GoodputMeasurement on a 1s
		// sampleInterval, so its queue is never empty at teardown.
		//
		// Short, not long. A test manager has nothing to drain that matters,
		// and a generous grace would hide a reconcile that genuinely ignores
		// context cancellation, which is a real bug worth failing on. At 10s
		// against a 30s wait, a hung runnable now surfaces as the manager's own
		// timeout error, which names the runnable, instead of the harness's
		// generic one, which names nothing.
		GracefulShutdownTimeout: ptr.To(10 * time.Second),
		Metrics: metricsserver.Options{
			BindAddress: "0", // Disable metrics server — tests read from the global registry directly.
		},
		// Use production's cache configuration so the harness exercises the same
		// informer scoping (only GPU-labelled Nodes and job-labelled Pods are
		// cached), production's client configuration, which reads ConfigMaps
		// and PVCs live (ADR-092), and production's cache, which refuses a Pod
		// read the job-scoped cache cannot answer (ADR-102).
		Cache:    controller.CacheOptions(),
		Client:   controller.ClientOptions(),
		NewCache: controller.NewCache,
		Controller: crconfig.Controller{
			SkipNameValidation:      func() *bool { v := true; return &v }(),
			MaxConcurrentReconciles: 5, // Prevent stale objects from blocking the reconcile queue.
		},
	})
	require.NoError(t, err)

	// Register field indexes through the same entry point production uses, so the
	// harness cannot drift from cmd/manager.
	require.NoError(t, controller.RegisterFieldIndexes(context.Background(), mgr.GetFieldIndexer()))
	controller.SetupStatusMetrics(mgr)

	// Register all controllers with short requeue intervals for test speed.
	jobRecorder := mgr.GetEventRecorder("job-controller")
	if checkpoint != nil {
		checkpoint.recorder.EventRecorder = jobRecorder
		jobRecorder = checkpoint.recorder
	}
	jobClient := mgr.GetClient()
	if caseCfg.RejectWorkloadCreates {
		jobClient = &workloadCreateRejectingClient{Client: jobClient}
	}
	if marker := caseCfg.RejectWorkloadCreatesWhile; marker != nil {
		jobClient = &workloadAdmissionRejectingClient{Client: jobClient, reader: mgr.GetAPIReader(), marker: *marker}
	}
	// One reviewer for both reconcilers, as in the manager: the Job
	// controller's check on a Forbidden workload create sees the same
	// namespace labels and cached answers as the Workflow's access check.
	accessReviewer := &labelAccessReviewer{
		reader:  mgr.GetAPIReader(),
		real:    controller.NewAccessReviewer(mgr.GetClient()),
		revoked: map[string]bool{},
	}
	err = (&controller.JobReconciler{
		Client:                   jobClient,
		APIReader:                mgr.GetAPIReader(),
		Scheme:                   mgr.GetScheme(),
		Recorder:                 jobRecorder,
		WorkloadRequeueInterval:  1 * time.Second,
		MeasurementTimeout:       3 * time.Second,
		WorkloadCreationDeadline: time.Duration(caseCfg.WorkloadCreationDeadlineSeconds) * time.Second,
		AccessReviewer:           accessReviewer,
		// Component-result rows are read from pod logs, so the Job tier needs
		// the same injected fetcher the two measurement controllers get.
		LogFetcher: fetcher,
	}).SetupWithManager(mgr)
	require.NoError(t, err)

	workflowClient := mgr.GetClient()
	if caseCfg.RejectDependencyCreates {
		workflowClient = &dependencyCreateRejectingClient{Client: workflowClient}
	}
	if caseCfg.RejectNodeResultWrites {
		workflowClient = &nodeResultWriteRejectingClient{Client: workflowClient, reader: mgr.GetAPIReader()}
	}
	err = (&controller.WorkflowReconciler{
		Client:                 workflowClient,
		Scheme:                 mgr.GetScheme(),
		Recorder:               mgr.GetEventRecorder("workflow-controller"),
		JobRequeueInterval:     1 * time.Second,
		AccessReviewer:         accessReviewer,
		NamespaceAccessTimeout: time.Duration(caseCfg.NamespaceAccessTimeoutSeconds) * time.Second,
	}).SetupWithManager(mgr)
	require.NoError(t, err)

	certificationClient := mgr.GetClient()
	certificationRecorder := mgr.GetEventRecorder("certification-controller")
	if nodePollRecorder != nil {
		nodePollRecorder.EventRecorder = certificationRecorder
		certificationRecorder = nodePollRecorder
	}
	if rejectWorkflowCreates {
		certificationClient = &workflowCreateRejectingClient{Client: certificationClient}
	}
	var certificationAPIReader client.Reader
	if nadFailures != nil {
		nadFailures.Reader = mgr.GetAPIReader()
		certificationAPIReader = nadFailures
	}
	err = (&controller.CertificationReconciler{
		Client:                  certificationClient,
		APIReader:               certificationAPIReader,
		Scheme:                  mgr.GetScheme(),
		Recorder:                certificationRecorder,
		WorkflowRequeueInterval: 1 * time.Second,
	}).SetupWithManager(mgr)
	require.NoError(t, err)

	err = (&controller.GoodputMeasurementReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		Recorder:   mgr.GetEventRecorder("goodputmeasurement-controller"),
		LogFetcher: fetcher,
	}).SetupWithManager(mgr)
	require.NoError(t, err)

	err = (&controller.BandwidthMeasurementReconciler{
		Client:     mgr.GetClient(),
		APIReader:  mgr.GetAPIReader(),
		Scheme:     mgr.GetScheme(),
		Recorder:   mgr.GetEventRecorder("bandwidthmeasurement-controller"),
		LogFetcher: fetcher,
	}).SetupWithManager(mgr)
	require.NoError(t, err)

	err = (&controller.WorkloadRunReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorder("workloadrun-controller"),
	}).SetupWithManager(mgr)
	require.NoError(t, err)

	var ctx context.Context
	var cancel context.CancelFunc
	if !deadline.IsZero() {
		ctx, cancel = context.WithDeadline(context.Background(), deadline)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := mgr.Start(ctx); err != nil {
			t.Logf("Manager stopped: %v", err)
		}
	}()

	// Wait for informer caches to sync before returning.
	// Without this, the controller may reconcile before pods/nodes
	// are visible in the cache, causing flaky test results.
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		cancel()
		t.Fatal("timed out waiting for informer cache sync")
	}

	return mgr, cancel, stopped
}

// fakeLogFetcher returns pre-loaded log lines keyed by pod name.
type fakeLogFetcher struct {
	logs map[string][]string
}

func (f *fakeLogFetcher) FetchLogs(_ context.Context, _, podName string, opts podlogs.LogOptions) ([]string, error) {
	lines, ok := f.logs[podName]
	if !ok {
		return nil, fmt.Errorf("no fake logs for pod %s", podName)
	}
	if opts.SinceTime == nil {
		return lines, nil
	}
	// Mirror the real fetcher: SinceTime is passed server-side and the kubelet
	// returns only records at or after it (pkg/podlogs/fetcher.go). Filter the
	// canned lines by their leading RFC3339 timestamp; lines without a parseable
	// timestamp are kept so fixtures without timestamps behave as before.
	since := opts.SinceTime.Time
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		fields := strings.SplitN(line, " ", 2)
		if ts, err := time.Parse(time.RFC3339Nano, fields[0]); err == nil && ts.Before(since) {
			continue
		}
		filtered = append(filtered, line)
	}
	return filtered, nil
}

func buildFakeLogFetcher(tc *testutil.TestCase) podlogs.PodLogFetcher {
	logs := make(map[string][]string)
	for name, content := range tc.Inputs {
		if strings.HasPrefix(name, "input_logs_") && strings.HasSuffix(name, ".txt") {
			podName := strings.TrimSuffix(strings.TrimPrefix(name, "input_logs_"), ".txt")
			logs[podName] = strings.Split(content, "\n")
		}
	}
	return &fakeLogFetcher{logs: logs}
}

// waitConfig specifies what condition to wait for and what objects to collect.
type conditionWait struct {
	RestartCount    *int32 `json:"restartCount,omitempty"`
	FailedNodeCount int    `json:"failedNodeCount,omitempty"`
	// GroupNodesRecorded additionally requires every group in a Workflow's
	// orchestration status to carry a non-empty node list. Under Unpinned
	// placement the list starts empty and is backfilled from where the pods
	// actually landed, on a later reconcile than the one that set the
	// condition; a step that must observe the recorded placement before it
	// changes the cluster waits on this rather than on the condition alone.
	GroupNodesRecorded bool `json:"groupNodesRecorded,omitempty"`
	// ComponentResultsSealed additionally requires a Job's per-component
	// result seal to have reached a terminal phase, or a Workflow's totals to
	// be published. Both are written on a later reconcile than the one that
	// set the condition — the Job tier produces rows in its own pass after the
	// verdict, and the Workflow sums them when it observes that seal — so a
	// wait on the condition alone races them (ADR-090).
	ComponentResultsSealed bool   `json:"componentResultsSealed,omitempty"`
	Kind                   string `json:"kind"`
	Name                   string `json:"name"`
	Namespace              string `json:"namespace"`
	Condition              string `json:"condition"`
	Reason                 string `json:"reason,omitempty"` // optional: wait for specific reason
}

type eventTestStep struct {
	WaitFor conditionWait `json:"waitFor"`
	Patches []struct {
		Target collectSpec     `json:"target"`
		Status bool            `json:"status,omitempty"`
		Patch  json.RawMessage `json:"patch"`
	} `json:"patches"`
	// Deletes removes objects once the step's wait is satisfied, after its
	// patches. The manager keeps running, so controllers see the deletion as
	// they would on a cluster: finalizers hold, drain barriers apply.
	Deletes []collectSpec `json:"deletes,omitempty"`
}

type waitConfig struct {
	VerifyNodePollEvents   bool `json:"verifyNodePollEvents,omitempty"`
	VerifyCheckpointEvents bool `json:"verifyCheckpointEvents,omitempty"`
	RejectWorkflowCreates  bool `json:"rejectWorkflowCreates,omitempty"`
	// RejectDependencyCreates makes the Workflow controller's dependency
	// creates fail with Forbidden, as an admission policy or a removed
	// RoleBinding would (ADR-092). Whether the Workflow then waits or fails
	// depends on what the access review says about the namespace.
	RejectDependencyCreates bool `json:"rejectDependencyCreates,omitempty"`
	// RejectNodeResultWrites makes the Workflow controller's node-result
	// ConfigMap writes fail with Forbidden while the namespace is labelled
	// revoked-after-check, as they would once its access is revoked mid-run
	// (a step that removes the label restores access), or node-results-rejected,
	// as an admission policy or ResourceQuota would with access granted.
	RejectNodeResultWrites bool `json:"rejectNodeResultWrites,omitempty"`
	// RejectWorkloadCreates makes the Job controller's TrainJob creates fail
	// with Forbidden, as they would once the binding is removed between the
	// Job's creation and its TrainJob's.
	RejectWorkloadCreates bool `json:"rejectWorkloadCreates,omitempty"`
	// NamespaceAccessTimeoutSeconds sets the Workflow controller's
	// --namespace-access-timeout. Zero uses the default.
	// RejectWorkloadCreatesWhile makes the Job controller's workload creates
	// fail with an admission-style Forbidden while the named ConfigMap
	// exists, so a step can clear the rejection by deleting it (issue #488).
	// The SelfSubjectAccessReview still reaches the real API server, which
	// allows it, so the rejection is classified as admission, not RBAC.
	RejectWorkloadCreatesWhile *collectSpec `json:"rejectWorkloadCreatesWhile,omitempty"`
	// FailFirstNADLists makes the Certification controller's first N
	// NetworkAttachmentDefinition Lists fail with a transient server error,
	// so OCI RDMA network detection has to requeue rather than fail the
	// Certification (ADR-103).
	FailFirstNADLists int `json:"failFirstNADLists,omitempty"`
	// NamespaceAccessTimeoutSeconds sets the Workflow controller's
	// --namespace-access-timeout. Zero uses the default.
	NamespaceAccessTimeoutSeconds int `json:"namespaceAccessTimeoutSeconds,omitempty"`
	// WorkloadCreationDeadlineSeconds sets JobReconciler.WorkloadCreationDeadline;
	// zero keeps the 10m default.
	WorkloadCreationDeadlineSeconds int           `json:"workloadCreationDeadlineSeconds,omitempty"`
	WaitFor                         conditionWait `json:"waitFor"`
	// Steps drive external changes only after observing the preceding state.
	// All waits and writes share the event case's original deadline.
	Steps                   []eventTestStep              `json:"steps,omitempty"`
	Collect                 []collectSpec                `json:"collect"`
	CollectMetrics          *collectMetricsSpec          `json:"collectMetrics,omitempty"`
	CollectBandwidthMetrics *collectBandwidthMetricsSpec `json:"collectBandwidthMetrics,omitempty"`
	CollectJobMetrics       *collectJobMetricsSpec       `json:"collectJobMetrics,omitempty"`
	CollectTopologyMetrics  *collectTopologyMetricsSpec  `json:"collectTopologyMetrics,omitempty"`
	Events                  []eventCollectionSpec        `json:"events,omitempty"`
	// GenerateNodes creates N GPU nodes programmatically before test objects.
	// Avoids repeating Node YAML in fixtures for multi-node tests.
	GenerateNodes *generateNodesSpec `json:"generateNodes,omitempty"`
	// VerifySpecImmutable attempts a spec edit on each listed object after the
	// initial wait and requires the API server to reject it via the CRD's
	// spec-level transition rule (issue #215: specs are immutable after
	// creation because the controllers never apply post-launch edits).
	// Each rejection is recorded in the golden output.
	VerifySpecImmutable []verifySpecImmutableSpec `json:"verifySpecImmutable,omitempty"`
	// VerifyFrozenGoodput drives the ADR-072 determinism check: after the
	// initial wait it snapshots the named GoodputMeasurement's status, touches
	// the referenced Job, strips the Complete condition to force the
	// controller back through the full terminal path (the stale-cache /
	// restart re-entry from issue #177), waits for Complete to be restored,
	// and asserts the regenerated status is byte-identical (modulo condition
	// transition timestamps, which re-adding a condition necessarily moves).
	VerifyFrozenGoodput *verifyFrozenGoodputSpec `json:"verifyFrozenGoodput,omitempty"`
	// DeleteAfterWait lists resources to delete after the initial wait completes.
	// The manager remains running so controllers can process the deletion cascade.
	DeleteAfterWait []collectSpec `json:"deleteAfterWait,omitempty"`
	// WaitForDeletion lists resources that must be fully deleted before collection.
	WaitForDeletion []collectSpec `json:"waitForDeletion,omitempty"`
	// ExpectAbsent lists resources that must not exist when collection runs.
	//
	// A fixture asserting a terminal failure needs this: collecting only the
	// failed parent would pass just as well if reconciliation had created a
	// child before giving up. Each entry is recorded in the golden so the
	// absence is a visible expectation rather than a silent one.
	ExpectAbsent   []collectSpec `json:"expectAbsent,omitempty"`
	TimeoutSeconds int           `json:"timeoutSeconds"`
}

// Inject only the Create failure; status writes and Event recording still use
// the real API server, so the golden can compare persisted conditions and rows.
type workflowCreateRejectingClient struct{ client.Client }

func (c *workflowCreateRejectingClient) Create(
	ctx context.Context, obj client.Object, opts ...client.CreateOption,
) error {
	if _, ok := obj.(*nvcrev1alpha1.Workflow); ok {
		return apierrors.NewForbidden(schema.GroupResource{Group: nvcrev1alpha1.GroupVersion.Group, Resource: "workflows"},
			obj.GetName(), fmt.Errorf("injected Workflow Create rejection"))
	}
	return c.Client.Create(ctx, obj, opts...)
}

// Inject only the dependency Create failure, with the status code an admission
// rejection or a missing RoleBinding produces. Dependencies are created as
// unstructured objects; node-result ConfigMaps are typed and unaffected.
type dependencyCreateRejectingClient struct{ client.Client }

func (c *dependencyCreateRejectingClient) Create(
	ctx context.Context, obj client.Object, opts ...client.CreateOption,
) error {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		gvk := u.GroupVersionKind()
		return apierrors.NewForbidden(
			schema.GroupResource{Group: gvk.Group, Resource: strings.ToLower(gvk.Kind) + "s"},
			obj.GetName(), fmt.Errorf("injected dependency Create rejection"))
	}
	return c.Client.Create(ctx, obj, opts...)
}

// Inject only the node-result ConfigMap writes' failure, while the namespace
// is labelled revoked-after-check. Dependencies are unstructured, so a typed
// ConfigMap here is always a node-result record.
type nodeResultWriteRejectingClient struct {
	client.Client
	reader client.Reader
}

func (c *nodeResultWriteRejectingClient) revoked(ctx context.Context, obj client.Object) bool {
	if _, ok := obj.(*corev1.ConfigMap); !ok {
		return false
	}
	ns := &corev1.Namespace{}
	if err := c.reader.Get(ctx, client.ObjectKey{Name: obj.GetNamespace()}, ns); err != nil {
		return false
	}
	switch ns.Labels[accessLabel] {
	case accessRevokedAfterCheck, accessNodeResultsRejected:
		return true
	}
	return false
}

func (c *nodeResultWriteRejectingClient) Create(
	ctx context.Context, obj client.Object, opts ...client.CreateOption,
) error {
	if c.revoked(ctx, obj) {
		return nodeResultsForbidden(obj)
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *nodeResultWriteRejectingClient) Update(
	ctx context.Context, obj client.Object, opts ...client.UpdateOption,
) error {
	if c.revoked(ctx, obj) {
		return nodeResultsForbidden(obj)
	}
	return c.Client.Update(ctx, obj, opts...)
}

func nodeResultsForbidden(obj client.Object) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(),
		fmt.Errorf("injected node-result write rejection"))
}

// Inject only the TrainJob create failure.
type workloadCreateRejectingClient struct{ client.Client }

func (c *workloadCreateRejectingClient) Create(
	ctx context.Context, obj client.Object, opts ...client.CreateOption,
) error {
	if _, ok := obj.(*trainerv1alpha1.TrainJob); ok {
		return apierrors.NewForbidden(schema.GroupResource{Group: trainerv1alpha1.GroupVersion.Group, Resource: "trainjobs"},
			obj.GetName(), fmt.Errorf("injected TrainJob Create rejection"))
	}
	return c.Client.Create(ctx, obj, opts...)
}

// nadListFailingReader fails the first remaining NetworkAttachmentDefinition
// Lists with a transient server error, then reads through.
type nadListFailingReader struct {
	client.Reader
	mu        sync.Mutex
	remaining int
}

func (r *nadListFailingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if u, ok := list.(*unstructured.UnstructuredList); ok &&
		u.GroupVersionKind().Kind == "NetworkAttachmentDefinitionList" {
		r.mu.Lock()
		fail := r.remaining > 0
		if fail {
			r.remaining--
		}
		r.mu.Unlock()
		if fail {
			return apierrors.NewInternalError(errors.New("injected transient NetworkAttachmentDefinition list failure"))
		}
	}
	return r.Reader.List(ctx, list, opts...)
}

// left is how many injected failures were not served. A case that reaches
// its waitFor with failures left never retried a NetworkAttachmentDefinition
// List, so it could not show the requeue it is there for.
func (r *nadListFailingReader) left() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.remaining
}

// workloadAdmissionRejectingClient fails TrainJob creates the way an
// admission webhook or ValidatingAdmissionPolicy denial does, for as long as
// the marker ConfigMap exists. Every other call, including the access review,
// goes to the real API server.
type workloadAdmissionRejectingClient struct {
	client.Client
	reader client.Reader
	marker collectSpec
}

func (c *workloadAdmissionRejectingClient) Create(
	ctx context.Context, obj client.Object, opts ...client.CreateOption,
) error {
	if _, ok := obj.(*trainerv1alpha1.TrainJob); ok {
		err := c.reader.Get(ctx, client.ObjectKey{Namespace: c.marker.Namespace, Name: c.marker.Name}, &corev1.ConfigMap{})
		switch {
		case err == nil:
			return apierrors.NewForbidden(schema.GroupResource{Group: trainerv1alpha1.GroupVersion.Group, Resource: "trainjobs"},
				obj.GetName(), errors.New(`admission webhook "deny.example.com" denied the request: injected rejection`))
		case !apierrors.IsNotFound(err):
			return err
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

// accessLabel sets how the injected AccessReviewer answers for a namespace.
// envtest does not enforce RBAC, so the cases that need a denial label their
// namespace instead (ADR-092).
const accessLabel = "test.nvcre.nvidia.com/access"

// accessRevokedAfterCheck is the accessLabel value for access revoked between
// the check and a write; see labelAccessReviewer.
const accessRevokedAfterCheck = "revoked-after-check"

// accessNodeResultsRejected is the accessLabel value for node-result writes an
// admission policy or ResourceQuota rejects while access stays granted: the
// reviewer answers as for an unlabelled namespace.
const accessNodeResultsRejected = "node-results-rejected"

// labelAccessReviewer answers from the reviewed namespace's accessLabel:
//
//	denied               every check is denied
//	error                the review cannot be created
//	revoked-after-check  allowed until a fresh review, denied from then on:
//	                     a binding removed between the check and a write,
//	                     where the fresh review also replaces the cached answer.
//	                     Removing the label restores access: the next review
//	                     clears the revocation.
//
// Unlabelled namespaces get real SelfSubjectAccessReviews from envtest, which
// allow everything, so every other case still runs the production reviewer.
type labelAccessReviewer struct {
	reader client.Reader
	real   controller.AccessReviewer

	mu      sync.Mutex
	revoked map[string]bool
}

func (r *labelAccessReviewer) Review(
	ctx context.Context, namespace string, checks []controller.AccessCheck, fresh bool,
) ([]controller.AccessCheck, error) {
	ns := &corev1.Namespace{}
	if err := r.reader.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		return nil, err
	}
	if ns.Labels[accessLabel] != accessRevokedAfterCheck {
		r.mu.Lock()
		delete(r.revoked, namespace)
		r.mu.Unlock()
	}
	switch ns.Labels[accessLabel] {
	case "denied":
		return checks, nil
	case "error":
		return nil, errors.New("injected: SelfSubjectAccessReview could not be created")
	case accessRevokedAfterCheck:
		r.mu.Lock()
		defer r.mu.Unlock()
		if fresh {
			r.revoked[namespace] = true
		}
		if r.revoked[namespace] {
			return checks, nil
		}
		return nil, nil
	}
	return r.real.Review(ctx, namespace, checks, fresh)
}

// CachedDenials answers without a review or an API read, as the
// production reviewer does: a namespace revoked by a fresh review stays
// denied, and any other defers to the real reviewer's cache. A namespace
// labelled denied or error never gets this far, because the check before
// discovery waits on it first.
func (r *labelAccessReviewer) CachedDenials(
	namespace string, checks []controller.AccessCheck,
) []controller.AccessCheck {
	r.mu.Lock()
	revoked := r.revoked[namespace]
	r.mu.Unlock()
	if revoked {
		return checks
	}
	if cached, ok := r.real.(controller.CachedAccessReviewer); ok {
		return cached.CachedDenials(namespace, checks)
	}
	return nil
}

type eventCollectionSpec struct {
	InvolvedKind string             `json:"involvedKind"`
	InvolvedName string             `json:"involvedName"`
	Namespace    string             `json:"namespace"`
	Expect       []eventExpectation `json:"expect"`
}

type eventExpectation struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

type eventProjection struct {
	Type           string                   `json:"type"`
	Reason         string                   `json:"reason"`
	Message        string                   `json:"message"`
	InvolvedObject involvedObjectProjection `json:"involvedObject"`
	Count          int32                    `json:"count"`
}

type involvedObjectProjection struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// verifySpecImmutableSpec describes one spec edit that must be rejected.
// SpecPatch is a JSON merge patch document applied under .spec; Field names
// the edited field so multiple edits on one object stay distinct in the golden.
type verifySpecImmutableSpec struct {
	Kind      string          `json:"kind"`
	Name      string          `json:"name"`
	Namespace string          `json:"namespace"`
	Field     string          `json:"field"`
	SpecPatch json.RawMessage `json:"specPatch"`
}

type generateNodesSpec struct {
	Count      int               `json:"count"`
	Labels     map[string]string `json:"labels"`
	ProviderID string            `json:"providerID,omitempty"`
}

type verifyFrozenGoodputSpec struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Mode selects the re-entry style. "strip" (default) removes the Complete
	// condition to force a full terminal re-run and asserts byte-identical
	// regeneration — valid where every terminal field is a pure recompute.
	// "intact" leaves Complete in place and asserts the first-write-wins guard
	// keeps every status byte untouched. That is the honest assertion for the
	// Failed path: handleFailed's lostWorkTime/interruptionCount are
	// accumulators, so a strip-and-rerun legitimately re-adds them and
	// byte-identity cannot hold there.
	Mode string `json:"mode,omitempty"`
}

type collectMetricsSpec struct {
	Namespace      string   `json:"namespace"`
	Measurement    string   `json:"measurement"`
	SanitizeFields []string `json:"sanitizeFields"`
}

type collectBandwidthMetricsSpec struct {
	Namespace   string `json:"namespace"`
	Measurement string `json:"measurement"`
}

type collectJobMetricsSpec struct {
	Namespace string `json:"namespace"`
	Job       string `json:"job"`
	Workflow  string `json:"workflow"`
}

type collectTopologyMetricsSpec struct {
	Namespace   string `json:"namespace"`
	Workflow    string `json:"workflow"`
	TopologyKey string `json:"topologyKey"`
}

type collectSpec struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// StripFinalizers is honored by deleteAfterWait only: it force-removes the
	// object's finalizers after the delete, for kinds whose finalizer-removing
	// controller does not run under envtest (e.g. the pvc-protection controller
	// for PVCs). This makes the object actually disappear, simulating the API
	// server's GC cascade fully removing it mid-test.
	StripFinalizers bool `json:"stripFinalizers,omitempty"`
}

func parseWaitConfig(tc *testutil.TestCase) waitConfig {
	data, ok := tc.Inputs["input_config.yaml"]
	if !ok {
		panic("test case missing input_config.yaml")
	}
	var cfg waitConfig
	if err := sigyaml.Unmarshal([]byte(data), &cfg); err != nil {
		panic(fmt.Sprintf("failed to parse input_config.yaml: %v", err))
	}
	if cfg.TimeoutSeconds == 0 {
		cfg.TimeoutSeconds = 30
	}
	return cfg
}

func eventCaseDeadline(cfg waitConfig) time.Time {
	if len(cfg.Events) == 0 && !cfg.VerifyCheckpointEvents && !cfg.VerifyNodePollEvents {
		return time.Time{}
	}
	return time.Now().Add(eventCaseTimeout)
}

func boundedWaitTimeout(t *testing.T, configured time.Duration, deadline time.Time) time.Duration {
	t.Helper()
	if deadline.IsZero() {
		return configured
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		t.Fatalf("event-enabled test exceeded its cumulative %s deadline", eventCaseTimeout)
	}
	return min(configured, remaining)
}

func ensureBeforeDeadline(t *testing.T, deadline time.Time) {
	t.Helper()
	if !deadline.IsZero() && time.Now().After(deadline) {
		t.Fatalf("event-enabled test exceeded its cumulative %s deadline", eventCaseTimeout)
	}
}

func contextForDeadline(deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(context.Background())
	}
	return context.WithDeadline(context.Background(), deadline)
}

func waitForCondition(t *testing.T, c client.Client, cfg waitConfig, deadline time.Time) {
	t.Helper()
	ctx, cancel := contextForDeadline(deadline)
	defer cancel()
	timeout := boundedWaitTimeout(t, time.Duration(cfg.TimeoutSeconds)*time.Second, deadline)
	interval := 500 * time.Millisecond

	spec := collectSpec{
		Kind:      cfg.WaitFor.Kind,
		Name:      cfg.WaitFor.Name,
		Namespace: cfg.WaitFor.Namespace,
	}
	rejectUnknownKind(t, spec)
	require.False(t, cfg.WaitFor.GroupNodesRecorded && spec.Kind != "Workflow",
		"groupNodesRecorded is only honored on a Workflow wait, got %s/%s", spec.Kind, spec.Name)
	require.Eventually(t, func() bool {
		obj, err := readObject(ctx, c, spec)
		if err != nil {
			return false
		}

		reason := cfg.WaitFor.Reason
		switch o := obj.(type) {
		case *nvcrev1alpha1.Job:
			if cfg.WaitFor.RestartCount != nil && o.Status.RestartCount != *cfg.WaitFor.RestartCount {
				return false
			}
			if cfg.WaitFor.FailedNodeCount > 0 && len(o.Status.FailedNodes) != cfg.WaitFor.FailedNodeCount {
				return false
			}
			if cfg.WaitFor.ComponentResultsSealed && !jobComponentResultsSealed(o) {
				return false
			}
			return hasConditionWithReason(o.Status.Conditions, cfg.WaitFor.Condition, reason)
		case *nvcrev1alpha1.Workflow:
			if cfg.WaitFor.GroupNodesRecorded && !allGroupNodesRecorded(o) {
				return false
			}
			if cfg.WaitFor.ComponentResultsSealed && o.Status.ComponentResults == nil {
				return false
			}
			return hasConditionWithReason(o.Status.Conditions, cfg.WaitFor.Condition, reason)
		case *nvcrev1alpha1.Certification:
			return hasConditionWithReason(o.Status.Conditions, cfg.WaitFor.Condition, reason)
		case *nvcrev1alpha1.WorkloadRun:
			return hasConditionWithReason(o.Status.Conditions, cfg.WaitFor.Condition, reason)
		case *nvcrev1alpha1.GoodputMeasurement:
			return hasConditionWithReason(o.Status.Conditions, cfg.WaitFor.Condition, reason)
		case *nvcrev1alpha1.BandwidthMeasurement:
			return hasConditionWithReason(o.Status.Conditions, cfg.WaitFor.Condition, reason)
		}
		return false
	}, timeout, interval, "timed out waiting for condition %s on %s/%s",
		cfg.WaitFor.Condition, cfg.WaitFor.Kind, cfg.WaitFor.Name)
}

// jobComponentResultsSealed reports whether a Job's component-result seal has
// reached a phase the Job tier will not move off. Writing is excluded on
// purpose: a Job sitting there has produced its rows but not finished writing
// the shards, and a golden captured then records counts whose objects may not
// all exist. See conditionWait.ComponentResultsSealed.
func jobComponentResultsSealed(j *nvcrev1alpha1.Job) bool {
	seal := j.Status.ComponentResults
	if seal == nil {
		return false
	}
	switch seal.Phase {
	case nvcrev1alpha1.ComponentResultsNone,
		nvcrev1alpha1.ComponentResultsComplete,
		nvcrev1alpha1.ComponentResultsPartial:
		return true
	default:
		return false
	}
}

// allGroupNodesRecorded reports whether every orchestration group on the
// Workflow has at least one node recorded. See conditionWait.GroupNodesRecorded.
func allGroupNodesRecorded(w *nvcrev1alpha1.Workflow) bool {
	if w.Status.Orchestration == nil || len(w.Status.Orchestration.Groups) == 0 {
		return false
	}
	for _, g := range w.Status.Orchestration.Groups {
		if len(g.Nodes) == 0 {
			return false
		}
	}
	return true
}

// deleteAfterWait deletes the specified resources while the manager is still running,
// allowing controllers to process the deletion cascade (finalizers, child cleanup, etc.).
func deleteAfterWait(t *testing.T, c client.Client, specs []collectSpec, deadline time.Time) {
	t.Helper()
	ctx, cancel := contextForDeadline(deadline)
	defer cancel()
	for _, spec := range specs {
		obj := getObject(ctx, t, c, spec)
		require.NotNil(t, obj, "deleteAfterWait: %s/%s not found", spec.Kind, spec.Name)
		require.NoError(t, c.Delete(ctx, obj),
			"deleteAfterWait: failed to delete %s/%s", spec.Kind, spec.Name)
		t.Logf("deleteAfterWait: deleted %s/%s", spec.Kind, spec.Name)
		if spec.StripFinalizers {
			require.Eventually(t, func() bool {
				fresh, err := readObject(ctx, c, spec)
				if apierrors.IsNotFound(err) {
					return true
				}
				if err != nil {
					t.Logf("deleteAfterWait: retrying finalizer strip on %s/%s: %v", spec.Kind, spec.Name, err)
					return false
				}
				if len(fresh.GetFinalizers()) > 0 {
					fresh.SetFinalizers(nil)
					if err := c.Update(ctx, fresh); err != nil {
						t.Logf("deleteAfterWait: retrying finalizer strip on %s/%s: %v", spec.Kind, spec.Name, err)
						return false
					}
				}
				return true
			}, boundedWaitTimeout(t, 10*time.Second, deadline), 100*time.Millisecond,
				"deleteAfterWait: failed to strip finalizers from %s/%s", spec.Kind, spec.Name)
		}
	}
}

// waitForDeletion polls until all specified resources are fully removed from the API server.
func waitForDeletion(t *testing.T, c client.Client, cfg waitConfig, deadline time.Time) {
	t.Helper()
	ctx, cancel := contextForDeadline(deadline)
	defer cancel()
	interval := 500 * time.Millisecond

	for _, spec := range cfg.WaitForDeletion {
		rejectUnknownKind(t, spec)
		timeout := boundedWaitTimeout(t, time.Duration(cfg.TimeoutSeconds)*time.Second, deadline)
		require.Eventually(t, func() bool {
			_, err := readObject(ctx, c, spec)
			return ctx.Err() == nil && apierrors.IsNotFound(err)
		}, timeout, interval, "timed out waiting for deletion of %s/%s", spec.Kind, spec.Name)
	}
}

// verifyFrozenGoodput pins the ADR-072 freeze: a Complete GoodputMeasurement's
// status must be a pure function of its persisted status, the Job, and the
// final log parse. It snapshots the status, touches the referenced Job, strips
// the Complete condition so the controller replays the entire terminal path —
// exactly what a stale informer cache or a controller restart before the
// Complete write causes — waits for Complete to be restored, and requires the
// regenerated status (including result, trainingTimeSec, and completionTime)
// to be byte-identical. Only condition transition timestamps are cleared
// before comparing: re-adding the stripped condition necessarily refreshes its
// LastTransitionTime.
// direct must be an uncached API client: the check strips a condition and then
// waits for the controller to restore it, and a cached read could satisfy the
// wait with the stale pre-strip object. cached is the manager's client, polled
// at the end so the subsequent collection sees the restored state.
func verifyFrozenGoodput(
	t *testing.T, direct, cached client.Client, cfg waitConfig, deadline time.Time,
) map[string]any {
	t.Helper()
	ctx, cancel := contextForDeadline(deadline)
	defer cancel()
	key := types.NamespacedName{Name: cfg.VerifyFrozenGoodput.Name, Namespace: cfg.VerifyFrozenGoodput.Namespace}
	gm := &nvcrev1alpha1.GoodputMeasurement{}
	require.NoError(t, direct.Get(ctx, key, gm))
	before := frozenStatusJSON(t, gm)

	// Touch the referenced Job: reconciling a terminal Job must not move the
	// measurement.
	if jobName := gm.Spec.JobRef.Name; jobName != "" {
		job := &nvcrev1alpha1.Job{}
		require.NoError(t, direct.Get(ctx, types.NamespacedName{Name: jobName, Namespace: key.Namespace}, job))
		if job.Annotations == nil {
			job.Annotations = map[string]string{}
		}
		job.Annotations["test.nvcre.nvidia.com/touched"] = "true"
		require.NoError(t, direct.Update(ctx, job))
	}

	// Intact mode: the GM controller has no Job watch, so the Job touch above
	// does not itself trigger a GM reconcile — and any GM reconcile that does
	// run (GM watch events, requeues) returns at the Complete gate. The
	// require.Never below therefore pins the ADR-072 convention directly:
	// nothing writes to a GoodputMeasurement whose Complete condition is True,
	// so nothing in the status — condition timestamps included — may move
	// during the window.
	if cfg.VerifyFrozenGoodput.Mode == "intact" {
		beforeRaw := rawStatusJSON(t, gm)
		require.Never(t, func() bool {
			fresh := &nvcrev1alpha1.GoodputMeasurement{}
			if err := direct.Get(ctx, key, fresh); err != nil {
				return false
			}
			return rawStatusJSON(t, fresh) != beforeRaw
		}, boundedWaitTimeout(t, 4*time.Second, deadline), 250*time.Millisecond,
			"status moved during a replay with Complete intact (first-write-wins violated, ADR-072)")
		return map[string]any{
			"untouchedWithCompleteIntact": true,
			"result":                      gm.Status.Result,
			"trainingTimeSec":             gm.Status.TrainingTimeSec,
			"startTime":                   gm.Status.StartTime,
			"completionTime":              gm.Status.CompletionTime,
		}
	}

	// Strip Complete to force the controller back through the terminal path.
	apimeta.RemoveStatusCondition(&gm.Status.Conditions, nvcrev1alpha1.GoodputMeasurementComplete)
	require.NoError(t, direct.Status().Update(ctx, gm))

	timeout := boundedWaitTimeout(t, time.Duration(cfg.TimeoutSeconds)*time.Second, deadline)
	require.Eventually(t, func() bool {
		fresh := &nvcrev1alpha1.GoodputMeasurement{}
		if err := direct.Get(ctx, key, fresh); err != nil {
			return false
		}
		return hasConditionWithReason(fresh.Status.Conditions, nvcrev1alpha1.GoodputMeasurementComplete, "")
	}, timeout, 250*time.Millisecond, "Complete was not restored after terminal re-entry")

	after := &nvcrev1alpha1.GoodputMeasurement{}
	require.NoError(t, direct.Get(ctx, key, after))
	afterJSON := frozenStatusJSON(t, after)

	require.Equal(t, before, afterJSON,
		"terminal re-entry must regenerate a byte-identical status (ADR-072)")

	// Let the manager's cache catch up so collection sees the restored state.
	timeout = boundedWaitTimeout(t, time.Duration(cfg.TimeoutSeconds)*time.Second, deadline)
	require.Eventually(t, func() bool {
		fresh := &nvcrev1alpha1.GoodputMeasurement{}
		if err := cached.Get(ctx, key, fresh); err != nil {
			return false
		}
		return hasConditionWithReason(fresh.Status.Conditions, nvcrev1alpha1.GoodputMeasurementComplete, "")
	}, timeout, 250*time.Millisecond, "manager cache did not observe the restored Complete condition")

	return map[string]any{
		"byteIdenticalAfterReentry": before == afterJSON,
		"result":                    after.Status.Result,
		"trainingTimeSec":           after.Status.TrainingTimeSec,
		"startTime":                 after.Status.StartTime,
		"completionTime":            after.Status.CompletionTime,
	}
}

// verifySpecImmutable pins the whole-spec transition rule from issue #215:
// once a Certification or WorkloadRun exists, every spec edit must be rejected
// by the API server with the CRD's "spec is immutable after creation" message
// — the controllers never propagate post-launch edits to the child Workflow,
// so accepting one would silently ignore it (single category / WorkloadRun) or
// apply it only to later pending categories (multi-category Certification).
// Each entry applies a JSON merge patch under .spec via a direct (uncached)
// client and requires an Invalid rejection carrying the rule message. The
// returned map is embedded in the golden so every rejection is pinned.
func verifySpecImmutable(
	t *testing.T, c client.Client, specs []verifySpecImmutableSpec, deadline time.Time,
) map[string]any {
	t.Helper()
	ctx, cancel := contextForDeadline(deadline)
	defer cancel()

	results := make(map[string]any, len(specs))
	for _, s := range specs {
		obj := getObject(ctx, t, c, collectSpec{Kind: s.Kind, Name: s.Name, Namespace: s.Namespace})
		require.NotNil(t, obj, "verifySpecImmutable: %s/%s not found", s.Kind, s.Name)

		patch := fmt.Sprintf(`{"spec":%s}`, s.SpecPatch)
		err := c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(patch)))
		require.Error(t, err,
			"verifySpecImmutable: spec.%s edit on %s/%s was accepted; expected rejection",
			s.Field, s.Kind, s.Name)
		require.True(t, apierrors.IsInvalid(err),
			"verifySpecImmutable: expected Invalid rejection for spec.%s on %s/%s, got: %v",
			s.Field, s.Kind, s.Name, err)
		require.Contains(t, err.Error(), "spec is immutable after creation",
			"verifySpecImmutable: wrong rejection message for spec.%s on %s/%s",
			s.Field, s.Kind, s.Name)

		results[fmt.Sprintf("%s/%s/%s/spec.%s", s.Kind, s.Namespace, s.Name, s.Field)] = map[string]any{
			"rejected": true,
			"message":  "spec is immutable after creation",
		}
	}
	return results
}

// rawStatusJSON marshals the full status, timestamps included — used by the
// intact-mode check where nothing at all may change.
func rawStatusJSON(t *testing.T, gm *nvcrev1alpha1.GoodputMeasurement) string {
	t.Helper()
	b, err := json.Marshal(gm.Status)
	require.NoError(t, err)
	return string(b)
}

// frozenStatusJSON marshals a measurement status for byte-level comparison
// across terminal re-entries. Conditions are a set keyed by type: stripping
// and re-adding one necessarily re-appends it and refreshes its transition
// timestamp, so conditions are sorted by type and their timestamps cleared.
// Every other byte must match.
func frozenStatusJSON(t *testing.T, gm *nvcrev1alpha1.GoodputMeasurement) string {
	t.Helper()
	s := gm.Status.DeepCopy()
	clearConditionTimestamps(s.Conditions)
	slices.SortFunc(s.Conditions, func(a, b metav1.Condition) int {
		return strings.Compare(a.Type, b.Type)
	})
	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}

func hasConditionWithReason(conditions []metav1.Condition, condType, reason string) bool {
	for _, c := range conditions {
		if c.Type == condType && c.Status == metav1.ConditionTrue {
			if reason == "" || c.Reason == reason {
				return true
			}
		}
	}
	return false
}

var errUnknownKind = errors.New("unknown kind")

func rejectUnknownKind(t *testing.T, spec collectSpec) {
	t.Helper()
	if _, _, err := objectForKind(spec.Kind); errors.Is(err, errUnknownKind) {
		t.Fatalf("unknown kind: %s", spec.Kind)
	}
}

func getObject(ctx context.Context, t *testing.T, c client.Client, spec collectSpec) client.Object {
	t.Helper()
	obj, err := readObject(ctx, c, spec)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err, "reading %s/%s", spec.Kind, spec.Name)
	return obj
}

// readObject preserves errors so absence is never inferred from a failed read.
func readObject(ctx context.Context, c client.Client, spec collectSpec) (client.Object, error) {
	obj, namespaced, err := objectForKind(spec.Kind)
	if err != nil {
		return nil, err
	}
	key := types.NamespacedName{Name: spec.Name, Namespace: spec.Namespace}
	if !namespaced {
		key.Namespace = ""
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.Get(ctx, key, obj); err != nil {
		return nil, err
	}
	// A typed read that bypasses the informer cache comes back without
	// apiVersion and kind; ConfigMaps and PVCs always do (ClientOptions,
	// ADR-092). Restore them from the scheme so the golden records the same
	// object either way.
	if obj.GetObjectKind().GroupVersionKind().Empty() {
		gvk, err := apiutil.GVKForObject(obj, c.Scheme())
		if err != nil {
			return nil, err
		}
		obj.GetObjectKind().SetGroupVersionKind(gvk)
	}
	return obj, nil
}

func objectForKind(kind string) (client.Object, bool, error) {
	switch kind {
	case kindJob:
		return &nvcrev1alpha1.Job{}, true, nil
	case "Workflow":
		return &nvcrev1alpha1.Workflow{}, true, nil
	case "Certification":
		return &nvcrev1alpha1.Certification{}, true, nil
	case "WorkloadRun":
		return &nvcrev1alpha1.WorkloadRun{}, true, nil
	case "GoodputMeasurement":
		return &nvcrev1alpha1.GoodputMeasurement{}, true, nil
	case "BandwidthMeasurement":
		return &nvcrev1alpha1.BandwidthMeasurement{}, true, nil
	case "PersistentVolumeClaim":
		return &corev1.PersistentVolumeClaim{}, true, nil
	case "PersistentVolume":
		return &corev1.PersistentVolume{}, false, nil
	case kindConfigMap:
		return &corev1.ConfigMap{}, true, nil
	case "Node":
		return &corev1.Node{}, false, nil
	case "LogProfile":
		return &nvcrev1alpha1.LogProfile{}, false, nil
	case "Namespace":
		return &corev1.Namespace{}, false, nil
	case "TrainJob":
		return &trainerv1alpha1.TrainJob{}, true, nil
	case "TrainingRuntime":
		// Collected as unstructured because Workflow dependencies are opaque
		// JSON. The test must read the created object rather than a typed view
		// of what NVCRE intended to create.
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(trainerv1alpha1.GroupVersion.WithKind("TrainingRuntime"))
		return obj, true, nil
	case "ResourceClaimTemplate":
		// Unstructured for the same reason as TrainingRuntime.
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{
			Group: "resource.k8s.io", Version: "v1", Kind: "ResourceClaimTemplate",
		})
		return obj, true, nil
	case "Pod":
		return &corev1.Pod{}, true, nil
	case "BatchJob":
		return &batchv1.Job{}, true, nil
	default:
		return nil, false, fmt.Errorf("%w: %s", errUnknownKind, kind)
	}
}

// requireAbsent fails unless the API server confirms that the named object
// does not exist. It deliberately preserves non-NotFound errors: forbidden,
// timeout, or unregistered-kind failures are not proof of absence.
func requireAbsent(
	ctx context.Context, t *testing.T, c client.Client, spec collectSpec,
) string {
	t.Helper()
	key := fmt.Sprintf("%s/%s", spec.Kind, spec.Name)

	_, err := readObject(ctx, c, spec)
	if err == nil {
		t.Fatalf("%s exists in namespace %s but the case requires it never to have been created",
			key, spec.Namespace)
	}
	require.Truef(t, apierrors.IsNotFound(err),
		"reading %s in namespace %s to prove it is absent failed with a non-NotFound error: %v",
		key, spec.Namespace, err)
	return key
}

func waitForEvents(t *testing.T, c client.Client, cfg waitConfig, deadline time.Time) {
	t.Helper()
	if len(cfg.Events) == 0 {
		return
	}

	for _, spec := range cfg.Events {
		ctx, cancel := contextForDeadline(deadline)
		obj := getObject(ctx, t, c, collectSpec{
			Kind:      spec.InvolvedKind,
			Name:      spec.InvolvedName,
			Namespace: spec.Namespace,
		})
		require.NotNil(t, obj, "failed to resolve event object %s/%s in namespace %s",
			spec.InvolvedKind, spec.InvolvedName, spec.Namespace)
		uid := obj.GetUID()
		require.NotEmpty(t, uid, "event object %s/%s has no UID", spec.InvolvedKind, spec.InvolvedName)

		timeout := boundedWaitTimeout(t, time.Duration(cfg.TimeoutSeconds)*time.Second, deadline)
		require.Eventually(t, func() bool {
			rows, err := listEventProjections(ctx, c, spec, uid)
			if err != nil {
				return false
			}
			for _, expected := range spec.Expect {
				if !slices.ContainsFunc(rows, func(row eventProjection) bool {
					return row.Type == expected.Type && row.Reason == expected.Reason
				}) {
					return false
				}
			}
			return true
		}, timeout, 250*time.Millisecond,
			"timed out waiting for expected Events regarding %s/%s", spec.InvolvedKind, spec.InvolvedName)
		cancel()
	}
}

func collectEventProjections(
	t *testing.T, c client.Client, specs []eventCollectionSpec, deadline time.Time,
) []eventProjection {
	t.Helper()
	rows := make([]eventProjection, 0)
	for _, spec := range specs {
		ensureBeforeDeadline(t, deadline)
		ctx, cancel := contextForDeadline(deadline)
		obj := getObject(ctx, t, c, collectSpec{
			Kind:      spec.InvolvedKind,
			Name:      spec.InvolvedName,
			Namespace: spec.Namespace,
		})
		require.NotNil(t, obj, "failed to resolve event object %s/%s in namespace %s",
			spec.InvolvedKind, spec.InvolvedName, spec.Namespace)
		current, err := listEventProjections(ctx, c, spec, obj.GetUID())
		cancel()
		require.NoError(t, err)
		rows = append(rows, current...)
		ensureBeforeDeadline(t, deadline)
	}
	slices.SortFunc(rows, compareEventProjections)
	return rows
}

func listEventProjections(
	ctx context.Context, c client.Client, spec eventCollectionSpec, uid types.UID,
) ([]eventProjection, error) {
	list := &eventsv1.EventList{}
	if err := c.List(ctx, list, client.InNamespace(spec.Namespace)); err != nil {
		return nil, err
	}

	rows := make([]eventProjection, 0)
	for i := range list.Items {
		event := &list.Items[i]
		if event.Regarding.UID != uid {
			continue
		}
		count := int32(1)
		if event.Series != nil {
			count = event.Series.Count
		}
		rows = append(rows, eventProjection{
			Type:    event.Type,
			Reason:  event.Reason,
			Message: nodeResultsNameRE.ReplaceAllString(event.Note, "$1"),
			InvolvedObject: involvedObjectProjection{
				Kind: event.Regarding.Kind,
				Name: event.Regarding.Name,
			},
			Count: count,
		})
	}
	slices.SortFunc(rows, compareEventProjections)
	return rows, nil
}

// nodeResultsNameRE matches a node-result ConfigMap name, which ends in a
// prefix of the Workflow's random UID. Event messages that name one are
// normalized to the bare prefix, as sanitizeNodeResultsRef does for status.
var nodeResultsNameRE = regexp.MustCompile(`\b((?:succeeded|failed)-nodes)-[0-9a-f]{8}\b`)

func compareEventProjections(a, b eventProjection) int {
	return cmp.Or(
		strings.Compare(a.Type, b.Type),
		strings.Compare(a.Reason, b.Reason),
		strings.Compare(a.Message, b.Message),
		strings.Compare(a.InvolvedObject.Kind, b.InvolvedObject.Kind),
		strings.Compare(a.InvolvedObject.Name, b.InvolvedObject.Name),
		cmp.Compare(a.Count, b.Count),
	)
}

func collectAndSerialize(
	t *testing.T,
	c client.Client,
	eventClient client.Client,
	cfg waitConfig,
	deadline time.Time,
	frozenGoodput, specImmutability map[string]any,
) string {
	t.Helper()
	ctx, cancel := contextForDeadline(deadline)
	defer cancel()

	results := make(map[string]any)
	if frozenGoodput != nil {
		results["frozenGoodput"] = frozenGoodput
	}
	if specImmutability != nil {
		results["specImmutability"] = specImmutability
	}
	if len(cfg.Events) > 0 {
		results["events"] = collectEventProjections(t, eventClient, cfg.Events, deadline)
	}
	for _, spec := range cfg.Collect {
		obj := getObject(ctx, t, c, spec)
		require.NotNil(t, obj, "failed to collect %s/%s in namespace %s", spec.Kind, spec.Name, spec.Namespace)
		sanitizeObject(obj)
		key := fmt.Sprintf("%s/%s", spec.Kind, spec.Name)
		results[key] = obj
	}

	if len(cfg.ExpectAbsent) > 0 {
		absent := make(map[string]any, len(cfg.ExpectAbsent))
		for _, spec := range cfg.ExpectAbsent {
			absent[requireAbsent(ctx, t, eventClient, spec)] = "notCreated"
		}
		results["expectAbsent"] = absent
	}

	// Include Prometheus gauge values when configured.
	if cm := cfg.CollectMetrics; cm != nil {
		metrics := collectGoodputMetrics(t, cm.Namespace, cm.Measurement)
		for _, field := range cm.SanitizeFields {
			metrics[field] = 0
		}
		results["metrics"] = metrics
	}

	// Include NCCL bandwidth Prometheus gauge values when configured.
	if bm := cfg.CollectBandwidthMetrics; bm != nil {
		results["bandwidthMetrics"] = collectBandwidthMetrics(t, bm.Namespace, bm.Measurement)
	}

	// Include job-level Prometheus metrics when configured.
	if jm := cfg.CollectJobMetrics; jm != nil {
		results["jobMetrics"] = collectJobMetrics(t, jm.Namespace, jm.Job, jm.Workflow)
	}

	// Include topology Prometheus gauge values when configured.
	if tm := cfg.CollectTopologyMetrics; tm != nil {
		results["topologyMetrics"] = collectTopologyMetrics(t, tm.Namespace, tm.Workflow, tm.TopologyKey)
	}

	data, err := json.MarshalIndent(results, "", "  ")
	require.NoError(t, err)
	return string(data) + "\n"
}

// sanitizeObject removes volatile metadata fields for stable golden file comparison.
func sanitizeObject(obj client.Object) {
	obj.SetResourceVersion("")
	obj.SetUID("")
	obj.SetGeneration(0)
	obj.SetCreationTimestamp(metav1.Time{})
	obj.SetManagedFields(nil)
	obj.SetSelfLink("")
	// Objects collected mid-deletion (e.g. a Job held by its pod-drain
	// barrier) carry wall-clock deletion metadata; clear it for stable goldens.
	obj.SetDeletionTimestamp(nil)
	obj.SetDeletionGracePeriodSeconds(nil)

	// Clear owner reference UIDs (they are non-deterministic).
	refs := obj.GetOwnerReferences()
	for i := range refs {
		refs[i].UID = ""
	}
	obj.SetOwnerReferences(refs)

	// Normalize the workflow-uid creation-identity annotation: it embeds the
	// Workflow's UID, which changes every envtest run.
	if ann := obj.GetAnnotations(); ann["nvcre.nvidia.com/workflow-uid"] != "" {
		ann["nvcre.nvidia.com/workflow-uid"] = "workflow-uid"
		obj.SetAnnotations(ann)
	}
	// Likewise the job-uid annotation a BandwidthMeasurement records for the
	// Job it measures.
	if ann := obj.GetAnnotations(); ann["nvcre.nvidia.com/job-uid"] != "" {
		ann["nvcre.nvidia.com/job-uid"] = "job-uid"
		obj.SetAnnotations(ann)
	}

	// Clear condition timestamps.
	switch o := obj.(type) {
	case *nvcrev1alpha1.Job:
		clearConditionTimestamps(o.Status.Conditions)
		// Sanitize stall detection messages (contain non-deterministic elapsed time).
		for i := range o.Status.Conditions {
			if o.Status.Conditions[i].Reason == "WorkloadStalled" {
				o.Status.Conditions[i].Message = "Workload stalled"
			}
		}
		// workloadStartTime is wall clock; normalize to a fixed placeholder so
		// goldens stay deterministic while still pinning whether it was set.
		// A pending (e.g. suspended) workload must NOT have it.
		if o.Status.WorkloadStartTime != nil {
			o.Status.WorkloadStartTime = &metav1.Time{Time: time.Unix(0, 0).UTC()}
		}
		// schedulingBlockedSince is wall clock for the same reason; normalize
		// to a fixed placeholder so goldens stay deterministic while still
		// pinning whether a blocked episode is recorded (ADR-083).
		if o.Status.SchedulingBlockedSince != nil {
			o.Status.SchedulingBlockedSince = &metav1.Time{Time: time.Unix(0, 0).UTC()}
		}
		// workloadCreationRejectedSince is wall clock too (issue #488).
		if o.Status.WorkloadCreationRejectedSince != nil {
			o.Status.WorkloadCreationRejectedSince = &metav1.Time{Time: time.Unix(0, 0).UTC()}
		}
		// The component-result seal records when it was written. Normalized to
		// the same placeholder, so a golden still pins that a seal exists and
		// what it counted without pinning the clock.
		if o.Status.ComponentResults != nil && o.Status.ComponentResults.SealedAt != nil {
			o.Status.ComponentResults.SealedAt = &metav1.Time{Time: time.Unix(0, 0).UTC()}
		}
	case *nvcrev1alpha1.Workflow:
		clearConditionTimestamps(o.Status.Conditions)
		// Node-result ConfigMaps use generateName, so their names are
		// non-deterministic; normalize the refs to stable placeholders.
		sanitizeNodeResultsRef(o.Status.SucceededNodesRef, o.Status.FailedNodesRef)
		// The component-result selector embeds the Workflow's UID, which
		// changes every envtest run. Normalized to the label key alone, so a
		// golden pins that a selector is published and on which key.
		if cr := o.Status.ComponentResults; cr != nil && cr.Selector != "" {
			cr.Selector = "nvcre.nvidia.com/workflow-uid=workflow-uid"
		}
		// Clear time-dependent fields in group statuses.
		if o.Status.Orchestration != nil {
			for i := range o.Status.Orchestration.Groups {
				o.Status.Orchestration.Groups[i].StartTime = nil
				o.Status.Orchestration.Groups[i].CompletionTime = nil
			}
			for i := range o.Status.Orchestration.IterationHistory {
				for j := range o.Status.Orchestration.IterationHistory[i].Groups {
					o.Status.Orchestration.IterationHistory[i].Groups[j].StartTime = nil
					o.Status.Orchestration.IterationHistory[i].Groups[j].CompletionTime = nil
				}
			}
		}
	case *nvcrev1alpha1.Certification:
		clearConditionTimestamps(o.Status.Conditions)
		for i := range o.Status.CategoryStatuses {
			sanitizeNodeResultsRef(o.Status.CategoryStatuses[i].SucceededNodesRef, o.Status.CategoryStatuses[i].FailedNodesRef)
		}
	case *nvcrev1alpha1.WorkloadRun:
		clearConditionTimestamps(o.Status.Conditions)
		sanitizeNodeResultsRef(o.Status.SucceededNodesRef, o.Status.FailedNodesRef)
	case *nvcrev1alpha1.GoodputMeasurement:
		clearConditionTimestamps(o.Status.Conditions)
		// Clear time-dependent fields.
		o.Status.StartTime = nil
		o.Status.CompletionTime = nil
		o.Status.LastStepTimestamp = nil
		o.Status.ApplicationStopTime = nil
		// Clear time-dependent numeric fields (training time changes with wall clock).
		o.Status.TrainingTimeSec = ""
		o.Status.Result = ""
		o.Status.AvgTFLOPSPerGPU = ""
		// Clear pending interruption timestamps (they contain wall-clock times).
		if o.Status.PendingInterruption != nil {
			o.Status.PendingInterruption.TCheckpoint = nil
			o.Status.PendingInterruption.TInterrupt = nil
		}
	case *nvcrev1alpha1.BandwidthMeasurement:
		clearConditionTimestamps(o.Status.Conditions)
		o.Status.StartTime = nil
		o.Status.CompletionTime = nil
	case *corev1.PersistentVolume:
		o.Status.LastPhaseTransitionTime = nil
	case *corev1.Node:
		clearNodeConditionTimestamps(o.Status.Conditions)
	case *trainerv1alpha1.TrainJob:
		clearConditionTimestamps(o.Status.Conditions)
	case *batchv1.Job:
		clearBatchJobConditionTimestamps(o.Status.Conditions)
	}
}

func clearBatchJobConditionTimestamps(conditions []batchv1.JobCondition) {
	for i := range conditions {
		conditions[i].LastTransitionTime = metav1.Time{}
		conditions[i].LastProbeTime = metav1.Time{}
	}
}

// sanitizeNodeResultsRef normalizes the UID-based ConfigMap names in node-result
// references to stable placeholders so golden files are deterministic (the Workflow
// UID changes every envtest run). The ref structure and kind are preserved.
func sanitizeNodeResultsRef(succeeded, failed *corev1.TypedLocalObjectReference) {
	if succeeded != nil && succeeded.Name != "" {
		succeeded.Name = "succeeded-nodes"
	}
	if failed != nil && failed.Name != "" {
		failed.Name = "failed-nodes"
	}
}

func clearConditionTimestamps(conditions []metav1.Condition) {
	for i := range conditions {
		conditions[i].LastTransitionTime = metav1.Time{}
	}
}

func clearNodeConditionTimestamps(conditions []corev1.NodeCondition) {
	for i := range conditions {
		conditions[i].LastTransitionTime = metav1.Time{}
		conditions[i].LastHeartbeatTime = metav1.Time{}
	}
}

// collectGoodputMetrics gathers from the controller-runtime metrics registry
// (the same data source the /metrics HTTP endpoint serves) and returns the
// gauge values for the given namespace/measurement labels keyed by metric name.
func collectGoodputMetrics(t *testing.T, namespace, measurementName string) map[string]float64 {
	t.Helper()

	gathered, err := crmetrics.Registry.Gather()
	require.NoError(t, err)

	idx := make(map[string]int, len(gathered))
	for i, mf := range gathered {
		idx[mf.GetName()] = i
	}

	names := []string{
		"nvcre_goodput_avg_step_time_seconds",
		"nvcre_goodput_avg_tflops_per_gpu",
		"nvcre_goodput_checkpoint_save_time_seconds",
		"nvcre_goodput_lost_work_time_seconds",
		"nvcre_goodput_non_warmup_time_seconds",
		"nvcre_goodput_ratio",
		"nvcre_goodput_reschedule_time_seconds",
		"nvcre_goodput_resume_time_seconds",
		"nvcre_goodput_training_time_seconds",
		"nvcre_goodput_warmup_time_seconds",
	}

	result := make(map[string]float64, len(names))
	for _, name := range names {
		famIdx, ok := idx[name]
		fam := gathered[famIdx]
		require.True(t, ok, "metric %s not found in /metrics output", name)

		for _, m := range fam.GetMetric() {
			nsMatch, measMatch := false, false
			for _, lp := range m.GetLabel() {
				if lp.GetName() == metricLabelNamespace && lp.GetValue() == namespace {
					nsMatch = true
				}
				if lp.GetName() == "measurement" && lp.GetValue() == measurementName {
					measMatch = true
				}
			}
			if nsMatch && measMatch {
				result[name] = m.GetGauge().GetValue()
				break
			}
		}
		_, found := result[name]
		require.True(t, found, "metric %s missing labels namespace=%s measurement=%s", name, namespace, measurementName)
	}
	return result
}

// collectBandwidthMetrics gathers NCCL bandwidth gauge metrics from the controller-runtime
// metrics registry. Returns a map of "metric_name:message_size_bytes" → gauge value.
func collectBandwidthMetrics(t *testing.T, namespace, measurementName string) map[string]float64 {
	t.Helper()

	gathered, err := crmetrics.Registry.Gather()
	require.NoError(t, err)

	idx := make(map[string]int, len(gathered))
	for i, mf := range gathered {
		idx[mf.GetName()] = i
	}

	names := []string{
		"nvcre_nccl_algbw_gbs",
		"nvcre_nccl_busbw_gbs",
		"nvcre_nccl_algbw_gbps",
		"nvcre_nccl_busbw_gbps",
	}

	result := make(map[string]float64)
	for _, name := range names {
		famIdx, ok := idx[name]
		fam := gathered[famIdx]
		if !ok {
			continue // Metrics may not exist yet if no data points parsed
		}

		for _, m := range fam.GetMetric() {
			nsMatch, measMatch := false, false
			sizeLabel := ""
			for _, lp := range m.GetLabel() {
				if lp.GetName() == metricLabelNamespace && lp.GetValue() == namespace {
					nsMatch = true
				}
				if lp.GetName() == "measurement" && lp.GetValue() == measurementName {
					measMatch = true
				}
				if lp.GetName() == "message_size_bytes" {
					sizeLabel = lp.GetValue()
				}
			}
			if nsMatch && measMatch && sizeLabel != "" {
				key := fmt.Sprintf("%s:%s", name, sizeLabel)
				result[key] = m.GetGauge().GetValue()
			}
		}
	}
	return result
}

// collectJobMetrics gathers job-level gauge metrics from the controller-runtime
// metrics registry, matching by namespace, job, and workflow labels.
func collectJobMetrics(t *testing.T, namespace, jobName, workflow string) map[string]float64 {
	t.Helper()

	gathered, err := crmetrics.Registry.Gather()
	require.NoError(t, err)

	idx := make(map[string]int, len(gathered))
	for i, mf := range gathered {
		idx[mf.GetName()] = i
	}

	// Only collect gauge metrics (not counters or histograms) for stable golden output.
	names := []string{
		"nvcre_job_status",
		"nvcre_job_failed_nodes",
	}

	result := make(map[string]float64, len(names))
	for _, name := range names {
		famIdx, ok := idx[name]
		fam := gathered[famIdx]
		if !ok {
			continue
		}

		for _, m := range fam.GetMetric() {
			nsMatch, jobMatch, wfMatch := false, false, false
			statusLabel := ""
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case metricLabelNamespace:
					nsMatch = lp.GetValue() == namespace
				case "job":
					jobMatch = lp.GetValue() == jobName
				case "workflow":
					wfMatch = lp.GetValue() == workflow
				case "status":
					statusLabel = lp.GetValue()
				}
			}
			if nsMatch && jobMatch && wfMatch {
				key := name
				if statusLabel != "" {
					key = name + "{status=" + statusLabel + "}"
				}
				result[key] = m.GetGauge().GetValue()
			}
		}
	}
	return result
}

// collectTopologyMetrics gathers topology validated/failed node gauges from the
// controller-runtime metrics registry. Returns a sorted map of
// "metric_name{domain=...,node=...}" → gauge value for stable golden comparison.
func collectTopologyMetrics(t *testing.T, namespace, workflow, topologyKey string) map[string]float64 {
	t.Helper()

	gathered, err := crmetrics.Registry.Gather()
	require.NoError(t, err)

	idx := make(map[string]int, len(gathered))
	for i, mf := range gathered {
		idx[mf.GetName()] = i
	}

	names := []string{
		"nvcre_topology_validated_nodes",
		"nvcre_topology_failed_nodes",
	}

	result := make(map[string]float64)
	for _, name := range names {
		famIdx, ok := idx[name]
		fam := gathered[famIdx]
		if !ok {
			continue
		}

		for _, m := range fam.GetMetric() {
			nsMatch, wfMatch, tkMatch := false, false, false
			domainLabel, nodeLabel := "", ""
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case metricLabelNamespace:
					nsMatch = lp.GetValue() == namespace
				case "workflow":
					wfMatch = lp.GetValue() == workflow
				case "topology_key":
					tkMatch = lp.GetValue() == topologyKey
				case "domain":
					domainLabel = lp.GetValue()
				case "node":
					nodeLabel = lp.GetValue()
				}
			}
			if nsMatch && wfMatch && tkMatch && domainLabel != "" && nodeLabel != "" {
				key := fmt.Sprintf("%s{domain=%s,node=%s}", name, domainLabel, nodeLabel)
				result[key] = m.GetGauge().GetValue()
			}
		}
	}
	return result
}
