package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/RBLN-SW/k8s-dra-driver-npu/pkg/consts"
	smi "github.com/rbln-sw/rblnlib-go/pkg/smi/v1"
	resourceapi "k8s.io/api/resource/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
)

// DRA retains the physical allocation across boots; runtime artifacts are boot-local.
type claimIdentity struct {
	BootID  string
	Devices map[string]physicalDevice
	Groups  map[string]int64 `json:"groups,omitempty"`
}

type physicalDevice struct {
	Address, Parent, Profile, Type string
}

func (s *DeviceState) claimIdentity(ctx context.Context, claim *resourceapi.ResourceClaim, prepared bool) (claimIdentity, error) {
	record := claimIdentity{BootID: s.bootID, Devices: map[string]physicalDevice{}}
	if claim.Status.Allocation == nil {
		return record, fmt.Errorf("claim not yet allocated")
	}
	var intent deviceIntent
	if s.readIntent != nil {
		var err error
		intent, err = s.readIntent(ctx)
		if err != nil {
			return record, err
		}
		if intent.maintenance {
			return record, fmt.Errorf("driver maintenance on %s", s.nodeName)
		}
	}
	for _, allocation := range claim.Status.Allocation.Devices.Results {
		if allocation.Driver != consts.DriverName {
			continue
		}
		dev, ok := s.allocatable[allocation.Device]
		if !ok && prepared {
			// A fault withdraws devices from new allocations. Existing
			// consumers may replay their verified runtime state.
			for _, existing := range s.npuDevices {
				if existing.Name == allocation.Device {
					dev, ok = existing, true
					break
				}
			}
		}
		if !ok {
			return record, fmt.Errorf("requested device is not allocatable: %v", allocation.Device)
		}
		if allocation.Pool != s.nodeName {
			return record, fmt.Errorf("allocated pool %q does not match node %q", allocation.Pool, s.nodeName)
		}
		if err := validateAllocatedDevice(ctx, s.sysfsPCIDevicesRoot, dev); err != nil {
			return record, err
		}
		physical := identityOf(dev)
		if !s.permitted(ctx, intent, physical) {
			return record, fmt.Errorf("device %s does not match desired configuration", dev.Name)
		}
		record.Devices[dev.Name] = physical
		if isVfioDevice(dev) {
			if record.Groups == nil {
				record.Groups = map[string]int64{}
			}
			group := dev.Attributes[iommuGroupAttributeKey].IntValue
			if group == nil {
				return record, fmt.Errorf("missing IOMMU group for %s", dev.Name)
			}
			record.Groups[dev.Name] = *group
		}
	}
	return record, nil
}

func (s *DeviceState) canReuseClaim(uid string, devices PreparedDevices, current, previous claimIdentity, known bool) (bool, error) {
	if known {
		if !reflect.DeepEqual(previous.Devices, current.Devices) {
			return false, fmt.Errorf("physical identity changed for prepared claim %s", uid)
		}
		if previous.BootID != current.BootID || !reflect.DeepEqual(previous.Groups, current.Groups) {
			return false, nil
		}
	}
	// Legacy checkpoints are reusable when the runtime artifacts still
	// exist. A cold boot normally removes the entire CDI directory.
	for _, dev := range devices {
		if _, ok := current.Devices[dev.DeviceName]; !ok {
			return false, fmt.Errorf("checkpoint device %s no longer allocated", dev.DeviceName)
		}
		if dev.ContainerEdits == nil || dev.ContainerEdits.ContainerEdits == nil {
			return false, nil
		}
		for _, node := range dev.ContainerEdits.DeviceNodes {
			path := node.HostPath
			if path == "" {
				path = node.Path
			}
			if _, err := os.Stat(path); err != nil {
				return false, nil
			}
		}
		for _, mount := range dev.ContainerEdits.Mounts {
			if strings.HasPrefix(mount.HostPath, kubevirtMetadataBasePath+"/") {
				if _, err := os.Stat(mount.HostPath); err != nil {
					return false, nil
				}
			}
		}
		for _, id := range dev.CdiDeviceIds {
			qual, name, ok := strings.Cut(id, "=")
			if !ok || qual != s.cdi.kind() {
				return false, nil
			}
			key := uid
			if name == cdiCommonDeviceName {
				key = cdiCommonDeviceName
			}
			specPath := filepath.Join(s.cdi.root, cdiapi.GenerateTransientSpecName(s.cdi.vendor(), s.cdi.class, key)+".yaml")
			spec, err := cdiapi.ReadSpec(specPath, 0)
			if err != nil || spec.GetDevice(name) == nil {
				return false, nil
			}
		}
	}
	return true, nil
}

// After a V1 writer drops V2, validate the actual private RSD group or
// the VFIO group in the saved runtime edits before importing live state.
func verifyLegacyGrant(ctx context.Context, devices PreparedDevices, id claimIdentity) error {
	var addresses []string
	var group uint64
	for _, d := range devices {
		physical := id.Devices[d.DeviceName]
		if physical.Type == "vfio" {
			expected, ok := id.Groups[d.DeviceName]
			if !ok {
				return fmt.Errorf("missing legacy VFIO group for %s", d.DeviceName)
			}
			found := false
			for _, n := range d.ContainerEdits.DeviceNodes {
				p := n.HostPath
				if p == "" {
					p = n.Path
				}
				if p == fmt.Sprintf("/dev/vfio/%d", expected) {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("legacy VFIO group changed for %s", d.DeviceName)
			}
			continue
		}
		addresses = append(addresses, physical.Address)
		var current uint64
		for _, n := range d.ContainerEdits.DeviceNodes {
			p := n.HostPath
			if p == "" {
				p = n.Path
			}
			if num, ok := strings.CutPrefix(p, "/dev/rsd"); ok {
				g, err := strconv.ParseUint(num, 10, 32)
				if err != nil || g == 0 {
					return fmt.Errorf("invalid legacy RSD group %s", p)
				}
				current = g
			}
		}
		if current == 0 || (group != 0 && group != current) {
			return fmt.Errorf("inconsistent legacy RSD group for %s", d.DeviceName)
		}
		group = current
	}
	if len(addresses) == 0 {
		return nil
	}
	client, err := smi.New(smi.Options{})
	if err != nil {
		return err
	}
	groups, err := client.ListGroups(ctx)
	if err != nil {
		return err
	}
	return smi.ValidateGroupMembers(uint32(group), addresses, groups)
}
