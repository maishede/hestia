package server

import "testing"

func TestGPUProbeReportsActionableFailure(t *testing.T) {
	for _, tc := range []struct{ detail, want string }{
		{"Driver does not support the required nvenc API version", "driver"},
		{"Cannot load libnvidia-encode.so.1", "driver"},
		{"MFX_ERR_DEVICE_BUSY", "busy"},
		{"No capable devices found", "probeFailed"},
		{"Cannot allocate memory", "probeFailed"},
	} {
		if got := gpuProbeFailure(tc.detail); got != tc.want {
			t.Errorf("gpuProbeFailure(%q) = %q, want %q", tc.detail, got, tc.want)
		}
	}
}
