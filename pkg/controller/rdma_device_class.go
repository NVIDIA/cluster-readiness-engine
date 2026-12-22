// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	nvcrev1alpha1 "github.com/NVIDIA/cluster-readiness-engine/api/v1alpha1"
	"github.com/NVIDIA/cluster-readiness-engine/pkg/catalog"
)

// RDMA NICs through a DRA DeviceClass the user names (ADR-113), a third NIC
// wiring beside nicResourceName (ADR-075) and networkAttachments (ADR-104).

// rdmaDeviceClassError is an rdmaDeviceClassName the catalog cannot render a
// usable claim for. It is terminal: the spec is immutable, and the target's
// platform and GPU architecture do not change between retries.
type rdmaDeviceClassError struct {
	Message string
}

func (e *rdmaDeviceClassError) Error() string { return e.Message }

// OptionsOwnNICWiring reports whether resolved options choose the NIC wiring
// themselves, through networkAttachments or rdmaDeviceClassName, in which
// case NIC resource auto-detection (ADR-075) is skipped.
func OptionsOwnNICWiring(opts *nvcrev1alpha1.CategoryOptions) bool {
	return len(opts.NetworkAttachments) > 0 || opts.RDMADeviceClassName != nil
}

// CheckRDMADeviceClass checks every category whose merged options set
// rdmaDeviceClassName (ADR-113), before any Workflow is created: the platform
// must be on-prem, the options must pass CheckResolvedRDMADeviceClass, the
// selector must fit the API server's byte limit, and mlnxPerNode must resolve
// above 0 (not checked without a GPU architecture, which the render reports
// instead). platformName and gpuArch are the ones override matching uses. A
// CheckResolvedRDMADeviceClass error is returned as a plain error, so it fails
// the Certification as WorkflowValidationFailed; the others are
// *rdmaDeviceClassError.
func CheckRDMADeviceClass(spec *nvcrev1alpha1.CertificationSpec, platformName, gpuArch string) error {
	type classCategory struct {
		name string
		opts nvcrev1alpha1.CategoryOptions
	}
	var withClass []classCategory
	var names []string
	for _, category := range spec.Categories {
		opts := ResolveOptions(&spec.CategoryOptions, category.Options)
		if opts.RDMADeviceClassName == nil {
			continue
		}
		name := category.Domain + "/" + category.Variant
		withClass = append(withClass, classCategory{name: name, opts: opts})
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(withClass) == 0 {
		return nil
	}
	if platformName != platformOnPrem {
		return &rdmaDeviceClassError{Message: fmt.Sprintf(
			"rdmaDeviceClassName is set for %s, but the target platform is %q; NVCRE renders the DRA RDMA claim"+
				" only on on-prem targets. Remove rdmaDeviceClassName to use the platform's own NIC wiring",
			strings.Join(names, ", "), platformName)}
	}
	defaultCount := catalog.GPUDefaults(gpuArch, platformName).MlnxPerNode
	var noCount []string
	for _, c := range withClass {
		if err := CheckResolvedRDMADeviceClass(&c.opts); err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		if sel := c.opts.RDMADeviceSelector; sel != nil && len(*sel) > nvcrev1alpha1.MaxRDMADeviceSelectorLength {
			return &rdmaDeviceClassError{Message: fmt.Sprintf(
				"rdmaDeviceSelector for %s is %d bytes; the API server accepts at most %d bytes in a device"+
					" selector expression", c.name, len(*sel), nvcrev1alpha1.MaxRDMADeviceSelectorLength)}
		}
		if gpuArch == "" {
			continue
		}
		count := defaultCount
		if c.opts.MlnxPerNode != nil {
			count = *c.opts.MlnxPerNode
		}
		if count <= 0 && !slices.Contains(noCount, c.name) {
			noCount = append(noCount, c.name)
		}
	}
	if len(noCount) > 0 {
		return &rdmaDeviceClassError{Message: fmt.Sprintf(
			"rdmaDeviceClassName is set for %s, but mlnxPerNode resolves to 0 there (GPU architecture %q);"+
				" rdmaDeviceClassName needs mlnxPerNode above 0, the number of RDMA NICs each node should claim."+
				" Set mlnxPerNode, or set rdmaDeviceClassName only in the categories that should claim NICs",
			strings.Join(noCount, ", "), gpuArch)}
	}
	return nil
}

// CheckResolvedRDMADeviceClass checks the rdmaDeviceClassName exclusions on
// one category's merged options, where a spec-level rdmaDeviceAccess: hostPath
// and a per-category class (or the reverse) first meet. As with
// CheckResolvedNetworkAttachments, hostPath is not cleared in ResolveOptions.
// The other checks are defensive.
func CheckResolvedRDMADeviceClass(opts *nvcrev1alpha1.CategoryOptions) error {
	if opts.RDMADeviceClassName == nil {
		if opts.RDMADeviceSelector != nil {
			return errors.New("rdmaDeviceSelector requires rdmaDeviceClassName")
		}
		return nil
	}
	if opts.NicResourceName != nil {
		return errors.New("rdmaDeviceClassName and nicResourceName are mutually exclusive")
	}
	if len(opts.NetworkAttachments) > 0 {
		return errors.New("rdmaDeviceClassName and networkAttachments are mutually exclusive")
	}
	if opts.RDMADeviceAccess == nvcrev1alpha1.RDMADeviceAccessHostPath {
		return errors.New("rdmaDeviceClassName cannot be combined with rdmaDeviceAccess: hostPath," +
			" including when one is set at the spec level and the other in the category's options;" +
			" set each of them only in the categories that use it")
	}
	return nil
}

// rdmaDeviceClassToken renders "dra<hash8>" over the class and the selector,
// length-prefixed as in envToken, since a selector may contain any character.
func rdmaDeviceClassToken(class string, selector *string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d:%s", len(class), class)
	if selector != nil {
		_, _ = fmt.Fprintf(h, "|%d:%s", len(*selector), *selector)
	}
	return "dra" + hex.EncodeToString(h.Sum(nil))[:8]
}
