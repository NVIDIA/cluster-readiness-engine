// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
)

// NIC resource auto-detection for the on-prem NVL72 override (ADR-075) and
// the on-prem x86 HGX B200/B300 override (ADR-094).
//
// The override injects an RDMA NIC resource request only when a resource name
// is known, and the name depends on the device plugin a site runs, so there is
// no safe default. The spec field (nicResourceName) always wins; when it is
// unset, detection fills the gap from node allocatable, and it never guesses:
// zero or multiple qualifying candidates means nothing is injected, exactly
// today's field-unset behavior.

const (
	// nicResourcePrefixRDMA admits any extended resource under the rdma/
	// domain (rdma/ib, rdma/shared_ib, rdma/roce_gdr, ...), the convention
	// the k8s-rdma-shared-dev-plugin family uses.
	nicResourcePrefixRDMA = "rdma/"
	// nicResourceMlnxNics is the one exact-name candidate outside the rdma/
	// domain: the name the Mellanox host-device plugin advertises, and the
	// default the Azure, Forge and TogetherAI templates request.
	nicResourceMlnxNics = "nvidia.com/mlnxnics"
)

// isOnPremNICOverrideTarget reports whether the detected platform/architecture
// pair is one the on-prem NIC-requesting overrides match: the ADR-075 NVL72
// block (gb200, gb300, vera-rubin-nvl72) or the ADR-094 x86 HGX block (b200,
// b300). NIC detection is gated on it so no other platform ever sees a
// detected name or a detection event. Azure, Forge and TogetherAI also consume
// nicResourceName (issue #583), but they fall back to nvidia.com/mlnxnics when
// it is unset, so detecting a name there would change what a cluster that
// leaves the field unset requests.
func isOnPremNICOverrideTarget(platformName, gpuArch string) bool {
	if platformName != platformOnPrem {
		return false
	}
	switch gpuArch {
	case "gb200", "gb300", "vera-rubin-nvl72", "b200", "b300":
		return true
	}
	return false
}

// nicDetection is the outcome of one NIC resource auto-detection pass, as
// resolved by resolveNICResourceName.
type nicDetection struct {
	// Name is the detected resource name; non-empty only when exactly one
	// candidate qualifies (or the field was set, which bypasses detection).
	Name string
	// Qualifying is the sorted list of candidates allocatable at Required on
	// every target node.
	Qualifying []string
	// Present is the sorted list of candidate names listed in allocatable on
	// at least one node, at any quantity (including zero). It distinguishes
	// "no candidate resource exists at all" from "candidates exist but none
	// covers the requested count on every node" in nicDetectionMessage.
	Present []string
	// Required is the per-container request count candidates were qualified
	// against: the resolved mlnxPerNode, which detection only runs for when
	// it is positive.
	Required int64
	// Ran is true only when the field was unset and the on-prem NIC override
	// gate matched, which is exactly when a zero-or-ambiguous result
	// (Name == "") should be surfaced to the user via nicDetectionMessage.
	Ran bool
}

// detectNICResource inspects node allocatable for the RDMA NIC extended
// resource the on-prem override should request. The candidate set is small
// and deliberate: any resource name starting with "rdma/" plus the exact name
// "nvidia.com/mlnxnics". A candidate qualifies only when its allocatable
// count is at least required — the resolved mlnxPerNode the templates will
// request per container — on every node in nodes; a node that omits the
// resource, or reports fewer than required, disqualifies it, because
// injecting a request one node cannot satisfy leaves that node's pods
// permanently Pending, the exact failure ADR-058 called out.
//
// Returns the detected name, the qualifying candidates, and every candidate
// name present in any node's allocatable (all sorted). The name is non-empty
// only when exactly one candidate qualifies; with zero or two or more,
// detection refuses to guess and returns "" so the caller injects nothing.
// An empty node list yields no candidates.
func detectNICResource(nodes []corev1.Node, required int64) (name string, qualifying, present []string) {
	if len(nodes) == 0 {
		return "", nil, nil
	}
	covered := map[string]int{}
	seen := map[string]bool{}
	for i := range nodes {
		for res, qty := range nodes[i].Status.Allocatable {
			rn := string(res)
			if !strings.HasPrefix(rn, nicResourcePrefixRDMA) && rn != nicResourceMlnxNics {
				continue
			}
			seen[rn] = true
			if qty.CmpInt64(required) >= 0 {
				covered[rn]++
			}
		}
	}
	for rn, count := range covered {
		if count == len(nodes) {
			qualifying = append(qualifying, rn)
		}
	}
	for rn := range seen {
		present = append(present, rn)
	}
	slices.Sort(qualifying)
	slices.Sort(present)
	if len(qualifying) == 1 {
		return qualifying[0], qualifying, present
	}
	return "", qualifying, present
}

// resolveCategoryNICResourceName is resolveNICResourceName for one category's
// merged options. Options that own the NIC wiring (OptionsOwnNICWiring) skip
// detection, so a worker is never asked for the same NICs twice.
func resolveCategoryNICResourceName(
	opts *nvcrev1alpha1.CategoryOptions, platformName, gpuArch string, nodes []corev1.Node, mlnxPerNode int32,
) nicDetection {
	if OptionsOwnNICWiring(opts) {
		return nicDetection{}
	}
	return resolveNICResourceName(opts.NicResourceName, platformName, gpuArch, nodes, mlnxPerNode)
}

// resolveNICResourceName resolves the effective NIC resource name the way
// every consumer (both controllers and the CLI dry-run paths) must agree on:
// the user-supplied field always wins; otherwise detection runs only for the
// on-prem NVL72 or x86 HGX target the overrides match and only when a NIC is
// actually wanted, and only a single candidate allocatable at the resolved
// mlnxPerNode count on every node is used. mlnxPerNode must be the caller's
// fully resolved value (field or catalog default), because that is exactly
// what the dep fragments request per container.
func resolveNICResourceName(
	field *string, platformName, gpuArch string, nodes []corev1.Node, mlnxPerNode int32,
) nicDetection {
	if field != nil {
		return nicDetection{Name: *field}
	}
	if !isOnPremNICOverrideTarget(platformName, gpuArch) {
		return nicDetection{}
	}
	// A resolved count of zero is the opt-out, not a request for zero devices:
	// the dep fragments gate their NIC block on a positive count, so no name
	// detection could return would be requested, and the refusal event would
	// tell a site to configure a NIC it declined. vera-rubin-nvl72 is the first
	// architecture in the gate whose catalog default is zero.
	if mlnxPerNode <= 0 {
		return nicDetection{}
	}
	required := int64(mlnxPerNode)
	name, qualifying, present := detectNICResource(nodes, required)
	return nicDetection{
		Name:       name,
		Qualifying: qualifying,
		Present:    present,
		Required:   required,
		Ran:        true,
	}
}

// nicDetectionMessage renders the user-facing explanation for a detection
// pass that refused to pick a name: whether the ambiguity was multiple
// qualifying candidates, no candidate resource on any node, or candidates
// that exist but cannot cover the requested count on every node — and which
// field resolves it. Used verbatim as the NICResourceDetection event message
// by the controllers and printed by the CLI dry-run paths.
func nicDetectionMessage(d nicDetection) string {
	switch {
	case len(d.Qualifying) > 1:
		return fmt.Sprintf("NIC resource auto-detection found multiple candidates"+
			" allocatable on every target node (%s); no NIC resource is requested."+
			" Set nicResourceName to choose one.", strings.Join(d.Qualifying, ", "))
	case len(d.Present) == 0:
		return "NIC resource auto-detection found no RDMA extended resource" +
			" (rdma/* or nvidia.com/mlnxnics) on any target node;" +
			" no NIC resource is requested. Set nicResourceName to request one."
	default:
		return fmt.Sprintf("NIC resource auto-detection found candidates (%s), but"+
			" none is allocatable at the requested count %d on every target node;"+
			" no NIC resource is requested. Set nicResourceName to request one,"+
			" or adjust mlnxPerNode.", strings.Join(d.Present, ", "), d.Required)
	}
}
