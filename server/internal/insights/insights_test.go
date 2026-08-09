package insights

import (
	"strings"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/inventory"
	"github.com/gtek-it/castor/server/internal/provider"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

func ruleSet(f Feed) map[string]int {
	m := map[string]int{}
	for _, in := range f.Insights {
		m[in.Rule]++
	}
	return m
}

// findRule returns the first insight for a rule + entity id.
func findRule(f Feed, rule, entityID string) *Insight {
	for i := range f.Insights {
		if f.Insights[i].Rule == rule && f.Insights[i].EntityID == entityID {
			return &f.Insights[i]
		}
	}
	return nil
}

// TestNoBackupSilentWithoutEvidence pins the INVERTED behaviour of vm.no_backup:
// it used to fire on every running VM whose labels lacked a "backup" key — keys no
// provider ever sets — which flagged 100% of a fleet, including VMs covered by a
// UniHV backup policy. With no policy index supplied the rule now knows nothing and
// says nothing; the feed states that the check did not run instead.
func TestNoBackupSilentWithoutEvidence(t *testing.T) {
	now := time.Now()
	u := inventory.Unified{
		VMs: []vprovider.VM{
			{ID: "vm1", Name: "prod-db", ProviderID: "p1", State: vprovider.StateRunning},
		},
	}
	f := Analyze(u, DefaultThresholds(), now)
	rs := ruleSet(f)
	if rs["vm.no_backup"] != 0 {
		t.Errorf("no_backup must not fire without a policy index, got %d", rs["vm.no_backup"])
	}
	if rs["insights.protection_unevaluated"] != 1 {
		t.Errorf("the feed must declare that backup coverage was not evaluated, got %d", rs["insights.protection_unevaluated"])
	}
}

// TestNoBackupUsesPolicyIndex covers the four coverage outcomes.
func TestNoBackupUsesPolicyIndex(t *testing.T) {
	now := time.Now()
	u := inventory.Unified{
		VMs: []vprovider.VM{
			{ID: "covered-backup", Name: "db", ProviderID: "p1", State: vprovider.StateRunning},
			{ID: "covered-repl", Name: "app", ProviderID: "p1", State: vprovider.StateRunning},
			{ID: "policy-off", Name: "legacy", ProviderID: "p1", State: vprovider.StateRunning},
			{ID: "uncovered", Name: "orphan", ProviderID: "p1", State: vprovider.StateRunning},
			{ID: "external", Name: "veeamed", ProviderID: "p1", State: vprovider.StateRunning, Labels: map[string]string{"backup": "true"}},
			// Stopped VMs are out of scope for this rule.
			{ID: "stopped", Name: "off", ProviderID: "p1", State: vprovider.StateStopped},
		},
	}
	idx := NewProtectionIndex()
	idx.AddBackupPolicy("p1", "covered-backup", "nightly", true)
	idx.AddReplicationPolicy("p1", "covered-repl", "dr-to-site-b", true)
	idx.AddBackupPolicy("p1", "policy-off", "weekly", false)

	f := AnalyzeWith(u, DefaultThresholds(), now, Evidence{Protection: idx})
	rs := ruleSet(f)
	if rs["vm.no_backup"] != 2 {
		t.Fatalf("expected 2 no_backup (policy-off + uncovered), got %d", rs["vm.no_backup"])
	}
	if rs["insights.protection_unevaluated"] != 0 {
		t.Errorf("coverage WAS evaluated; the not-evaluated finding must be absent")
	}
	off := findRule(f, "vm.no_backup", "policy-off")
	if off == nil || !strings.Contains(off.Detail, "weekly (backup)") {
		t.Errorf("the disabled-policy finding must name the policy, got %+v", off)
	}
	orphan := findRule(f, "vm.no_backup", "uncovered")
	if orphan == nil || !strings.Contains(orphan.Detail, "vm_backup_policies") ||
		!strings.Contains(orphan.Detail, "replication_policies") {
		t.Errorf("the uncovered finding must name both tables it consulted, got %+v", orphan)
	}
}

// TestNoBackupEmptyIndexIsAVerdict: an empty (non-nil) index means both tables were
// read and hold nothing, which IS grounds to flag every running VM.
func TestNoBackupEmptyIndexIsAVerdict(t *testing.T) {
	now := time.Now()
	u := inventory.Unified{
		VMs: []vprovider.VM{{ID: "vm1", Name: "db", ProviderID: "p1", State: vprovider.StateRunning}},
	}
	f := AnalyzeWith(u, DefaultThresholds(), now, Evidence{Protection: NewProtectionIndex()})
	if ruleSet(f)["vm.no_backup"] != 1 {
		t.Errorf("an empty index is a real verdict and must flag the VM")
	}
}

func TestSnapshotSprawl(t *testing.T) {
	now := time.Now()
	u := inventory.Unified{
		VMs: []vprovider.VM{
			{ID: "vm1", Name: "prod-db", ProviderID: "p1", State: vprovider.StateRunning, SnapshotCount: 7},
			{ID: "vm2", Name: "safe", ProviderID: "p1", State: vprovider.StateRunning, SnapshotCount: 1},
		},
	}
	if ruleSet(Analyze(u, DefaultThresholds(), now))["vm.snapshot_sprawl"] != 1 {
		t.Errorf("expected exactly 1 snapshot_sprawl")
	}
}

func TestReclaimCandidate(t *testing.T) {
	now := time.Now()
	old := now.Add(-60 * 24 * time.Hour)
	recent := now.Add(-2 * 24 * time.Hour)
	u := inventory.Unified{
		VMs: []vprovider.VM{
			{ID: "old", Name: "ancient", ProviderID: "p1", State: vprovider.StateStopped, CreatedAt: old},
			{ID: "new", Name: "fresh", ProviderID: "p1", State: vprovider.StateStopped, CreatedAt: recent},
			// No CreatedAt (KVM/Xen today): the rule has nothing to measure and stays silent.
			{ID: "unknown-age", Name: "nodate", ProviderID: "p1", State: vprovider.StateStopped},
		},
	}
	f := Analyze(u, DefaultThresholds(), now)
	if ruleSet(f)["vm.reclaim_candidate"] != 1 {
		t.Fatalf("expected exactly 1 reclaim candidate (old only), got %d", ruleSet(f)["vm.reclaim_candidate"])
	}
	// The rule must not present creation age as downtime: it says which one it is.
	in := findRule(f, "vm.reclaim_candidate", "old")
	if in == nil || !strings.Contains(in.Detail, "creation age, not downtime") {
		t.Errorf("reclaim detail must not assert an unmeasured downtime, got %+v", in)
	}
	if in != nil && strings.Contains(in.Detail, "has been stopped and exists for") {
		t.Errorf("reclaim detail still states a downtime it never measured: %q", in.Detail)
	}
}

// TestClusterSingleHostNeedsAttestation pins the INVERTED behaviour of
// cluster.single_host: a one-host cluster used to raise a permanent critical even
// when the transport simply cannot enumerate peers (Hyper-V over WinRM). It now
// requires the provider to attest complete membership.
func TestClusterSingleHostNeedsAttestation(t *testing.T) {
	now := time.Now()
	u := inventory.Unified{
		Clusters: []vprovider.Cluster{
			{ID: "c1", Name: "single", ProviderID: "p1", HostIDs: []string{"h1"}},
			{ID: "c2", Name: "noha", ProviderID: "p1", HostIDs: []string{"h1", "h2"}, HAEnabled: false},
			{ID: "c3", Name: "good", ProviderID: "p1", HostIDs: []string{"h1", "h2"}, HAEnabled: true},
			{ID: "c4", Name: "nomembers", ProviderID: "p1"},
		},
	}

	// Without attestation: no SPOF verdict, but the ambiguity is reported, and the
	// multi-host rules are unaffected (an incomplete list can only under-count).
	f := Analyze(u, DefaultThresholds(), now)
	rs := ruleSet(f)
	if rs["cluster.single_host"] != 0 {
		t.Errorf("single_host must stay silent without membership attestation, got %d", rs["cluster.single_host"])
	}
	if rs["cluster.membership_unverified"] != 2 {
		t.Errorf("expected 2 membership_unverified (c1 + c4), got %d", rs["cluster.membership_unverified"])
	}
	if rs["cluster.ha_disabled"] != 1 {
		t.Errorf("expected 1 ha_disabled, got %d", rs["cluster.ha_disabled"])
	}

	// With attestation: the one-host cluster is a proven SPOF, and criticals sort first.
	ev := Evidence{ClusterMembershipComplete: map[string]bool{"p1": true}}
	f = AnalyzeWith(u, DefaultThresholds(), now, ev)
	rs = ruleSet(f)
	if rs["cluster.single_host"] != 1 {
		t.Errorf("expected 1 single_host once membership is attested, got %d", rs["cluster.single_host"])
	}
	// c4 reports zero hosts: that is still not proof of a single-node cluster.
	if rs["cluster.membership_unverified"] != 1 {
		t.Errorf("a cluster reporting 0 hosts stays unverified, got %d", rs["cluster.membership_unverified"])
	}
	if len(f.Insights) == 0 || f.Insights[0].Severity != SeverityCritical {
		t.Errorf("critical findings should sort first")
	}
}

func TestContainerAndDegradedRules(t *testing.T) {
	now := time.Now()
	u := inventory.Unified{
		Workloads: []inventory.UnifiedWorkload{
			{HostID: "h1", Workload: provider.Workload{ID: "ct1", Name: "loop", State: provider.StateRestarting}},
			{HostID: "h1", Workload: provider.Workload{ID: "ct2", Name: "ok", State: provider.StateRunning}},
		},
		Degraded: []string{"hypervisor:esxi-1"},
	}
	f := Analyze(u, DefaultThresholds(), now)
	rs := ruleSet(f)
	if rs["container.unstable"] != 1 {
		t.Errorf("expected 1 unstable container, got %d", rs["container.unstable"])
	}
	if rs["provider.degraded"] != 1 {
		t.Errorf("expected 1 degraded provider, got %d", rs["provider.degraded"])
	}
	if f.Counts[SeverityCritical] < 1 {
		t.Errorf("degraded provider should be critical")
	}
}

func TestDeterministicIDs(t *testing.T) {
	now := time.Now()
	u := inventory.Unified{
		VMs:      []vprovider.VM{{ID: "vm1", Name: "x", ProviderID: "p1", State: vprovider.StateRunning}},
		Clusters: []vprovider.Cluster{{ID: "c1", Name: "single", ProviderID: "p1", HostIDs: []string{"h1"}}},
	}
	ev := Evidence{
		Protection:                NewProtectionIndex(),
		ClusterMembershipComplete: map[string]bool{"p1": true},
	}
	a := AnalyzeWith(u, DefaultThresholds(), now, ev)
	b := AnalyzeWith(u, DefaultThresholds(), now, ev)
	if len(a.Insights) < 2 {
		t.Fatalf("fixture should produce findings, got %d", len(a.Insights))
	}
	if len(a.Insights) != len(b.Insights) {
		t.Fatalf("non-deterministic count")
	}
	for i := range a.Insights {
		if a.Insights[i].ID != b.Insights[i].ID {
			t.Errorf("insight id not stable: %q vs %q", a.Insights[i].ID, b.Insights[i].ID)
		}
	}
}

// TestCoverageDetailIsOrderIndependent proves the emitted text does not depend on
// the order the caller fed the policy rows in (the detail lists disabled policies
// sorted), so a scan is idempotent across restarts.
func TestCoverageDetailIsOrderIndependent(t *testing.T) {
	now := time.Now()
	u := inventory.Unified{
		VMs: []vprovider.VM{{ID: "vm1", Name: "db", ProviderID: "p1", State: vprovider.StateRunning}},
	}
	a := NewProtectionIndex()
	a.AddBackupPolicy("p1", "vm1", "zeta", false)
	a.AddBackupPolicy("p1", "vm1", "alpha", false)
	b := NewProtectionIndex()
	b.AddBackupPolicy("p1", "vm1", "alpha", false)
	b.AddBackupPolicy("p1", "vm1", "zeta", false)

	fa := AnalyzeWith(u, DefaultThresholds(), now, Evidence{Protection: a})
	fb := AnalyzeWith(u, DefaultThresholds(), now, Evidence{Protection: b})
	ia, ib := findRule(fa, "vm.no_backup", "vm1"), findRule(fb, "vm.no_backup", "vm1")
	if ia == nil || ib == nil || ia.Detail != ib.Detail {
		t.Errorf("detail must be independent of policy insertion order:\n%+v\n%+v", ia, ib)
	}
}
