package drm_test

import (
	"fmt"

	"github.com/NeowayLabs/drm"
)

func ExampleHasDumbBuffer() {
	// This example shows how to test if your graphics card
	// supports 'dumb buffers' capability. With this capability
	// you can create simple memory-mapped buffers without any
	// driver-dependent code.
	//
	// It has no fixed Output comment because the result depends on the
	// hardware present (a machine without /dev/dri simply reports that no
	// device is available).

	file, err := drm.OpenCard(0)
	if err != nil {
		fmt.Printf("no device")
		return
	}
	defer file.Close()
	if !drm.HasDumbBuffer(file) {
		fmt.Printf("drm device does not support dumb buffers")
		return
	}
	fmt.Printf("ok")
}

func ExampleListDevices() {
	// Shows how to enumerate the available dri devices. On a machine without
	// /dev/dri the enumeration yields nothing and ListDevices returns an empty
	// slice without error.
	//
	// It has no fixed Output comment because the printed driver names depend on
	// the hardware present.

	devs := drm.ListDevices()
	if len(devs) == 0 {
		fmt.Printf("no devices")
		return
	}
	for _, dev := range devs {
		fmt.Printf("Driver name: %s\n", dev.Name)
	}
}
