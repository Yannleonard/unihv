# UniHV — VM / Hypervisor Feature-Gap Analysis

> **Re-derived line by line from the code on 2026-08-09** (plan V1 item 11,
> `docs/PLAN-LIVRAISON-2026-08-09.md:258`). Every status cell below carries the
> `file:line` it was read from. Nothing in this document is a plan, an intention or a
> recollection: if a row says a capability exists, the citation is the code that does it,
> and if a row says it refuses, the citation is the `ErrUnsupported` return.
>
> The previous revision of this file marked **five already-built features as "missing P0"**
> and marked **six KVM-only features as unqualified "done"**. That is the same defect class
> as a capability bit that overstates: it sent work at things that exist and hid the fact
> that the other three hypervisors have nothing. See §0.3 for the full retraction list.

---

## 0. How to read this document

### 0.1 Status vocabulary

| Status | Meaning |
|---|---|
| **RÉEL** | The native hypervisor API is called and its post-condition is checked. Cite the call. |
| **RÉEL (KVM)** | Same, but implemented on **one** provider only. The other three return `ErrUnsupported`. |
| **REFUS** | Deliberately returns `ErrUnsupported` / a hard error. **This is a shipped state, not a gap** — it is what an operator should see, and the button is greyed with the reason. |
| **PARTIEL** | A real path exists but does not cover the advertised surface. The gap is named. |
| **ABSENT** | No code. Nothing is advertised either — no capability bit, no route, no button. |
| **MENSONGE** | **Still fabricates.** Reports success or a measurement for work it did not do. These are the rows to fix first; each names its audit finding. |

### 0.2 Proof vocabulary — this distinction has already cost this project once

| Proof | Meaning |
|---|---|
| **sim** | Proven only against an in-memory simulator (`vprovider/sim`, `hyperv/sim_backend.go`, the XAPI fake in `xen/sim_backend.go`). The simulator **is** its own system of record, so a write always "works" there. A green sim test says nothing about a real host. |
| **vcsim** | Proven against VMware's `vcsim`, i.e. the real govmomi client over a fake vCenter. Stronger than sim: the wire format and method names are real. The behaviour of the actual ESXi datapath is not. |
| **libvirt** | Proven against a real `libvirtd` (`kvm/live_conformance_test.go`, `kvm/realexport_test.go`, gated on `UNIHV_LIBVIRT_URI`, provisioned by `.github/workflows/integration.yml`). |
| **hôte réel** | Proven against a physical/production hypervisor with the native verification command recorded. |
| **aucune** | No test exercises this path at all. |

**Measured today: not one row in this document carries `hôte réel`.** The only deployed
Hyper-V host runs agent 0.7.0 while the tree declares 0.8.0
(`docs/PLAN-LIVRAISON-2026-08-09.md:617`), so even the console wave is proven nowhere.

### 0.3 Retractions — claims this file made that the code contradicts

| Was | Line (old rev) | Truth | Evidence |
|---|---|---|---|
| "Bulk operations — **missing** P0" | §9 | **Built.** `POST /vm/bulk` with power/snapshot/delete verbs. | `api/router.go:116`, `api/bulk.go:17,65` |
| "API tokens — **missing** P0" | §9 | **Built.** Bearer tokens, SHA-256 at rest, scoped, with CRUD + UI. | `authz/bearer.go:10,30,64`, `api/router.go:605-614`, `ui/src/views/ApiTokens.tsx` |
| "Alerting / thresholds — **missing** P0" | §7 | **Built** (and it lies about its inputs — see §7). | `alarms/alarms.go`, `api/alarms.go:466-487` |
| "Notification channels — **missing** P1" | §7 | **Built.** Real webhook POST and real SMTP. | `alarms/alarms.go:119,121` |
| "Global search — **missing** P1" | §10 | **Built.** Cmd+K palette over routes, actions and `/inventory`. | `ui/src/components/CommandPalette.tsx:1-13` |
| "Right-side action drawers — **missing for VMs**" | §10 | **Built.** `useVMActions` renders nine action `<Drawer>` surfaces (plus a closed-state guard at `:1080`). | `ui/src/views/useVMActions.tsx:531,590,651,708,779,824,871,948,1260` |
| "VM templates — **done**" | §1 | **KVM only.** `MarkTemplate` exists on exactly one provider. | `kvm/kvm.go:750`; no other `MarkTemplate` in `vprovider/` |
| "Cloud-init / sysprep — **done**" | §1 | **KVM only.** | `kvm/cloudinit.go`, `kvm/sysprep.go`; no equivalent elsewhere |
| "Online disk resize — **done**" | §2 | **KVM only.** | `kvm/kvm.go:1406` |
| "Disk QoS — **done**" | §2 | **KVM only.** | `kvm/kvm.go:1452` |
| "Delete a single snapshot — **done**" | §2 | **KVM + the Hyper-V agent only.** | `kvm/kvm.go:1381`, `hypervagent/provider.go:534` |
| "Console noVNC (KVM/**ESXi/Xen**) — **have**" | §4 | **KVM and Hyper-V only.** Neither `esxi` nor `xen` defines a `Console` method or sets `CapConsole`. | `kvm/kvm.go:1127`, `hyperv/live_windows.go:2166`, `hypervagent/provider.go:399`; `esxi/esxi.go:30-35` and `xen/xen.go:32-38` have no `CapConsole` |
| "Backup to cloud backends — **partial**, not wired" | §5 | **Wired.** The backup engine uploads to the registered `ObjectStore`. | `backup/backup.go` `exportAndUpload`; `api/backups_vm.go:25` |
| "VM-level backup job — **missing** P0" | §5 | **Built** (scheduler + retention + UI). | `backup/backup.go:184,313,338-350`, `api/backups_vm.go:331-348`, `ui/src/views/VMBackups.tsx` |
| "DR one-click failover — **have**" | §5 | **Now a refusal** — it refused to power on an empty replica. | `replication/replication.go:517,527` |

---

## 1. What the product actually does today (baseline — do NOT re-scope)

Every bullet is scoped to the providers that implement it. "4/4" means all of
KVM / Hyper-V / ESXi / Xen.

- **Provider seam** (`vprovider`): `HypervisorProvider` + declarative `CapabilityMatrix`
  (pre-flight greying, never "click then 405"), `ErrUnsupported` / `ErrNotFound` /
  `ErrConflict` / `ErrInvalidSpec` sentinels, normalized entities, a task model.
  4/4. `vprovider/vprovider.go`, `vprovider/extended.go:361,377,380`.
- **Conformance suite** (`vprovider/conformance`): now runs against **live harnesses**, not
  only the sims — `RunConformanceWithOptions` (`conformance.go:87`),
  `RunNoFabricatedSuccess` (`:791`), `RunCapabilityReachability` (`:1007`),
  `RequireLiveEnv` (`:1364`). Wired at `esxi/live_conformance_test.go` (vcsim),
  `xen/live_conformance_test.go` (recorded XAPI wire), `kvm/live_conformance_test.go`
  (real libvirtd), `hyperv/live_{,com_,winrm_}conformance_test.go`.
  **These suites are red today by design** — the reds are the V3/V7 backlog.
- **CI compiles the binary the client runs**: `GOOS=windows` build + vet is blocking on
  every PR, and a `windows-latest` job runs the test suite on main
  (`.github/workflows/ci.yml:310-337,354-385`). Before 2026-08-09 the ~6 600 lines behind
  `//go:build windows` were never typechecked.
- **Lifecycle**: create, power (start/stop/reset/suspend/resume), delete, reconfigure
  (**vCPU + memory only**), snapshot create/list/revert. 4/4 in contract; see §1 and §2
  tables for which of those are real per provider.
- **Clone**: **RÉEL on KVM only** (`kvm/live_libvirt.go:576` `cloneDomain` —
  `StorageVolCreateXMLFrom` per disk, MACs cleared, guest-customization dropped,
  partial copies rolled back). **REFUS on ESXi / Xen / Hyper-V live**
  (`esxi/esxi.go:564`, `xen/xen.go:588`, `hyperv/provider.go:745`), and `CapClone` is
  cleared from their live matrices (`esxi/live_vsphere.go:91`, `xen/live_xapi.go:76`,
  `hyperv/provider.go:289-300`).
- **Intra-hypervisor migrate**: real on ESXi (`RelocateVM_Task`, incl. storage vMotion) and
  Xen (`VM.pool_migrate`). **KVM refuses cross-host** — no peer libvirtd URI mapping
  (`kvm/kvm.go:838`). **Hyper-V refuses** — no `migrateBackend` on either transport
  (`hyperv/provider.go:810`).
- **Export for V2V**: real streams on ESXi (OVF via `HttpNfcLease`) and Xen; **hard error**
  on Hyper-V (`hyperv/provider.go:864`), the agent (`hypervagent/provider.go:674`) and
  KVM's non-`qemu-img` path (`kvm/kvm.go:865`).
- **Optional interfaces** (`vprovider/extended.go`): `ConsoleProvider` **KVM + Hyper-V**;
  `NetworkWriter` and `StorageProvider` KVM/ESXi/Xen live; `DeviceManager` hot-plug
  **KVM only** (`kvm/kvm.go:1240,1320`); `MaintenanceProvider` **KVM only**
  (`kvm/kvm_maintenance.go:47,118`); `FailoverProvider` and `PlacementProvider`
  **ESXi only** (`esxi/esxi.go:956,1038`).
- **KVM live backend**: the only N2 provider. Real libvirt define/start, vCPU/mem
  (config+live), snapshots, network define, volume create + ISO stream-upload,
  `qemu-img` export, guest-agent-first graceful shutdown that **confirms** the terminal
  state (`kvm/live_libvirt.go:1005-1056`).
- **V2V engine** (`migrate`): **REFUS.** Every migration is blocked in pre-flight naming
  the target provider, and `target.CreateVM` is not called anywhere in the package
  (`migrate/migrate.go:57,190-192,223-239`). See §5.
- **Backup** (`backup`): snapshot → export → convert → **mandatory AES-256-GCM** → upload,
  with SHA-256 of both ciphertext and plaintext, scheduler and retention pruning.
  **Restore is a refusal** (`backup/backup.go:176,630`). See §5.
- **DR** (`replication`): scheduled cycles, consistency snapshot **now always removed**,
  cycle ring-buffer. **Every cycle refuses today** for want of a byte counter, and
  `Failover` refuses an empty replica (`replication/replication.go:44-49,421-431,517-534`).
- **Storage backends** (`storage`): NFS / iSCSI / SMB (as libvirt pools) + S3 + Azure Blob
  + local, each with a real connectivity `Test`. **The NFS/SMB object path writes inside
  the UniHV container, not on the NAS** — see §5 and `storage/san.go:83-94`.
- **FinOps** (`finops`), **Insights** (`insights`), **Alarms** (`alarms` + `api/alarms.go`):
  the engines are real and tested; **their inputs are partly fabricated** — see §7.
- **Security**: RBAC at provider/host scope, AAL step-up on mutations, TOTP, OIDC, LDAP,
  API tokens. **TOTP is not enforced** (`api/auth.go:196-208`) — B3, still open.
- **UI**: VMs list + detail, 4-step create wizard, action **drawers**, Cmd+K palette,
  health score, theme toggle, networks, storage, clusters, replication, finops, insights,
  connections, storage backends, migration, alarms, API tokens.
  **`DataTable` still has no `error` prop** — a failed list renders as "empty"
  (`ui/src/components/DataTable.tsx`, B14).

---

## 2. VM Lifecycle & Hardware

| Feature | Status | Scope | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|---|
| CPU topology (sockets/cores/threads) | ABSENT | — | `kvm/live_libvirt.go` `renderDomainXML` emits a flat `<vcpu>`; no `<topology>` | aucune | P0 | M |
| CPU model / host-passthrough | ABSENT | — | no `<cpu>` element emitted anywhere in `renderDomainXML` | aucune | P0 | M |
| NUMA / vNUMA | ABSENT | — | — | aucune | P1 | L |
| CPU pinning (`cputune`) | ABSENT | — | — | aucune | P1 | M |
| Hugepages backing | ABSENT | — | — | aucune | P2 | M |
| Memory ballooning min/max | ABSENT | — | single `<memory>` == `<currentMemory>` | aucune | P1 | M |
| vTPM 2.0 | ABSENT — **and the UI invents it** | — | no `<tpm>` in create XML; `ui/src/views/useVMActions.tsx:1792-1793` renders a "TPM" row from `vm.labels.tpm` under the phrase *"Reported by hypervisor"*, which no provider sets | aucune | P0 | M |
| Secure Boot (UEFI + SB keys) | PARTIEL → **RÉEL (KVM)** | KVM | KVM pins the OVMF MS-keys template with a per-VM non-truncated nvram path and emits the required SMM; nothing on the other three | libvirt | P0 | M |
| GPU / PCI passthrough (`<hostdev>`) | ABSENT | — | — | aucune | P0 | L |
| USB redirect | ABSENT | — | — | aucune | P2 | M |
| Serial / text console | ABSENT | — | no `<serial>`/`<console>` device; console path is graphical only | aucune | P1 | M |
| Guest-agent channel + integration | PARTIEL | KVM | `kvm/live_libvirt.go:1005-1039` uses the agent for graceful shutdown and confirms the terminal state; the channel is not added at create, and `VM.IPAddresses` is not populated from the agent | libvirt | P0 | M |
| Boot device order | PARTIEL — **and the UI invents it** | KVM | only `BootISO` forces `order=1`; `useVMActions.tsx:1796` renders a "Boot order" row that no provider populates | aucune | P1 | S |
| **VM templates** (mark + deploy-from) | **RÉEL (KVM)** | KVM | `kvm/kvm.go:750` `MarkTemplate`. **No `MarkTemplate` exists on ESXi, Xen or Hyper-V** — `CapTemplates` is in `kvm.go:43` and nowhere else | sim + libvirt | P0 (3 providers) | M |
| **Cloud-init / sysprep** | **RÉEL (KVM)** | KVM | `kvm/cloudinit.go`, `kvm/sysprep.go`. Note: `xorriso` is **not** in the container image, so seed-ISO build from the container is unproven | sim | P0 (3 providers) | M |
| Reconfigure: firmware / topology / devices | PARTIEL (vCPU+mem) — **MENSONGE on ESXi & Xen** | — | `esxi/esxi.go:440-487` and `xen/xen.go:468-516` mutate a struct that the next `getVM` rebuilds from the wire (`esxi/live_vsphere.go:275-282`), then report success. No `ReconfigureVM_Task`, no `VM.set_VCPUs_max` anywhere. Audit #13; `conformance.go` now fails this on the live suites | vcsim (red) | P0 | M |
| RAM / CPU hot-add | PARTIEL | KVM | config+live set; no guest-side guarantee, no UI gate | libvirt | P1 | S |
| Watchdog device | ABSENT | — | — | aucune | P2 | S |
| Disk bus selection (virtio/scsi/sata/nvme) | ABSENT | — | virtio hardcoded in create and hot-add | aucune | P1 | S |

## 3. Storage

| Feature | Status | Scope | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|---|
| Thin vs thick provisioning | PARTIEL | KVM | `thick` flag reaches `provisionVolumeProv` (`kvm/live_libvirt.go:2136`); no UI, no policy | libvirt | P1 | M |
| **Online disk resize (grow)** | **RÉEL (KVM)** | KVM | `kvm/kvm.go:1406` → `DomainBlockResize`. `CapDiskResize` is set nowhere else | libvirt | P0 (3 providers) | M |
| Storage migration / svMotion | PARTIEL | ESXi | real storage vMotion on ESXi; `MigrateOptions.TargetStorage` ignored by KVM | vcsim | P0 | L |
| Datastore / volume browser | PARTIEL | KVM/ESXi/Xen | `ListVolumes` per pool; no tree, no file browse | sim | P1 | M |
| Multipath (iSCSI/FC) | ABSENT | — | — | aucune | P2 | L |
| **Disk QoS (IOPS/BW)** | **RÉEL (KVM)** | KVM | `kvm/kvm.go:1452` → `DomainSetBlockIoTune` | libvirt | P1 (3 providers) | S→M |
| TRIM / discard | ABSENT | — | — | aucune | P1 | S |
| Shared-storage awareness for live-migrate | PARTIEL | — | pools list `HostIDs`; no shared-vs-local gating | sim | P1 | M |
| Snapshot tree + branch merge | PARTIEL | — | flat list with a `ParentID` field that no live backend populates; no tree UI | sim | P0 | M |
| **Delete a single snapshot** | **RÉEL (KVM + agent)** | KVM, Hyper-V agent | `kvm/kvm.go:1381`, `hypervagent/provider.go:534`. **ESXi, Xen and both direct Hyper-V transports have no `DeleteSnapshot` at all** while all four advertise `CapSnapshot` | sim + libvirt | P0 | M |
| **`DeleteDisks` honoured** | **RÉEL / REFUS — fixed 2026-08-09** | 4/4 | ESXi was **inverted**: `Destroy_Task` deleted the VMDKs even with the box unticked. Now `deleteDisks=false → UnregisterVM`, `true → Destroy_Task` (`esxi/live_vsphere.go:449-493`, routed at `esxi/esxi.go:450-465`). KVM / Xen / Hyper-V honour `false` and **refuse** `true` with `ErrUnsupported` (`kvm/kvm.go:539`, `xen/xen.go:467`, `hyperv/provider.go:596`) | vcsim, libvirt | — | — |
| **KVM volume naming** | **RÉEL — fixed 2026-08-09** | KVM | volume names were built with `sanitizeBridge`, whose loop stops at 8 chars, so `web-server-prod-01` and `-02` both requested `webserve-vda.qcow2` and the second silently adopted the first's image. Now `volumeNameFor` (`kvm/live_libvirt.go:1907-1952`, 48-char cap + crypto/rand suffix) at all three call sites (`:511`, `:2073`, `resource_qos.go:448`), and a pre-existing volume is `ErrConflict` (`:1979-1990`) instead of adoption | libvirt | — | — |
| Storage backends as real VM disk targets | ABSENT | — | backends are backup/ISO targets only | — | P1 | M |

## 4. Networking

| Feature | Status | Scope | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|---|
| Distributed virtual switch | ABSENT | — | per-host libvirt nets only; ESXi DVPGs are read but down-cast to standard portgroups (`esxi/live_convert.go:169-176`) | aucune | P1 | L |
| VLAN trunking / per-NIC tag | PARTIEL | — | `NetworkSpec.VLAN` at network level only. **ESXi reports every network as a portgroup in VLAN 0** and **Xen hardcodes `VLAN: 0`** (`esxi/live_convert.go:169-176`, `xen/live_records.go:154-163`) — audit #27/#28 | aucune | P1 | M |
| SR-IOV VF assignment | ABSENT | — | — | aucune | P2 | L |
| NIC bonding / teaming | ABSENT | — | — | aucune | P2 | M |
| Network QoS per NIC | ABSENT | — | — | aucune | P1 | M |
| Firewall / security groups | ABSENT | — | — | aucune | P0 | L |
| SDN overlay (VXLAN/Geneve) | ABSENT | — | — | aucune | P2 | L |
| IPAM | ABSENT | — | — | aucune | P1 | M |
| Port mirroring / SPAN | ABSENT | — | — | aucune | P2 | M |
| NIC model selector in UI | PARTIEL | — | model field in spec; no UI selector | sim | P2 | S |
| **Physical switch VLAN write (SNMP/OVS)** | **MENSONGE** | — | `network/switch_snmp.go:119` and `network/ovs.go:145` hardcode VLAN status `"active"` while the status OID is written 20 lines below. 1 862 lines that write VLANs onto production switches with **zero tests** (risk R7) | aucune | P0 | M |

## 5. Backup / Snapshot / DR

This is the section that changed most on 2026-08-09. Three engines used to report success
while moving zero bytes; all three now refuse.

| Feature | Status | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|
| **V2V cross-hypervisor** | **REFUS** | `migrate/migrate.go:57` `ErrNoImportSeam`; `:190-192` pre-flight emits the blocking issue naming the target provider id and kind; `:223-239` `Run` refuses before anything is created. `mapToTargetSpec`, `io.Copy(io.Discard, pr)` and every `target.CreateVM` are **deleted**; `fail` (`:322`) is the only terminal transition left, so "migration complete" is structurally unreachable. `TestPackageCannotDiscardOrCreate` parses the package AST and fails if `io.Discard` or `CreateVM` reappear | sim | P0 | XL |
| **Backup: VM-level job + scheduler + retention** | **RÉEL** | `backup/backup.go:184` `Policy`, `:313` `runPolicy`, `:338-350` `pruneRetention`; routes `api/backups_vm.go:331-348`; UI `ui/src/views/VMBackups.tsx` | sim | — | — |
| **Backup: encryption** | **RÉEL — mandatory since 2026-08-09** | the key is resolved **first**, before the provider lookup, the record row and the snapshot, so a refusal leaves nothing behind (`backup/backup.go:385-393`). No key ⇒ `ErrEncryptionKeyMissing` (`:170`) naming `SettingBackupEncryptionKey`. The plaintext branch of `exportAndUpload` is **deleted**; the function hard-errors on a non-32-byte key (`:521-527`). Before this, `EncryptKey` had no caller outside the package and every qcow2 went to S3/Azure/NAS in clear (audit #4 / B10) | sim | — | — |
| **Backup: integrity** | **RÉEL** | `DiskArtifact.SHA256` (bytes as stored) + `PlainSHA256` (pre-encryption), computed inside the existing copy with `io.TeeReader` + `io.MultiWriter` so there is **no extra pass** over a multi-GB image (`backup.go:98-110,1153-1193`). A short `PutObject` is now a hard error, so a truncated upload finalizes as `error`, not `completed`. `VerifyBackup` (`:715`) re-reads and checks both digests; an artifact with no digest is reported **unverifiable**, never assumed good | sim | — | — |
| **Backup: multi-disk VM** | **REFUS** | `ExportVM` yields one stream, so a 2-disk VM used to be recorded as a *completed* 1-disk backup. `backup.go:421-427` now refuses | sim | P0 | M |
| **Restore (full VM / disk / file)** | **REFUS** | `backup.go:176` `ErrRestoreUnsupported`, returned by `Restore` (`:630`) after validating record, status, target provider, `CapCreateVM`, backend, manifest and artifact reachability — the message names the backend, the artifact key, its size, its SHA-256 and the manual recovery procedure. It never calls `CreateVM` or `PowerOp`. Previously it downloaded, converted, `os.Stat`'d, **deleted** the disk and created a VM with hardcoded `VCPUs: 2, MemoryMB: 4096` (audit #2 / B1) | sim | P0 | L |
| **Manifest trust** | **RÉEL** | `readManifest` (`backup.go:682`) now hard-errors on a missing/unparseable/disk-less `manifest.json`; it used to fall back to the DB row, so a backup whose manifest was never written still looked restorable | sim | — | — |
| Incremental / CBT | ABSENT | export is a full convert each time | aucune | P0 | L |
| Application-consistent quiescing | PARTIEL | `SnapshotOptions.Quiesce` exists; KVM does not wire `qemu-ga fsfreeze`; ESXi does not forward it | sim | P0 | M |
| **Backup to S3 / Azure / NAS** | **RÉEL (S3, Azure, local)** — **MENSONGE (NFS/SMB)** | S3 and Azure Blob are real REST clients. `storage/san.go:83-94` `fsDelegate` returns a `localBackend` rooted at `/var/lib/libvirt/storage/<pool>` — a path that exists **on the KVM host**, not in the UniHV container, and the probe pool is destroyed and undefined right after `Test` (`san.go:73,79`). So "Test connection" passes and **no byte reaches the NAS** (B11) | sim | P0 | M |
| **DR: replication cycle** | **REFUS** | `replication/replication.go:417-431`: after a `PhaseDone` V2V pass the cycle demands `BytesTransferred > 0`; zero ⇒ `StatusError`, **no** `LastSyncAt`, **no** replica adoption, `ErrNoDataTransferred` (`:44-49`) naming the empty VM left on the target. `transferredBytes` (`:461`) returns 0 and says why: `migrate.Progress` carries no byte counter and no provider has an import seam | sim | P0 | XL |
| **DR: `BytesTransferred`** | **RÉEL (0) — was MENSONGE** | it used to be the replica's **provisioned capacity** — 500 GB reported for a VM that received nothing, and 0 on KVM — with the comment admitting *"so RPO dashboards have a figure"* (audit #22). It is now a cumulative count of real bytes, which is 0 | sim | — | — |
| **DR: source snapshot cleanup** | **RÉEL — fixed 2026-08-09** | `unihv-repl-<ts>` was created every cycle and `DeleteSnapshot` was called nowhere in the package: 288 leaked snapshots/day at RPO 5 min (audit #10). Now deleted on success, failure and panic, resolved **by name** via `ListSnapshots` (`Task.EntityID` from `Snapshot()` is the VM id, not the snapshot id), under `context.WithoutCancel` (`replication.go:356-392,475-509`). Where the source cannot delete it (no `SnapshotManager` — live ESXi and Xen) the snapshot is **not taken at all** and the cycle records "crash-consistent only" | sim | — | — |
| **DR: `Retain`** | **RETIRÉ DU CONTRAT — fixed 2026-08-10** | it was validated, persisted and displayed, and applied by nothing. Rather than warn about a knob the product cannot honour, the knob is gone: absent from `replication.Policy`, from `store.ReplicationPolicy`, from `ReplicationPolicyInput`/`View` in `ui/src/lib/types.ts`, and from the create form. `api/replication.go:40` keeps the JSON key declared as a **pointer** for one release — `decodeJSON` calls `DisallowUnknownFields`, so a browser on a cached bundle would 422 — and `validate()` (`:60`) **refuses any non-zero value by name** instead of swallowing it. Re-introducing it is plan V4 item 7, which ships actual pruning | sim | — | — |
| **DR: one-click failover** | **REFUS** | `failoverRefusal` (`replication.go:301`) is the single decision point: it refuses whenever `ReplicaDataBytes <= 0`, and `Engine.Failover` (`:684`), `State.FailoverBlockedReason` (`:152`) and the API 409 all return **its** sentence, so the greyed button and the error say the same words. Nothing is powered on, the policy is not marked `failed_over`, replication is not paused. It previously powered on an empty replica and presented it as a successful recovery (audit #3) | sim | P0 | — |
| Failback | ABSENT | — | aucune | P1 | M |
| Fleet RPO dashboard | PARTIEL | per-policy `State`; `measuredRpoSeconds` is now permanently 0 and the UI still presents it as health | sim | P1 | S |
| Test failover (sandbox) | ABSENT | — | aucune | P2 | M |

## 6. Clusters & Scheduling

| Feature | Status | Scope | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|---|
| Cluster topology read | RÉEL | 4/4 | `GetClusterTopology`, `NodeState` | sim, vcsim | — | — |
| **`VM.ClusterID` usable** | **ABSENT on 3/4** | Xen only | ESXi's `convertVM` (`live_convert.go:18`) never sets it — only `convertHost` does (`:118`); Hyper-V likewise sets it on hosts and clusters only (`live_windows.go:707,762`); KVM sets the **constant** `"kvm-logical-cluster"` on every VM (`kvm/kvm.go:215`, `libvirt.go:236`), which groups nothing. Only Xen carries a native pool ref (`xen/xen.go:137`). Consequence: `Placement` is empty, and the cluster-boundary guard in `pickFailoverTarget` (`esxi/esxi.go:1004-1006`) short-circuits on `vm.ClusterID != ""` and never fires | sim | P0 | M |
| HA auto-restart on host failure | ABSENT | — | `Cluster.HAEnabled` is a read-only flag; no watchdog, no restart orchestration. **`EventHostStateChanged` is emitted by zero providers** | aucune | P0 | L |
| **`Cluster.HAEnabled` on Hyper-V** | **MENSONGE** | Hyper-V | hardcoded `true` on both transports (`hyperv/live_windows.go:765`, `live_winrm.go:464`), which makes the `cluster.ha_disabled` rule (`insights/insights.go:234`) structurally unreachable on the platform it matters most for (audit #23) | aucune | P1 | S |
| DRS-style load balancing | ABSENT (own) / **RÉEL read-only (ESXi)** | ESXi | UniHV does not balance; it reads vSphere's own recommendations (`esxi/esxi.go:1038`, `esxi/live_vsphere_placement.go`) and returns **empty, never fabricated**, when DRS is off | vcsim | P1 | L |
| Affinity / anti-affinity rules | ABSENT | — | — | aucune | P1 | M |
| **Maintenance mode + evacuation** | **RÉEL (KVM only)** | KVM | `kvm/kvm_maintenance.go:47,118`. It is the honest model: a single-node host reports *"no evacuation target (single host) — running VMs left in place"*, and a partial evacuation reports *"evacuation INCOMPLETE: N of M moved … still on host"* rather than leading with a completion claim. **ESXi, Xen and Hyper-V have no `EnterMaintenance` at all** — `CapMaintenance` appears in `kvm/kvm.go:43` and nowhere else. State is in-memory (`p.maint`), so it does not survive a restart | sim | P0 (3 providers) | M |
| **Failover (relocate onto a healthy node)** | **RÉEL (ESXi only)** | ESXi | `esxi/esxi.go:956` → `RelocateVM_Task` with `HighPriority`. **KVM, Xen and Hyper-V do not implement `FailoverVM`** and do not set `CapFailover` | vcsim | P0 (3 providers) | M |
| Resource pools / quotas | ABSENT | — | — | aucune | P1 | M |
| Batch / rolling live-migration | PARTIEL | — | single-VM migrate; the batch verb exists in `/vm/bulk` but not a rolling host evacuate | sim | P1 | M |
| Capacity-aware placement | ABSENT | — | `pickFailoverTarget` (`esxi/esxi.go:992-1022`) has a least-loaded heuristic and correct maintenance/disconnected filters, but its cluster-boundary guard (`:1004-1006`) is unreachable — see `VM.ClusterID` above | aucune | P1 | M |

## 7. Observability

| Feature | Status | Scope | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|---|
| Per-VM metric history | PARTIEL | KVM, ESXi | real on KVM (CPU% derived from two `cpuTime` reads; **zero samples for a stopped domain**) and ESXi (`PerformanceManager`). No server-side retention ring, so `MetricWindow.Since` selects nothing and FinOps rightsizing is structurally dead | libvirt, vcsim | P1 | M |
| **Hyper-V VM metrics (COM)** | **MENSONGE, now partly fenced** | Hyper-V | the four classes queried at `live_windows_metrics.go:93,111,121,134` (`Win32_PerfFormattedData_HyperV_HyperV_*`) do not exist — the correct shape is used 50 lines below (`:186`). `measured` flags were added 2026-08-09 (`:106,180-215`) so a running VM with no counter instance now produces an **error naming the class**, not a zero sample. **The four class names are still UNVERIFIED**: the file header (`:11-46`) carries an explicit `UNVERIFIED (2026-08-09)` block, and the real list must be frozen with `Get-CimClass -Namespace root\cimv2 -ClassName Win32_PerfFormattedData_*HyperV*` on the reference host (plan V2.10). Until then the honest outcome on a live VM is probably an error | aucune | P0 | S |
| **Alerting / thresholds + notify** | **RÉEL engine, MENSONGE inputs** | — | definitions, active instances, channels: `api/alarms.go:466-487`; real webhook POST and real SMTP (`alarms/alarms.go:119,121`). **But** `metricValue` (`alarms.go:607-620`) returns `0` for memory when `MemLimitBytes == 0`, and `vmReading`/`hostReading` set `hasData = true` unconditionally (`:564,:588`) — so a "memory > 90%" alarm never fires and a "< 10%" alarm fires everywhere. `dsReading` (`:592-604`) makes the distinction correctly and is the model to copy (audit #18) | sim | P0 | S |
| **Notification channels** | RÉEL | — | webhook + SMTP, both real transports | proven against MailHog | — | — |
| Events timeline per VM/host | PARTIEL | — | `StreamEvents` has **no production consumer**; the VM detail "Events" card actually queries the audit log (`ui/src/views/VirtualMachineDetail.tsx:933`) | sim | P1 | M |
| **WinRM `CapEvents`** | **REFUS — fixed 2026-08-09** | Hyper-V WinRM | there is no event source in `live_winrm.go` at all; `StreamEvents` fell back to a one-shot snapshot that closed the channel. `CapEvents` is now cleared from `liveFullCaps` (`live_winrm.go:99-122`) | — | — | — |
| Performance charts | PARTIEL | — | single CPU/mem chart; no host roll-up, no range picker | sim | P1 | M |
| **Host metrics route** | ABSENT | — | `hostMetrics` is implemented on all four providers and has **no HTTP route** | — | P1 | S |
| Topology / relationship map | ABSENT | — | no `Topology.tsx` | aucune | P2 | L |
| Audit log | RÉEL | — | `AuditWrap` outermost, one row even on a denied mutation; keyset-paginated | unit | — | — |
| **`/metrics` (Prometheus)** | ABSENT | — | 14 log lines for the whole backend, no metrics endpoint | — | P1 | M |

### Insights rules — what each one actually asserts

| Rule | Status | Evidence |
|---|---|---|
| `vm.no_backup` | **MENSONGE** — fires on 100 % of running VMs | `insights/insights.go:117-127,167` matches labels `backup` / `io.castor.backup` / `replication` / `veeam.backup`. **No provider in `vprovider/` ever sets any of them**, and the rule does not consult `vm_backup_policies` or `replication_policies`. A VM covered by a UniHV backup policy is still flagged unprotected (audit #20) |
| `vm.reclaim_candidate` | **MENSONGE** | presents the VM's **age** as its stop duration, and is structurally dead on KVM and Xen where `CreatedAt` is never populated (`insights.go:194-207`, audit #21) |
| `cluster.single_host` | **UNPROVEN — the audit claim did not reproduce** | the audit said WinRM enumerates a single node, making this a permanent critical on multi-node clusters. `listClustersScript` (`hyperv/live_winrm.go:806-810`) runs `Get-Cluster` then `@($c.Nodes.Name)`, which reads like a full enumeration, and when the `FailoverClusters` module is absent it reports **no cluster at all** rather than a one-node one. The rule itself (`insights.go:221-237`) is real. **Verdict deferred to a measurement on a real 2-node cluster** — which does not exist yet (risk R10) |
| `cluster.ha_disabled` | unreachable on Hyper-V | see `Cluster.HAEnabled` above |

### FinOps inputs

| Input | Status | Evidence |
|---|---|---|
| Hyper-V WinRM memory | **MENSONGE** | `MemoryMB` is read from `Msvm_MemorySettingData.Limit` (`live_winrm.go:771`) — the **dynamic maximum**, 1 048 576 MB by default — so a default VM is priced at roughly \$2 665/month. `VirtualQuantity` is the field that holds the assigned memory and it is written but not read back (`:864`) (audit #19) |
| KVM / Xen disk capacity | PARTIEL | `Disk.CapacityGB` is not filled on the KVM domain path, so storage prices to \$0 |
| Container sizing | **MENSONGE** | every running workload is billed at a constant `defaultContainerVCPU` / `defaultContainerMemGB` (`finops/engine.go:200-206`) regardless of its real limits |

## 8. Security / RBAC / Multi-tenant

| Feature | Status | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|
| RBAC (scoped, wildcards, "grant only what you hold") | RÉEL | `authz/rbac.go`; 30 unit tests over crypto, scope matching, sliding + absolute TTL, self-protection | unit | — | — |
| API tokens (bearer, SHA-256 at rest, scoped) | RÉEL | `authz/bearer.go:10,30,64`; `api/router.go:605-614` | unit | — | — |
| **2FA enforcement** | **MENSONGE (B3)** | `api/auth.go:196-200` mints an authenticated session and sets the cookies **before** the TOTP step, then returns `requiresTotp: true` over an already-valid cookie (`:202-208`). `authz/middleware.go:316-338` short-circuits unless `SettingTOTPRequiredForMut`, seeded `"false"` (`store/seed.go:188`). `/auth/totp/verify` has no throttle and `authz.ErrRateLimited` has **zero call sites** in the tree. `authz/stepup_test.go:24-28` currently pins this as correct and must be inverted in the same commit as the fix | unit (pins the defect) | P0 | M |
| SSO (OIDC / LDAP) | RÉEL-ish, **untested** | 696 lines that decide who is an administrator, **zero tests** (risk R7) | aucune | P0 | M |
| Secrets at rest | RÉEL | AES-256-GCM with prepended nonce in 9 tables, never plaintext, `json:"-"` discipline (`authz/crypto.go`) | unit | — | — |
| **Multi-tenant** | **ABSENT — vocabulary only** | permission catalogue, columns, middleware and a `Tenants.tsx` page exist; `grep -rn "internal/tenant" server/` returns **one comment** (`authz/rbac.go:78`). The UI page calls routes that do not exist | aucune | P0 | L |
| Per-tenant quotas / isolation | ABSENT | depends on the above | aucune | P0 | M |
| Project / folder hierarchy | ABSENT | flat provider scope | aucune | P1 | M |
| Tag-based policy | PARTIEL | `Labels` filter only | sim | P1 | M |
| Encryption at rest for VM disks | ABSENT | — | aucune | P1 | L |
| KMS / Vault integration | ABSENT | — | aucune | P2 | M |

## 9. Automation / API / IaC

| Feature | Status | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|
| REST API | RÉEL | one error envelope, one RBAC choke point, fixed `AuditWrap → AAL → RequirePermission` chain over ~200 routes | unit | — | — |
| **Bulk operations** | **RÉEL, but B4** | `POST /vm/bulk` (`api/router.go:116`, `api/bulk.go:65`) reaches power, snapshot and delete-with-`Force` (`bulk.go:128-135`) — **without `az.RequireAAL`**, while every unitary VM route has it (`vm_routes.go:50-78`). This is a privilege-elevation bypass, not a feature gap | unit | P0 | S |
| **API tokens** | RÉEL | see §8 | unit | — | — |
| **Async task model** | **ABSENT (B9)** | `vp.Task` has `Progress` and `TaskCancelled`; there is no `tasks` table, no `/tasks` route, and `TaskTracker` (`vprovider/task.go:47-114`) is an unbounded map with no reader. Every mutation blocks the HTTP request: `CreateVM` 3 min, **`Clone` 60 s**, `Snapshot` 120 s, `Migrate` 120 s (`api/vm_mutations.go:45,115,163,193`). The new real KVM clone is a synchronous full-image copy, so any sizeable disk **will** exceed that 60 s — nothing is fabricated (the client times out while libvirt finishes) but no surface will ever show the result | — | P0 | L |
| Terraform provider | ABSENT | — | aucune | P0 | M |
| Ansible collection | ABSENT | — | aucune | P1 | M |
| Webhooks (event → external) | PARTIEL | alarm channels only, not a general event bus | sim | P1 | M |
| Scheduled tasks (general cron) | PARTIEL | replication + backup schedulers only | sim | P1 | M |
| Tags + saved searches | PARTIEL | `Labels` in `ListOptions`; no saved searches | sim | P1 | S |
| **Permissions with no route** | **MENSONGE** | `vm.export`, `docker.container.pause`, `docker.container.unpause` and `tenant.*` are in the catalogue (`api/permissions.go:131`) and the seed (`store/seed.go:132`) with no `RequirePermission` behind them. `mustChangePassword` is collected, persisted, displayed and enforced by nothing (`api/auth.go:58,68`) | aucune | P1 | S |

## 10. UX / Operability

| Feature | Status | Evidence | Proof | Pri | Effort |
|---|---|---|---|---|---|
| **Right-side action drawers** | RÉEL | nine action `<Drawer>` surfaces in `ui/src/views/useVMActions.tsx` (`:531…:1260`) | vitest partial | — | — |
| **Global search (Cmd+K)** | RÉEL | `ui/src/components/CommandPalette.tsx` — routes (perm-filtered) + quick actions + live `/inventory` resources | aucune | — | — |
| **Dark / light theme** | RÉEL | `ui/src/components/ThemeToggle.tsx` + `ui/src/styles/tokens.css` | aucune | — | — |
| Health score on the dashboard | RÉEL | `ui/src/components/HealthScore.tsx` | aucune | — | — |
| **A list error cannot be displayed** | **MENSONGE (B14)** | `DataTable`'s `Props<T>` (`ui/src/components/DataTable.tsx:26-40`) has **no `error` field** — every zero-row case renders `EmptyState`. **Measured, and the plan's number is stale**: 43 views under `ui/src/views/` reference `isLoading`; **10 do handle `isError`** with their own banner (`Insights.tsx:73`, `FinOps.tsx:82`, `NetworkDevices.tsx:304,635,792,817`, `StorageEnterprise.tsx:322,675`, `ContainerEndpoints.tsx:258`, `Tenants.tsx:207`, `VMClusters.tsx:138`, `VirtualMachineDetail.tsx:97`, `K8sWorkloads.tsx:487`). The flagship lists are **not** among them: `VirtualMachines.tsx:404-407` branches on `isLoading` only and hands the result straight to `DataTable`, and `VMStorage.tsx:226,288,367` does the same. A 405 on `VMVolumes` — exactly the Hyper-V agent case — reads as "No volumes" | aucune | P0 | M |
| **Hot-plug buttons with no gate** | **MENSONGE (B15)** | four bare `<ActionButton>`s in a drawer opened on `reconfigure` (`useVMActions.tsx:1464,1546,1704,1731`) while the routes require `CapHotPlug` (`vm_routes.go:118-125`), which neither ESXi nor Xen advertises → guaranteed 405 | aucune | P0 | S |
| **Invented hardware rows** | **MENSONGE** | `useVMActions.tsx:1792-1793` (TPM) and `:1796` (Boot order) render values from labels no provider sets, under the phrase *"Reported by hypervisor"* | aucune | P0 | S |
| **"Linked clone" checkbox** | **MENSONGE** | `useVMActions.tsx:633-636` offers "Linked clone (share base disks)". The only provider that clones for real copies every volume with `StorageVolCreateXMLFrom` — there is no linked path anywhere | aucune | P0 | S |
| **Migration UI** | **MENSONGE** | `ui/src/views/Migration.tsx:349` renders "Migration complete", a branch the engine can no longer reach; the Migrate button is not gated on the pre-flight verdict | aucune | P0 | S |
| **Replication UI** | **HONNÊTE — fixed 2026-08-10** | the `Retain (cycles)` input is gone and the field is no longer sent; `state.warnings` and `cycle.warning` are rendered verbatim; the Failover button is greyed on `state.failoverBlockedReason` and **displays the server's own sentence**, so button and 409 cannot disagree. Residual: `warnings` reaches the list view only as a `title=` tooltip on a 13 px icon — the readable banner is inside the History drawer (V10) | aucune | P1 | S |
| Rich edit-settings panel | PARTIEL | reconfigure is vCPU + memory | sim | P0 | M |
| CD/DVD inline mount/eject | PARTIEL | hot-plug API exists (KVM only); no UI affordance | libvirt | P1 | S |
| Bulk select + act in list | PARTIEL | `/vm/bulk` exists; the list has no multi-select | — | P0 | M |
| Keyboard shortcuts | PARTIEL | Cmd+K only; table rows and sort headers are not focusable, ~247/260 fields have no accessible name | aucune | P2 | M |
| Create wizard (topology / cloud-init / template step) | PARTIEL | 4 steps; gated on `kind === "hyperv"` instead of on capabilities | sim | P0 | M |
| Consolidated ops dashboard | PARTIEL | FinOps + Insights pages | aucune | P1 | M |
| **Runbook / packaging** | **MENSONGE (B13)** | `docs/runbooks/install.md:22` clones `github.com/gtek-it/castor`, `:28` starts the wrong compose, and describes `/data/castor.db` while `docker-compose.unihv.yml:61` sets `/data/unihv.db`. The documented backup (`:158-183`) copies one file and omits `/data/agent-pki` and `/data/iso-library` — **a restore per the documentation bricks every enrolled Hyper-V agent** | aucune | P0 | M |

---

## 11. What "shipped as a refusal" means for the roadmap

Eight capabilities were converted from fabricated success to honest refusal on 2026-08-09.
None of them is a regression, and none of them should be re-listed as "missing" work that
was never done — the work that remains is the **implementation behind the refusal**, which
is V4 and V7 in `docs/PLAN-LIVRAISON-2026-08-09.md`.

| Refusal | Where | What has to be built to lift it |
|---|---|---|
| V2V migration | `migrate/migrate.go:223` | `vprovider.ImportProvider` + a per-provider disk-upload path (V4.1) |
| Backup restore | `backup/backup.go:630` | the same import seam, plus spec derivation from the manifest (V4.3) |
| Replication cycle | `replication/replication.go:421` | a real count of bytes **written into the replica**; a count of *converted* bytes must not be wired there — that rebuilds audit #22 one level down |
| Failover | `replication/replication.go:527` | follows from the above |
| Clone on ESXi | `esxi/esxi.go:564` | `CloneVM_Task` (V7-B) |
| Clone on Xen | `xen/xen.go:588` | `VM.copy` + `VDI.create`/`VBD.create`/`VIF.create` (V7-C) |
| Clone on Hyper-V | `hyperv/provider.go:745` | `Export-VM` + `Import-VM -Copy -GenerateNewId` behind the `cloneBackend` seam (V7-A) |
| `DeleteDisks:true` on KVM/Xen/Hyper-V | `kvm/kvm.go:539`, `xen/xen.go:467`, `hyperv/provider.go:596` | volume enumeration + delete per provider (V7) |
| Multi-disk backup | `backup/backup.go:421` | a multi-stream export container (tar/OVF) (V4.4) |

---

## 12. Top 12 to build next, re-ordered against the code as it stands

The previous "Top 15" was written when the data pipeline was believed to work. It is not a
ranking any more, it is a historical artefact. This list replaces it.

| # | Item | Section | Why now |
|---|---|---|---|
| 1 | **Fix the alarm reading path** (`metricValue → (float64, bool)`) | §7 | Two-line shape change, copied from `dsReading` which already does it right. Today every memory alarm is silently wrong in **both** directions. |
| 2 | **`DataTable` error prop + the 25 views** | §10 | A failing list is indistinguishable from an empty one, on every screen, including the exact 405 the Hyper-V agent produces. |
| 3 | **`RequireAAL` on `/vm/bulk`** | §9 | One middleware. It is a live privilege-elevation bypass to power/snapshot/force-delete. |
| 4 | **Enforce TOTP + rate limiting** | §8 | B3. Invert `authz/stepup_test.go:24-28` in the same commit. |
| 5 | **Wire the backup encryption key** (`api/server.go:104`, `store/seed.go`) | §5 | **Until this lands, every backup fails** — correctly, but it must not be discovered in production. Seed the setting empty; never auto-generate a key nobody escrows. |
| 6 | **Freeze the real Hyper-V perf class names** on the reference host | §7 | The `measured` flags now turn a wrong class into an error instead of a zero — which means the client's metrics are about to go red rather than silently lie. Finish it. |
| 7 | ~~**Remove the invented UI surfaces** (TPM, Boot order, Linked clone, "Migration complete", `Retain`)~~ **DONE 2026-08-09/10** | §10 | Small diffs; they were the last places where the UI claimed something the server cannot do. |
| 8 | ~~**`vm.no_backup` queries the policy tables**~~ **DONE 2026-08-10** | §7 | `api/insights.go:insightsEvidence` builds a `ProtectionIndex` from `ListVMBackupPolicies` + `ListReplicationPolicies`; **either** read failing yields a nil index, which keeps the rule silent and emits `insights.protection_unevaluated` rather than calling a protected VM unprotected. |
| 9 | **Widen the write seams** (`createVM`/`destroyVM`/`createSnapshot`/`setPower` return `error`) | §2 | V3. Nothing in §2/§3/§6 is verifiable until a write can report a refusal. |
| 10 | **`vprovider.ImportProvider` + KVM `StorageVolUpload`** | §5 | Lifts the V2V, restore and replication refusals for the first provider. Ship per provider, KVM → Xen → ESXi → Hyper-V. |
| 11 | **Async task model + `tasks` table** | §9 | B9, and now urgent: the real KVM clone is a synchronous image copy behind a 60 s HTTP timeout. |
| 12 | **Console for ESXi and Xen** | §4 | The two products named as replacement targets have no console at all. `internal/guac` already proxies VNC/RDP; ESXi needs `AcquireTicket("webmks")`, Xen `/console?ref=`. |

### Deliberately deferred (do not re-open without deal pressure)

Distributed switch / SDN overlay, multipath, SR-IOV, GPU passthrough, encryption at rest,
per-tenant quotas, HA/DRS orchestration, CBT. All L-effort, all in the incumbents' deepest
moats, and every one of them presupposes items 9–11 above.
