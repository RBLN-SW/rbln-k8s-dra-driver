package main

import (
	"context"

	host "github.com/rbln-sw/rblnlib-go/pkg/host/v1"
	smi "github.com/rbln-sw/rblnlib-go/pkg/smi/v1"
)

func prepareRSDGroup(ctx context.Context, busIDs []string) (string, error) {
	c, err := smi.New(smi.Options{ReplaceIntersectingGroups: true})
	if err != nil {
		return "", err
	}
	group, err := c.RecreateGroup(ctx, busIDs)
	if err != nil {
		return "", err
	}
	machine, err := host.New(host.Options{})
	if err != nil {
		return "", err
	}
	node, err := machine.WaitForNode(ctx, group.Node)
	return node.HostPath, err
}

// releaseRSDGroups returns busIDs to the default RSD group (host /dev/rsd0)
// and reports the destroyed group IDs. It replaces intersecting groups like
// prepareRSDGroup: the caller owns the allocation of every function in busIDs.
func releaseRSDGroups(ctx context.Context, busIDs []string) ([]uint32, error) {
	c, err := smi.New(smi.Options{ReplaceIntersectingGroups: true})
	if err != nil {
		return nil, err
	}
	return c.ReleaseGroups(ctx, busIDs)
}
