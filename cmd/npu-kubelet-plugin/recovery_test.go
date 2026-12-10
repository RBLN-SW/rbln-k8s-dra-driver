package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"
)

func TestPrepareRecoversVolatileStateWithoutBlockingCleanup(t *testing.T) {
	state := prepareStateFor(t, "/dev/null")
	state.readIntent = func(context.Context) (deviceIntent, error) {
		return deviceIntent{Workload: "container", Default: "vf4"}, nil
	}
	claim := allocatedClaim()
	if _, err := state.Prepare(t.Context(), claim); err == nil {
		t.Fatal("accepted a fenced claim")
	}
	state.readIntent = func(context.Context) (deviceIntent, error) {
		return deviceIntent{Workload: "container", Default: "pf"}, nil
	}
	if _, err := state.Prepare(t.Context(), claim); err != nil {
		t.Fatal(err)
	}
	state.bootID = "next-boot"
	entries, err := os.ReadDir(state.cdi.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".yaml" && e.Name() != rblnRuntimeSpecFile && e.Name() != rblnRDSSpecFile {
			if err := os.Remove(filepath.Join(state.cdi.root, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	rebuilt := false
	state.rsdGroupFn = func(_ context.Context, _ []string) (string, error) { rebuilt = true; return "/dev/null", nil }
	if _, err := state.Prepare(t.Context(), claim); err != nil || !rebuilt {
		t.Fatalf("cold replay failed: rebuilt=%t err=%v", rebuilt, err)
	}
	state.readIntent = func(context.Context) (deviceIntent, error) { return deviceIntent{}, fmt.Errorf("unavailable") }
	if err := state.Unprepare(t.Context(), string(claim.UID)); err != nil {
		t.Fatalf("cleanup behind fence: %v", err)
	}
}

func TestPartialRestorationAllowsOnlyMatchingFunction(t *testing.T) {
	st := prepareStateFor(t, "/dev/null")
	fence := func(profile string) {
		st.readIntent = func(context.Context) (deviceIntent, error) {
			return deviceIntent{Workload: "container", Default: profile}, nil
		}
	}
	fence("vf4")
	if _, err := st.Prepare(t.Context(), allocatedClaim()); err == nil {
		t.Fatal("accepted an old profile")
	}
	fence("pf")
	if _, err := st.Prepare(t.Context(), allocatedClaim()); err != nil {
		t.Fatalf("ready PF waited for other cards: %v", err)
	}
	st.npuDevices = []resourceapi.Device{st.allocatable["null"], {Name: "other", Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{pciBusIDAttributeKey: {StringValue: ptr.To("0000:20:00.0")}}}}
	st.rebuildResources()
	snapshot := st.DriverResources()
	view, err := st.advertised(t.Context(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if got := view.Pools[st.nodeName].Slices[0].Devices; len(got) != 1 || got[0].Name != "null" {
		t.Fatalf("incorrect partial inventory: %v", got)
	}
	if len(snapshot.Pools[st.nodeName].Slices[0].Devices) != 2 {
		t.Fatal("filtered view mutated discovery")
	}
}

func TestAdmissionProfiles(t *testing.T) {
	st := DeviceState{}
	for _, mode := range []string{"container", "vm-passthrough"} {
		for _, p := range []string{"pf", "vf1", "vf4"} {
			d := physicalDevice{Address: "0000:01:00.0", Type: deviceTypeNpu, Profile: "none"}
			if p != "pf" {
				d.Parent = "0000:02:00.0"
				d.Type = deviceTypeNpuVF
				d.Profile = p
			}
			if mode == "vm-passthrough" {
				d.Type = deviceTypeVfio
			}
			if !st.permitted(t.Context(), deviceIntent{Workload: mode, Default: p}, d) {
				t.Fatalf("%s/%s rejected", mode, p)
			}
			d.Type = "unknown"
			if st.permitted(t.Context(), deviceIntent{Workload: mode, Default: p}, d) {
				t.Fatalf("%s/%s accepted unknown binding", mode, p)
			}
		}
	}
}
