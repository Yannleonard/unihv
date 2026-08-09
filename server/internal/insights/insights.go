// Package insights is UniHV's cross-domain best-practice / drift / health rules
// engine. It scans the UNIFIED inventory (VMs across every hypervisor AND
// containers across every orchestrator) and emits an actionable feed of findings
// — risky configuration, reclaim candidates, snapshot sprawl, single points of
// failure — each with a severity and a concrete suggested action.
//
// No competitor offers a single insights feed spanning hypervisors AND
// orchestrators: vCenter has scattered alarms, Prism has its own analysis,
// Proxmox has none, Portainer/Rancher none for VMs. UniHV computes it all in one
// pure pass over the aggregator output.
//
// Every rule is a pure function of (inventory, evidence, thresholds, now) so the
// whole engine is deterministic and unit-testable with crafted fixtures, and it
// imports no hypervisor/orchestrator SDK and no database driver.
//
// # Evidence, and why two rules stay silent without it
//
// Two claims cannot be derived from an inventory snapshot at all:
//
//   - "this VM is unprotected" — UniHV's backup and replication policies live in
//     SQLite (vm_backup_policies, replication_policies), not in any hypervisor, so
//     nothing in the snapshot can answer it;
//   - "this cluster really has one node" — a transport that cannot enumerate peers
//     reports one host exactly like a genuine single-node cluster does. The Hyper-V
//     WinRM backend is the everyday case: listHosts (live_winrm.go) runs
//     Get-CimInstance Win32_ComputerSystem on the connected machine and can only
//     ever describe that one machine.
//
// Both facts are supplied by the caller through Evidence. When the caller supplies
// nothing, the rules that need it emit NOTHING rather than guess, and the feed
// carries an explicit "not evaluated" finding instead, so an empty result is never
// mistaken for a clean bill of health.
package insights

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gtek-it/castor/server/internal/inventory"
	"github.com/gtek-it/castor/server/internal/provider"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// Severity orders findings for the UI (critical first).
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarn     Severity = "warn"
	SeverityInfo     Severity = "info"
)

func sevRank(s Severity) int {
	switch s {
	case SeverityCritical:
		return 0
	case SeverityWarn:
		return 1
	default:
		return 2
	}
}

// Category groups findings in the UI.
type Category string

const (
	CatResilience   Category = "resilience"   // HA / SPOF / no backup
	CatReclaim      Category = "reclaim"      // wasted / unused resources
	CatHousekeeping Category = "housekeeping" // snapshot sprawl, orphans
	CatHealth       Category = "health"       // degraded / error state
)

// Insight is one finding in the feed.
type Insight struct {
	ID         string   `json:"id"`   // stable rule+entity id (idempotent across scans)
	Rule       string   `json:"rule"` // rule key (e.g. "vm.no_snapshot")
	Severity   Severity `json:"severity"`
	Category   Category `json:"category"`
	Title      string   `json:"title"`
	Detail     string   `json:"detail"`
	Suggestion string   `json:"suggestion"`

	// Affected entity (best-effort; some cluster-level rules have no single entity).
	EntityID   string `json:"entityId,omitempty"`
	EntityName string `json:"entityName,omitempty"`
	EntityType string `json:"entityType,omitempty"` // vm|container|cluster|host
	Provider   string `json:"providerId,omitempty"`
	Kind       string `json:"kind,omitempty"`
}

// Thresholds tune the time/size-based rules. Sensible defaults ship enabled.
type Thresholds struct {
	// StaleSnapshotDays: snapshots older than this are flagged (sprawl / space).
	StaleSnapshotDays int `json:"staleSnapshotDays"`
	// PoweredOffDays: minimum AGE (time since CreatedAt) at which a stopped VM is
	// reported as a reclaim candidate. Despite the name it is NOT a downtime
	// threshold: the normalized VM contract carries no state-change timestamp, so
	// downtime is not knowable here — see vm.reclaim_candidate in vmRules. The JSON
	// name is kept because it is persisted in the settings table and sent by the UI.
	PoweredOffDays int `json:"poweredOffDays"`
	// SnapshotCountWarn: a VM carrying at least this many snapshots is flagged.
	SnapshotCountWarn int `json:"snapshotCountWarn"`
}

// DefaultThresholds are conservative, production-friendly defaults.
func DefaultThresholds() Thresholds {
	return Thresholds{
		StaleSnapshotDays: 14,
		PoweredOffDays:    30,
		SnapshotCountWarn: 5,
	}
}

// Normalize replaces non-positive values with defaults.
func (t Thresholds) Normalize() Thresholds {
	d := DefaultThresholds()
	if t.StaleSnapshotDays <= 0 {
		t.StaleSnapshotDays = d.StaleSnapshotDays
	}
	if t.PoweredOffDays <= 0 {
		t.PoweredOffDays = d.PoweredOffDays
	}
	if t.SnapshotCountWarn <= 0 {
		t.SnapshotCountWarn = d.SnapshotCountWarn
	}
	return t
}

// Feed is the analyzed output: the findings plus a severity histogram for the UI
// header.
type Feed struct {
	Insights    []Insight        `json:"insights"`
	Counts      map[Severity]int `json:"counts"`
	GeneratedAt time.Time        `json:"generatedAt"`
}

// ---------------------------------------------------------------------------
// Evidence — facts the inventory snapshot cannot carry
// ---------------------------------------------------------------------------

// Evidence carries the facts a rule needs that the unified inventory cannot hold.
// The zero value means "nothing was verified", and every rule that depends on a
// field stays quiet, which is the only honest behaviour available: a wrong
// "unprotected" verdict sends an operator to buy backup for a VM that already has
// one, and a wrong "single-host cluster" verdict makes a healthy multi-node cluster
// look like a permanent critical.
type Evidence struct {
	// Protection indexes the UniHV policies that name a VM. The caller MUST build it
	// from BOTH durable tables — vm_backup_policies (store.ListVMBackupPolicies) and
	// replication_policies (store.ListReplicationPolicies) — because vm.no_backup
	// states in its detail text that both were consulted. The caller MUST leave this
	// nil when either read FAILED: a failed read means "unknown", never "no policy".
	// An index that is non-nil but empty is a real verdict (both tables read, nothing
	// covers anything) and does flag every running VM.
	Protection *ProtectionIndex

	// ClusterMembershipComplete is keyed by provider id and is true only for a
	// provider whose ListClusters is known to enumerate EVERY node of a cluster.
	// Absent or false means the transport cannot prove membership and
	// cluster.single_host stays silent for that provider's clusters, because an
	// under-reported node list is indistinguishable from a real single-node cluster.
	// Note the asymmetry that makes cluster.ha_disabled need no attestation: an
	// incomplete enumeration can only UNDER-count nodes, so len(HostIDs) >= 2 is
	// still proof of a multi-host cluster.
	ClusterMembershipComplete map[string]bool
}

// membershipProven reports whether the provider attested that its cluster read
// enumerates every node of the cluster.
func (e Evidence) membershipProven(providerID string) bool {
	return e.ClusterMembershipComplete[providerID]
}

// PolicyKind names the durable table a Coverage entry came from.
type PolicyKind string

const (
	PolicyBackup      PolicyKind = "backup"      // a vm_backup_policies row
	PolicyReplication PolicyKind = "replication" // a replication_policies row
)

// Coverage is one policy row that names a VM. Enabled is the policy's own enabled
// flag, and it is load-bearing: a disabled policy is a definition, not a
// protection — it runs nothing and produces no restorable copy — so the rule says
// exactly that instead of clearing the VM.
type Coverage struct {
	Kind    PolicyKind
	Name    string
	Enabled bool
}

// ProtectionIndex answers "which UniHV policies name this VM?" for the
// (provider, vm) pairs in the inventory. The API layer builds it from the two
// policy tables and hands it in, so this package keeps importing no store and no
// SQL driver and stays a pure function of its inputs.
type ProtectionIndex struct {
	byVM map[string][]Coverage
}

// NewProtectionIndex returns an empty index, which asserts "the policy tables were
// read and nothing covers anything" — a real verdict that makes vm.no_backup fire.
// Do NOT hand an empty index to AnalyzeWith when a read FAILED: pass a nil
// *ProtectionIndex, which asserts nothing and keeps the rule silent.
func NewProtectionIndex() *ProtectionIndex {
	return &ProtectionIndex{byVM: map[string][]Coverage{}}
}

func protectionKey(providerID, vmID string) string { return providerID + "\x00" + vmID }

// AddBackupPolicy records one vm_backup_policies row, keyed on (provider_id, vm_id).
func (p *ProtectionIndex) AddBackupPolicy(providerID, vmID, name string, enabled bool) {
	p.add(providerID, vmID, Coverage{Kind: PolicyBackup, Name: name, Enabled: enabled})
}

// AddReplicationPolicy records one replication_policies row, keyed on its SOURCE
// (source_provider_id, source_vm_id): the replica is what protects the source VM,
// so the target side is deliberately not indexed.
func (p *ProtectionIndex) AddReplicationPolicy(sourceProviderID, sourceVMID, name string, enabled bool) {
	p.add(sourceProviderID, sourceVMID, Coverage{Kind: PolicyReplication, Name: name, Enabled: enabled})
}

func (p *ProtectionIndex) add(providerID, vmID string, c Coverage) {
	if p == nil || vmID == "" {
		return
	}
	if p.byVM == nil {
		p.byVM = map[string][]Coverage{}
	}
	k := protectionKey(providerID, vmID)
	p.byVM[k] = append(p.byVM[k], c)
}

// CoverageFor returns every policy naming the VM; nil when none does, and nil on a
// nil index (callers must distinguish "no coverage" from "not looked up" through
// Evidence.Protection itself, not through this result).
func (p *ProtectionIndex) CoverageFor(providerID, vmID string) []Coverage {
	if p == nil {
		return nil
	}
	return p.byVM[protectionKey(providerID, vmID)]
}

// splitCoverage counts the enabled policies and returns the sorted names of the
// disabled ones (sorted so the emitted detail text is caller-order independent, and
// therefore stable across scans).
func splitCoverage(cov []Coverage) (active int, disabledNames []string) {
	for _, c := range cov {
		if c.Enabled {
			active++
			continue
		}
		n := c.Name
		if n == "" {
			n = string(c.Kind) + " policy"
		}
		disabledNames = append(disabledNames, fmt.Sprintf("%s (%s)", n, c.Kind))
	}
	sort.Strings(disabledNames)
	return active, disabledNames
}

// hasExternalProtectionLabel reports whether an operator explicitly tagged a VM as
// protected by a tool UniHV does not manage (Veeam, a NAS agent, an in-guest job).
// NO UniHV provider ever populates these keys — grepping vprovider/ for "backup" or
// "io.castor.backup" returns nothing outside tests — so this is an operator-set
// OPT-OUT, never evidence that a backup exists. It is consulted only AFTER the
// policy tables came back with nothing for the VM.
func hasExternalProtectionLabel(labels map[string]string) bool {
	keys := []string{"backup", "io.castor.backup", "replication", "io.castor.replication", "veeam.backup"}
	for _, k := range keys {
		if v, ok := labels[k]; ok && v != "" && v != "false" && v != "0" {
			return true
		}
	}
	return false
}

// Analyze runs every rule that needs no external evidence over the unified
// snapshot. The two rules that cannot decide from the snapshot alone
// (vm.no_backup, cluster.single_host) report that they could not run instead of
// guessing — pass the missing facts through AnalyzeWith to make them decide.
func Analyze(u inventory.Unified, th Thresholds, now time.Time) Feed {
	return AnalyzeWith(u, th, now, Evidence{})
}

// AnalyzeWith runs every rule over the unified snapshot plus the caller-supplied
// evidence and returns a sorted feed. Pure: deterministic for a given
// (inventory, thresholds, evidence, now).
func AnalyzeWith(u inventory.Unified, th Thresholds, now time.Time, ev Evidence) Feed {
	th = th.Normalize()
	var out []Insight

	out = append(out, vmRules(u, th, now, ev)...)
	out = append(out, clusterRules(u, ev)...)
	out = append(out, containerRules(u)...)
	out = append(out, degradedRules(u)...)
	out = append(out, evidenceGapRules(u, ev)...)

	// Stable, severity-first ordering.
	sort.SliceStable(out, func(i, j int) bool {
		if sevRank(out[i].Severity) != sevRank(out[j].Severity) {
			return sevRank(out[i].Severity) < sevRank(out[j].Severity)
		}
		if out[i].Rule != out[j].Rule {
			return out[i].Rule < out[j].Rule
		}
		return out[i].ID < out[j].ID
	})

	counts := map[Severity]int{SeverityCritical: 0, SeverityWarn: 0, SeverityInfo: 0}
	for _, in := range out {
		counts[in.Severity]++
	}
	return Feed{Insights: out, Counts: counts, GeneratedAt: now}
}

func vmRules(u inventory.Unified, th Thresholds, now time.Time, ev Evidence) []Insight {
	var out []Insight
	for _, vm := range u.VMs {
		base := Insight{
			EntityID:   vm.ID,
			EntityName: vm.Name,
			EntityType: "vm",
			Provider:   vm.ProviderID,
			Kind:       string(vm.Kind),
		}

		// vm.no_backup only speaks once it has actually looked. Coverage lives in the
		// vm_backup_policies and replication_policies tables, which this package cannot
		// reach; Evidence.Protection is the caller's readout of both. With no index
		// there is nothing to conclude, so the rule emits nothing at all and
		// evidenceGapRules says out loud that the check did not run.
		if vm.State == vprovider.StateRunning && ev.Protection != nil {
			active, disabled := splitCoverage(ev.Protection.CoverageFor(vm.ProviderID, vm.ID))
			switch {
			case active > 0:
				// At least one enabled backup or replication policy names this VM: protected.
			case len(disabled) > 0:
				in := base
				in.ID = "vm.no_backup:" + vm.ProviderID + ":" + vm.ID
				in.Rule = "vm.no_backup"
				in.Severity = SeverityWarn
				in.Category = CatResilience
				in.Title = "Backup/replication policy is disabled"
				in.Detail = fmt.Sprintf("%q is running and every policy naming it is disabled (%s); a disabled policy runs nothing, so no restorable copy is being produced.",
					vm.Name, strings.Join(disabled, ", "))
				in.Suggestion = "Re-enable the policy, or replace it if it is obsolete."
				out = append(out, in)
			case hasExternalProtectionLabel(vm.Labels):
				// The operator asserts a third-party tool protects this VM. UniHV has no way
				// to verify that claim, and equally no grounds to contradict it, so no finding.
			default:
				in := base
				in.ID = "vm.no_backup:" + vm.ProviderID + ":" + vm.ID
				in.Rule = "vm.no_backup"
				in.Severity = SeverityWarn
				in.Category = CatResilience
				in.Title = "VM is covered by no backup or replication policy"
				in.Detail = fmt.Sprintf("%q is running and neither vm_backup_policies nor replication_policies holds a row naming it (%s/%s) — nothing is producing a restorable copy.",
					vm.Name, vm.ProviderID, vm.ID)
				in.Suggestion = "Create a backup policy for this VM, or a replication policy with it as source. If a tool outside UniHV already protects it, label the VM backup=true to silence this."
				out = append(out, in)
			}
		}

		// Snapshot sprawl: many snapshots eat space + degrade performance.
		if vm.SnapshotCount >= th.SnapshotCountWarn {
			in := base
			in.ID = "vm.snapshot_sprawl:" + vm.ProviderID + ":" + vm.ID
			in.Rule = "vm.snapshot_sprawl"
			in.Severity = SeverityWarn
			in.Category = CatHousekeeping
			in.Title = "Snapshot sprawl"
			in.Detail = fmt.Sprintf("%q carries %d snapshots; long snapshot chains consume storage and slow I/O.", vm.Name, vm.SnapshotCount)
			in.Suggestion = "Consolidate or delete old snapshots."
			out = append(out, in)
		}

		// Reclaim candidate. The only time this rule has is CreatedAt: the normalized VM
		// header carries no per-state-change timestamp, so how long the VM has been
		// STOPPED is not knowable here and the finding must not state one. It therefore
		// gates on AGE and says age — it used to read "has been stopped and exists for N+
		// days", which presented the VM's creation age as its downtime. A provider that
		// leaves CreatedAt zero yields NO finding at all rather than a guess, so this rule
		// is structurally silent wherever creation time is not reported.
		if vm.State == vprovider.StateStopped && !vm.CreatedAt.IsZero() {
			age := now.Sub(vm.CreatedAt)
			if age >= time.Duration(th.PoweredOffDays)*24*time.Hour {
				in := base
				in.ID = "vm.reclaim_candidate:" + vm.ProviderID + ":" + vm.ID
				in.Rule = "vm.reclaim_candidate"
				in.Severity = SeverityInfo
				in.Category = CatReclaim
				in.Title = "Stopped VM — reclaim candidate"
				in.Detail = fmt.Sprintf("%q is powered off and was created %d days ago; its disks still consume storage. How long it has been stopped is NOT reported by the hypervisor contract, so this figure is creation age, not downtime.",
					vm.Name, int(age.Hours()/24))
				in.Suggestion = "Check the last power-off in the hypervisor's own event log, then delete the VM with its disks if it is no longer needed."
				out = append(out, in)
			}
		}
	}
	return out
}

// clusterRules flags resilience problems at the cluster level.
func clusterRules(u inventory.Unified, ev Evidence) []Insight {
	var out []Insight

	for _, cl := range u.Clusters {
		base := Insight{
			EntityID:   cl.ID,
			EntityName: cl.Name,
			EntityType: "cluster",
			Provider:   cl.ProviderID,
			Kind:       string(cl.Kind),
		}

		switch {
		// Single-host cluster = no failover domain (SPOF) — but only when the provider
		// attested that its cluster read enumerates every node. Without that attestation
		// a one-host list proves nothing: the Hyper-V WinRM backend's listHosts only ever
		// describes the machine the session is connected to, so a healthy multi-node
		// failover cluster would look identical to a real single-node one and earn a
		// permanent critical.
		case len(cl.HostIDs) == 1 && ev.membershipProven(cl.ProviderID):
			in := base
			in.ID = "cluster.single_host:" + cl.ProviderID + ":" + cl.ID
			in.Rule = "cluster.single_host"
			in.Severity = SeverityCritical
			in.Category = CatResilience
			in.Title = "Single-host cluster (no failover)"
			in.Detail = fmt.Sprintf("Cluster %q has 1 host and %s reports complete cluster membership; a single-host cluster has no HA failover domain.", cl.Name, cl.ProviderID)
			in.Suggestion = "Add at least one more host so HA can restart VMs on a survivor."
			out = append(out, in)

		// Fewer than two hosts reported and no attestation: the honest finding is that
		// the question is open, not that the cluster is a SPOF.
		case len(cl.HostIDs) <= 1:
			in := base
			in.ID = "cluster.membership_unverified:" + cl.ProviderID + ":" + cl.ID
			in.Rule = "cluster.membership_unverified"
			in.Severity = SeverityInfo
			in.Category = CatResilience
			in.Title = "Cluster membership could not be verified"
			in.Detail = fmt.Sprintf("Cluster %q reports %d host(s), and provider %s did not attest that its cluster read enumerates every node — a transport that can only see the host it is connected to reports exactly this. No single-point-of-failure verdict is issued for this cluster.",
				cl.Name, len(cl.HostIDs), cl.ProviderID)
			in.Suggestion = "Read the node list on the hypervisor itself (Get-ClusterNode on Hyper-V, the cluster view on vCenter/XenCenter) to judge redundancy."
			out = append(out, in)

		// Two or more hosts is proof of a multi-host cluster whatever the transport: an
		// incomplete enumeration can only under-count. So HA disabled here is a real
		// finding — a configured failover domain left switched off.
		case !cl.HAEnabled:
			in := base
			in.ID = "cluster.ha_disabled:" + cl.ProviderID + ":" + cl.ID
			in.Rule = "cluster.ha_disabled"
			in.Severity = SeverityWarn
			in.Category = CatResilience
			in.Title = "HA disabled on a multi-host cluster"
			in.Detail = fmt.Sprintf("Cluster %q has %d hosts but HA is disabled; a host failure will not auto-restart its VMs.", cl.Name, len(cl.HostIDs))
			in.Suggestion = "Enable HA so VMs restart automatically on a host failure."
			out = append(out, in)
		}
	}
	return out
}

// containerRules flags container-domain best-practice issues.
func containerRules(u inventory.Unified) []Insight {
	var out []Insight
	for _, w := range u.Workloads {
		// Container stuck in a non-running, non-terminal state (restart loop / pending).
		if w.State == provider.StateRestarting || w.State == provider.StatePending {
			out = append(out, Insight{
				ID:         "container.unstable:" + w.HostID + ":" + w.ID,
				Rule:       "container.unstable",
				Severity:   SeverityWarn,
				Category:   CatHealth,
				Title:      "Container not stable",
				Detail:     fmt.Sprintf("%q on %s is %s — possible crash loop or scheduling problem.", w.Name, w.HostID, w.State),
				Suggestion: "Inspect logs and events; check resource limits and the image entrypoint.",
				EntityID:   w.ID,
				EntityName: w.Name,
				EntityType: "container",
				Provider:   w.ProviderID,
				Kind:       string(w.Kind),
			})
		}
	}
	return out
}

// degradedRules surfaces providers/hosts the aggregator marked degraded.
func degradedRules(u inventory.Unified) []Insight {
	var out []Insight
	for _, d := range u.Degraded {
		out = append(out, Insight{
			ID:         "provider.degraded:" + d,
			Rule:       "provider.degraded",
			Severity:   SeverityCritical,
			Category:   CatHealth,
			Title:      "Provider degraded",
			Detail:     fmt.Sprintf("%s failed an inventory read; its data may be stale or incomplete.", d),
			Suggestion: "Check connectivity and credentials for this provider/host.",
			EntityID:   d,
			EntityType: "host",
		})
	}
	return out
}

// evidenceGapRules reports the checks that did NOT run, so a short feed is never
// read as a clean bill of health. Each of these disappears the moment the caller
// supplies the corresponding Evidence field.
func evidenceGapRules(u inventory.Unified, ev Evidence) []Insight {
	var out []Insight

	if ev.Protection == nil && len(u.VMs) > 0 {
		running := 0
		for _, vm := range u.VMs {
			if vm.State == vprovider.StateRunning {
				running++
			}
		}
		if running > 0 {
			in := Insight{}
			in.ID = "insights.protection_unevaluated"
			in.Rule = "insights.protection_unevaluated"
			in.Severity = SeverityInfo
			in.Category = CatResilience
			in.Title = "Backup coverage was not evaluated"
			in.Detail = fmt.Sprintf("%d running VM(s) were scanned, but this feed was computed without the backup/replication policy index, so NONE of them was checked for protection. The absence of a \"no backup\" finding below therefore proves nothing.",
				running)
			in.Suggestion = "Build the feed with insights.Evidence.Protection, filled from vm_backup_policies and replication_policies."
			out = append(out, in)
		}
	}
	return out
}
