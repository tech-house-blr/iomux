package ui

import (
	"reflect"
	"testing"

	"github.com/tech-house-blr/iomux/internal/model"
)

func TestIdenticalGPUPeers(t *testing.T) {
	gpus := []model.GPUDevice{
		{VendorID: "10DE", DeviceID: "2684", LocationPath: "0000:01:00.0"},
		{VendorID: "10de", DeviceID: "2684", LocationPath: "0000:02:00.0"},
		{VendorID: "8086", DeviceID: "a780", LocationPath: "0000:00:02.0"},
	}
	got := identicalGPUPeers(gpus, 0)
	if !reflect.DeepEqual(got, []string{"0000:02:00.0"}) {
		t.Fatalf("identicalGPUPeers = %v", got)
	}
	if peers := identicalGPUPeers(gpus, 2); len(peers) != 0 {
		t.Fatalf("expected no peers for unique GPU, got %v", peers)
	}
	if peers := identicalGPUPeers(gpus, 9); peers != nil {
		t.Fatalf("expected nil for out of range index, got %v", peers)
	}
}

func TestHasNonVFIOCompanion(t *testing.T) {
	if !hasNonVFIOCompanion(model.GPUDevice{
		CompanionDevices: []string{"01:00.1 Audio [10de:22be] (snd_hda_intel)"},
	}) {
		t.Fatalf("expected snd_hda_intel companion to flag partial VFIO")
	}
	if hasNonVFIOCompanion(model.GPUDevice{
		CompanionDevices: []string{"01:00.1 Audio [10de:22be] (vfio-pci)"},
	}) {
		t.Fatalf("expected vfio-pci companion to pass")
	}
}
