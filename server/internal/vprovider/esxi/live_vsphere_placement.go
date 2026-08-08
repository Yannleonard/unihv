// modeled on server/internal/vprovider/esxi/live_vsphere_metrics.go extension seam
//
// live_vsphere_placement.go implements the DRS-placement extension
// (vprovider.PlacementProvider) on the live govmomi vSphere backend. It is PURE Go
// (govmomi SOAP, no cgo) and carries NO build tag, like the rest of the live
// backend. The simBackend does NOT implement placementBackend, so the default
// sim-backed provider does not advertise CapDRSPlacement and
// PlacementRecommendations returns ErrUnsupported at the Provider seam.
//
// Official vSphere API surface used (via govmomi, 1:1 with the vim25 SOAP API):
//   placement: property.Collector.RetrieveOne over a ClusterComputeResource moRef
//              for the native "recommendation" list (ClusterRecommendation, the
//              current DRS API) + the deprecated "drsRecommendation" list
//              (ClusterDrsRecommendation whose migrationList carries the
//              destination HostSystem per VM — the only place vSphere exposes the
//              target host). When DRS is disabled or the cluster is balanced the
//              lists are empty — the result is NEVER fabricated.
package esxi

import (
	"context"
	"strings"
	"time"

	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// placementBackend is the OPTIONAL seam a vsphereBackend may satisfy to surface
// REAL vSphere DRS placement recommendations (ClusterComputeResource.
// Recommendation). The live govmomi backend implements it; the simBackend does
// NOT, so Provider.PlacementRecommendations (gated by CapDRSPlacement, advertised
// only in LiveCaps) returns ErrUnsupported for the default sim-backed provider.
type placementBackend interface {
	// placementRecommendations returns the live DRS placement suggestions for
	// clusterID. An empty result means DRS is disabled or the cluster is balanced —
	// it is NEVER fabricated.
	placementRecommendations(ctx context.Context, clusterID string) ([]vp.PlacementRecommendation, error)
}

// placementRecommendations reads the REAL DRS recommendation list for a cluster
// (ClusterComputeResource.recommendation + the deprecated drsRecommendation whose
// migrationList carries the destination host). Each recommendation becomes a
// PlacementRecommendation; when DRS is disabled or the cluster is balanced, the
// result is empty — never fabricated. VM/host names are enriched best-effort from
// the cached inventory.
func (b *liveBackend) placementRecommendations(ctx context.Context, clusterID string) ([]vp.PlacementRecommendation, error) {
	client := b.clientRef()
	if client == nil {
		return nil, errNoConn
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Fetch the cluster's native DRS recommendation lists (current + deprecated).
	clRef := types.ManagedObjectReference{Type: "ClusterComputeResource", Value: clusterID}
	var moCl mo.ClusterComputeResource
	pc := property.DefaultCollector(client)
	if err := pc.RetrieveOne(cctx, clRef, []string{"recommendation", "drsRecommendation"}, &moCl); err != nil {
		return nil, mapVimErr(err)
	}

	// Destination-host enrichment: the deprecated drsRecommendation.migrationList is
	// the only place vSphere exposes the destination HostSystem per VM, so build a
	// vmMoRef -> destHostMoRef map from it (best-effort).
	dest := map[string]string{}
	for _, dr := range moCl.DrsRecommendation {
		for _, m := range dr.MigrationList {
			dest[m.Vm.Value] = m.Destination.Value
		}
	}

	out := make([]vp.PlacementRecommendation, 0)
	for _, rec := range moCl.Recommendation {
		// vSphere rates recommendations 1 (lowest confidence) .. 5 (highest). The
		// contract expresses priority as 1=high .. 5=low, so invert the rating.
		prio := 6 - int(rec.Rating)
		if prio < 1 {
			prio = 1
		} else if prio > 5 {
			prio = 5
		}
		reason := strings.TrimSpace(rec.ReasonText)
		if reason == "" {
			reason = rec.Reason
		}
		// Each recommendation's actions target the VM(s) to move (ClusterAction.Target).
		for _, a := range rec.Action {
			ca := a.GetClusterAction()
			if ca == nil || ca.Target == nil || ca.Target.Type != "VirtualMachine" {
				continue
			}
			pr := vp.PlacementRecommendation{
				VMID:     ca.Target.Value,
				Reason:   reason,
				Priority: prio,
			}
			if dh, ok := dest[ca.Target.Value]; ok {
				pr.TargetNodeID = dh
			}
			out = append(out, pr)
		}
	}

	// Best-effort name enrichment from the cached inventory (never fabricates ids).
	if len(out) > 0 {
		vmNames := map[string]string{}
		for _, v := range b.listVMs() {
			vmNames[v.MoRef] = v.Name
		}
		hostNames := map[string]string{}
		for _, h := range b.listHosts() {
			hostNames[h.MoRef] = h.Name
		}
		for i := range out {
			out[i].VMName = vmNames[out[i].VMID]
			out[i].TargetName = hostNames[out[i].TargetNodeID]
		}
	}
	return out, nil
}

// compile-time assertion: the live backend serves the DRS-placement extension.
var _ placementBackend = (*liveBackend)(nil)
