package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/dynamic-resource-allocation/resourceslice"
)

type deviceIntent struct {
	maintenance bool
	Workload    string         `json:"workload"`
	Default     string         `json:"default"`
	Overrides   map[int]string `json:"overrides,omitempty"`
}

func newIntentReader(cfg *Config) func(context.Context) (deviceIntent, error) {
	if cfg.coreclient == nil {
		return nil
	}
	return func(ctx context.Context) (deviceIntent, error) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		node, err := cfg.coreclient.CoreV1().Nodes().Get(ctx, cfg.flags.nodeName, metav1.GetOptions{})
		if err != nil {
			return deviceIntent{}, err
		}
		return desiredFromLabels(node.Labels)
	}
}

// With no device manager, physical discovery is authoritative. An explicit
// workload label wins over the existing deployment labels set by the operator.
func desiredFromLabels(labels map[string]string) (deviceIntent, error) {
	switch labels["rebellions.ai/npu.deploy.device-config-manager"] {
	case "", "false":
		return deviceIntent{}, nil
	case "true", "paused-for-driver-upgrade":
	default:
		return deviceIntent{}, fmt.Errorf("device configuration is paused")
	}
	w, ok := labels["rebellions.ai/npu.workload.config"]
	if !ok {
		_, vm := labels["rebellions.ai/npu.deploy.sandbox-device-plugin"]
		_, native := labels["rebellions.ai/npu.deploy.device-plugin"]
		if vm == native {
			return deviceIntent{}, fmt.Errorf("waiting for resolved node workload labels")
		}
		w = "container"
		if vm {
			w = "vm-passthrough"
		}
	}
	p, ok := labels["rebellions.ai/npu.partition"]
	if !ok {
		p = "pf"
	}
	intent := deviceIntent{Workload: w, Default: p, maintenance: labels["rebellions.ai/npu.deploy.device-config-manager"] == "paused-for-driver-upgrade"}
	if (w != "container" && w != "vm-passthrough") || !validProfile(p) {
		return intent, fmt.Errorf("invalid node workload %q or profile %q", w, p)
	}
	for k, v := range labels {
		suffix, ok := strings.CutPrefix(k, "rebellions.ai/npu.partition.")
		if !ok {
			continue
		}
		i, err := strconv.Atoi(suffix)
		if err != nil || i < 0 || strconv.Itoa(i) != suffix || !validProfile(v) || v == p || (w == "vm-passthrough" && (p == "pf") != (v == "pf")) {
			continue
		}
		if intent.Overrides == nil {
			intent.Overrides = map[int]string{}
		}
		intent.Overrides[i] = v
	}
	return intent, nil
}

func validProfile(p string) bool { return p == "pf" || p == "vf1" || p == "vf4" }

func identityOf(dev resourcev1.Device) physicalDevice {
	return physicalDevice{Address: deviceStringAttr(dev, pciBusIDAttributeKey), Parent: deviceStringAttr(dev, parentPCIBusIDAttributeKey), Profile: deviceStringAttr(dev, partitionModeAttributeKey), Type: deviceStringAttr(dev, deviceTypeAttributeKey)}
}
func (d physicalDevice) pf() string {
	if d.Parent != "" {
		return d.Parent
	}
	return d.Address
}

func (s *DeviceState) permitted(ctx context.Context, intent deviceIntent, d physicalDevice) bool {
	if intent.Workload == "" {
		return true
	}
	profile := intent.Default
	if len(intent.Overrides) > 0 {
		c, err := systemHost(s.sysfsPCIDevicesRoot)
		if err != nil {
			return false
		}
		pf, err := c.NativePF(ctx, d.pf())
		if err != nil {
			return false
		}
		if override, ok := intent.Overrides[int(pf.Index)]; ok {
			profile = override
		}
	}
	typ := deviceTypeNpu
	if profile == "pf" {
		profile = "none"
	} else {
		typ = deviceTypeNpuVF
	}
	if intent.Workload == "vm-passthrough" {
		typ = deviceTypeVfio
	}
	return d.Profile == profile && d.Type == typ && (d.Parent == "") == (profile == "none")
}

func (s *DeviceState) advertised(ctx context.Context, resources resourceslice.DriverResources) (resourceslice.DriverResources, error) {
	intent, err := s.readIntent(ctx)
	if err != nil {
		return emptyResources(s.nodeName), err
	}
	return s.advertisedFor(ctx, resources, intent), nil
}
func (s *DeviceState) advertisedFor(ctx context.Context, resources resourceslice.DriverResources, intent deviceIntent) resourceslice.DriverResources {
	view := resources.DeepCopy()
	for name, pool := range view.Pools {
		for i := range pool.Slices {
			pool.Slices[i].Devices = slices.DeleteFunc(pool.Slices[i].Devices, func(d resourcev1.Device) bool {
				return !s.permitted(ctx, intent, identityOf(d))
			})
		}
		view.Pools[name] = pool
	}
	return *view
}
func emptyResources(node string) resourceslice.DriverResources {
	return resourceslice.DriverResources{Pools: map[string]resourceslice.Pool{node: {Slices: []resourceslice.Slice{{}}}}}
}
