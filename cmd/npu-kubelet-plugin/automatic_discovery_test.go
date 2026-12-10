package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
)

func TestDiscoveryUsesExistingLabels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
		w, p   string
		bad    bool
	}{
		{"standalone", nil, "", "", false},
		{"DCM disabled", map[string]string{"rebellions.ai/npu.deploy.device-config-manager": "false"}, "", "", false},
		{"VM policy default", map[string]string{"rebellions.ai/npu.deploy.device-config-manager": "true", "rebellions.ai/npu.deploy.sandbox-device-plugin": "true"}, "vm-passthrough", "pf", false},
		{"explicit VF profile", map[string]string{"rebellions.ai/npu.deploy.device-config-manager": "true", "rebellions.ai/npu.workload.config": "container", "rebellions.ai/npu.partition": "vf1"}, "container", "vf1", false},
		{"unresolved workload", map[string]string{"rebellions.ai/npu.deploy.device-config-manager": "true"}, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := desiredFromLabels(tc.labels)
			if (err != nil) != tc.bad || s.Workload != tc.w || s.Default != tc.p {
				t.Fatalf("intent=%+v err=%v", s, err)
			}
		})
	}
}

func TestRegisterWithNoDevicesAndNoDCM(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real kubelet plugin registration uses Linux boot ID")
	}
	// Use short UNIX socket paths.
	root, err := os.MkdirTemp("", "rbln-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cfg := &Config{flags: &Flags{nodeName: "empty", kubeletRegistrarDirectoryPath: filepath.Join(root, "reg"), kubeletPluginsDirectoryPath: filepath.Join(root, "plugins"), cdiRoot: filepath.Join(root, "cdi")}, sysfsPCIDevicesRoot: filepath.Join(root, "pci"), coreclient: fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "empty", UID: types.UID("node-uid")}}), cancelMainCtx: cancel}
	for _, dir := range []string{cfg.flags.kubeletRegistrarDirectoryPath, cfg.DriverPluginPath(), cfg.flags.cdiRoot, cfg.sysfsPCIDevicesRoot} {
		if err = os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	d, err := NewDriver(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(nil); _ = d.Shutdown() }()
	if _, err := os.Stat(filepath.Join(cfg.DriverPluginPath(), "dra.sock")); err != nil {
		t.Fatal(err)
	}
	results, err := d.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{{NamespacedName: types.NamespacedName{Namespace: "default", Name: "released"}, UID: "old-uid"}})
	if err != nil || results["old-uid"] != nil {
		t.Fatalf("Unprepare=%v %v", results, err)
	}
}

func TestMaintenanceFencesPrepareWithoutHidingLiveDevice(t *testing.T) {
	s := prepareStateFor(t, "/dev/null")
	intent, err := desiredFromLabels(map[string]string{"rebellions.ai/npu.deploy.device-config-manager": "paused-for-driver-upgrade", "rebellions.ai/npu.deploy.device-plugin": "true"})
	if err != nil || !intent.maintenance {
		t.Fatalf("missing maintenance fence: %+v %v", intent, err)
	}
	s.readIntent = func(context.Context) (deviceIntent, error) { return intent, nil }
	s.npuDevices = []resourcev1.Device{s.allocatable["null"]}
	s.rebuildResources()
	v := s.advertisedFor(t.Context(), s.DriverResources(), intent)
	if len(v.Pools[s.nodeName].Slices[0].Devices) != 1 {
		t.Fatal("active PCI vanished during maintenance")
	}
	if _, err = s.Prepare(t.Context(), allocatedClaim()); err == nil {
		t.Fatal("maintenance accepted Prepare")
	}
}

func TestScanReassertsUnchangedPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	root := t.TempDir()
	cfg := &Config{flags: &Flags{nodeName: "empty", cdiRoot: filepath.Join(root, "cdi"), kubeletPluginsDirectoryPath: filepath.Join(root, "plugins")}, sysfsPCIDevicesRoot: t.TempDir(), coreclient: fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "empty"}})}
	if err := os.MkdirAll(cfg.DriverPluginPath(), 0755); err != nil {
		t.Fatal(err)
	}
	s, err := NewDeviceState(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	d := driver{state: s}
	calls := 0
	d.runManagedScan(ctx, time.Millisecond, func(_ context.Context, r resourceslice.DriverResources) error {
		if _, ok := r.Pools["empty"]; !ok {
			t.Fatal("missing node pool")
		}
		calls++
		if calls == 3 {
			cancel()
		}
		return nil
	})
	if calls < 3 {
		t.Fatalf("unchanged pool published %d times", calls)
	}
}
