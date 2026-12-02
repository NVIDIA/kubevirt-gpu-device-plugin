/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 *
 * Redistribution and use in source and binary forms, with or without
 * modification, are permitted provided that the following conditions
 * are met:
 *  * Redistributions of source code must retain the above copyright
 *    notice, this list of conditions and the following disclaimer.
 *  * Redistributions in binary form must reproduce the above copyright
 *    notice, this list of conditions and the following disclaimer in the
 *    documentation and/or other materials provided with the distribution.
 *  * Neither the name of NVIDIA CORPORATION nor the names of its
 *    contributors may be used to endorse or promote products derived
 *    from this software without specific prior written permission.
 *
 * THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS ``AS IS'' AND ANY
 * EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
 * IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR
 * PURPOSE ARE DISCLAIMED.  IN NO EVENT SHALL THE COPYRIGHT OWNER OR
 * CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL,
 * EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO,
 * PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR
 * PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY
 * OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
 * (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
 * OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
 */

// This file discovers Nvidia vGPUs exposed through the vendor-specific VFIO
// framework used by Ada/Hopper+ GPUs (vGPU 17+) instead of mdev. Unlike
// mdev-backed vGPUs, these are SR-IOV Virtual Functions that stay bound to
// the "nvidia" host driver and are configured directly on the PCI function
// via sysfs, rather than through /sys/bus/mdev.
package device_plugin

import (
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// nvidiaDriverName is the host driver that vGPU-capable VFs stay bound to
	// when using the vendor-specific VFIO framework (as opposed to vfio-pci
	// used for classic GPU passthrough)
	nvidiaDriverName = "nvidia"
	// vfioVGpuSysfsDir is the vendor-specific sysfs directory exposed under
	// each PCI function capable of vGPU (both the Physical Function and its
	// Virtual Functions)
	vfioVGpuSysfsDir = "nvidia"
	// currentVgpuTypeFile contains the numeric vGPU type id configured on a
	// VF, or "0" if no type has been configured yet
	currentVgpuTypeFile = "current_vgpu_type"
	// creatableVgpuTypesFile lists the vGPU types that can be created on a
	// function, one per line, formatted as "<id> : <name>"
	creatableVgpuTypesFile = "creatable_vgpu_types"
	// sriovTotalVfsFile is only present on SR-IOV Physical Functions
	sriovTotalVfsFile = "sriov_totalvfs"
	// physfnLink is the symlink present on every Virtual Function pointing
	// back at its parent Physical Function
	physfnLink = "physfn"
	// unconfiguredVgpuType is the current_vgpu_type value of a VF that has no
	// vGPU type configured
	unconfiguredVgpuType = "0"
)

// Matches creatable_vgpu_types entries such as "1428 : NVIDIA H200X-141C"
var creatableVgpuTypeRegexp = regexp.MustCompile(`^\s*([0-9]+)\s*:\s*(.+?)\s*$`)
var whitespaceRegexp = regexp.MustCompile(`\s+`)

// Key is the vGPU profile name (sanitized the same way as the mdev vGPU type
// name) and value is the list of Nvidia vGPU VFs of that profile, discovered
// through the vendor-specific VFIO framework
var vfioVGpuMap map[string][]NvidiaGpuDevice

var readVfioVgpuFile = readVfioVgpuFileFunc
var isPhysicalFunction = isPhysicalFunctionFunc

// createVfioVGpuMap discovers NVIDIA vGPUs exposed through the vendor-specific
// VFIO framework: SR-IOV VFs that stay bound to the "nvidia" driver and expose
// their vGPU state under /sys/bus/pci/devices/<address>/nvidia/. mdev-backed
// vGPUs are discovered by createVgpuIDMap instead.
//
// A VF is a configured vGPU when current_vgpu_type is non-zero. The profile
// name comes from creatable_vgpu_types, which shrinks on configured functions,
// so the catalogs of every function of one physical card are merged first.
// Catalogs are keyed by the Physical Function address (the VF's physfn link)
// and never merged across cards: vGPU type ids are unique only within one
// card. When no function of the card lists the type any more, the card's NVML
// supported-type list is consulted; if that fails too, the VF is skipped.
//
// Discovered VFs are added to the shared iommuMap and bdfToIommuMap, so
// GenericDevicePlugin allocates and health-checks them like GPU passthrough.
func createVfioVGpuMap() {
	vfioVGpuMap = make(map[string][]NvidiaGpuDevice)
	if iommuMap == nil {
		iommuMap = make(map[string][]NvidiaGpuDevice)
	}
	if bdfToIommuMap == nil {
		bdfToIommuMap = make(map[string]string)
	}

	type vfioVGpuVF struct {
		device     NvidiaGpuDevice
		typeID     string
		iommuGroup string
		pfAddress  string
	}
	var vfs []vfioVGpuVF
	vgpuTypeNamesByPF := make(map[string]map[string]string)

	walkErr := filepath.Walk(basePath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			log.Printf("Error accessing file path %q: %v\n", path, err)
			return err
		}
		if info.IsDir() {
			return nil
		}
		vendorID, err := readHexIDFromFile(basePath, info.Name(), "vendor")
		if err != nil || vendorID != nvidiaVendorID {
			return nil
		}
		driver, err := readLink(basePath, info.Name(), "driver")
		if err != nil || driver != nvidiaDriverName {
			return nil
		}
		// A GPU the host driver uses directly has no vendor-specific VFIO
		// directory; checking it first keeps such a GPU from logging a
		// missing physfn on every scan.
		if _, err := os.Stat(filepath.Join(basePath, info.Name(), vfioVGpuSysfsDir)); err != nil {
			return nil
		}

		isPF := isPhysicalFunction(basePath, info.Name())
		pfAddress := info.Name()
		if !isPF {
			physfn, err := readLink(basePath, info.Name(), physfnLink)
			if err != nil {
				log.Printf("Could not determine parent Physical Function for VF %s: %v", info.Name(), err)
				return nil
			}
			pfAddress = physfn
		}

		// Merge this function's creatable vGPU types into its own card's
		// catalog before deciding whether it is itself a configured VF.
		if data, err := readVfioVgpuFile(basePath, info.Name(), creatableVgpuTypesFile); err == nil {
			if vgpuTypeNamesByPF[pfAddress] == nil {
				vgpuTypeNamesByPF[pfAddress] = make(map[string]string)
			}
			mergeCreatableVgpuTypes(vgpuTypeNamesByPF[pfAddress], data)
		}
		if isPF {
			return nil
		}

		typeID, err := readVfioVgpuFile(basePath, info.Name(), currentVgpuTypeFile)
		if err != nil {
			// Not a vGPU-capable function
			return nil
		}
		if typeID == "" || typeID == unconfiguredVgpuType {
			log.Printf("Skipping unconfigured vGPU VF %s", info.Name())
			return nil
		}
		iommuGroup, err := readLink(basePath, info.Name(), "iommu_group")
		if err != nil {
			log.Println("Could not get IOMMU Group for device ", info.Name())
			return nil
		}
		numaNode, err := readNUMANode(basePath, info.Name())
		if err != nil {
			log.Printf("Could not get NUMA node for device %s: %v. Defaulting to NUMA node 0", info.Name(), err)
			numaNode = 0
		}
		vfs = append(vfs, vfioVGpuVF{
			device:     NvidiaGpuDevice{addr: info.Name(), numaNode: numaNode},
			typeID:     typeID,
			iommuGroup: iommuGroup,
			pfAddress:  pfAddress,
		})
		return nil
	})
	if walkErr != nil {
		log.Printf("Error discovering vendor-specific VFIO vGPU VFs: %v", walkErr)
	}

	// Cached per PF for the duration of the scan.
	nvmlNamesByPF := make(map[string]map[string]string)
	nvmlSupportedNames := func(pfAddress string) map[string]string {
		if names, done := nvmlNamesByPF[pfAddress]; done {
			return names
		}
		names, err := resolveVgpuTypeNamesViaNVML(pfAddress)
		if err != nil {
			log.Printf("Could not resolve supported vGPU types of PF %s via NVML: %v", pfAddress, err)
			names = map[string]string{}
		}
		nvmlNamesByPF[pfAddress] = names
		return names
	}

	for _, vf := range vfs {
		vGpuName, ok := vgpuTypeNamesByPF[vf.pfAddress][vf.typeID]
		if !ok {
			if name, found := nvmlSupportedNames(vf.pfAddress)[vf.typeID]; found {
				log.Printf("Resolved vGPU type %s on VF %s via NVML (the card's own sysfs catalog does not list it)", vf.typeID, vf.device.addr)
				vGpuName = name
			} else {
				log.Printf("Error: could not resolve the name of vGPU type %s configured on VF %s (parent PF %s) from the card's own sysfs catalog or NVML, skipping device", vf.typeID, vf.device.addr, vf.pfAddress)
				continue
			}
		}
		vfioVGpuMap[vGpuName] = append(vfioVGpuMap[vGpuName], vf.device)
		iommuMap[vf.iommuGroup] = append(iommuMap[vf.iommuGroup], vf.device)
		bdfToIommuMap[vf.device.addr] = vf.iommuGroup
	}
}

// mergeCreatableVgpuTypes parses creatable_vgpu_types content and merges its
// "<id> : <name>" entries into vgpuTypeNames. Lines that do not match the
// format are ignored. vGPU type names are sanitized the same way as mdev type
// names (readVgpuIDFromFileFunc) so that both vGPU frameworks expose
// identically formatted resource names for a profile of the same name.
func mergeCreatableVgpuTypes(vgpuTypeNames map[string]string, data string) {
	for _, line := range strings.Split(data, "\n") {
		match := creatableVgpuTypeRegexp.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		typeID := match[1]
		vGpuName := whitespaceRegexp.ReplaceAllString(match[2], "_")
		if existing, ok := vgpuTypeNames[typeID]; ok {
			if existing != vGpuName {
				log.Printf("Error: conflicting names for vGPU type %s: %s and %s, keeping %s", typeID, existing, vGpuName, existing)
			}
			continue
		}
		vgpuTypeNames[typeID] = vGpuName
	}
}

// readVfioVgpuFileFunc reads a file from the vendor-specific sysfs directory
// of a vGPU-capable PCI function.
func readVfioVgpuFileFunc(basePath string, deviceAddress string, fileName string) (string, error) {
	data, err := os.ReadFile(filepath.Join(basePath, deviceAddress, vfioVGpuSysfsDir, fileName))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// isPhysicalFunctionFunc returns true if a device is an SR-IOV Physical
// Function. Only Physical Functions expose the sriov_totalvfs attribute.
func isPhysicalFunctionFunc(basePath string, deviceAddress string) bool {
	_, err := os.Stat(filepath.Join(basePath, deviceAddress, sriovTotalVfsFile))
	return err == nil
}
