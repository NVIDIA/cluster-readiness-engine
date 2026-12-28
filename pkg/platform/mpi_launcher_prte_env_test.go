// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package platform

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// TestMPILauncherPRTEEnv requires every base MPI launcher container rendered by
// the sshd-worker-invariants cases to carry the Open MPI 5 (PRRTE) hostfile and
// SSH args. Without them Open MPI 5 starts every rank on the launcher.
// Override fragments are skipped: the dependency merge unions env by name, so
// they inherit both from the base launcher.
func TestMPILauncherPRTEEnv(t *testing.T) {
	dir := filepath.Join("testdata", "sshd-worker-invariants")
	cases, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, c := range cases {
		t.Run(c.Name(), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, c.Name(), "input.yaml"))
			require.NoError(t, err)
			var in sshdInvariantsInput
			require.NoError(t, yaml.Unmarshal(raw, &in))
			found, _, err := renderSSHDCase(t, in)
			require.NoError(t, err)

			launchers := 0
			for _, fc := range found {
				if fc.fragment || fc.init || fc.job != launcherJobName {
					continue
				}
				launchers++
				env := containerEnv(fc.c)
				require.Equal(t, mpiHostfilePath, env["PRTE_MCA_prte_default_hostfile"], fc.source)
				require.Contains(t, env["PRTE_MCA_plm_ssh_args"], "StrictHostKeyChecking=no", fc.source)
			}
			if in.Source == invSourceCatalog || (in.Source == invSourceBuilder && in.FrameworkType == invFrameworkMPI) {
				require.Positive(t, launchers, "no MPI launcher rendered")
			}
		})
	}
}

// containerEnv returns a rendered container's literal env values by name.
func containerEnv(c map[string]any) map[string]string {
	out := map[string]string{}
	list, _ := c[keyEnv].([]any)
	for _, item := range list {
		if e, ok := item.(map[string]any); ok {
			name, _ := e[keyName].(string)
			value, _ := e["value"].(string)
			out[name] = value
		}
	}
	return out
}
