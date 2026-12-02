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
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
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

// mapsMu guards the shared discovery maps consumed by GenericDevicePlugin
// (iommuMap, bdfToIommuMap, vfioVGpuMap).
var mapsMu sync.RWMutex

// vfioIommuBDFs records the (PCI address -> IOMMU group) entries that the
// vendor-specific VFIO vGPU discovery last installed into iommuMap and
// bdfToIommuMap. Rediscovery uses it to remove its own previous contribution
// without disturbing entries owned by the GPU-passthrough discovery
// (createIommuDeviceMap), which shares those two maps.
var vfioIommuBDFs = map[string]string{}

// resolvedVfioVF is a single vendor-specific VFIO vGPU Virtual Function whose
// configured profile name has already been resolved. It is the pure output of
// discovery, decoupled from the shared maps so the same discovery can feed both
// the one-shot startup path and the periodic rediscovery diff.
type resolvedVfioVF struct {
	profileName string
	device      NvidiaGpuDevice
	iommuGroup  string
}

var readVfioVgpuFile = readVfioVgpuFileFunc
var isPhysicalFunction = isPhysicalFunctionFunc

// discoverVfioVGpus is the discovery entry point, overridable in tests. It
// performs a full sysfs (and, as a fallback, NVML) scan and returns the
// resolved VFs without touching any shared state. A non-nil error means the
// result may be missing VFs that are still configured.
var discoverVfioVGpus = discoverVfioVGpusFunc

// createVfioVGpuMap performs the one-shot startup discovery of vendor-specific
// VFIO vGPU VFs and publishes the result into the shared maps consumed by
// GenericDevicePlugin.
func createVfioVGpuMap() {
	resolved, err := discoverVfioVGpus()
	if err != nil {
		log.Printf("Error: %v", err)
	}
	mapsMu.Lock()
	defer mapsMu.Unlock()
	publishVfioVGpusLocked(resolved)
}

// publishVfioVGpusLocked rebuilds vfioVGpuMap from the freshly resolved VFs and
// replaces this discovery's contribution to the shared iommuMap and
// bdfToIommuMap, leaving GPU-passthrough entries untouched. Callers must hold
// mapsMu for writing.
func publishVfioVGpusLocked(resolved []resolvedVfioVF) {
	if iommuMap == nil {
		iommuMap = make(map[string][]NvidiaGpuDevice)
	}
	if bdfToIommuMap == nil {
		bdfToIommuMap = make(map[string]string)
	}

	// Remove the VF entries this discovery installed on the previous run so a
	// VF that has since disappeared or moved profiles no longer lingers in the
	// shared maps. Only addresses this discovery owns are touched.
	for bdf, group := range vfioIommuBDFs {
		delete(bdfToIommuMap, bdf)
		devices, ok := iommuMap[group]
		if !ok {
			continue
		}
		filtered := devices[:0:0]
		for _, dev := range devices {
			if dev.addr != bdf {
				filtered = append(filtered, dev)
			}
		}
		if len(filtered) == 0 {
			delete(iommuMap, group)
		} else {
			iommuMap[group] = filtered
		}
	}

	vfioVGpuMap = make(map[string][]NvidiaGpuDevice)
	installed := make(map[string]string, len(resolved))
	for _, vf := range resolved {
		vfioVGpuMap[vf.profileName] = append(vfioVGpuMap[vf.profileName], vf.device)
		iommuMap[vf.iommuGroup] = append(iommuMap[vf.iommuGroup], vf.device)
		bdfToIommuMap[vf.device.addr] = vf.iommuGroup
		installed[vf.device.addr] = vf.iommuGroup
	}
	vfioIommuBDFs = installed
}

// discoverVfioVGpusFunc discovers NVIDIA vGPUs exposed through the
// vendor-specific VFIO framework and returns them with their profile name
// resolved: SR-IOV VFs that stay bound to the "nvidia" driver and expose their
// vGPU state under /sys/bus/pci/devices/<address>/nvidia/. mdev-backed vGPUs
// are discovered by createVgpuIDMap instead.
//
// A VF is a configured vGPU when current_vgpu_type is non-zero. The profile
// name comes from creatable_vgpu_types, which shrinks on configured functions,
// so the catalogs of every function of one physical card are merged first.
// Catalogs are keyed by the Physical Function address (the VF's physfn link)
// and never merged across cards: vGPU type ids are unique only within one
// card. When no function of the card lists the type any more, the card's NVML
// supported-type list is consulted; if that fails too, the VF is skipped.
//
// It reads only sysfs (and NVML as a fallback) and does not mutate any shared
// state, so it is safe to call repeatedly from the rediscovery loop. The
// returned VFs are published into the shared iommuMap and bdfToIommuMap by
// publishVfioVGpusLocked, so Allocate and the health check for these devices
// reuse the exact same PCI/IOMMU-group contract as classic GPU passthrough -
// no vendor-VFIO-specific Allocate logic is required.
func discoverVfioVGpusFunc() ([]resolvedVfioVF, error) {
	type vfioVGpuVF struct {
		device     NvidiaGpuDevice
		typeID     string
		iommuGroup string
		pfAddress  string
	}
	var vfs []vfioVGpuVF
	vgpuTypeNamesByPF := make(map[string]map[string]string)

	// A missing file or link means the function is not, or no longer, a vGPU
	// VF. Any other read error could hide a configured VF, so it makes the
	// scan incomplete.
	var failures []string
	readFailed := func(device string, what string, err error) bool {
		if err == nil {
			return false
		}
		if !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, fmt.Sprintf("%s of %s: %v", what, device, err))
		}
		return true
	}

	walkErr := filepath.Walk(basePath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			log.Printf("Error accessing file path %q: %v\n", path, err)
			return err
		}
		if info.IsDir() {
			return nil
		}
		vendorID, err := readHexIDFromFile(basePath, info.Name(), "vendor")
		if readFailed(info.Name(), "vendor", err) || vendorID != nvidiaVendorID {
			return nil
		}
		driver, err := readLink(basePath, info.Name(), "driver")
		if readFailed(info.Name(), "driver", err) || driver != nvidiaDriverName {
			return nil
		}
		// A GPU the host driver uses directly has no vendor-specific VFIO
		// directory; checking it first keeps such a GPU from logging a
		// missing physfn on every scan.
		if _, err := os.Stat(filepath.Join(basePath, info.Name(), vfioVGpuSysfsDir)); readFailed(info.Name(), vfioVGpuSysfsDir, err) {
			return nil
		}

		isPF := isPhysicalFunction(basePath, info.Name())
		if !isPF {
			// isPhysicalFunction cannot tell a missing sriov_totalvfs from a
			// failed stat; a PF misread as a VF would drop its catalog.
			_, err := os.Stat(filepath.Join(basePath, info.Name(), sriovTotalVfsFile))
			readFailed(info.Name(), sriovTotalVfsFile, err)
		}
		pfAddress := info.Name()
		if !isPF {
			physfn, err := readLink(basePath, info.Name(), physfnLink)
			if readFailed(info.Name(), physfnLink, err) {
				log.Printf("Could not determine parent Physical Function for VF %s: %v", info.Name(), err)
				return nil
			}
			pfAddress = physfn
		}

		// Merge this function's creatable vGPU types into its own card's
		// catalog before deciding whether it is itself a configured VF.
		data, err := readVfioVgpuFile(basePath, info.Name(), creatableVgpuTypesFile)
		if !readFailed(info.Name(), creatableVgpuTypesFile, err) {
			if vgpuTypeNamesByPF[pfAddress] == nil {
				vgpuTypeNamesByPF[pfAddress] = make(map[string]string)
			}
			mergeCreatableVgpuTypes(vgpuTypeNamesByPF[pfAddress], data)
		}
		if isPF {
			return nil
		}

		typeID, err := readVfioVgpuFile(basePath, info.Name(), currentVgpuTypeFile)
		if readFailed(info.Name(), currentVgpuTypeFile, err) {
			return nil
		}
		if typeID == "" || typeID == unconfiguredVgpuType {
			log.Printf("Skipping unconfigured vGPU VF %s", info.Name())
			return nil
		}
		iommuGroup, err := readLink(basePath, info.Name(), "iommu_group")
		if readFailed(info.Name(), "iommu_group", err) {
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
		failures = append(failures, fmt.Sprintf("walking %s: %v", basePath, walkErr))
	}

	// Cached per PF for the duration of the scan.
	nvmlNamesByPF := make(map[string]map[string]string)
	nvmlErrByPF := make(map[string]error)
	nvmlSupportedNames := func(pfAddress string) map[string]string {
		if names, done := nvmlNamesByPF[pfAddress]; done {
			return names
		}
		names, err := resolveVgpuTypeNamesViaNVML(pfAddress)
		if err != nil {
			log.Printf("Could not resolve supported vGPU types of PF %s via NVML: %v", pfAddress, err)
			names = map[string]string{}
			nvmlErrByPF[pfAddress] = err
		}
		nvmlNamesByPF[pfAddress] = names
		return names
	}

	resolved := make([]resolvedVfioVF, 0, len(vfs))
	for _, vf := range vfs {
		vGpuName, ok := vgpuTypeNamesByPF[vf.pfAddress][vf.typeID]
		if !ok {
			if name, found := nvmlSupportedNames(vf.pfAddress)[vf.typeID]; found {
				log.Printf("Resolved vGPU type %s on VF %s via NVML (the card's own sysfs catalog does not list it)", vf.typeID, vf.device.addr)
				vGpuName = name
			} else {
				log.Printf("Error: could not resolve the name of vGPU type %s configured on VF %s (parent PF %s) from the card's own sysfs catalog or NVML, skipping device", vf.typeID, vf.device.addr, vf.pfAddress)
				if err := nvmlErrByPF[vf.pfAddress]; err != nil {
					failures = append(failures, fmt.Sprintf("NVML lookup for VF %s (parent PF %s): %v", vf.device.addr, vf.pfAddress, err))
				}
				continue
			}
		}
		resolved = append(resolved, resolvedVfioVF{
			profileName: vGpuName,
			device:      vf.device,
			iommuGroup:  vf.iommuGroup,
		})
	}
	if len(failures) > 0 {
		return resolved, fmt.Errorf("incomplete vendor-specific VFIO vGPU scan: %s", strings.Join(failures, "; "))
	}
	return resolved, nil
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
