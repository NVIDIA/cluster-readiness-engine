// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// ParseGPUArchFlag normalizes --gpu-arch through gpu.ParseProduct, which takes
// the first segment before a separator. Every architecture gpu-defaults.yaml
// lists is therefore a value a user may pass and that must survive the round
// trip, and one whose name contains a separator only does so if ParseProduct
// recognizes it before that fallback. vera-rubin-nvl72 is the first such name;
// it reduced to "vera" and was rejected as unknown, by an error that listed it
// among the valid values.
func TestParseGPUArchFlagAcceptsEveryKnownArchitecture(t *testing.T) {
	archs := KnownGPUArchs()
	t.Logf("Checking the %d architectures gpu-defaults.yaml lists: %v", len(archs), archs)
	require.NotEmpty(t, archs)

	t.Log("Testing that each one is accepted and returned unchanged")
	for _, arch := range archs {
		got, err := ParseGPUArchFlag(arch)
		require.NoErrorf(t, err, "--gpu-arch %q is a known architecture but was rejected", arch)
		require.Equalf(t, arch, got, "--gpu-arch %q did not round trip", arch)
	}

	t.Log("Testing that the product name the driver reports resolves to the same value")
	got, err := ParseGPUArchFlag("NVIDIA-VR-NVL72")
	require.NoError(t, err)
	require.Equal(t, "vera-rubin-nvl72", got)

	t.Log("Testing that a truncation of a known name is still rejected")
	_, err = ParseGPUArchFlag("vera")
	require.Error(t, err)
}
