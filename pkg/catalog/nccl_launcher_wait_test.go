// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"strings"
	"testing"
)

// TestNCCLEntriesWaitForWorkers pins issue #545 on the catalog path: every
// multi-node MPI NCCL entry carries the wait-for-workers init container that
// probes every worker over ssh against Trainer's hostfile. The script body is
// kept identical to platform.launcherWaitScript by
// TestLauncherWaitScriptMatchesCatalog in pkg/platform.
func TestNCCLEntriesWaitForWorkers(t *testing.T) {
	var checked int
	for _, c := range List() {
		if c.Domain != "communication" || !strings.HasPrefix(c.Variant, "nccl-") {
			continue
		}
		spec := buildForRestartPolicy(t, c)
		jobs := replicatedJobsOf(t, spec)
		launcher, hasLauncher := jobs["launcher"]
		if !hasLauncher {
			continue
		}
		wait := waitForWorkersInit(t, c.Variant, launcher)
		script := initContainerScript(wait)
		for _, marker := range []string{
			"ssh -n -o BatchMode=yes",
			"deadline=$((start + 1200))",
			"command -v timeout",
			"ConnectTimeout=5",
			"no hosts in /etc/mpi/hostfile",
			`case "$h" in`,
			"$self",
			"not every worker answered sshd within 20 minutes",
		} {
			if !strings.Contains(script, marker) {
				t.Errorf("%s: wait-for-workers script missing %q", c.Variant, marker)
			}
		}
		if !hasMount(wait, "mpi-hostfile", "/etc/mpi") {
			t.Errorf("%s: wait-for-workers missing mpi-hostfile mount at /etc/mpi", c.Variant)
		}
		if !hasMount(wait, "mpi-ssh-auth", "/tmp/mpi-ssh-raw") {
			t.Errorf("%s: wait-for-workers missing mpi-ssh-auth mount", c.Variant)
		}
		if !hasMount(wait, "ssh-keys", "/root/.ssh") {
			t.Errorf("%s: wait-for-workers missing ssh-keys mount", c.Variant)
		}
		checked++
	}
	if checked < 3 {
		t.Fatalf("checked %d multi-node NCCL launchers, want at least 3 (all-reduce, all-gather, alltoall)", checked)
	}
}

func waitForWorkersInit(t *testing.T, variant string, launcher map[string]any) map[string]any {
	t.Helper()
	inits, _ := dig(launcher, "template", "spec", "template", "spec")["initContainers"].([]any)
	for _, c := range inits {
		init, _ := c.(map[string]any)
		if name, _ := init["name"].(string); name == "wait-for-workers" {
			return init
		}
	}
	t.Fatalf("%s: no wait-for-workers init container", variant)
	return nil
}

func initContainerScript(c map[string]any) string {
	args, _ := c["args"].([]any)
	var parts []string
	for _, a := range args {
		if s, ok := a.(string); ok {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

func hasMount(c map[string]any, name, mountPath string) bool {
	mounts, _ := c["volumeMounts"].([]any)
	for _, m := range mounts {
		mount, _ := m.(map[string]any)
		if mount["name"] == name && mount["mountPath"] == mountPath {
			return true
		}
	}
	return false
}
