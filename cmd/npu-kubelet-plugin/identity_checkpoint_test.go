package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestIdentityCheckpointRollForwardAndBack(t *testing.T) {
	golden, err := os.ReadFile("testdata/pre-migration-checkpoint.json")
	if err != nil {
		t.Fatal(err)
	}
	cp := newCheckpoint()
	if err = cp.UnmarshalCheckpoint(golden); err != nil {
		t.Fatal(err)
	}
	const uid = "legacy-claim-uid"
	id := claimIdentity{BootID: "first", Devices: map[string]physicalDevice{"rbln1": {Address: "0000:01:00.0", Profile: "none", Type: "npu"}}}
	state := newTestState(t)
	cp.recordIdentity(uid, id)
	if err := state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp); err != nil {
		t.Fatal(err)
	}
	disk := newCheckpoint()
	if err = state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, disk); err != nil {
		t.Fatal(err)
	}
	prior, ok := disk.identity(uid)
	if !ok || prior.BootID != id.BootID {
		t.Fatalf("identity lost on checkpoint round trip: %+v", prior)
	}
	data, err := disk.MarshalCheckpoint()
	if err != nil {
		t.Fatal(err)
	}
	// A released reader ignores the v2 property and checks its V1 projection.
	var old struct {
		Checksum uint64        `json:"checksum"`
		V1       *CheckpointV1 `json:"v1,omitempty"`
	}
	if err = json.Unmarshal(data, &old); err != nil {
		t.Fatal(err)
	}
	rewritten, err := json.Marshal(old)
	if err != nil || !bytes.Equal(rewritten, golden) {
		t.Fatalf("V1 rollback wire data changed: %s %v", rewritten, err)
	}
	if err = disk.UnmarshalCheckpoint(rewritten); err != nil {
		t.Fatal(err)
	}
	if err = disk.VerifyChecksum(); err != nil {
		t.Fatal(err)
	}
	if _, known := disk.identity(uid); known {
		t.Fatal("V1 rewrite retained a stale V2 identity")
	}
	if err = disk.UnmarshalCheckpoint(bytes.Replace(data, []byte("0000:01:00.0"), []byte("0000:02:00.0"), 1)); err != nil {
		t.Fatal(err)
	}
	if disk.VerifyChecksum() == nil {
		t.Fatal("accepted modified V2 identity")
	}
}

func TestPrepareStoresIdentityInCheckpoint(t *testing.T) {
	state := prepareStateFor(t, "/dev/null")
	claim := allocatedClaim()
	if _, err := state.Prepare(t.Context(), claim); err != nil {
		t.Fatal(err)
	}
	cp := newCheckpoint()
	if err := state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp); err != nil {
		t.Fatal(err)
	}
	uid := string(claim.UID)
	id, ok := cp.identity(uid)
	if !ok {
		t.Fatal("missing physical identity")
	}
	for n, d := range id.Devices {
		d.Address = "0000:ff:1e.5"
		id.Devices[n] = d
	}
	cp.recordIdentity(uid, id)
	if err := state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp); err != nil {
		t.Fatal(err)
	}
	if _, err := state.Prepare(t.Context(), claim); err == nil {
		t.Fatal("accepted different physical device")
	}
	if err := state.Unprepare(t.Context(), uid); err != nil {
		t.Fatal(err)
	}
	if err := state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp); err != nil {
		t.Fatal(err)
	}
	if _, ok := cp.identity(uid); ok || len(cp.V1.PreparedClaims) != 0 {
		t.Fatal("partial unprepare checkpoint")
	}
}
