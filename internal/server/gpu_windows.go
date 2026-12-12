package server

import (
	"errors"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func gpuAdapters() ([]gpuAdapter, error) {
	display := windows.GUID{Data1: 0x4d36e968, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18}}
	devices, err := windows.SetupDiGetClassDevsEx(&display, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, err
	}
	defer devices.Close()

	var adapters []gpuAdapter
	for i := 0; ; i++ {
		adapter, err := windows.SetupDiEnumDeviceInfo(devices, i)
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			return adapters, nil
		}
		if err != nil {
			return nil, err
		}
		id, err := windows.SetupDiGetDeviceInstanceId(devices, adapter)
		if err != nil {
			continue
		}
		property := func(key windows.SPDRP) string {
			value, _ := windows.SetupDiGetDeviceRegistryProperty(devices, adapter, key)
			str, _ := value.(string)
			return str
		}
		name := property(windows.SPDRP_FRIENDLYNAME)
		if name == "" {
			name = property(windows.SPDRP_DEVICEDESC)
		}
		driver := ""
		if rel := property(windows.SPDRP_DRIVER); rel != "" {
			if key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Class\`+rel, registry.QUERY_VALUE); err == nil {
				driver, _, _ = key.GetStringValue("DriverVersion")
				key.Close()
			}
		}
		if name == "" {
			name = id
		}
		adapters = append(adapters, gpuAdapter{name: name, deviceID: id, driver: driver})
	}
}
