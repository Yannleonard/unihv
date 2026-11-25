// ui/src/views/VMCreateWizard.tsx
//
// Multi-step "Create VM" wizard (route /vms/new). Steps (STEPS below):
//   1. Basics        — name, hypervisor, host/cluster, guest OS, firmware
//   2. Compute       — vCPUs, memory (MB), optional topology
//   3. Storage       — disk size + storage pool + format (per hypervisor kind);
//                      optional boot ISO (picked from the ISO volumes of a pool)
//   4. Network       — pick a virtual network
//   5. Security      — vTPM / Secure Boot (where the hypervisor supports them)
//   6. Customization — cloud-init / sysprep (where the hypervisor supports them)
// then POST a VMSpec to /vm/providers/{pid}/vms and show the returned Task. A
// rejected create keeps the form and shows the server's message inline.
//
// The provider list comes from useVMCapabilityLookup; only providers advertising
// "create_vm" are offered. Host/cluster/storage/network choices are loaded live
// from the selected provider. Every step validates before "Next"/"Create".

import { useEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import { useQueryClient } from "@tanstack/react-query";
import { api } from "../lib/api";
import { useAuth } from "../lib/auth";
import {
  useVMCapabilityLookup,
  useVMClusters,
  useVMHosts,
  useVMStorage,
  useVMNetworks,
  useVMVolumes,
} from "../lib/hooks";
import { hasVMCap, can } from "../lib/rbac";
import { PageHeader } from "../components/PageHeader";
import { EmptyState } from "../components/EmptyState";
import { ActionButton } from "../components/ActionButton";
import { TextField, SelectField } from "../components/Field";
import { IconVM, IconCheck } from "../components/icons";
import { toast } from "../lib/toast";
import { formatBytes } from "../lib/format";
import {
  clusterDisplayName,
  coerceDiskFormat,
  createFeaturesForKind,
  describeError,
  diskFormatsForKind,
  errorLine,
  isUsableDiskPool,
  kindLabel,
  pickDefaultPool,
  taskFailure,
  type ErrorText,
} from "../lib/vmNames";
import type { VMSpec, VMTask } from "../lib/types";
import { effectiveVcpus } from "../lib/vmForms";
import { QueryError, UnavailableNotice } from "../components/QueryError";

const STEPS = ["Basics", "Compute", "Storage", "Network", "Security", "Customization"] as const;
type StepIndex = 0 | 1 | 2 | 3 | 4 | 5;

export function VMCreateWizard() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { permissions } = useAuth();
  const { providers, providerLabel, providerName, capsForProvider } = useVMCapabilityLookup();

  // Only providers that can create VMs are eligible targets.
  const eligible = useMemo(() => providers.filter((p) => hasVMCap(p.capabilities, "create_vm")), [providers]);

  const [step, setStep] = useState<StepIndex>(0);

  // ---- form state ----
  const [pid, setPid] = useState("");
  const [name, setName] = useState("");
  const [hostId, setHostId] = useState("");
  const [clusterId, setClusterId] = useState("");
  const [guestOs, setGuestOs] = useState("");
  const [firmware, setFirmware] = useState<"bios" | "uefi">("bios");

  const [vcpus, setVcpus] = useState("2");
  const [memoryMb, setMemoryMb] = useState("2048");
  // ---- CPU topology + model (Lot 4A; optional advanced — off by default) ----
  const [cpuTopo, setCpuTopo] = useState(false);
  const [cpuSockets, setCpuSockets] = useState("1");
  const [cpuCores, setCpuCores] = useState("2");
  const [cpuThreads, setCpuThreads] = useState("1");
  const [cpuModel, setCpuModel] = useState(""); // "" = host-passthrough (default)
  // ---- Mark the created VM as a golden-image template (Lot 4A) ----
  const [isTemplate, setIsTemplate] = useState(false);

  const [diskGb, setDiskGb] = useState("20");
  const [diskFormat, setDiskFormat] = useState<string>("qcow2");
  const [storageId, setStorageId] = useState("");
  const [isoPoolId, setIsoPoolId] = useState("");
  const [bootIso, setBootIso] = useState("");

  const [networkId, setNetworkId] = useState("");

  // ---- Security (vTPM 2.0 + UEFI Secure Boot) ----
  const [tpm, setTpm] = useState(false);
  const [secureBoot, setSecureBoot] = useState(false);

  // ---- Guest customization (cloud-init / NoCloud) ----
  const [ciEnabled, setCiEnabled] = useState(false);
  const [ciHostname, setCiHostname] = useState("");
  const [ciUsername, setCiUsername] = useState("");
  const [ciPassword, setCiPassword] = useState("");
  const [ciSshKeys, setCiSshKeys] = useState(""); // one public key per line
  const [ciRunCmd, setCiRunCmd] = useState(""); // one command per line

  // ---- Windows guest customization (sysprep / autounattend.xml) ----
  const [spEnabled, setSpEnabled] = useState(false);
  const [spComputerName, setSpComputerName] = useState("");
  const [spAdminPassword, setSpAdminPassword] = useState("");
  const [spProductKey, setSpProductKey] = useState("");
  const [spOrgName, setSpOrgName] = useState("");
  const [spTimeZone, setSpTimeZone] = useState("");
  const [spLocale, setSpLocale] = useState("");

  const [submitting, setSubmitting] = useState(false);
  const [task, setTask] = useState<VMTask | null>(null);
  // The last rejected create (server message + requestId), shown inline until the
  // next attempt so a failure can never look like "nothing happened".
  const [submitError, setSubmitError] = useState<ErrorText | null>(null);

  // Default the provider to the first eligible one.
  useEffect(() => {
    if (!pid && eligible.length > 0) setPid(eligible[0]!.id);
  }, [eligible, pid]);

  // ---- live provider resources ----
  const kind = providers.find((p) => p.id === pid)?.kind;
  const caps = capsForProvider(pid);
  const features = createFeaturesForKind(kind);
  const formats = diskFormatsForKind(kind);
  const canTemplate = hasVMCap(caps, "templates");
  const hostsQ = useVMHosts(pid, hasVMCap(caps, "list_hosts"));
  const hosts = hostsQ.data ?? [];
  const clustersQ = useVMClusters(pid, hasVMCap(caps, "list_clusters") && can(permissions, "vm.cluster.read"));
  const clusters = clustersQ.data ?? [];
  const storageQ = useVMStorage(pid, !!pid);
  const pools = storageQ.data ?? [];
  const networksQ = useVMNetworks(pid, !!pid);
  const networks = networksQ.data ?? [];
  const isoVolsQ = useVMVolumes(pid, isoPoolId, !!pid && !!isoPoolId);
  const isos = useMemo(() => (isoVolsQ.data ?? []).filter((v) => v.isIso), [isoVolsQ.data]);

  // Default storage pool once pools load: the usable pool with the most free
  // space — never a full / removable / ISO-only one (e.g. Xen "Removable storage").
  // An empty selection is kept only when no pool is usable at all.
  useEffect(() => {
    if (pools.length === 0 || pools.some((p) => p.id === storageId)) return;
    const def = pickDefaultPool(pools);
    if (def !== storageId) setStorageId(def);
  }, [pools, storageId]);
  const selectedPool = pools.find((p) => p.id === storageId);
  const noUsablePool = pools.length > 0 && !pools.some(isUsableDiskPool);

  // Keep the disk format valid for the selected hypervisor kind.
  useEffect(() => {
    const next = coerceDiskFormat(kind, diskFormat);
    if (next !== diskFormat) setDiskFormat(next);
  }, [kind, diskFormat]);

  // Drop options the selected hypervisor cannot honour (they would be rejected).
  useEffect(() => {
    if (!features.tpm && tpm) setTpm(false);
    if (!features.cloudInit && ciEnabled) setCiEnabled(false);
    if (!features.sysprep && spEnabled) setSpEnabled(false);
    if (!features.cpuModel && cpuModel) setCpuModel("");
    if (!canTemplate && isTemplate) setIsTemplate(false);
  }, [canTemplate, isTemplate, features.tpm, features.cloudInit, features.sysprep, features.cpuModel, tpm, ciEnabled, spEnabled, cpuModel]);

  const canCreate = can(permissions, "vm.create");

  // ---- per-step validation ----
  const vcpusNum = Number(vcpus);
  const memNum = Number(memoryMb);
  const diskNum = Number(diskGb);

  // CPU topology (Lot 4A): when enabled, the effective vCPU count is
  // sockets*cores*threads (the backend derives <vcpu> the same way).
  const sNum = Number(cpuSockets);
  const cNum = Number(cpuCores);
  const tNum = Number(cpuThreads);
  const topoOk =
    Number.isInteger(sNum) && sNum > 0 &&
    Number.isInteger(cNum) && cNum > 0 &&
    Number.isInteger(tNum) && tNum > 0;
  const topoTotal = topoOk ? sNum * cNum * tNum : 0;

  const step0Ok = name.trim().length > 0 && !!pid;
  const step1Ok = cpuTopo
    ? topoOk && Number.isFinite(memNum) && memNum > 0
    : Number.isInteger(vcpusNum) && vcpusNum > 0 && Number.isFinite(memNum) && memNum > 0;
  const diskTooBig =
    !!selectedPool && selectedPool.freeGb !== undefined && Number.isFinite(diskNum) && diskNum > selectedPool.freeGb;
  const step2Ok = Number.isFinite(diskNum) && diskNum > 0;
  const step3Ok = networks.length === 0 || !!networkId;
  const step4Ok = true; // Security toggles are always optional.
  const step5Ok = true; // Cloud-init customization is always optional.

  const stepValid = [step0Ok, step1Ok, step2Ok, step3Ok, step4Ok, step5Ok][step];

  // Secure Boot requires UEFI firmware; keep the firmware selector consistent so the
  // user can't pick BIOS + Secure Boot (the backend would force UEFI anyway).
  useEffect(() => {
    if (secureBoot && firmware !== "uefi") setFirmware("uefi");
  }, [secureBoot, firmware]);

  const submit = async () => {
    if (!step0Ok || !step1Ok || !step2Ok) return;
    // With an explicit topology the flat vCPU field is hidden: the count sent MUST
    // be sockets × cores × threads (Hyper-V rejects a mismatch; Xen would silently
    // use the stale flat value).
    const vcpusToSend = effectiveVcpus(cpuTopo, vcpusNum, sNum, cNum, tNum);
    if (vcpusToSend === undefined) return;
    const spec: VMSpec = {
      name: name.trim(),
      hostId: hostId.trim() || undefined,
      clusterId: clusterId.trim() || undefined,
      vcpus: vcpusToSend,
      memoryMb: memNum,
      guestOs: guestOs.trim() || undefined,
      firmware,
      disks: [
        {
          capacityGb: diskNum,
          format: diskFormat || undefined,
          storageId: storageId || undefined,
        },
      ],
      nics: networkId ? [{ networkId }] : [],
      bootIso: bootIso || undefined,
      tpm: tpm || undefined,
      secureBoot: secureBoot || undefined,
      isTemplate: isTemplate || undefined,
    };
    // CPU topology + model (Lot 4A): when enabled, send the explicit topology next
    // to the matching vcpus count. Empty model => hypervisor default.
    if (cpuTopo && topoOk) {
      spec.cpu = {
        sockets: sNum,
        coresPerSocket: cNum,
        threadsPerCore: tNum,
        model: cpuModel.trim() || undefined,
      };
    }
    if (ciEnabled) {
      const sshKeys = ciSshKeys.split("\n").map((s) => s.trim()).filter(Boolean);
      const runCmd = ciRunCmd.split("\n").map((s) => s.trim()).filter(Boolean);
      spec.cloudInit = {
        hostname: ciHostname.trim() || undefined,
        username: ciUsername.trim() || undefined,
        password: ciPassword || undefined,
        sshAuthorizedKeys: sshKeys.length > 0 ? sshKeys : undefined,
        runCmd: runCmd.length > 0 ? runCmd : undefined,
      };
    }
    // Windows sysprep (Lot 4A): autounattend.xml seed for an unattended Windows deploy.
    if (spEnabled) {
      spec.sysprep = {
        computerName: spComputerName.trim() || undefined,
        adminPassword: spAdminPassword || undefined,
        productKey: spProductKey.trim() || undefined,
        orgName: spOrgName.trim() || undefined,
        timeZone: spTimeZone.trim() || undefined,
        locale: spLocale.trim() || undefined,
      };
    }
    setSubmitting(true);
    setSubmitError(null);
    try {
      const t = await api.vmCreate(pid, spec);
      // A 2xx can still carry a failed hypervisor task — that is not a success.
      const failure = taskFailure(t);
      if (failure) {
        setSubmitError({ message: failure });
        toast.error("Create failed", failure);
        return;
      }
      setTask(t ?? { id: "" });
      toast.success("VM creation requested", name.trim());
      queryClient.invalidateQueries({ queryKey: ["inventory"] });
      queryClient.invalidateQueries({ queryKey: ["vms", pid] });
    } catch (err) {
      setSubmitError(describeError(err));
      toast.error("Create failed", errorLine(err));
    } finally {
      setSubmitting(false);
    }
  };

  // ---- access / availability gates ----
  if (eligible.length === 0) {
    return (
      <div className="page">
        <PageHeader title="Create virtual machine" actions={<ActionButton variant="ghost" onClick={() => navigate("/vms")}>Back to virtual machines</ActionButton>} />
        <div className="card card-pad">
          <EmptyState
            icon={<IconVM size={40} />}
            title="No hypervisor supports VM creation"
            message="None of the connected hypervisor providers advertise the create_vm capability. Connect a hypervisor that supports provisioning."
          />
        </div>
      </div>
    );
  }

  if (!canCreate) {
    return (
      <div className="page">
        <PageHeader title="Create virtual machine" actions={<ActionButton variant="ghost" onClick={() => navigate("/vms")}>Back to virtual machines</ActionButton>} />
        <div className="card card-pad">
          <EmptyState icon={<IconVM size={40} />} title="Access denied" message="You lack the vm.create permission required to provision virtual machines." />
        </div>
      </div>
    );
  }

  // ---- success panel after submit ----
  if (task) {
    return (
      <div className="page">
        <PageHeader title="Create virtual machine" />
        <div className="card card-pad col" style={{ gap: "var(--sp-4)" }}>
          <div className="row" style={{ gap: "var(--sp-2)", color: "var(--success)", fontWeight: 600 }}>
            <IconCheck size={18} />
            {task.state === "succeeded" ? "VM created" : "VM creation requested"}
          </div>
          <div className="text-sm secondary">
            {task.state === "succeeded" ? (
              <>
                <strong className="mono">{name.trim()}</strong> was created on <strong>{providerLabel(pid)}</strong>. The
                hypervisor reported the task below as succeeded.
              </>
            ) : (
              <>
                <strong className="mono">{name.trim()}</strong> is being created on <strong>{providerLabel(pid)}</strong>.
                The hypervisor is processing the task below; the VM appears in the list once provisioning completes.
              </>
            )}
          </div>
          <dl className="dl">
            <dt>Task ID</dt>
            <dd className="mono">{task.id || "—"}</dd>
            <dt>State</dt>
            <dd>{task.state || "submitted"}</dd>
            {task.progress !== undefined ? (
              <>
                <dt>Progress</dt>
                <dd className="mono">{Math.round(task.progress)}%</dd>
              </>
            ) : null}
            {task.message ? (
              <>
                <dt>Message</dt>
                <dd>{task.message}</dd>
              </>
            ) : null}
            {task.error ? (
              <>
                <dt>Error</dt>
                <dd style={{ color: "var(--danger)" }}>{task.error}</dd>
              </>
            ) : null}
          </dl>
          <div className="row" style={{ gap: "var(--sp-2)" }}>
            {task.entityId ? (
              <ActionButton
                variant="primary"
                onClick={() => navigate(`/vms/${encodeURIComponent(pid)}/${encodeURIComponent(task.entityId as string)}`)}
              >
                Open the new VM
              </ActionButton>
            ) : null}
            <ActionButton variant={task.entityId ? "ghost" : "primary"} onClick={() => navigate("/vms")}>
              Go to virtual machines
            </ActionButton>
          </div>
        </div>
      </div>
    );
  }

  return (
    <div className="page">
      <PageHeader
        title={
          <span className="row" style={{ gap: "var(--sp-3)" }}>
            <IconVM size={20} />
            Create virtual machine
          </span>
        }
        subtitle={`Provision a new guest on a hypervisor in ${STEPS.length} steps.`}
        actions={
          <ActionButton variant="ghost" onClick={() => navigate("/vms")}>
            Cancel
          </ActionButton>
        }
      />

      {/* Step indicator */}
      <div className="card card-pad">
        <div className="row" style={{ gap: "var(--sp-3)", flexWrap: "wrap" }}>
          {STEPS.map((label, i) => {
            const active = i === step;
            const done = i < step;
            return (
              <div key={label} className="row" style={{ gap: "var(--sp-2)", alignItems: "center" }}>
                <span
                  className="pill"
                  style={{
                    color: active ? "var(--accent)" : done ? "var(--success)" : "var(--text-secondary)",
                    borderColor: active ? "var(--accent)" : done ? "var(--success)" : "var(--border)",
                    background: "transparent",
                  }}
                >
                  {done ? <IconCheck size={13} /> : <span className="mono">{i + 1}</span>}
                  {label}
                </span>
                {i < STEPS.length - 1 ? <span className="muted">›</span> : null}
              </div>
            );
          })}
        </div>
      </div>

      <div className="card card-pad col" style={{ gap: "var(--sp-4)" }}>
        {step === 0 ? (
          <div className="col" style={{ gap: "var(--sp-3)" }}>
            <TextField label="Name" autoFocus value={name} onChange={(e) => setName(e.target.value)} placeholder="my-vm" />
            <SelectField
              label="Hypervisor"
              value={pid}
              onChange={(e) => {
                setPid(e.target.value);
                setHostId("");
                setClusterId("");
                setSubmitError(null);
                setStorageId("");
                setNetworkId("");
                setIsoPoolId("");
                setBootIso("");
              }}
            >
              {eligible.map((p) => (
                <option key={p.id} value={p.id}>
                  {providerLabel(p.id)}
                </option>
              ))}
            </SelectField>
            <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
              <SelectField
                label="Host (optional)"
                value={hostId}
                disabled={hostsQ.isLoading}
                onChange={(e) => setHostId(e.target.value)}
              >
                <option value="">{hostsQ.isLoading ? "Loading hosts…" : "Auto / any host"}</option>
                {hosts.map((h) => (
                  <option key={h.id} value={h.id}>
                    {h.name || h.id}
                  </option>
                ))}
              </SelectField>
              {clustersQ.unavailableReason ? null : (
                <SelectField
                  label="Cluster (optional)"
                  value={clusterId}
                  disabled={clustersQ.isLoading}
                  onChange={(e) => setClusterId(e.target.value)}
                >
                  <option value="">{clustersQ.isLoading ? "Loading clusters…" : "None / hypervisor default"}</option>
                  {clusters.map((c) => (
                    <option key={c.id} value={c.id}>
                      {clusterDisplayName(c, (hid) => hosts.find((h) => h.id === hid)?.name || hid)}
                    </option>
                  ))}
                </SelectField>
              )}
            </div>
            {hostsQ.isError ? (
              <QueryError what="the hosts of this hypervisor" error={hostsQ.error} onRetry={() => hostsQ.refetch()}>
                {" The VM can still be created with automatic host placement."}
              </QueryError>
            ) : null}
            {clustersQ.unavailableReason ? (
              <UnavailableNotice reason={`Clusters: ${clustersQ.unavailableReason}`} />
            ) : clustersQ.isError ? (
              <QueryError what="the clusters of this hypervisor" error={clustersQ.error} onRetry={() => clustersQ.refetch()}>
                {" The VM can still be created without choosing a cluster."}
              </QueryError>
            ) : null}
            <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
              <TextField label="Guest OS (optional)" value={guestOs} onChange={(e) => setGuestOs(e.target.value)} placeholder="ubuntu64Guest" />
              <SelectField label="Firmware" value={firmware} onChange={(e) => setFirmware(e.target.value as "bios" | "uefi")}>
                <option value="bios">BIOS</option>
                <option value="uefi">UEFI</option>
              </SelectField>
            </div>
          </div>
        ) : null}

        {step === 1 ? (
          <div className="col" style={{ gap: "var(--sp-3)" }}>
            {!cpuTopo ? (
              <TextField
                label="vCPUs"
                type="number"
                min={1}
                value={vcpus}
                onChange={(e) => setVcpus(e.target.value)}
                error={vcpus !== "" && !step1Ok ? "Enter a positive whole number of vCPUs." : undefined}
                style={{ maxWidth: 200 }}
              />
            ) : null}

            {/* CPU topology + model (Lot 4A): optional advanced layout. Off by default
                keeps the simple flat vCPU field. */}
            <label className="checkbox-row">
              <input type="checkbox" checked={cpuTopo} onChange={(e) => setCpuTopo(e.target.checked)} />
              <span className="col" style={{ gap: 2 }}>
                <span>Advanced CPU topology</span>
                <span className="text-xs muted">Pin sockets / cores / threads and an optional CPU model (vCPUs = sockets × cores × threads).</span>
              </span>
            </label>
            {cpuTopo ? (
              <>
                <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
                  <TextField label="Sockets" type="number" min={1} value={cpuSockets} onChange={(e) => setCpuSockets(e.target.value)} style={{ maxWidth: 130 }} />
                  <TextField label="Cores / socket" type="number" min={1} value={cpuCores} onChange={(e) => setCpuCores(e.target.value)} style={{ maxWidth: 150 }} />
                  <TextField label="Threads / core" type="number" min={1} value={cpuThreads} onChange={(e) => setCpuThreads(e.target.value)} style={{ maxWidth: 150 }} />
                </div>
                {features.cpuModel ? (
                  <SelectField label="CPU model" value={cpuModel} onChange={(e) => setCpuModel(e.target.value)} style={{ maxWidth: 280 }}>
                    <option value="">host-passthrough (default — best performance)</option>
                    <option value="host-model">host-model (migratable within identical CPUs)</option>
                    <option value="Skylake-Server">Skylake-Server</option>
                    <option value="Cascadelake-Server">Cascadelake-Server</option>
                    <option value="EPYC">EPYC</option>
                    <option value="Westmere">Westmere (broad compatibility)</option>
                  </SelectField>
                ) : null}
                <span className="text-xs muted">
                  {topoOk ? `Total: ${topoTotal} vCPU${topoTotal === 1 ? "" : "s"}` : "Enter positive whole numbers for sockets, cores and threads."}
                </span>
              </>
            ) : null}

            <TextField
              label="Memory (MB)"
              type="number"
              min={1}
              value={memoryMb}
              onChange={(e) => setMemoryMb(e.target.value)}
              hint={Number.isFinite(memNum) && memNum > 0 ? formatBytes(memNum * 1024 * 1024, 0) : undefined}
              style={{ maxWidth: 200 }}
            />

            <div style={{ borderTop: "1px solid var(--border)", margin: "var(--sp-1) 0" }} />

            {/* Mark as template (Lot 4A) — only where the hypervisor supports templates */}
            <label className="checkbox-row" style={canTemplate ? undefined : { opacity: 0.6, cursor: "not-allowed" }} title={canTemplate ? undefined : "This hypervisor does not support VM templates"}>
              <input type="checkbox" checked={isTemplate} disabled={!canTemplate} onChange={(e) => setIsTemplate(e.target.checked)} />
              <span className="col" style={{ gap: 2 }}>
                <span>Mark as template</span>
                <span className="text-xs muted">Create this VM as a golden-image template — a source to deploy (clone) new VMs from, not run as-is.</span>
              </span>
            </label>
          </div>
        ) : null}

        {step === 2 ? (
          <div className="col" style={{ gap: "var(--sp-3)" }}>
            <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
              <TextField
                label="Disk size (GB)"
                type="number"
                min={1}
                value={diskGb}
                onChange={(e) => setDiskGb(e.target.value)}
                style={{ maxWidth: 160 }}
              />
              {formats.length > 0 ? (
                <SelectField label="Format" value={diskFormat} onChange={(e) => setDiskFormat(e.target.value)}>
                  {formats.map((f) => (
                    <option key={f} value={f}>
                      {f}
                    </option>
                  ))}
                </SelectField>
              ) : null}
              <SelectField label="Storage pool" value={storageId} onChange={(e) => setStorageId(e.target.value)}>
                {pools.length === 0 ? (
                  <option value="">{storageQ.isLoading ? "Loading pools…" : "No pools reported"}</option>
                ) : !storageId ? (
                  <option value="">Select a pool…</option>
                ) : null}
                {pools.map((p) => (
                  <option key={p.id} value={p.id} disabled={!isUsableDiskPool(p)}>
                    {p.name}
                    {p.freeGb !== undefined ? ` — ${formatBytes(Math.max(0, p.freeGb) * 1024 ** 3, 0)} free` : ""}
                    {!isUsableDiskPool(p) ? " (not usable for disks)" : ""}
                  </option>
                ))}
              </SelectField>
            </div>
            {storageQ.isError ? (
              <QueryError what="the storage pools" error={storageQ.error} onRetry={() => storageQ.refetch()}>
                {pools.length === 0 ? " No pool can be selected until they load." : null}
              </QueryError>
            ) : noUsablePool ? (
              <div className="banner warning" role="status">
                <span>
                  None of the storage pools of this hypervisor has free space for a new disk. Free up or add storage
                  before creating the VM.
                </span>
              </div>
            ) : diskTooBig ? (
              <div className="banner warning" role="status">
                <span>
                  The disk ({diskNum} GB) is larger than the free space of “{selectedPool!.name}” (
                  {formatBytes(Math.max(0, selectedPool!.freeGb ?? 0) * 1024 ** 3, 0)}). The hypervisor may reject it
                  or thin-provision it.
                </span>
              </div>
            ) : null}

            <div style={{ borderTop: "1px solid var(--border)", margin: "var(--sp-1) 0" }} />

            <span className="field-label" style={{ margin: 0 }}>
              Boot ISO (optional)
            </span>
            <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
              <SelectField
                label="ISO library (pool)"
                value={isoPoolId}
                onChange={(e) => {
                  setIsoPoolId(e.target.value);
                  setBootIso("");
                }}
              >
                <option value="">No boot ISO</option>
                {pools.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </SelectField>
              <SelectField
                label="ISO image"
                value={bootIso}
                onChange={(e) => setBootIso(e.target.value)}
                disabled={!isoPoolId}
              >
                <option value="">
                  {!isoPoolId
                    ? "Select a pool first"
                    : isoVolsQ.isLoading
                      ? "Loading…"
                      : isoVolsQ.isError
                        ? "Unavailable"
                        : isos.length === 0
                          ? "No ISOs in this pool"
                          : "None"}
                </option>
                {isos.map((v) => (
                  <option key={v.id} value={v.path || v.id}>
                    {v.name}
                  </option>
                ))}
              </SelectField>
            </div>
            {isoPoolId && isoVolsQ.isError ? (
              <div className="banner warning" role="status">
                <span>
                  {describeError(isoVolsQ.error).status === 405
                    ? `${providerName(pid)} does not expose the contents of this pool, so no ISO can be picked from it.`
                    : `Could not list the ISOs of this pool: ${errorLine(isoVolsQ.error)}`}
                </span>
              </div>
            ) : null}
            <span className="text-xs muted">
              Attach an ISO from the storage library to boot an installer. Upload ISOs on the VM Storage page.
            </span>
          </div>
        ) : null}

        {step === 3 ? (
          <div className="col" style={{ gap: "var(--sp-3)" }}>
            {networksQ.isLoading ? (
              <span className="text-sm muted">Loading networks…</span>
            ) : networksQ.isError && networks.length === 0 ? (
              <QueryError what="the networks" error={networksQ.error} onRetry={() => networksQ.refetch()}>
                {" If you continue, the VM is created without a network adapter."}
              </QueryError>
            ) : networks.length === 0 ? (
              <div className="banner" role="status">
                This provider reports no virtual networks. The VM will be created without a NIC; you can attach one later, or
                create a network on the VM Networks page first.
              </div>
            ) : (
              <SelectField label="Network" value={networkId} onChange={(e) => setNetworkId(e.target.value)}>
                <option value="">Select a network…</option>
                {networks.map((n) => (
                  <option key={n.id} value={n.id}>
                    {n.name}
                    {n.type ? ` (${n.type})` : ""}
                  </option>
                ))}
              </SelectField>
            )}
          </div>
        ) : null}

        {step === 4 ? (
          <div className="col" style={{ gap: "var(--sp-3)" }}>
            <span className="text-sm secondary">
              Security firmware for the guest. Windows 11 requires <strong>both</strong> a TPM 2.0 and UEFI Secure Boot.
            </span>
            <label className="row" style={{ gap: "var(--sp-2)", alignItems: "flex-start", cursor: features.tpm ? "pointer" : "not-allowed" }}>
              <input type="checkbox" checked={tpm} disabled={!features.tpm} onChange={(e) => setTpm(e.target.checked)} />
              <span className="col" style={{ gap: 2 }}>
                <span style={{ fontWeight: 600 }}>TPM 2.0 (required for Windows 11)</span>
                <span className="text-xs muted">
                  {features.tpm
                    ? "Adds an emulated TPM 2.0 device (vTPM, swtpm-backed) for measured boot and BitLocker."
                    : `Not available: UniHV cannot create a virtual TPM on ${kindLabel(kind)} hypervisors.`}
                </span>
              </span>
            </label>
            <label className="row" style={{ gap: "var(--sp-2)", alignItems: "flex-start", cursor: "pointer" }}>
              <input type="checkbox" checked={secureBoot} onChange={(e) => setSecureBoot(e.target.checked)} />
              <span className="col" style={{ gap: 2 }}>
                <span style={{ fontWeight: 600 }}>Secure Boot (UEFI)</span>
                <span className="text-xs muted">Boots signed firmware only. Forces UEFI firmware.</span>
              </span>
            </label>
            {secureBoot && firmware !== "uefi" ? (
              <span className="text-xs muted">Firmware switched to UEFI (Secure Boot requires it).</span>
            ) : null}
            {(tpm || secureBoot) && !(tpm && secureBoot) ? (
              <div className="banner" role="status">
                Windows 11 needs <strong>both</strong> TPM 2.0 and Secure Boot. The VM will still be created with only the
                selected option(s).
              </div>
            ) : null}
          </div>
        ) : null}

        {step === 5 && !features.cloudInit && !features.sysprep ? (
          <div className="banner info" role="status">
            <span>
              Guest customization (cloud-init / Windows sysprep) is only applied on KVM hypervisors. It is not available
              on {providerLabel(pid)}; the VM will be created without it.
            </span>
          </div>
        ) : null}

        {step === 5 && (features.cloudInit || features.sysprep) ? (
          <div className="col" style={{ gap: "var(--sp-3)" }}>
            <label className="row" style={{ gap: "var(--sp-2)", alignItems: "flex-start", cursor: "pointer" }}>
              <input type="checkbox" checked={ciEnabled} onChange={(e) => setCiEnabled(e.target.checked)} />
              <span className="col" style={{ gap: 2 }}>
                <span style={{ fontWeight: 600 }}>Enable cloud-init guest customization</span>
                <span className="text-xs muted">
                  Generates a NoCloud seed ISO (user-data + meta-data) so the guest self-configures on first boot.
                  Requires a <strong>cloud-init-enabled guest image</strong> (e.g. an Ubuntu/Debian/Fedora cloud image).
                </span>
              </span>
            </label>
            {ciEnabled ? (
              <>
                <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
                  <TextField label="Hostname" value={ciHostname} onChange={(e) => setCiHostname(e.target.value)} placeholder="my-host" />
                  <TextField label="Username" value={ciUsername} onChange={(e) => setCiUsername(e.target.value)} placeholder="cloud" />
                  <TextField
                    label="Password"
                    type="password"
                    value={ciPassword}
                    onChange={(e) => setCiPassword(e.target.value)}
                    placeholder="optional"
                  />
                </div>
                <label className="field">
                  <span className="field-label">SSH public key(s) — one per line</span>
                  <textarea
                    className="input"
                    rows={3}
                    value={ciSshKeys}
                    onChange={(e) => setCiSshKeys(e.target.value)}
                    placeholder="ssh-ed25519 AAAA... user@host"
                    style={{ fontFamily: "var(--font-mono)", resize: "vertical" }}
                  />
                </label>
                <label className="field">
                  <span className="field-label">First-boot commands (runcmd) — one per line</span>
                  <textarea
                    className="input"
                    rows={3}
                    value={ciRunCmd}
                    onChange={(e) => setCiRunCmd(e.target.value)}
                    placeholder="apt-get update"
                    style={{ fontFamily: "var(--font-mono)", resize: "vertical" }}
                  />
                </label>
                <span className="text-xs muted">
                  Cloud-init is applied by KVM/libvirt providers only; non-cloud-init guest images will ignore the seed.
                </span>
              </>
            ) : null}

            <div style={{ borderTop: "1px solid var(--border)", margin: "var(--sp-1) 0" }} />

            {/* Windows sysprep (Lot 4A) — the Windows analogue of cloud-init */}
            <label className="row" style={{ gap: "var(--sp-2)", alignItems: "flex-start", cursor: "pointer" }}>
              <input type="checkbox" checked={spEnabled} onChange={(e) => setSpEnabled(e.target.checked)} />
              <span className="col" style={{ gap: 2 }}>
                <span style={{ fontWeight: 600 }}>Enable Windows sysprep (unattended)</span>
                <span className="text-xs muted">
                  Generates an <strong>autounattend.xml</strong> seed ISO so a <strong>Windows</strong> guest installs
                  unattended (computer name, admin password, locale, time zone). Windows guests only.
                </span>
              </span>
            </label>
            {spEnabled ? (
              <>
                <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
                  <TextField label="Computer name" value={spComputerName} onChange={(e) => setSpComputerName(e.target.value)} placeholder="WIN-APP01" />
                  <TextField
                    label="Administrator password"
                    type="password"
                    value={spAdminPassword}
                    onChange={(e) => setSpAdminPassword(e.target.value)}
                    placeholder="optional"
                  />
                  <TextField label="Organization" value={spOrgName} onChange={(e) => setSpOrgName(e.target.value)} placeholder="optional" />
                </div>
                <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
                  <TextField label="Product key" value={spProductKey} onChange={(e) => setSpProductKey(e.target.value)} placeholder="XXXXX-XXXXX-XXXXX-XXXXX-XXXXX" />
                  <TextField label="Locale" value={spLocale} onChange={(e) => setSpLocale(e.target.value)} placeholder="en-US" />
                  <TextField label="Time zone" value={spTimeZone} onChange={(e) => setSpTimeZone(e.target.value)} placeholder="UTC" />
                </div>
                <span className="text-xs muted">
                  Sysprep is applied by KVM/libvirt providers only; the answer file drives Windows Setup's specialize/OOBE passes.
                </span>
              </>
            ) : null}
          </div>
        ) : null}

        {submitError ? (
          <div className="banner danger" role="alert">
            <span>
              <strong>The VM was not created.</strong> {submitError.message}
              {submitError.status || submitError.requestId ? (
                <span className="text-xs muted">
                  {" "}
                  ({[submitError.status ? `HTTP ${submitError.status}` : "", submitError.requestId ? `request ${submitError.requestId}` : ""]
                    .filter(Boolean)
                    .join(" · ")}
                  )
                </span>
              ) : null}
            </span>
          </div>
        ) : null}

        {/* Navigation */}
        <div className="row">
          <ActionButton variant="ghost" disabled={step === 0 || submitting} onClick={() => setStep((s) => (s - 1) as StepIndex)}>
            Back
          </ActionButton>
          <span className="spacer" />
          {step < STEPS.length - 1 ? (
            <ActionButton
              variant="primary"
              disabled={!stepValid}
              tooltip={stepValid ? undefined : "Complete this step to continue"}
              onClick={() => setStep((s) => (s + 1) as StepIndex)}
            >
              Next
            </ActionButton>
          ) : (
            <ActionButton
              variant="primary"
              loading={submitting}
              disabled={submitting || !step0Ok || !step1Ok || !step2Ok || !step3Ok}
              onClick={submit}
            >
              Create VM
            </ActionButton>
          )}
        </div>
      </div>
    </div>
  );
}
