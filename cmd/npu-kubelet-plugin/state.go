/*
 * Copyright 2023 The Kubernetes Authors.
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
 */

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	system "github.com/rbln-sw/rblnlib-go/pkg/system/v1"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	"k8s.io/utils/ptr"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"github.com/RBLN-SW/k8s-dra-driver-npu/pkg/consts"
	"github.com/RBLN-SW/k8s-dra-driver-npu/pkg/logging"
	"github.com/rbln-sw/rblnlib-go/pkg/device"
)

type (
	AllocatableDevices map[string]resourceapi.Device
	PreparedClaims     map[string]PreparedDevices
	// inventoryFunc is the shape of device.GetDevices, the rbln-smi inventory.
	inventoryFunc func(context.Context) ([]device.Device, error)
)

const (
	deviceNodePollTimeout  = 5 * time.Second
	deviceNodePollInterval = 100 * time.Millisecond
	pciBusIDAttributeKey   = resourceapi.QualifiedName("resource.kubernetes.io/pciBusID")
	pcieRootAttributeKey   = resourceapi.QualifiedName("resource.kubernetes.io/pcieRoot")
	numaNodeAttributeKey   = resourceapi.QualifiedName("resource.kubernetes.io/numaNode")
	// dranetNumaNodeAttributeKey mirrors numaNodeAttributeKey under the key
	// DraNet and dra-driver-cpu publish, so one claim can matchAttribute
	// NPUs with NICs/CPUs across drivers.
	dranetNumaNodeAttributeKey = resourceapi.QualifiedName("dra.net/numaNode")
	deviceTypeAttributeKey     = resourceapi.QualifiedName("type")
	vfAttributeKey             = resourceapi.QualifiedName("vf")
	iommuGroupAttributeKey     = resourceapi.QualifiedName("iommuGroup")

	deviceTypeNpu   = "npu"
	deviceTypeNpuVF = "npu-vf"
	deviceTypeVfio  = "vfio"
)

type DeviceState struct {
	sync.Mutex
	nodeName          string
	cdi               *CDIHandler
	driverResources   resourceslice.DriverResources
	allocatable       AllocatableDevices
	checkpointManager checkpointmanager.CheckpointManager
	readIntent        func(context.Context) (deviceIntent, error)
	bootID            string
	rsdGroupFn        func(context.Context, []string) (string, error)
	rsdReleaseFn      func(context.Context, []string) ([]uint32, error)
	resolveNodes      func(context.Context, string) ([]system.DeviceNode, error)
	// inventoryFn reads the rbln-smi inventory; tests inject a fake.
	inventoryFn inventoryFunc

	npuDevices               []resourceapi.Device
	vfioDevices              []resourceapi.Device
	sysfsPCIDevicesRoot      string
	sysfsRebellionsClassRoot string
	deviceHealth             map[string]deviceHealth
	// scan holds the transition flags behind the scan loop's logging. Only
	// the scan goroutine touches it, so it needs no lock.
	scan scanStatus
}

func NewDeviceState(ctx context.Context, config *Config) (*DeviceState, error) {
	logger := logging.FromContext(ctx)
	sysfsRoot := config.sysfsPCIDevicesRoot
	if sysfsRoot == "" {
		sysfsRoot = sysfsPCIDevicesRoot
	}
	inventoryFn := config.inventoryFn
	if inventoryFn == nil {
		inventoryFn = getSystemDevices
	}

	var vfioDevices, npuDevices []resourceapi.Device
	var npuErr error
	reader := newIntentReader(config)
	if reader == nil {
		var vfioSkipped []skippedDevice
		var vfioErr error
		vfioDevices, vfioSkipped, vfioErr = enumerateVfioDevices(ctx, sysfsRoot, nil)
		if vfioErr != nil {
			// Not fatal: a container-only node is unaffected and the periodic
			// scan retries. Error rather than warn because on a passthrough
			// node this is the record that explains why no VM can be scheduled.
			logger.Error("Failed to enumerate vfio-pci NPU devices", "err", vfioErr,
				"impact", "no passthrough device is published until a scan succeeds")
			vfioDevices = nil
		}
		// rbln-smi runs only when sysfs shows an NPU the native driver could be
		// exposing. A VM-passthrough node has none (in VF mode its hosting PF
		// stays native but is not a compute endpoint) and no rbln-smi binary
		// either. An unreadable sysfs fails open into the rbln-smi path.

		var npuSkipped []skippedDevice

		if candidates, err := countNativeCandidates(ctx, sysfsRoot, nil); err != nil || candidates > 0 {
			npuDevices, npuSkipped, npuErr = enumerateNpuDevices(ctx, sysfsRoot, inventoryFn)
		} else {
			logger.Info("No NPU bound to the native driver, skipping rbln-smi", "vfioDeviceCount", len(vfioDevices))
		}
		if npuErr != nil {
			logger.Error("rbln-smi enumeration failed, starting without native devices", "err", npuErr,
				"impact", "native NPUs are not published until a device scan succeeds")
			npuDevices = nil
		}
		if len(npuDevices) == 0 && len(vfioDevices) == 0 {
			// The DaemonSet only lands on nodes labelled as having NPUs, so zero
			// devices of either kind means the label, the kernel driver and
			// reality disagree.
			logger.Warn("No NPU devices found on this node",
				"impact", "the published ResourceSlice will be empty and no pod can be scheduled here")
		}
		// Per-device detail is what answers "the slice shows N devices but the
		// node has M". Logged once here rather than in the enumeration, which
		// the scan loop repeats every tick.
		for _, d := range vfioDevices {
			logger.Debug("Enumerated vfio-pci NPU device",
				"device", d.Name,
				"productName", deviceStringAttr(d, "productName"),
				"pciDeviceID", deviceStringAttr(d, "pciDeviceID"),
				"pciBusID", deviceStringAttr(d, pciBusIDAttributeKey),
				"pcieRoot", deviceStringAttr(d, pcieRootAttributeKey),
				"iommuGroup", deviceIntAttr(d, iommuGroupAttributeKey),
				"numaNode", deviceIntAttr(d, numaNodeAttributeKey),
				"vf", deviceBoolAttr(d, vfAttributeKey))
		}
		logSkippedDevices(ctx, slices.Concat(npuSkipped, vfioSkipped))
		for _, d := range npuDevices {
			var memoryTotalBytes int64
			if capacity, ok := d.Capacity["memory"]; ok {
				memoryTotalBytes = capacity.Value.Value()
			}
			logger.Debug("Enumerated NPU device",
				"device", d.Name, "productName", deviceStringAttr(d, "productName"), "uuid", deviceStringAttr(d, "uuid"),
				"pciBusID", deviceStringAttr(d, pciBusIDAttributeKey), "pcieRoot", deviceStringAttr(d, pcieRootAttributeKey),
				"numaNode", deviceIntAttr(d, numaNodeAttributeKey),
				"firmwareVersion", deviceStringAttr(d, "firmwareVersion"), "driverVersion", deviceStringAttr(d, "driverVersion"),
				"memoryTotalBytes", memoryTotalBytes,
				"vf", deviceBoolAttr(d, vfAttributeKey), "partitionMode", deviceStringAttr(d, partitionModeAttributeKey),
				"parentPCIBusID", deviceStringAttr(d, parentPCIBusIDAttributeKey), "numVFs", deviceIntAttr(d, numVFsAttributeKey))
		}

	}
	cdi, err := NewCDIHandler(config.flags.cdiRoot, "npu")
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI handler: %w", err)
	}

	checkpointManager, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
	if err != nil {
		return nil, fmt.Errorf("unable to create checkpoint manager: %w", err)
	}

	state := &DeviceState{
		nodeName:                 config.flags.nodeName,
		cdi:                      cdi,
		checkpointManager:        checkpointManager,
		readIntent:               reader,
		bootID:                   config.bootID,
		rsdGroupFn:               prepareRSDGroup,
		rsdReleaseFn:             releaseRSDGroups,
		inventoryFn:              inventoryFn,
		npuDevices:               npuDevices,
		vfioDevices:              vfioDevices,
		sysfsPCIDevicesRoot:      sysfsRoot,
		sysfsRebellionsClassRoot: config.sysfsRebellionsClassRoot,
		// A startup failure is the first tick of a failing streak: the loop
		// then reports recovery instead of repeating the error.
		scan: scanStatus{npuFailing: npuErr != nil},
	}
	state.refreshDeviceHealth(ctx)
	state.rebuildResources()

	checkpoints, err := state.checkpointManager.ListCheckpoints()
	if err != nil {
		return nil, fmt.Errorf("unable to list checkpoints: %w", err)
	}

	if slices.Contains(checkpoints, DriverPluginCheckpointFile) {
		cp := newCheckpoint()
		if err := checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp); err != nil {
			return nil, err
		}
		return state, nil
	}

	checkpoint := newCheckpoint()
	if err := state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		return nil, fmt.Errorf("unable to sync to checkpoint: %w", err)
	}

	return state, nil
}

// Callers must hold the lock unless the state is not shared yet.
func (s *DeviceState) rebuildResources() {
	var devices []resourceapi.Device
	for _, d := range s.npuDevices {
		if !s.deviceHealth[d.Name].unhealthy {
			devices = append(devices, d)
		}
	}
	devices = append(devices, s.vfioDevices...)

	allocatable := make(AllocatableDevices, len(devices))
	for _, d := range devices {
		allocatable[d.Name] = d
	}

	s.allocatable = allocatable
	s.driverResources = resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			s.nodeName: {
				Slices: []resourceslice.Slice{
					{
						Devices: devices,
					},
				},
			},
		},
	}
}

func (s *DeviceState) DriverResources() resourceslice.DriverResources {
	s.Lock()
	defer s.Unlock()
	return s.driverResources
}

// deviceNameDelta returns the names present only in next (added), only in
// prev (removed), and in both with a different device (changed). The last
// list identifies firmware/driver version or topology attribute updates on
// an unchanged logical device; profile changes appear as added/removed names.
func deviceNameDelta(prev, next []resourceapi.Device) (added, removed, changed []string) {
	index := func(devices []resourceapi.Device) map[string]resourceapi.Device {
		byName := make(map[string]resourceapi.Device, len(devices))
		for _, d := range devices {
			byName[d.Name] = d
		}
		return byName
	}
	prevByName, nextByName := index(prev), index(next)
	added, removed, changed = []string{}, []string{}, []string{}
	for _, d := range next {
		p, ok := prevByName[d.Name]
		switch {
		case !ok:
			added = append(added, d.Name)
		case !equality.Semantic.DeepEqual(p, d):
			changed = append(changed, d.Name)
		}
	}
	for _, d := range prev {
		if _, ok := nextByName[d.Name]; !ok {
			removed = append(removed, d.Name)
		}
	}
	return added, removed, changed
}

func (s *DeviceState) Prepare(ctx context.Context, claim *resourceapi.ResourceClaim) (_ []*drapbv1.Device, err error) {
	s.Lock()
	defer s.Unlock()

	claimUID := string(claim.UID)
	checkpoint := newCheckpoint()
	if err := s.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		return nil, fmt.Errorf("unable to sync from checkpoint: %w", err)
	}
	preparedClaims := checkpoint.V1.PreparedClaims

	identity, err := s.claimIdentity(ctx, claim, preparedClaims[claimUID] != nil)
	if err != nil {
		return nil, err
	}
	if previous := preparedClaims[claimUID]; previous != nil {
		prior, known := checkpoint.identity(claimUID)
		reusable, err := s.canReuseClaim(claimUID, previous, identity, prior, known)
		if err != nil {
			return nil, err
		}
		if !known {
			if !reusable {
				return nil, fmt.Errorf("cannot prove legacy allocation %s without live runtime devices", claimUID)
			}
			if err := verifyLegacyGrant(ctx, previous, identity); err != nil {
				return nil, err
			}
		}
		if reusable {
			if _, err := s.claimIdentity(ctx, claim, true); err != nil {
				return nil, err
			}
			if !known {
				checkpoint.recordIdentity(claimUID, identity)
				if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
					return nil, err
				}
			}
			return previous.GetDevices(), nil
		}
	}

	preparedDevices, rsdBusIDs, err := s.prepareDevices(ctx, claim)
	// Kubelet unprepares a claim even when its Prepare never succeeded, but
	// Unprepare no-ops for a claim the checkpoint does not record. So any
	// failure from here on releases the RSD group this call created; a retry
	// regroups.
	defer func() {
		if err != nil && len(rsdBusIDs) > 0 {
			s.rollbackRSDGroups(ctx, rsdBusIDs)
		}
	}()
	if err != nil {
		return nil, fmt.Errorf("prepare failed: %w", err)
	}

	// Preparing an RSD group or waiting for device nodes can span a PCI
	// reconfiguration. Re-read the live assignment before publishing it.
	if _, err := s.claimIdentity(ctx, claim, false); err != nil {
		return nil, err
	}

	// Write the metadata before the CDI spec: the spec bind-mounts the
	// metadata files, so it must not reference paths that failed to
	// materialize. Any later failure rolls the metadata back by claim UID
	// (owner-marker scan) — metadata left behind by a failed Prepare would
	// otherwise never be collected, because Unprepare no-ops for claims the
	// checkpoint does not record.
	replay := preparedClaims[claimUID] != nil
	if s.claimHasVfioDevice(claim) {
		if err := writeKubeVirtMetadata(kubevirtMetadataBasePath, claim, s.allocatable); err != nil {
			if !replay {
				s.rollbackKubeVirtMetadata(ctx, claimUID)
			}
			return nil, fmt.Errorf("unable to write KubeVirt device metadata: %w", err)
		}
	}

	if err = s.cdi.CreateClaimSpecFile(ctx, claimUID, preparedDevices); err != nil {
		if !replay {
			s.rollbackKubeVirtMetadata(ctx, claimUID)
		}
		return nil, fmt.Errorf("unable to create CDI spec file for claim: %w", err)
	}

	checkpoint.recordIdentity(claimUID, identity)
	preparedClaims[claimUID] = preparedDevices
	if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		if !replay {
			s.rollbackKubeVirtMetadata(ctx, claimUID)
		}
		return nil, fmt.Errorf("unable to sync to checkpoint: %w", err)
	}

	return preparedClaims[claimUID].GetDevices(), nil
}

// rollbackRSDGroups returns the NPUs of a failed Prepare to the default RSD
// group. Like the metadata rollback, its own failure is only logged; the
// prepare error is what the caller returns.
func (s *DeviceState) rollbackRSDGroups(ctx context.Context, busIDs []string) {
	if _, err := s.rsdReleaseFn(ctx, busIDs); err != nil {
		logging.FromContext(ctx).Warn("Failed to release RSD group after prepare failure",
			"err", err, "busIDs", busIDs,
			"impact", "these NPUs stay out of the default RSD group until they are prepared again or the driver reloads")
	}
}

// rollbackKubeVirtMetadata removes whatever metadata a failed Prepare left
// behind. The prepare error itself is what the caller returns and logs; the
// rollback failure is only logged here because nothing else would mention it,
// and the leftover directory blocks a later claim with the same name.
func (s *DeviceState) rollbackKubeVirtMetadata(ctx context.Context, claimUID string) {
	if err := removeKubeVirtMetadataForClaim(kubevirtMetadataBasePath, claimUID); err != nil {
		logging.FromContext(ctx).Warn("Failed to roll back KubeVirt device metadata after prepare failure",
			"err", err,
			"impact", "a later claim with the same name on this node fails to prepare until the directory is removed")
	}
}

// Callers must hold the lock.
func (s *DeviceState) claimHasVfioDevice(claim *resourceapi.ResourceClaim) bool {
	if claim.Status.Allocation == nil {
		return false
	}
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}
		if device, ok := s.allocatable[result.Device]; ok && isVfioDevice(device) {
			return true
		}
	}
	return false
}

func (s *DeviceState) Unprepare(ctx context.Context, claimUID string) error {
	s.Lock()
	defer s.Unlock()

	logger := logging.FromContext(ctx)

	checkpoint := newCheckpoint()
	if err := s.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		return fmt.Errorf("unable to sync from checkpoint: %w", err)
	}
	preparedClaims := checkpoint.V1.PreparedClaims

	if preparedClaims[claimUID] == nil {
		// A legitimate no-op, but a silent one leaves an operator chasing
		// leaked device nodes with no evidence either way.
		logger.Debug("No prepared state for claim, nothing to unprepare")
		return nil
	}

	// Captured before the delete below, so the record can name what was torn
	// down. Prepare logs the device names it injected; without the same names
	// here an operator cannot reconcile the two halves of a claim's lifecycle.
	deviceNames := preparedClaims[claimUID].GetDeviceNames()

	if err := s.unprepareDevices(ctx, preparedClaims[claimUID]); err != nil {
		return fmt.Errorf("unprepare failed: %w", err)
	}

	err := s.cdi.DeleteClaimSpecFile(ctx, claimUID)
	if err != nil {
		return fmt.Errorf("unable to delete CDI spec file for claim: %w", err)
	}

	if err := removeKubeVirtMetadataForClaim(kubevirtMetadataBasePath, claimUID); err != nil {
		return fmt.Errorf("unable to remove KubeVirt device metadata: %w", err)
	}

	delete(preparedClaims, claimUID)
	if checkpoint.V2 != nil {
		delete(checkpoint.V2.Identities, claimUID)
	}
	if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		return fmt.Errorf("unable to sync to checkpoint: %w", err)
	}

	logger.Info("Unprepared devices for claim", "devices", deviceNames)
	return nil
}

// prepareDevices builds the claim's CDI edits. It also returns the bus IDs of
// the native NPUs it put in an RSD group, from the group call on and with an
// error too, so a failed Prepare can release that group.
func (s *DeviceState) prepareDevices(ctx context.Context, claim *resourceapi.ResourceClaim) (PreparedDevices, []string, error) {
	logger := logging.FromContext(ctx)

	if claim.Status.Allocation == nil {
		return nil, nil, fmt.Errorf("claim not yet allocated")
	}

	var results []*resourceapi.DeviceRequestAllocationResult
	for i := range claim.Status.Allocation.Devices.Results {
		result := &claim.Status.Allocation.Devices.Results[i]
		if result.Driver != consts.DriverName {
			continue
		}
		allocated, exists := s.allocatable[result.Device]
		if !exists {
			return nil, nil, fmt.Errorf("requested device is not allocatable: %v", result.Device)
		}
		if result.Pool != s.nodeName {
			return nil, nil, fmt.Errorf("allocated pool %q does not match this node %q", result.Pool, s.nodeName)
		}
		if err := validateAllocatedDevice(ctx, s.sysfsPCIDevicesRoot, allocated); err != nil {
			return nil, nil, fmt.Errorf("allocated device %s is unavailable: %w", result.Device, err)
		}
		// Recheck before any CDI/RSD side effects: status may have changed
		// since the last scan, or periodic scanning may be disabled.
		if !isVfioDevice(allocated) {
			health := s.checkDeviceHealth(ctx, allocated)
			if health.unhealthy {
				return nil, nil, fmt.Errorf("allocated device %s is unhealthy: %s", result.Device, health.status)
			}
		}
		results = append(results, result)
	}

	// RSD groups only exist for devices driven by the rebellions kernel driver.
	var npuBusIDs []string
	for _, result := range results {
		device := s.allocatable[result.Device]
		if isVfioDevice(device) {
			continue
		}
		busID, err := devicePCIBusID(device)
		if err != nil {
			return nil, nil, err
		}
		npuBusIDs = append(npuBusIDs, busID)
	}

	// Keep RSD member numbering stable regardless of allocation result order.
	slices.Sort(npuBusIDs)
	hostRsdPath := ""
	var rdsNodes []*cdispec.DeviceNode
	if len(npuBusIDs) > 0 {
		// Native devices and the toolkit can appear after startup. A failed
		// runtime read fails this Prepare; kubelet retries when it is ready.
		if err := s.cdi.CreateCommonSpecFile(ctx); err != nil {
			return nil, nil, fmt.Errorf("create common CDI spec: %w", err)
		}
		var err error
		hostRsdPath, err = s.rsdGroupFn(ctx, npuBusIDs)
		if err != nil {
			return nil, npuBusIDs, fmt.Errorf("prepare RSD group for %v: %w", npuBusIDs, err)
		}
		if hostRsdPath == "" {
			return nil, npuBusIDs, fmt.Errorf("RSD group preparation returned no device path for %v", npuBusIDs)
		}
		logger.Info("Prepared RSD group device", "hostRsdPath", hostRsdPath, "busIDs", npuBusIDs)

		// RDS, like the RSD group, only exists for devices driven by the
		// rebellions kernel driver; a passthrough-only claim never needs it.
		rdsNodes, err = s.cdi.getRDSDeviceNodes()
		if err != nil {
			logger.Warn("Reading RDS CDI spec failed, continuing without RDS", "err", err)
		}
	}

	// Metadata is per request: mount its files once, on the request's first
	// vfio device, instead of duplicating them on every device.
	metadataMounted := map[string]bool{}

	var preparedDevices PreparedDevices
	rdsInjected := false
	for _, result := range results {
		var edits *cdispec.ContainerEdits
		var err error

		vfio := isVfioDevice(s.allocatable[result.Device])
		if vfio {
			var metadataMounts []*cdispec.Mount
			if requestName := kubevirtMetadataRequestName(result); !metadataMounted[requestName] {
				metadataMounts = kubevirtMetadataMounts(kubevirtMetadataBasePath, claim, requestName)
				metadataMounted[requestName] = true
			}
			edits, err = vfioContainerEdits(ctx, s.allocatable[result.Device], metadataMounts)
		} else {
			edits, err = s.applyConfig(ctx, result.Device, hostRsdPath)
		}
		if err != nil {
			return nil, npuBusIDs, err
		}

		// RDS is a claim-scoped shared device (like /dev/rsd0); inject it once,
		// and only for devices driven by the rebellions kernel driver.
		if !vfio && !rdsInjected {
			edits.DeviceNodes = append(edits.DeviceNodes, rdsNodes...)
			rdsInjected = true
		}

		device := &PreparedDevice{
			Device: drapbv1.Device{
				RequestNames: []string{result.Request},
				PoolName:     result.Pool,
				DeviceName:   result.Device,
				CdiDeviceIds: s.cdi.GetClaimDevices(string(claim.UID), []string{result.Device}, !vfio),
			},
			ContainerEdits: &cdiapi.ContainerEdits{ContainerEdits: edits},
		}
		preparedDevices = append(preparedDevices, device)
	}

	return preparedDevices, npuBusIDs, nil
}

// unprepareDevices returns the claim's native NPUs to the default RSD group.
// Kubelet unprepares only after every pod on this node that uses the claim is
// gone, and the claim holds these devices exclusively until then, so any
// private group holding them is this claim's. A failure keeps the claim in the
// checkpoint and kubelet retries the unprepare.
//
// The checkpoint stores device names only (CheckpointV1 cannot grow a field),
// so the bus IDs come from the current inventory. A device the inventory no
// longer lists is skipped; prepare's ReplaceIntersectingGroups still replaces
// its group when the device is allocated again.
func (s *DeviceState) unprepareDevices(ctx context.Context, devices PreparedDevices) error {
	logger := logging.FromContext(ctx)
	native := make(map[string]resourceapi.Device, len(s.npuDevices))
	for _, d := range s.npuDevices {
		native[d.Name] = d
	}
	var busIDs []string
	for _, pd := range devices {
		d, ok := native[pd.DeviceName]
		if !ok {
			if !slices.ContainsFunc(s.vfioDevices, func(v resourceapi.Device) bool { return v.Name == pd.DeviceName }) {
				logger.Warn("Prepared device is no longer in the inventory, not releasing its RSD group",
					"device", pd.DeviceName,
					"impact", "its functions stay out of the default RSD group until the device is allocated again or the driver reloads")
			}
			continue
		}
		busID, err := devicePCIBusID(d)
		if err != nil {
			return err
		}
		busIDs = append(busIDs, busID)
	}
	if len(busIDs) == 0 {
		return nil
	}
	released, err := s.rsdReleaseFn(ctx, busIDs)
	if err != nil {
		return fmt.Errorf("release RSD groups for %v: %w", busIDs, err)
	}
	if len(released) > 0 {
		logger.Info("Released RSD groups", "groups", released, "busIDs", busIDs)
	}
	return nil
}

func newDeviceNode(ctx context.Context, containerPath, hostPath string) (*cdispec.DeviceNode, error) {
	if _, err := waitForDeviceNode(ctx, hostPath); err != nil {
		return nil, fmt.Errorf("stat device %q: %w", hostPath, err)
	}
	return &cdispec.DeviceNode{
		Path:     containerPath,
		HostPath: hostPath,
	}, nil
}

// waitForDeviceNode polls because a freshly created RSD group node can lag the
// call that created it. The wait is logged so a multi-second stall in prepare is
// attributable; the timeout error itself is not logged here, it is returned and
// logged once at the driver boundary with the claim attached.
func waitForDeviceNode(ctx context.Context, hostPath string) (os.FileInfo, error) {
	deadline := time.Now().Add(deviceNodePollTimeout)
	started := time.Now()
	waited := false
	for {
		fi, err := os.Stat(hostPath)
		if err == nil {
			if waited {
				logging.FromContext(ctx).Debug("Device node appeared",
					"hostPath", hostPath, "waited", time.Since(started).String())
			}
			return fi, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		if !waited {
			waited = true
			logging.FromContext(ctx).Debug("Waiting for device node to appear",
				"hostPath", hostPath, "timeout", deviceNodePollTimeout.String())
		}
		time.Sleep(deviceNodePollInterval)
	}
}

// applyConfig requires a non-empty RSD path validated by prepareDevices.
func (s *DeviceState) applyConfig(ctx context.Context, deviceName, hostRsdPath string) (*cdispec.ContainerEdits, error) {
	edits := &cdispec.ContainerEdits{}
	rsdNode, err := newDeviceNode(ctx, "/dev/rsd0", hostRsdPath)
	if err != nil {
		return nil, fmt.Errorf("rsd device node: %w", err)
	}
	edits.DeviceNodes = append(edits.DeviceNodes, rsdNode)
	allocatable, ok := s.allocatable[deviceName]
	if !ok {
		return nil, fmt.Errorf("allocatable device %q not found", deviceName)
	}
	nodeName := deviceStringAttr(allocatable, deviceNodeNameAttributeKey)
	if nodeName == "" || nodeName == "." || nodeName == ".." || filepath.Base(nodeName) != nodeName {
		return nil, fmt.Errorf("invalid native device node name %q for %s", nodeName, deviceName)
	}
	address, err := devicePCIBusID(allocatable)
	if err != nil {
		return nil, err
	}
	resolve := s.resolveNodes
	if resolve == nil {
		resolve = nativeSystemNodes
	}
	nodes, err := resolve(ctx, address)
	if err != nil {
		return nil, err
	}
	for _, node := range nodes {
		nativeNode, err := newDeviceNode(ctx, node.Path, node.HostPath)
		if err != nil {
			return nil, err
		}
		edits.DeviceNodes = append(edits.DeviceNodes, nativeNode)
	}

	return edits, nil
}

func devicePCIBusID(device resourceapi.Device) (string, error) {
	attr, ok := device.Attributes[pciBusIDAttributeKey]
	if !ok || attr.StringValue == nil || *attr.StringValue == "" {
		return "", fmt.Errorf("allocatable device %q is missing attribute %s", device.Name, pciBusIDAttributeKey)
	}
	return *attr.StringValue, nil
}

// deviceStringAttr, deviceIntAttr and deviceBoolAttr unwrap an attribute for
// logging. The typed values are pointers, which the text handler would render
// as addresses; nil stands for "unset" so the key still appears in the record.
func deviceStringAttr(device resourceapi.Device, key resourceapi.QualifiedName) string {
	if attr, ok := device.Attributes[key]; ok && attr.StringValue != nil {
		return *attr.StringValue
	}
	return ""
}

func deviceIntAttr(device resourceapi.Device, key resourceapi.QualifiedName) any {
	if attr, ok := device.Attributes[key]; ok && attr.IntValue != nil {
		return *attr.IntValue
	}
	return nil
}

func deviceBoolAttr(device resourceapi.Device, key resourceapi.QualifiedName) any {
	if attr, ok := device.Attributes[key]; ok && attr.BoolValue != nil {
		return *attr.BoolValue
	}
	return nil
}

// setNumaNodeAttr adds the numaNode attribute for a device, or reports why it
// could not. Dropping it silently degrades topology-aware allocation with no
// way to tell from the outside that the device lost its NUMA affinity. The
// value is mirrored under the DraNet key so one claim can matchAttribute NPUs
// with NICs/CPUs published by other drivers.
func setNumaNodeAttr(ctx context.Context, attrs map[resourceapi.QualifiedName]resourceapi.DeviceAttribute, deviceName, numaNode string) {
	if numaNode == "" {
		return
	}
	// rbln-smi prints "N/A" where sysfs reports -1.
	noAffinity := numaNode == "N/A"
	v, err := strconv.ParseInt(numaNode, 10, 64)
	if err != nil && !noAffinity {
		logging.FromContext(ctx).Warn("Ignoring unparseable NUMA node",
			"device", deviceName, "numaNode", numaNode, "err", err,
			"impact", "device published without a numaNode attribute")
		return
	}
	if noAffinity || v < 0 {
		// A device without NUMA affinity (single-socket hosts, or firmware
		// that does not expose it). The standard attribute is omitted rather
		// than published as -1, which no CPU or NIC device would match.
		// Expected on such hosts, so debug rather than warn.
		logging.FromContext(ctx).Debug("Device reports no NUMA affinity, omitting numaNode attribute",
			"device", deviceName, "numaNode", numaNode)
		return
	}
	attrs[numaNodeAttributeKey] = resourceapi.DeviceAttribute{IntValue: ptr.To(v)}
	attrs[dranetNumaNodeAttributeKey] = resourceapi.DeviceAttribute{IntValue: ptr.To(v)}
}

// setPCIERootAttr adds the standard pcieRoot attribute ("pci<domain>:<bus>",
// KEP-4381) resolved from sysfs, or reports why it could not. It is derived
// in-driver for npu and vfio devices alike so both enumerations agree and
// cross-driver matchAttribute with DraNet NICs works. Returns the value set,
// or "" when none was.
func setPCIERootAttr(ctx context.Context, attrs map[resourceapi.QualifiedName]resourceapi.DeviceAttribute, deviceName, sysfsRoot, busID string) string {
	pcieRoot, err := resolvePCIERootID(ctx, sysfsRoot, busID)
	if err == nil && pcieRoot == "" {
		err = errors.New("no pci<domain>:<bus> segment in the device path")
	}
	if err != nil {
		logging.FromContext(ctx).Warn("Ignoring unresolvable PCIe root",
			"device", deviceName, "pciBusID", busID, "err", err,
			"impact", "device published without a pcieRoot attribute")
		return ""
	}
	attrs[pcieRootAttributeKey] = resourceapi.DeviceAttribute{StringValue: ptr.To(pcieRoot)}
	return pcieRoot
}

func enumerateNpuDevices(ctx context.Context, sysfsRoot string, inventory inventoryFunc) ([]resourceapi.Device, []skippedDevice, error) {
	devs, err := inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	return npuDevicesFromInventory(ctx, sysfsRoot, devs)
}

// npuDevicesFromInventory converts an rbln-smi inventory into publishable
// devices. It runs on every scan tick, so it does not log; entries it drops
// come back as skippedDevice for the caller to report when that is news.
func npuDevicesFromInventory(ctx context.Context, sysfsRoot string, devs []device.Device) ([]resourceapi.Device, []skippedDevice, error) {
	var devices []resourceapi.Device
	var skipped []skippedDevice
	for _, d := range devs {
		machine, err := systemHost(sysfsRoot)
		if err != nil {
			return nil, nil, err
		}
		observed, err := machine.GetDevice(ctx, d.PCIBusID)
		if err != nil {
			if errors.Is(err, system.ErrDeviceNotFound) {
				skipped = append(skipped, skippedDevice{name: d.Name, pciBusID: d.PCIBusID, err: err})
				continue
			}
			return nil, nil, err
		}
		if !observed.DriverKnown {
			return nil, nil, system.IssuesError(observed.Issues)
		}
		driver := observed.Driver
		if driver != nativePCIDriverName {
			continue
		}
		sriov, err := probeSRIOV(ctx, sysfsRoot, d.PCIBusID)
		if err != nil {
			if !errors.Is(err, errUnsupportedDevice) {
				return nil, nil, err
			}
			skipped = append(skipped, skippedDevice{name: d.Name, pciBusID: d.PCIBusID, err: err})
			continue
		}
		if sriov.isHostingPF() {
			skipped = append(skipped, skippedDevice{name: d.Name, pciBusID: d.PCIBusID, sriov: sriov})
			continue
		}
		deviceType := deviceTypeNpu
		if sriov.isVF() {
			deviceType = deviceTypeNpuVF
		}
		attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNodeNameAttributeKey: {StringValue: ptr.To(d.Name)},
			deviceTypeAttributeKey: {
				StringValue: ptr.To(deviceType),
			},
			"productName": {
				StringValue: ptr.To(d.ProductName),
			},
			"sid": {
				StringValue: ptr.To(d.SID),
			},
			"uuid": {
				StringValue: ptr.To(d.UUID),
			},
			"pciDeviceID": {
				StringValue: ptr.To(d.PCIDeviceID),
			},
			pciBusIDAttributeKey: {
				StringValue: ptr.To(d.PCIBusID),
			},
			"pciLinkSpeed": {
				StringValue: ptr.To(d.PCILinkSpeed),
			},
			"pciLinkWidth": {
				StringValue: ptr.To(d.PCILinkWidth),
			},
			"firmwareVersion": {
				StringValue: ptr.To(d.FirmwareVersion),
			},
			"driverVersion": {
				StringValue: ptr.To(d.KMDVersion),
			},
		}
		sriov.setAttributes(attrs)
		setNumaNodeAttr(ctx, attrs, d.Name, d.PCINumaNode)
		setPCIERootAttr(ctx, attrs, d.Name, sysfsRoot, d.PCIBusID)
		device := resourceapi.Device{
			Name:       sriov.deviceName(d.Name),
			Attributes: attrs,
		}
		if d.MemoryTotalBytes > 0 {
			device.Capacity = map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
				"memory": {
					Value: *resource.NewQuantity(d.MemoryTotalBytes, resource.BinarySI),
				},
			}
		}
		devices = append(devices, device)
	}

	return devices, skipped, nil
}
