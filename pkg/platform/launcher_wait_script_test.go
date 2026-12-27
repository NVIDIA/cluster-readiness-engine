// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package platform

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestLauncherWaitScriptMatchesCatalog keeps the catalog lib copy of the wait
// script byte-identical to launcherWaitScript, the same contract
// mpi-worker-sshd-args.yaml has with sshdInstallCommand (issue #545).
func TestLauncherWaitScriptMatchesCatalog(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	libPath := filepath.Join(filepath.Dir(thisFile), "..", "catalog", "entries", "_lib", "nccl", "mpi-launcher-wait-for-workers.yaml")
	raw, err := os.ReadFile(libPath)
	if err != nil {
		t.Fatalf("read %s: %v", libPath, err)
	}
	var inits []map[string]any
	if err := yaml.Unmarshal(raw, &inits); err != nil {
		t.Fatalf("unmarshal %s: %v", libPath, err)
	}
	if len(inits) != 1 {
		t.Fatalf("%s: got %d init containers, want 1", libPath, len(inits))
	}
	args, _ := inits[0]["args"].([]any)
	if len(args) != 1 {
		t.Fatalf("%s: got %d args, want 1", libPath, len(args))
	}
	got, _ := args[0].(string)
	want := strings.TrimSpace(launcherWaitScript())
	if strings.TrimSpace(got) != want {
		t.Fatalf("%s script does not match launcherWaitScript verbatim; update the lib or the Go script together", libPath)
	}
	if name, _ := inits[0]["name"].(string); name != "wait-for-workers" {
		t.Errorf("%s: name = %q, want wait-for-workers", libPath, name)
	}
}
