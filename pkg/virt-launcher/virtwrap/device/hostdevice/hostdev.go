/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package hostdevice

import (
	"fmt"
	"strings"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/device"
)

const failedCreateHostDeviceFmt = "failed to create hostdevice for %s: %v"

type HostDeviceMetaData struct {
	AliasPrefix       string
	Name              string
	ResourceName      string
	VirtualGPUOptions *v1.VGPUOptions
	// DecorateHook is a function pointer that may be used to mutate the domain host-device
	// with additional specific parameters. E.g. guest PCI address.
	DecorateHook func(hostDevice *api.HostDevice) error
}

type createHostDevice func(HostDeviceMetaData, string) (*api.HostDevice, error)

type AddressPooler interface {
	Pop(key string) (value string, err error)
	PopAll(key string) (values []string, err error)
}

func CreatePCIHostDevices(hostDevicesData []HostDeviceMetaData, pciAddrPool AddressPooler) ([]api.HostDevice, error) {
	return createHostDevices(hostDevicesData, pciAddrPool, createPCIHostDevice)
}

func isVgpuDisplaySet(hostDevicesData []HostDeviceMetaData) bool {
	for _, hostDeviceData := range hostDevicesData {
		if hostDeviceData.VirtualGPUOptions != nil &&
			hostDeviceData.VirtualGPUOptions.Display != nil {
			return true
		}
	}
	return false
}

func CreateMDEVHostDevices(hostDevicesData []HostDeviceMetaData, mdevAddrPool AddressPooler, enableDefaultDisplay bool) ([]api.HostDevice, error) {
	if enableDefaultDisplay {
		devices, err := createHostDevices(hostDevicesData, mdevAddrPool, createMDEVHostDeviceWithDisplay)
		if err != nil {
			return devices, err
		}
		// add a default single display option with enabled ramfb
		// only if no vgpuDisplay option was configured.
		if !isVgpuDisplaySet(hostDevicesData) && len(devices) > 0 {
			devices[0].Display = "on"
			devices[0].RamFB = "on"
		}
		return devices, nil

	}
	return createHostDevices(hostDevicesData, mdevAddrPool, createMDEVHostDevice)
}

func CreateUSBHostDevices(hostDevicesData []HostDeviceMetaData, usbAddrPool AddressPooler) ([]api.HostDevice, error) {
	return createHostDevices(hostDevicesData, usbAddrPool, createUSBHostDevice)
}

func createHostDevices(hostDevicesData []HostDeviceMetaData, addrPool AddressPooler, createHostDev createHostDevice) ([]api.HostDevice, error) {
	var (
		hostDevices          []api.HostDevice
		hostDevicesAddresses []string
	)

	// Count how many times each resource is requested
	resourceCounts := make(map[string]int)
	for _, hostDeviceData := range hostDevicesData {
		resourceCounts[hostDeviceData.ResourceName]++
	}

	for _, hostDeviceData := range hostDevicesData {
		var addresses []string
		var err error

		// If this resource is only requested once, use PopAll() to get all addresses
		// (important for IOMMU groups where multiple PCI devices must be allocated together)
		// Otherwise, use Pop() to get one address at a time (normal multi-device case)
		if resourceCounts[hostDeviceData.ResourceName] == 1 {
			addresses, err = addrPool.PopAll(hostDeviceData.ResourceName)
		} else {
			var address string
			address, err = addrPool.Pop(hostDeviceData.ResourceName)
			if err == nil && address != "" {
				addresses = []string{address}
			}
		}

		if err != nil {
			return nil, fmt.Errorf(failedCreateHostDeviceFmt, hostDeviceData.Name, err)
		}

		// if Pop/PopAll succeeded but returned empty addresses, ignore the device and let the caller
		// decide if this is acceptable or not.
		if len(addresses) == 0 {
			continue
		}

		// Create one host device per address (important for IOMMU groups)
		for i, address := range addresses {
			// if the address is empty, skip it
			if address == "" {
				continue
			}

			// For multi-device IOMMU groups, create unique metadata per device
			deviceMetadata := hostDeviceData
			if len(addresses) > 1 {
				// Append index to make device names unique (e.g., "nvswitch-dev0", "nvswitch-dev1")
				deviceMetadata.Name = fmt.Sprintf("%s-dev%d", hostDeviceData.Name, i)
			}

			hostDevice, err := createHostDev(deviceMetadata, address)
			if err != nil {
				return nil, fmt.Errorf(failedCreateHostDeviceFmt, deviceMetadata.Name, err)
			}
			if deviceMetadata.DecorateHook != nil {
				if err := deviceMetadata.DecorateHook(hostDevice); err != nil {
					return nil, fmt.Errorf(failedCreateHostDeviceFmt, deviceMetadata.Name, err)
				}
			}
			hostDevices = append(hostDevices, *hostDevice)
			hostDevicesAddresses = append(hostDevicesAddresses, address)
		}
	}

	if len(hostDevices) > 0 {
		log.Log.Infof("host-devices created: [%s]", strings.Join(hostDevicesAddresses, ", "))
	}

	return hostDevices, nil
}

func createPCIHostDevice(hostDeviceData HostDeviceMetaData, hostPCIAddress string) (*api.HostDevice, error) {
	hostAddr, err := device.NewPciAddressField(hostPCIAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to create PCI device for %s: %v", hostDeviceData.Name, err)
	}
	domainHostDevice := &api.HostDevice{
		Alias:   api.NewUserDefinedAlias(hostDeviceData.AliasPrefix + hostDeviceData.Name),
		Source:  api.HostDeviceSource{Address: hostAddr},
		Type:    api.HostDevicePCI,
		Managed: "no",
	}
	return domainHostDevice, nil
}

func createMDEVHostDeviceWithDisplay(hostDeviceData HostDeviceMetaData, mdevUUID string) (*api.HostDevice, error) {
	mdev, err := createMDEVHostDevice(hostDeviceData, mdevUUID)
	if err != nil {
		return mdev, err
	}
	if hostDeviceData.VirtualGPUOptions != nil {
		if hostDeviceData.VirtualGPUOptions.Display != nil {
			displayEnabled := hostDeviceData.VirtualGPUOptions.Display.Enabled
			if displayEnabled == nil || *displayEnabled {
				mdev.Display = "on"
				if hostDeviceData.VirtualGPUOptions.Display.RamFB == nil || *hostDeviceData.VirtualGPUOptions.Display.RamFB.Enabled {
					mdev.RamFB = "on"
				}
			}
		}
	}
	return mdev, nil
}

func createMDEVHostDevice(hostDeviceData HostDeviceMetaData, mdevUUID string) (*api.HostDevice, error) {
	domainHostDevice := &api.HostDevice{
		Alias: api.NewUserDefinedAlias(hostDeviceData.AliasPrefix + hostDeviceData.Name),
		Source: api.HostDeviceSource{
			Address: &api.Address{
				UUID: mdevUUID,
			},
		},
		Type:  api.HostDeviceMDev,
		Mode:  "subsystem",
		Model: "vfio-pci",
	}
	return domainHostDevice, nil
}

func createUSBHostDevice(device HostDeviceMetaData, usbAddress string) (*api.HostDevice, error) {
	strs := strings.Split(usbAddress, ":")
	if len(strs) != 2 {
		return nil, fmt.Errorf("Bad value: %s", usbAddress)
	}
	bus, deviceNumber := strs[0], strs[1]

	return &api.HostDevice{
		Type:  api.HostDeviceUSB,
		Mode:  "subsystem",
		Alias: api.NewUserDefinedAlias("usb-host-" + device.Name),
		Source: api.HostDeviceSource{
			Address: &api.Address{
				Bus:    bus,
				Device: deviceNumber,
			},
		},
	}, nil
}
