package kvm

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"testing"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func findPool(t *testing.T, p *Provider, name string) (vp.StoragePool, bool) {
	t.Helper()
	pools, err := p.ListStorage(t.Context())
	if err != nil {
		t.Fatalf("ListStorage: %v", err)
	}
	for _, pl := range pools {
		if pl.Name == name {
			return pl, true
		}
	}
	return vp.StoragePool{}, false
}

func findNet(t *testing.T, p *Provider, name string) (vp.Network, bool) {
	t.Helper()
	nets, err := p.ListNetworks(t.Context())
	if err != nil {
		t.Fatalf("ListNetworks: %v", err)
	}
	for _, n := range nets {
		if n.Name == name {
			return n, true
		}
	}
	return vp.Network{}, false
}

// TestReal_StoragePools: a directory pool is really built on the host, serves
// volumes and VM disks, is protected while in use, and is removed with its
// directory. Pools that cannot start (unreachable NFS, missing volume group) are
// NOT left defined.
func TestReal_StoragePools(t *testing.T) {
	pr := realProof(t, "pool")
	name := pr.name("dir")
	dir := "/var/lib/libvirt/" + name
	if _, err := pr.p.CreateStoragePool(pr.ctx, vp.StoragePoolSpec{Name: name, Type: "dir", TargetPath: dir, Build: true, Autostart: true}); err != nil {
		t.Fatalf("CreateStoragePool: %v", err)
	}
	pool, ok := findPool(t, pr.p, name)
	if !ok || pool.Type != "dir" || !pool.Accessible || pool.TargetPath != dir || !pool.Autostart || pool.CapacityGB <= 0 {
		t.Fatalf("pool read back: %+v (found %v)", pool, ok)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("the pool directory %s was not built on the host: %v", dir, err)
	}
	if _, err := pr.p.CreateStoragePool(pr.ctx, vp.StoragePoolSpec{Name: name, Type: "dir", TargetPath: dir}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("a duplicate pool name must be ErrConflict, got %v", err)
	}
	// A volume and a VM disk in the new pool.
	if _, err := pr.p.CreateVolume(pr.ctx, vp.VolumeSpec{Name: pr.name("data.qcow2"), StorageID: name, CapacityGB: 0.0625}); err != nil {
		t.Fatalf("CreateVolume in the new pool: %v", err)
	}
	id := pr.emptyVM("vm", false, func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{CapacityGB: 0.0625, StorageID: name}} })
	d := getVM(t, pr.p, id)
	if !strings.HasPrefix(d.Disks[0].Path, dir+"/") || d.Disks[0].StorageID != name {
		t.Fatalf("the VM disk must live in the new pool: %+v", d.Disks[0])
	}
	vols, err := pr.p.ListVolumes(pr.ctx, name)
	if err != nil || len(vols) != 2 {
		t.Fatalf("ListVolumes(new pool): %d volumes, %v", len(vols), err)
	}
	// In use: neither stop nor delete.
	if _, err := pr.p.SetStoragePoolActive(pr.ctx, name, false); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("stopping a pool that holds a VM disk must be ErrConflict, got %v", err)
	}
	if _, err := pr.p.DeleteStoragePool(pr.ctx, name, false); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("deleting a pool that holds a VM disk must be ErrConflict, got %v", err)
	}
	pr.deleteVM(id)
	// Still one volume: deleting WITH data is refused, the pool stays usable.
	if _, err := pr.p.DeleteStoragePool(pr.ctx, name, true); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("deleting the data of a non-empty pool must be ErrConflict, got %v", err)
	}
	if pool, _ := findPool(t, pr.p, name); !pool.Accessible {
		t.Fatal("the refused delete stopped the pool")
	}
	if _, err := pr.p.DeleteVolume(pr.ctx, name, pr.name("data.qcow2")); err != nil {
		t.Fatalf("DeleteVolume: %v", err)
	}
	// stop / start
	if _, err := pr.p.SetStoragePoolActive(pr.ctx, name, false); err != nil {
		t.Fatalf("stop pool: %v", err)
	}
	if pool, _ := findPool(t, pr.p, name); pool.Accessible {
		t.Fatal("the pool is still active after being stopped")
	}
	if _, err := pr.p.SetStoragePoolActive(pr.ctx, name, true); err != nil {
		t.Fatalf("start pool: %v", err)
	}
	if pool, _ := findPool(t, pr.p, name); !pool.Accessible {
		t.Fatal("the pool is not active after being started")
	}
	// delete with its (empty) directory
	if _, err := pr.p.DeleteStoragePool(pr.ctx, name, true); err != nil {
		t.Fatalf("DeleteStoragePool: %v", err)
	}
	if _, ok := findPool(t, pr.p, name); ok {
		t.Fatal("the deleted pool is still listed")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the pool directory %s survived DeleteStoragePool(deleteData): %v", dir, err)
	}
	if _, err := pr.p.DeleteStoragePool(pr.ctx, name, false); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("deleting a missing pool must be ErrNotFound, got %v", err)
	}

	// Pools that cannot start must not stay defined (no half-created object).
	for _, spec := range []vp.StoragePoolSpec{
		{Name: pr.name("nfs"), Type: "netfs", SourceHosts: []string{"127.0.0.1"}, SourcePath: "/unihv-proof-no-such-export", TargetPath: "/var/lib/libvirt/" + pr.name("nfs-mnt"), Build: true},
		{Name: pr.name("lvm"), Type: "logical", SourceName: "unihv_proof_no_such_vg"},
	} {
		_, err := pr.p.CreateStoragePool(pr.ctx, spec)
		if err == nil {
			t.Errorf("a %s pool on a source that does not exist must fail", spec.Type)
		}
		if _, ok := findPool(t, pr.p, spec.Name); ok {
			t.Errorf("the failed %s pool was left defined", spec.Type)
		}
		t.Logf("%s pool on a missing source: refused (%v), nothing left defined", spec.Type, err)
	}
	_ = os.Remove("/var/lib/libvirt/" + pr.name("nfs-mnt"))
	// Spec validation.
	for what, spec := range map[string]vp.StoragePoolSpec{
		"relative path":       {Name: pr.name("x"), Type: "dir", TargetPath: "relative/dir"},
		"nfs without server":  {Name: pr.name("x"), Type: "netfs", SourcePath: "/export", TargetPath: "/mnt/x"},
		"iscsi without iqn":   {Name: pr.name("x"), Type: "iscsi", SourceHosts: []string{"10.0.0.1"}, SourceName: "target0"},
		"rbd without monitor": {Name: pr.name("x"), Type: "rbd", SourceName: "rbd"},
		"unknown type":        {Name: pr.name("x"), Type: "floppy"},
		"bad name":            {Name: "a b<c>", Type: "dir", TargetPath: "/tmp/x"},
		"auth without secret": {Name: pr.name("x"), Type: "rbd", SourceName: "rbd", SourceHosts: []string{"mon1"}, AuthUsername: "admin"},
	} {
		if _, err := pr.p.CreateStoragePool(pr.ctx, spec); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("%s: expected ErrInvalidSpec, got %v", what, err)
		}
	}
}

// TestReal_NetworksIPAM: managed networks honour the CIDR / DHCP range / static
// reservations given at creation, reservations are added / changed / removed on
// the running network (and persisted), a VLAN that cannot be honoured is refused,
// and a bridge network attaches VMs to an existing host bridge.
func TestReal_NetworksIPAM(t *testing.T) {
	pr := realProof(t, "net")
	name := pr.name("iso")
	const cidr = "10.213.77.0/24"
	_, err := pr.p.CreateNetworkWithOptions(pr.ctx,
		vp.NetworkSpec{Name: name, Type: "isolated", CIDR: cidr},
		vp.NetworkOptions{DHCPStart: "10.213.77.100", DHCPEnd: "10.213.77.150", Domain: "proof.lan",
			Hosts: []vp.DHCPHost{{MAC: "52:54:00:AA:BB:10", IP: "10.213.77.10", Name: "fixed"}}})
	if err != nil {
		t.Fatalf("CreateNetworkWithOptions: %v", err)
	}
	n, ok := findNet(t, pr.p, name)
	if !ok || n.Type != "isolated" || n.CIDR != cidr || n.DHCPStart != "10.213.77.100" || n.DHCPEnd != "10.213.77.150" || n.Bridge == "" || !n.Active {
		t.Fatalf("network read back: %+v (found %v)", n, ok)
	}
	// The bridge really exists on the host (when the test runs there).
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/sys/class/net/" + n.Bridge); err != nil {
			t.Errorf("host bridge %s of the network does not exist: %v", n.Bridge, err)
		}
	}
	netXML := func(flags uint32) string {
		t.Helper()
		h, err := pr.live.networkHandle(n.ID)
		if err != nil {
			t.Fatal(err)
		}
		pr.own(h.Name)
		x, err := pr.live.l.NetworkGetXMLDesc(h, flags)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	xmlHas(t, "network XML", netXML(0), "<domain name='proof.lan'", "<range start='10.213.77.100' end='10.213.77.150'/>")
	res, err := pr.p.ListDHCPReservations(pr.ctx, n.ID)
	if err != nil || len(res) != 1 || res[0].MAC != "52:54:00:aa:bb:10" || res[0].IP != "10.213.77.10" || res[0].Name != "fixed" {
		t.Fatalf("reservations after create: %+v, %v", res, err)
	}
	// add
	if err := pr.p.ReserveDHCPHost(pr.ctx, n.ID, vp.DHCPHost{MAC: "52:54:00:aa:bb:11", IP: "10.213.77.11", Name: "second"}); err != nil {
		t.Fatalf("ReserveDHCPHost: %v", err)
	}
	const inactiveFlag = 1 // VIR_NETWORK_XML_INACTIVE
	for _, x := range []string{netXML(0), netXML(inactiveFlag)} {
		xmlHas(t, "live and persistent network XML", x, "52:54:00:aa:bb:11", "10.213.77.11")
	}
	// change the address of an existing MAC
	if err := pr.p.ReserveDHCPHost(pr.ctx, n.ID, vp.DHCPHost{MAC: "52:54:00:aa:bb:11", IP: "10.213.77.12", Name: "second"}); err != nil {
		t.Fatalf("ReserveDHCPHost (modify): %v", err)
	}
	res, _ = pr.p.ListDHCPReservations(pr.ctx, n.ID)
	if len(res) != 2 || res[1].IP != "10.213.77.12" {
		t.Fatalf("reservations after modify: %+v", res)
	}
	// refusals
	if err := pr.p.ReserveDHCPHost(pr.ctx, n.ID, vp.DHCPHost{MAC: "52:54:00:aa:bb:99", IP: "10.213.77.10"}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("reserving an address already reserved must be ErrConflict, got %v", err)
	}
	for what, h := range map[string]vp.DHCPHost{
		"outside the subnet": {MAC: "52:54:00:aa:bb:20", IP: "192.168.200.5"},
		"the gateway":        {MAC: "52:54:00:aa:bb:20", IP: "10.213.77.1"},
		"bad MAC":            {MAC: "not-a-mac", IP: "10.213.77.20"},
		"bad IP":             {MAC: "52:54:00:aa:bb:20", IP: "10.213.77.999"},
	} {
		if err := pr.p.ReserveDHCPHost(pr.ctx, n.ID, h); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("reserving %s must be ErrInvalidSpec, got %v", what, err)
		}
	}
	// remove
	if err := pr.p.ReleaseDHCPHost(pr.ctx, n.ID, "52:54:00:AA:BB:11"); err != nil {
		t.Fatalf("ReleaseDHCPHost: %v", err)
	}
	if err := pr.p.ReleaseDHCPHost(pr.ctx, n.ID, "52:54:00:aa:bb:11"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("releasing a MAC with no reservation must be ErrNotFound, got %v", err)
	}
	if res, _ := pr.p.ListDHCPReservations(pr.ctx, n.ID); len(res) != 1 {
		t.Fatalf("reservations after release: %+v", res)
	}
	if strings.Contains(netXML(inactiveFlag), "52:54:00:aa:bb:11") {
		t.Error("the released reservation is still in the persistent definition")
	}
	// leases: a real query; no guest has asked for an address on this network.
	leases, err := pr.p.ListDHCPLeases(pr.ctx, n.ID)
	if err != nil || len(leases) != 0 {
		t.Fatalf("ListDHCPLeases: %+v, %v", leases, err)
	}

	// VLAN: honoured or refused, never ignored.
	for what, c := range map[string]struct {
		spec vp.NetworkSpec
		opts vp.NetworkOptions
	}{
		"VLAN on a NAT network":         {vp.NetworkSpec{Name: pr.name("v1"), Type: "nat", VLAN: 42}, vp.NetworkOptions{}},
		"VLAN on a Linux bridge":        {vp.NetworkSpec{Name: pr.name("v2"), Type: "bridge", Bridge: "virbr0", VLAN: 42}, vp.NetworkOptions{}},
		"trunk on an isolated network":  {vp.NetworkSpec{Name: pr.name("v3"), Type: "isolated"}, vp.NetworkOptions{TrunkVLANs: []int{10, 20}}},
		"bridge network without bridge": {vp.NetworkSpec{Name: pr.name("v4"), Type: "bridge"}, vp.NetworkOptions{}},
		"DHCP range outside the CIDR":   {vp.NetworkSpec{Name: pr.name("v5"), Type: "nat", CIDR: "10.213.78.0/24"}, vp.NetworkOptions{DHCPStart: "10.9.9.1", DHCPEnd: "10.9.9.9"}},
		"VLAN tag out of range":         {vp.NetworkSpec{Name: pr.name("v6"), Type: "bridge", Bridge: "virbr0", VLAN: 4999}, vp.NetworkOptions{OpenVSwitch: true}},
		"unknown type":                  {vp.NetworkSpec{Name: pr.name("v7"), Type: "token-ring"}, vp.NetworkOptions{}},
	} {
		if _, err := pr.p.CreateNetworkWithOptions(pr.ctx, c.spec, c.opts); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("%s: expected ErrInvalidSpec, got %v", what, err)
		}
		if _, left := findNet(t, pr.p, c.spec.Name); left {
			t.Errorf("%s: the refused network exists", what)
		}
	}

	// A bridge network on an existing host bridge; a VM NIC on it starts.
	brName := pr.name("br")
	if _, err := pr.p.CreateNetwork(pr.ctx, vp.NetworkSpec{Name: brName, Type: "bridge", Bridge: "virbr0"}); err != nil {
		t.Fatalf("bridge network: %v", err)
	}
	br, ok := findNet(t, pr.p, brName)
	if !ok || br.Type != "bridge" || br.Bridge != "virbr0" || !br.Active {
		t.Fatalf("bridge network read back: %+v", br)
	}
	id := pr.emptyVM("vm", true, func(s *vp.VMSpec) {
		s.NICs = []vp.NICSpec{{NetworkID: brName}, {NetworkID: name, MAC: "52:54:00:aa:bb:10"}}
	})
	d := getVM(t, pr.p, id)
	if d.State != vp.StateRunning || len(d.NICs) != 2 || d.NICs[0].NetworkID != brName {
		t.Fatalf("VM on the proof networks: state %s, NICs %+v", d.State, d.NICs)
	}
	xmlHas(t, "running VM on a bridge network", rawXML(t, pr.live, id, 0), "bridge='virbr0'")
	pr.deleteVM(id)
	for _, nn := range []vp.Network{n, br} {
		pr.own(nn.Name)
		if _, err := pr.p.DeleteNetwork(pr.ctx, nn.ID); err != nil {
			t.Fatalf("DeleteNetwork %s: %v", nn.Name, err)
		}
	}
	if _, ok := findNet(t, pr.p, name); ok {
		t.Fatal("the deleted network is still listed")
	}
}

// TestReal_Firewall: nwfilter-based per-NIC filters are defined, read back,
// replaced, bound to a NIC of a VM that starts with them, protected while bound,
// and removed.
func TestReal_Firewall(t *testing.T) {
	pr := realProof(t, "fw")
	name := pr.name("web")
	rules := []vp.FirewallRule{
		{Action: "accept", Direction: "in", Protocol: "tcp", PortStart: 22, RemoteCIDR: "10.0.0.0/8", Priority: 100},
		{Action: "accept", Direction: "in", Protocol: "tcp", PortStart: 8000, PortEnd: 8080},
		{Action: "accept", Direction: "out", Protocol: "all"},
		{Action: "drop", Direction: "in", Protocol: "all", Priority: 900},
	}
	if err := pr.p.SetFirewallFilter(pr.ctx, vp.FirewallFilter{Name: name, Rules: rules}); err != nil {
		t.Fatalf("SetFirewallFilter: %v", err)
	}
	get := func() (vp.FirewallFilter, bool) {
		t.Helper()
		all, err := pr.p.ListFirewallFilters(pr.ctx)
		if err != nil {
			t.Fatalf("ListFirewallFilters: %v", err)
		}
		for _, f := range all {
			if f.Name == name {
				return f, true
			}
		}
		return vp.FirewallFilter{}, false
	}
	f, ok := get()
	if !ok || len(f.Rules) != 4 {
		t.Fatalf("filter read back: %+v (found %v)", f, ok)
	}
	r0, r1, r3 := f.Rules[0], f.Rules[1], f.Rules[3]
	if r0.Action != "accept" || r0.Direction != "in" || r0.Protocol != "tcp" || r0.PortStart != 22 || r0.PortEnd != 22 || r0.RemoteCIDR != "10.0.0.0/8" || r0.Priority != 100 {
		t.Errorf("rule 1 read back: %+v", r0)
	}
	if r1.PortStart != 8000 || r1.PortEnd != 8080 || r1.RemoteCIDR != "" {
		t.Errorf("rule 2 read back: %+v", r1)
	}
	if r3.Action != "drop" || r3.Protocol != "all" || r3.Priority != 900 {
		t.Errorf("rule 4 read back: %+v", r3)
	}
	// replace
	if err := pr.p.SetFirewallFilter(pr.ctx, vp.FirewallFilter{Name: name, Rules: rules[:2]}); err != nil {
		t.Fatalf("SetFirewallFilter (replace): %v", err)
	}
	if f, _ := get(); len(f.Rules) != 2 {
		t.Fatalf("after replacing the rules: %+v", f)
	}
	// bound to a NIC of a VM that starts
	id := pr.emptyVM("vm", true, func(s *vp.VMSpec) { s.NICs = []vp.NICSpec{{NetworkID: "default", FilterRef: name}} })
	d := getVM(t, pr.p, id)
	if d.State != vp.StateRunning || d.NICs[0].FilterRef != name {
		t.Fatalf("VM with a filtered NIC: state %s, NIC %+v", d.State, d.NICs[0])
	}
	// libvirt's own statement that the filter is instantiated on the VM's tap device.
	bindings, _, err := pr.live.l.ConnectListAllNwfilterBindings(1, 0)
	if err != nil {
		t.Fatalf("list nwfilter bindings: %v", err)
	}
	bound := ""
	for _, bnd := range bindings {
		if bnd.Filtername == name {
			bound = bnd.Portdev
		}
	}
	if bound == "" {
		t.Fatalf("libvirt reports no nwfilter binding for filter %s on the running VM: %+v", name, bindings)
	}
	// ... and the packet filter of the host itself, when the test can read it.
	if out, err := exec.Command("iptables", "-S").CombinedOutput(); err == nil && isLoopbackHost(pr.live.es.host()) {
		if regexp.MustCompile(`F[IO]-`+regexp.QuoteMeta(bound)).Match(out) && strings.Contains(string(out), "--dport 22") {
			t.Logf("host iptables holds the filter's chains for %s (including the port-22 rule)", bound)
		} else {
			t.Errorf("libvirt bound the filter to %s but the host iptables shows no chain/rule for it:\n%s", bound, out)
		}
	}
	if err := pr.p.DeleteFirewallFilter(pr.ctx, name); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("deleting a filter bound to a NIC must be ErrConflict, got %v", err)
	}
	// hot-attach a filtered NIC too, then refuse an unknown filter.
	if _, err := pr.p.AttachNIC(pr.ctx, id, vp.NICSpec{NetworkID: "default", FilterRef: name}); err != nil {
		t.Fatalf("AttachNIC with a filter: %v", err)
	}
	if _, err := pr.p.AttachNIC(pr.ctx, id, vp.NICSpec{NetworkID: "default", FilterRef: pr.name("missing")}); err == nil {
		t.Error("attaching a NIC bound to a filter that does not exist must fail")
	}
	pr.deleteVM(id)
	if err := pr.p.DeleteFirewallFilter(pr.ctx, name); err != nil {
		t.Fatalf("DeleteFirewallFilter: %v", err)
	}
	if _, ok := get(); ok {
		t.Fatal("the deleted filter is still listed")
	}
	if err := pr.p.DeleteFirewallFilter(pr.ctx, name); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("deleting a missing filter must be ErrNotFound, got %v", err)
	}
	for what, bad := range map[string]vp.FirewallRule{
		"unknown action":   {Action: "tarpit", Direction: "in", Protocol: "tcp"},
		"unknown protocol": {Action: "drop", Direction: "in", Protocol: "ipx"},
		"port on icmp":     {Action: "drop", Direction: "in", Protocol: "icmp", PortStart: 80},
		"bad CIDR":         {Action: "drop", Direction: "in", Protocol: "tcp", RemoteCIDR: "10.0.0.0/99"},
		"inverted range":   {Action: "drop", Direction: "in", Protocol: "tcp", PortStart: 90, PortEnd: 80},
	} {
		if err := pr.p.SetFirewallFilter(pr.ctx, vp.FirewallFilter{Name: pr.name("bad"), Rules: []vp.FirewallRule{bad}}); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("%s: expected ErrInvalidSpec, got %v", what, err)
		}
	}
}

// TestReal_HostInfo: host details, the hardware choices the host accepts and its
// passthrough-capable devices come from libvirt and match what the host itself
// reports.
func TestReal_HostInfo(t *testing.T) {
	pr := realProof(t, "host")
	hd, err := pr.p.HostDetails(pr.ctx, "")
	if err != nil {
		t.Fatalf("HostDetails: %v", err)
	}
	if hd.CPUs <= 0 || hd.MemoryMB <= 0 || hd.CPUModel == "" || hd.Arch == "" || len(hd.CPUFeatures) == 0 ||
		hd.Virtualization != pr.live.virtType || hd.StoragePools < 1 || hd.Networks < 1 || hd.StorageCapacityGB <= 0 || hd.HypervisorVersion == "" {
		t.Fatalf("host details: %+v", hd)
	}
	cellCPUs := 0
	var cellMem int64
	for _, c := range hd.NUMA {
		cellCPUs += len(c.CPUs)
		cellMem += c.MemoryMB
	}
	if len(hd.NUMA) == 0 || cellCPUs != hd.CPUs {
		t.Errorf("NUMA cells hold %d CPUs but the host has %d: %+v", cellCPUs, hd.CPUs, hd.NUMA)
	}
	if (pr.live.virtType == "qemu") != (len(hd.Notes) > 0) {
		t.Errorf("the TCG caveat must be in Notes exactly when there is no KVM: %v", hd.Notes)
	}
	// Cross-check with the host itself (the test runs on the hypervisor here).
	if out, err := exec.Command("nproc", "--all").Output(); err == nil && isLoopbackHost(pr.live.es.host()) {
		if got := strings.TrimSpace(string(out)); got != itoa(hd.CPUs) {
			t.Errorf("host reports %s CPUs, HostDetails says %d", got, hd.CPUs)
		}
	}
	if _, err := pr.p.HostDetails(pr.ctx, "some-other-host"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("HostDetails(unknown host) must be ErrNotFound, got %v", err)
	}
	t.Logf("host: %d CPUs (%s %s), %d MB, %d NUMA cell(s), hugepages %+v, virtualization %s", hd.CPUs, hd.CPUVendor, hd.CPUModel, hd.MemoryMB, len(hd.NUMA), hd.HugePages, hd.Virtualization)

	q35, err := pr.p.HardwareCapabilities(pr.ctx, "", "q35")
	if err != nil {
		t.Fatalf("HardwareCapabilities(q35): %v", err)
	}
	pc, err := pr.p.HardwareCapabilities(pr.ctx, "", "i440fx")
	if err != nil {
		t.Fatalf("HardwareCapabilities(i440fx): %v", err)
	}
	in := func(list []string, v string) bool {
		for _, s := range list {
			if s == v {
				return true
			}
		}
		return false
	}
	if q35.VirtType != pr.live.virtType || !strings.Contains(q35.MachineType, "q35") || !in(q35.DiskBuses, "virtio") || !in(q35.DiskBuses, "sata") ||
		in(q35.DiskBuses, "ide") || len(q35.CPUModels) == 0 || !in(q35.GraphicsTypes, "vnc") || q35.MaxVCPUs <= 0 ||
		!in(q35.Firmwares, "bios") || !strings.Contains(q35.Raw, "<domainCapabilities>") || len(q35.MachineTypes) == 0 {
		t.Errorf("q35 capabilities: %+v", q35)
	}
	if !in(pc.DiskBuses, "ide") || strings.Contains(pc.MachineType, "q35") {
		t.Errorf("i440fx capabilities must offer the IDE bus: %+v", pc.DiskBuses)
	}
	// They agree with libvirt's own answer.
	raw := run(t, "virsh", "-c", "qemu:///system", "domcapabilities", "--machine", "q35", "--virttype", pr.live.virtType, "--arch", "x86_64")
	if isLoopbackHost(pr.live.es.host()) && strings.TrimSpace(raw) != strings.TrimSpace(q35.Raw) {
		t.Errorf("HardwareCapabilities.Raw differs from `virsh domcapabilities`")
	}
	if _, err := pr.p.HardwareCapabilities(pr.ctx, "", "no-such-machine-9"); err == nil {
		t.Error("capabilities of an unknown machine type must fail")
	}

	// Host devices.
	devs, err := pr.p.ListHostDevices(pr.ctx, "", "")
	if err != nil {
		t.Fatalf("ListHostDevices: %v", err)
	}
	counts := map[string]int{}
	pciRe := regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	for _, dv := range devs {
		counts[dv.Kind]++
		if dv.ID == "" || (dv.Kind == "pci" && !pciRe.MatchString(dv.Address)) {
			t.Errorf("malformed host device: %+v", dv)
		}
	}
	for kind, capName := range map[string]string{"pci": "pci", "usb": "usb_device", "mdev": "mdev"} {
		names, lerr := pr.live.l.NodeListDevices(libvirt.OptString{capName}, 4096, 0)
		if lerr != nil {
			continue
		}
		if counts[kind] != len(names) {
			t.Errorf("libvirt lists %d %s device(s), ListHostDevices returned %d", len(names), kind, counts[kind])
		}
		only, err := pr.p.ListHostDevices(pr.ctx, "", kind)
		if err != nil || len(only) != len(names) {
			t.Errorf("ListHostDevices(%s): %d devices, %v (libvirt: %d)", kind, len(only), err, len(names))
		}
	}
	t.Logf("host devices: %d PCI, %d USB, %d mediated", counts["pci"], counts["usb"], counts["mdev"])
	for _, dv := range devs {
		if dv.Kind == "pci" {
			t.Logf("  e.g. %s %s [%s:%s] driver=%q iommuGroup=%d", dv.Address, dv.Product, dv.VendorID, dv.ProductID, dv.Driver, dv.IOMMUGroup)
			break
		}
	}
	if _, err := pr.p.ListHostDevices(pr.ctx, "", "scsi-tape"); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("unknown device kind must be ErrInvalidSpec, got %v", err)
	}

	// Passthrough: the definition is accepted and read back. It cannot START here
	// (no IOMMU under software emulation) — the start must fail, not pretend.
	id := pr.emptyVM("pt", false, func(s *vp.VMSpec) {
		s.Hardware = &vp.HardwareSpec{HostDevices: []vp.HostDeviceSpec{
			{Type: "pci", Address: "0000:7f:1d.3"},
			{Type: "usb", VendorID: "1d6b", ProductID: "0x0002"},
			{Type: "mdev", MdevUUID: "4b20d080-1b54-4048-85b3-a6a62d165c01"},
		}}
		s.NICs = []vp.NICSpec{{SourceType: "hostdev", HostDevice: "0000:7f:10.1", VLAN: 42, MAC: "52:54:00:aa:dd:01"}}
	})
	defer pr.deleteVM(id)
	d := getVM(t, pr.p, id)
	hw := d.Hardware
	if len(hw.HostDevices) != 3 || hw.HostDevices[0].Address != "0000:7f:1d.3" || hw.HostDevices[1].VendorID != "0x1d6b" ||
		hw.HostDevices[1].ProductID != "0x0002" || hw.HostDevices[2].MdevUUID != "4b20d080-1b54-4048-85b3-a6a62d165c01" {
		t.Errorf("passthrough devices read back: %+v", hw.HostDevices)
	}
	if len(d.NICs) != 1 || d.NICs[0].SourceType != "hostdev" || d.NICs[0].VLAN != 42 {
		t.Errorf("SR-IOV NIC read back: %+v", d.NICs)
	}
	xmlHas(t, "passthrough definition", rawXML(t, pr.live, id, libvirt.DomainXMLInactive),
		"<hostdev mode='subsystem' type='pci' managed='yes'>", "<hostdev mode='subsystem' type='usb' managed='yes'>",
		"type='mdev'", "<interface type='hostdev' managed='yes'>", "<tag id='42'/>")
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err == nil {
		t.Error("a VM with passthrough devices that do not exist on this host started")
	} else {
		t.Logf("passthrough VM: defined and read back; start refused on this host as expected (%v)", err)
	}
	if st := getVM(t, pr.p, id).State; st != vp.StateStopped {
		t.Errorf("after the refused start the VM is %s", st)
	}
}

// TestReal_MigrationPreflight runs the host-migration pre-flight checks against a
// REAL libvirt destination — the same host, which they must detect and refuse.
// The migration itself needs a second host: see TestReal_MigrateToSecondHost.
func TestReal_MigrationPreflight(t *testing.T) {
	pr := realProof(t, "mig")
	if pr.live.es.transport != "tcp" {
		t.Skip("needs a tcp:// endpoint to address the same libvirt as a destination")
	}
	// Not advertised, and unreachable through the default live provider.
	if pr.p.Capabilities().Has(vp.CapHostMigrate) {
		t.Fatal("CapHostMigrate must not be advertised: migration to another host is not validated end to end")
	}
	id := pr.emptyVM("vm", false, nil)
	defer pr.deleteVM(id)
	dest := "qemu+tcp://" + pr.live.es.addr + "/system"
	if _, err := pr.p.MigrateToHost(pr.ctx, id, dest, vp.HostMigrateOptions{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("MigrateToHost on the default provider must be ErrUnsupported, got %v", err)
	}
	// Opted in (as an operator would for a two-host validation).
	p := New("kvm-proof-mig", WithBackend(pr.live), WithCaps(LiveCaps|vp.CapHostMigrate))
	check, err := p.CheckMigration(pr.ctx, id, dest, vp.HostMigrateOptions{})
	if err != nil {
		t.Fatalf("CheckMigration: %v", err)
	}
	if check.Compatible {
		t.Fatalf("migrating a VM onto its own host must be refused by the pre-flight checks: %+v", check)
	}
	joined := strings.Join(check.Reasons, " | ")
	if !strings.Contains(joined, "same UUID") {
		t.Errorf("the pre-flight check must say the VM already exists on the destination: %s", joined)
	}
	if strings.Contains(joined, "NOT checked") || strings.Contains(joined, "lacks features") {
		t.Errorf("the CPU comparison must have run against the destination and found the same CPU: %s", joined)
	}
	t.Logf("pre-flight against %s: %s", dest, joined)
	if _, err := p.MigrateToHost(pr.ctx, id, dest, vp.HostMigrateOptions{}); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("MigrateToHost must refuse when the pre-flight checks fail, got %v", err)
	}
	if _, err := p.GetVM(pr.ctx, id); err != nil {
		t.Fatalf("the refused migration lost the VM: %v", err)
	}
	// Live migration of a stopped VM / storage copy offline.
	if _, err := p.CheckMigration(pr.ctx, id, dest, vp.HostMigrateOptions{Live: true}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("a live migration of a stopped VM must be ErrConflict, got %v", err)
	}
	if _, err := p.CheckMigration(pr.ctx, id, dest, vp.HostMigrateOptions{CopyStorage: true}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("an offline migration with storage copy must be ErrUnsupported, got %v", err)
	}
	for _, bad := range []string{"", "host2", "esx://host2/system", "qemu+tcp://host2/session", "qemu+carrier-pigeon://host2/system"} {
		if _, err := p.CheckMigration(pr.ctx, id, bad, vp.HostMigrateOptions{}); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("destination %q must be ErrInvalidSpec, got %v", bad, err)
		}
	}
	// An unreachable destination is a blocking reason, not an error or a pass.
	check, err = p.CheckMigration(pr.ctx, id, "qemu+tcp://127.0.0.1:1/system", vp.HostMigrateOptions{})
	if err != nil || check.Compatible || !strings.Contains(strings.Join(check.Reasons, " "), "not reachable") {
		t.Errorf("unreachable destination: %+v, %v", check, err)
	}
}

// TestReal_MigrateToSecondHost really migrates a VM to another libvirt host. It
// needs UNIHV_LIBVIRT_MIGRATE_DEST_URI (e.g. qemu+tcp://host2/system), reachable
// from the SOURCE libvirtd, with shared storage or copyStorage on a running VM.
func TestReal_MigrateToSecondHost(t *testing.T) {
	dest := os.Getenv("UNIHV_LIBVIRT_MIGRATE_DEST_URI")
	if dest == "" {
		t.Skip("set UNIHV_LIBVIRT_MIGRATE_DEST_URI to a SECOND libvirt host to run the real host migration (not available in this environment)")
	}
	pr := realProof(t, "mig2")
	p := New("kvm-proof-mig2", WithBackend(pr.live), WithCaps(LiveCaps|vp.CapHostMigrate))
	id := pr.emptyVM("vm", true, nil)
	defer pr.deleteVM(id)
	name := getVM(t, pr.p, id).Name
	opts := vp.HostMigrateOptions{Live: true, CopyStorage: true}
	check, err := p.CheckMigration(pr.ctx, id, dest, opts)
	if err != nil || !check.Compatible {
		t.Fatalf("pre-flight: %+v, %v", check, err)
	}
	if _, err := p.MigrateToHost(pr.ctx, id, dest, opts); err != nil {
		t.Fatalf("MigrateToHost: %v", err)
	}
	if _, err := pr.p.GetVM(pr.ctx, id); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("after the migration the VM must be gone from the source, got %v", err)
	}
	md, _ := parseMigrateDest(dest)
	if md.endpoint == "" {
		t.Skip("destination not reachable by the pure-Go client: verify the VM there by hand")
	}
	dp, err := NewLiveWithID("kvm-proof-dest", md.endpoint)
	if err != nil {
		t.Fatalf("connect to the destination: %v", err)
	}
	defer dp.Close()
	vms, err := dp.ListVMs(pr.ctx, vp.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vms {
		if v.Name == name {
			if v.State != vp.StateRunning {
				t.Fatalf("the migrated VM is %s on the destination", v.State)
			}
			_, _ = dp.DeleteVM(pr.ctx, v.ID, vp.DeleteOptions{Force: true, DeleteDisks: true})
			return
		}
	}
	t.Fatal("the migrated VM is not on the destination")
}
