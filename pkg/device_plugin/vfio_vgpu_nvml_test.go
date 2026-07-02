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

package device_plugin

import (
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeVgpuTypeID has the numeric kind of the driver-backed nvml.VgpuTypeId,
// which the go-nvml mock (a struct) does not. Names come from
// fakeVgpuTypeNames; an id without an entry fails GetName.
type fakeVgpuTypeID uint32

var fakeVgpuTypeNames map[fakeVgpuTypeID]string

func (id fakeVgpuTypeID) GetName() (string, nvml.Return) {
	name, ok := fakeVgpuTypeNames[id]
	if !ok {
		return "", nvml.ERROR_NOT_FOUND
	}
	return name, nvml.SUCCESS
}

func (fakeVgpuTypeID) GetBAR1Info() (nvml.VgpuTypeBar1Info, nvml.Return) { panic("unused") }
func (fakeVgpuTypeID) GetCapabilities(nvml.VgpuCapability) (bool, nvml.Return) {
	panic("unused")
}
func (fakeVgpuTypeID) GetClass() (string, nvml.Return) { panic("unused") }
func (fakeVgpuTypeID) GetCreatablePlacements(nvml.Device) (nvml.VgpuPlacementList, nvml.Return) {
	panic("unused")
}
func (fakeVgpuTypeID) GetDeviceID() (uint64, uint64, nvml.Return)     { panic("unused") }
func (fakeVgpuTypeID) GetFrameRateLimit() (uint32, nvml.Return)       { panic("unused") }
func (fakeVgpuTypeID) GetFramebufferSize() (uint64, nvml.Return)      { panic("unused") }
func (fakeVgpuTypeID) GetGpuInstanceProfileId() (uint32, nvml.Return) { panic("unused") }
func (fakeVgpuTypeID) GetLicense() (string, nvml.Return)              { panic("unused") }
func (fakeVgpuTypeID) GetMaxInstances(nvml.Device) (int, nvml.Return) { panic("unused") }
func (fakeVgpuTypeID) GetMaxInstancesPerVm() (int, nvml.Return)       { panic("unused") }
func (fakeVgpuTypeID) GetNumDisplayHeads() (int, nvml.Return)         { panic("unused") }
func (fakeVgpuTypeID) GetResolution(int) (uint32, uint32, nvml.Return) {
	panic("unused")
}
func (fakeVgpuTypeID) GetSupportedPlacements(nvml.Device) (nvml.VgpuPlacementList, nvml.Return) {
	panic("unused")
}

var _ = Describe("NVML vGPU type name resolution", func() {
	var nvmllib *mock.Interface
	var device *mock.Device
	var shutdownCalls int

	BeforeEach(func() {
		fakeVgpuTypeNames = map[fakeVgpuTypeID]string{
			1428: vfioVgpuTypeName1,
			1414: vfioVgpuTypeName2,
		}
		shutdownCalls = 0
		device = &mock.Device{
			GetSupportedVgpusFunc: func() ([]nvml.VgpuTypeId, nvml.Return) {
				return []nvml.VgpuTypeId{fakeVgpuTypeID(1428), fakeVgpuTypeID(1414)}, nvml.SUCCESS
			},
		}
		nvmllib = &mock.Interface{
			InitFunc: func() nvml.Return { return nvml.SUCCESS },
			ShutdownFunc: func() nvml.Return {
				shutdownCalls++
				return nvml.SUCCESS
			},
			DeviceGetHandleByPciBusIdFunc: func(pciBusID string) (nvml.Device, nvml.Return) {
				if pciBusID != vfioPfAddress {
					return nil, nvml.ERROR_NOT_FOUND
				}
				return device, nvml.SUCCESS
			},
		}
	})

	It("Maps every supported type id of the card to its sanitized name", func() {
		names, err := supportedVgpuTypeNames(nvmllib, vfioPfAddress)

		Expect(err).ToNot(HaveOccurred())
		Expect(names).To(Equal(map[string]string{
			"1428": vfioVgpuResourceName1,
			"1414": vfioVgpuResourceName2,
		}))
		Expect(shutdownCalls).To(Equal(1))
	})

	It("Proceeds when NVML is already initialized", func() {
		nvmllib.InitFunc = func() nvml.Return { return nvml.ERROR_ALREADY_INITIALIZED }

		names, err := supportedVgpuTypeNames(nvmllib, vfioPfAddress)

		Expect(err).ToNot(HaveOccurred())
		Expect(names).To(HaveLen(2))
	})

	It("Fails when NVML cannot be initialized", func() {
		nvmllib.InitFunc = func() nvml.Return { return nvml.ERROR_LIBRARY_NOT_FOUND }

		names, err := supportedVgpuTypeNames(nvmllib, vfioPfAddress)

		Expect(err).To(MatchError(ContainSubstring("error initializing NVML")))
		Expect(names).To(BeNil())
		Expect(nvmllib.DeviceGetHandleByPciBusIdCalls()).To(BeEmpty())
	})

	It("Fails when the card has no NVML handle", func() {
		names, err := supportedVgpuTypeNames(nvmllib, vfioPfAddress2)

		Expect(err).To(MatchError(ContainSubstring("error getting device handle for PCI address " + vfioPfAddress2)))
		Expect(names).To(BeNil())
		Expect(shutdownCalls).To(Equal(1))
	})

	It("Fails when the supported vGPU types cannot be listed", func() {
		device.GetSupportedVgpusFunc = func() ([]nvml.VgpuTypeId, nvml.Return) {
			return nil, nvml.ERROR_NOT_SUPPORTED
		}

		names, err := supportedVgpuTypeNames(nvmllib, vfioPfAddress)

		Expect(err).To(MatchError(ContainSubstring("error getting supported vGPU types for " + vfioPfAddress)))
		Expect(names).To(BeNil())
	})

	It("Fails when a type name cannot be read", func() {
		delete(fakeVgpuTypeNames, 1414)

		names, err := supportedVgpuTypeNames(nvmllib, vfioPfAddress)

		Expect(err).To(MatchError(ContainSubstring("error getting the name of vGPU type 1414")))
		Expect(names).To(BeNil())
	})

	It("Fails when a type id is not numeric", func() {
		device.GetSupportedVgpusFunc = func() ([]nvml.VgpuTypeId, nvml.Return) {
			return []nvml.VgpuTypeId{fakeVgpuTypeID(1428), &mock.VgpuTypeId{}}, nvml.SUCCESS
		}

		names, err := supportedVgpuTypeNames(nvmllib, vfioPfAddress)

		Expect(err).To(MatchError(ContainSubstring("unable to determine the numeric vGPU type id")))
		Expect(names).To(BeNil())
	})

	Context("numericVgpuTypeID()", func() {
		It("Renders a numeric type id in decimal", func() {
			Expect(numericVgpuTypeID(fakeVgpuTypeID(1428))).To(Equal("1428"))
		})

		It("Rejects a type id that is not numeric", func() {
			_, err := numericVgpuTypeID(&mock.VgpuTypeId{})

			Expect(err).To(MatchError(ContainSubstring("unable to determine the numeric vGPU type id")))
		})
	})
})
