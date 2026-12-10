package main

import (
	"encoding/json"
	"fmt"

	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"
)

type Checkpoint struct {
	Checksum checksum.Checksum `json:"checksum"`
	V1       *CheckpointV1     `json:"v1,omitempty"`
	V2       *CheckpointV2     `json:"v2,omitempty"`
}

// The legacy checksum covers the exact V1 projection. A separate checksum
// binds the identities to both that projection and their contents.
type CheckpointV2 struct {
	Checksum   checksum.Checksum        `json:"checksum"`
	Identities map[string]claimIdentity `json:"identities"`
}

func (cp *Checkpoint) identity(uid string) (claimIdentity, bool) {
	if cp.V2 == nil {
		return claimIdentity{}, false
	}
	id, ok := cp.V2.Identities[uid]
	return id, ok
}

func (cp *Checkpoint) recordIdentity(uid string, id claimIdentity) {
	if cp.V2 == nil {
		cp.V2 = &CheckpointV2{}
	}
	if cp.V2.Identities == nil {
		cp.V2.Identities = make(map[string]claimIdentity)
	}
	cp.V2.Identities[uid] = id
}

// CheckpointV1 must keep exactly this field set: the checksum is computed
// over the marshaled struct, so adding a field breaks checksum verification
// for the version being rolled back to. KubeVirt metadata cleanup
// deliberately does NOT live here — Unprepare discovers the directories to
// remove by scanning the on-disk owner markers instead (kubevirt_metadata.go).
type CheckpointV1 struct {
	PreparedClaims PreparedClaims `json:"preparedClaims,omitempty"`
}

func newCheckpoint() *Checkpoint {
	pc := &Checkpoint{
		Checksum: 0,
		V1: &CheckpointV1{
			PreparedClaims: make(PreparedClaims),
		},
	}
	return pc
}

func (cp *Checkpoint) projection() ([]byte, error) {
	return json.Marshal(Checkpoint{V1: cp.V1})
}

func (cp *Checkpoint) identityPayload() ([]byte, error) {
	return json.Marshal(struct {
		V1Checksum checksum.Checksum
		Identities map[string]claimIdentity
	}{cp.Checksum, cp.V2.Identities})
}

func (cp *Checkpoint) MarshalCheckpoint() ([]byte, error) {
	raw, err := cp.projection()
	if err != nil {
		return nil, err
	}
	cp.Checksum = checksum.New(raw)
	if cp.V2 != nil {
		raw, err = cp.identityPayload()
		if err != nil {
			return nil, err
		}
		cp.V2.Checksum = checksum.New(raw)
	}
	return json.Marshal(cp)
}

func (cp *Checkpoint) UnmarshalCheckpoint(data []byte) error {
	decoded := newCheckpoint()
	if err := json.Unmarshal(data, decoded); err != nil {
		return err
	}
	if decoded.V1 == nil {
		return fmt.Errorf("missing V1 checkpoint")
	}
	*cp = *decoded
	return nil
}

func (cp *Checkpoint) VerifyChecksum() error {
	raw, err := cp.projection()
	if err != nil {
		return err
	}
	if err = cp.Checksum.Verify(raw); err != nil {
		return err
	}
	if cp.V2 != nil {
		raw, err = cp.identityPayload()
		if err != nil {
			return err
		}
		return cp.V2.Checksum.Verify(raw)
	}
	return nil
}
