// live_net.go: virtual networks beyond the basics — VLAN / Open vSwitch bridges,
// explicit DHCP ranges and static reservations (basic IPAM: leases + NetworkUpdate
// reservations), and nwfilter-based per-NIC firewall filters.
package kvm

import (
	"encoding/xml"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// validateNetworkSpec refuses what cannot be honoured instead of ignoring it.
func validateNetworkSpec(spec vp.NetworkSpec, opts vp.NetworkOptions) error {
	if !nameRe.MatchString(spec.Name) {
		return invalid("bad network name %q", spec.Name)
	}
	typ := strings.ToLower(spec.Type)
	switch typ {
	case "", "isolated", "nat", "route", "bridge", "vlan":
	default:
		return invalid("unknown network type %q (nat, isolated, route, bridge, vlan)", spec.Type)
	}
	if spec.VLAN < 0 || spec.VLAN > 4094 {
		return invalid("VLAN tag %d out of range (1-4094)", spec.VLAN)
	}
	for _, t := range opts.TrunkVLANs {
		if t < 1 || t > 4094 {
			return invalid("trunk VLAN tag %d out of range (1-4094)", t)
		}
	}
	tagged := spec.VLAN > 0 || len(opts.TrunkVLANs) > 0
	switch typ {
	case "bridge", "vlan":
		if strings.TrimSpace(spec.Bridge) == "" {
			return invalid("a %s network needs the host bridge to attach to (bridge)", typ)
		}
		if typ == "vlan" && !tagged {
			return invalid("a vlan network needs a VLAN tag")
		}
		// libvirt tags traffic on a host bridge only through an Open vSwitch port; a
		// Linux bridge needs a VLAN sub-interface created on the host instead.
		if tagged && typ == "bridge" && !opts.OpenVSwitch {
			return invalid("VLAN tagging on host bridge %q needs an Open vSwitch bridge (set openVSwitch), or bridge a VLAN sub-interface on the host and use it untagged", spec.Bridge)
		}
		if spec.CIDR != "" || opts.DHCPStart != "" || len(opts.Hosts) > 0 {
			return invalid("a %s network uses the addressing of the physical network: no CIDR / DHCP can be set on it", typ)
		}
	default:
		if tagged {
			return invalid("a VLAN tag is only supported on a bridge network backed by Open vSwitch, not on a %s network", firstNonEmpty(typ, "isolated"))
		}
	}
	if spec.CIDR != "" {
		_, ipnet, err := net.ParseCIDR(spec.CIDR)
		if err != nil || ipnet.IP.To4() == nil {
			return invalid("bad IPv4 CIDR %q", spec.CIDR)
		}
		if ones, _ := ipnet.Mask.Size(); ones > 30 {
			return invalid("CIDR %q is too small for a managed network", spec.CIDR)
		}
		inNet := func(what, s string) error {
			ip := net.ParseIP(s)
			if ip == nil || !ipnet.Contains(ip) {
				return invalid("%s %q is not inside %s", what, s, spec.CIDR)
			}
			return nil
		}
		if (opts.DHCPStart == "") != (opts.DHCPEnd == "") {
			return invalid("give both ends of the DHCP range")
		}
		if opts.DHCPStart != "" {
			if err := inNet("DHCP range start", opts.DHCPStart); err != nil {
				return err
			}
			if err := inNet("DHCP range end", opts.DHCPEnd); err != nil {
				return err
			}
		}
		for _, h := range opts.Hosts {
			if _, err := net.ParseMAC(h.MAC); err != nil {
				return invalid("bad MAC address %q in DHCP reservation", h.MAC)
			}
			if err := inNet("reserved address", h.IP); err != nil {
				return err
			}
		}
	} else if opts.DHCPStart != "" || len(opts.Hosts) > 0 {
		return invalid("a DHCP range / reservation needs the network CIDR")
	}
	if opts.Domain != "" && !nameRe.MatchString(opts.Domain) {
		return invalid("bad DNS domain %q", opts.Domain)
	}
	return nil
}

// renderNetworkXML builds libvirt <network> XML from a NetworkSpec (no options).
func renderNetworkXML(spec vp.NetworkSpec) string {
	return renderNetworkXMLOpts(spec, vp.NetworkOptions{})
}

// renderNetworkXMLOpts builds libvirt <network> XML. Supports nat / route (managed
// IP + DHCP), isolated, and bridge (host bridge, optionally Open vSwitch + VLAN).
func renderNetworkXMLOpts(spec vp.NetworkSpec, opts vp.NetworkOptions) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "<network>\n")
	fmt.Fprintf(&sb, "  <name>%s</name>\n", xmlEscape(spec.Name))
	typ := strings.ToLower(spec.Type)
	managedBridge := func() {
		if spec.Bridge != "" {
			fmt.Fprintf(&sb, "  <bridge name='%s' stp='on' delay='0'/>\n", xmlEscape(spec.Bridge))
		} else {
			// No name: libvirt picks a free virbrN (a name derived from the network name
			// collides as soon as two networks share a prefix).
			fmt.Fprintf(&sb, "  <bridge stp='on' delay='0'/>\n")
		}
	}
	switch typ {
	case "bridge", "vlan":
		fmt.Fprintf(&sb, "  <forward mode='bridge'/>\n")
		if spec.Bridge != "" {
			fmt.Fprintf(&sb, "  <bridge name='%s'/>\n", xmlEscape(spec.Bridge))
		}
		if opts.OpenVSwitch || typ == "vlan" {
			fmt.Fprintf(&sb, "  <virtualport type='openvswitch'/>\n")
		}
		if spec.VLAN > 0 || len(opts.TrunkVLANs) > 0 {
			if len(opts.TrunkVLANs) > 0 {
				fmt.Fprintf(&sb, "  <vlan trunk='yes'>\n")
				if spec.VLAN > 0 {
					fmt.Fprintf(&sb, "    <tag id='%d' nativeMode='untagged'/>\n", spec.VLAN)
				}
				for _, t := range opts.TrunkVLANs {
					if t != spec.VLAN {
						fmt.Fprintf(&sb, "    <tag id='%d'/>\n", t)
					}
				}
			} else {
				fmt.Fprintf(&sb, "  <vlan>\n    <tag id='%d'/>\n", spec.VLAN)
			}
			fmt.Fprintf(&sb, "  </vlan>\n")
		}
	case "isolated", "":
		// No <forward>: a host-private isolated network.
		managedBridge()
		if opts.Domain != "" {
			fmt.Fprintf(&sb, "  <domain name='%s'/>\n", xmlEscape(opts.Domain))
		}
		appendNetworkIPOpts(&sb, spec.CIDR, opts)
	default: // nat / route
		mode := "nat"
		if typ == "route" {
			mode = "route"
		}
		fmt.Fprintf(&sb, "  <forward mode='%s'/>\n", mode)
		managedBridge()
		if opts.Domain != "" {
			fmt.Fprintf(&sb, "  <domain name='%s'/>\n", xmlEscape(opts.Domain))
		}
		// libvirt REQUIRES an IP for nat/route forwarding. Without a CIDR, default to
		// a deterministic per-name managed subnet (192.168.<h>.0/24).
		cidr := spec.CIDR
		if cidr == "" {
			cidr = defaultNATCIDR(spec.Name)
		}
		appendNetworkIPOpts(&sb, cidr, opts)
	}
	fmt.Fprintf(&sb, "</network>\n")
	return sb.String()
}

// appendNetworkIPOpts renders the <ip>/<dhcp> block of a managed network: gateway
// = first address, DHCP range = opts or .2-.254 (the whole usable range of the
// subnet), plus the static reservations.
func appendNetworkIPOpts(sb *strings.Builder, cidr string, opts vp.NetworkOptions) {
	if cidr == "" {
		return
	}
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return
	}
	ip4 := ipnet.IP.To4()
	if ip4 == nil {
		return
	}
	prefix, _ := ipnet.Mask.Size()
	base := uint32(ip4[0])<<24 | uint32(ip4[1])<<16 | uint32(ip4[2])<<8 | uint32(ip4[3])
	size := uint32(1) << uint(32-prefix)
	toIP := func(v uint32) string {
		return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)).String()
	}
	fmt.Fprintf(sb, "  <ip address='%s' prefix='%d'>\n", toIP(base+1), prefix)
	if !opts.DisableDHCP {
		start, end := opts.DHCPStart, opts.DHCPEnd
		if start == "" {
			start, end = toIP(base+2), toIP(base+size-2)
		}
		fmt.Fprintf(sb, "    <dhcp>\n")
		fmt.Fprintf(sb, "      <range start='%s' end='%s'/>\n", xmlEscape(start), xmlEscape(end))
		for _, h := range opts.Hosts {
			fmt.Fprintf(sb, "      %s\n", renderDHCPHost(h))
		}
		fmt.Fprintf(sb, "    </dhcp>\n")
	}
	fmt.Fprintf(sb, "  </ip>\n")
}

func renderDHCPHost(h vp.DHCPHost) string {
	if h.Name != "" {
		return fmt.Sprintf("<host mac='%s' name='%s' ip='%s'/>", xmlEscape(strings.ToLower(h.MAC)), xmlEscape(h.Name), xmlEscape(h.IP))
	}
	return fmt.Sprintf("<host mac='%s' ip='%s'/>", xmlEscape(strings.ToLower(h.MAC)), xmlEscape(h.IP))
}

// networkXML is the subset of <network> read back.
type networkXML struct {
	Forward struct {
		Mode string `xml:"mode,attr"`
	} `xml:"forward"`
	Bridge struct {
		Name string `xml:"name,attr"`
	} `xml:"bridge"`
	VLAN struct {
		Trunk string `xml:"trunk,attr"`
		Tags  []struct {
			ID         int    `xml:"id,attr"`
			NativeMode string `xml:"nativeMode,attr"`
		} `xml:"tag"`
	} `xml:"vlan"`
	IPs []struct {
		Family  string `xml:"family,attr"`
		Address string `xml:"address,attr"`
		Prefix  string `xml:"prefix,attr"`
		Netmask string `xml:"netmask,attr"`
		DHCP    struct {
			Ranges []struct {
				Start string `xml:"start,attr"`
				End   string `xml:"end,attr"`
			} `xml:"range"`
			Hosts []struct {
				MAC  string `xml:"mac,attr"`
				Name string `xml:"name,attr"`
				IP   string `xml:"ip,attr"`
			} `xml:"host"`
		} `xml:"dhcp"`
	} `xml:"ip"`
}

// applyNetworkXML fills a libvirtNet from its XML.
func applyNetworkXML(n *libvirtNet, raw string) {
	var nx networkXML
	if err := xml.Unmarshal([]byte(raw), &nx); err != nil {
		return
	}
	n.Mode = nx.Forward.Mode
	if n.Mode == "" {
		n.Mode = "isolated"
	}
	n.Bridge = nx.Bridge.Name
	trunk := strings.EqualFold(nx.VLAN.Trunk, "yes") || len(nx.VLAN.Tags) > 1
	for _, t := range nx.VLAN.Tags {
		if !trunk || t.NativeMode != "" {
			n.VLAN = t.ID
		}
		if trunk && t.NativeMode == "" {
			n.Trunk = append(n.Trunk, t.ID)
		}
	}
	for _, ip := range nx.IPs {
		if ip.Family == "ipv6" || net.ParseIP(ip.Address).To4() == nil {
			continue
		}
		var mask net.IPMask
		if ip.Prefix != "" {
			mask = net.CIDRMask(atoiSafe(ip.Prefix), 32)
		} else if m := net.ParseIP(ip.Netmask).To4(); m != nil {
			mask = net.IPMask(m)
		}
		if mask != nil {
			ones, _ := mask.Size()
			n.CIDR = fmt.Sprintf("%s/%d", net.ParseIP(ip.Address).To4().Mask(mask), ones)
		}
		if len(ip.DHCP.Ranges) > 0 {
			n.DHCPStart, n.DHCPEnd = ip.DHCP.Ranges[0].Start, ip.DHCP.Ranges[0].End
		}
		break
	}
}

// createNetworkOpts defines, starts and autostarts a network.
func (b *liveBackend) createNetworkOpts(spec vp.NetworkSpec, opts vp.NetworkOptions) error {
	if err := validateNetworkSpec(spec, opts); err != nil {
		return err
	}
	l, err := b.lv()
	if err != nil {
		return err
	}
	network, err := l.NetworkDefineXML(renderNetworkXMLOpts(spec, opts))
	if err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	if err := l.NetworkCreate(network); err != nil {
		// roll back the persistent definition so a failed start leaves no orphan.
		_ = l.NetworkUndefine(network)
		b.fail(err)
		return mapLibvirtErr(err)
	}
	// autostart is best-effort; the network is up, do not fail the op.
	_ = l.NetworkSetAutostart(network, 1)
	b.mu.Lock()
	b.netHandles[uuidString(network.UUID)] = network
	b.mu.Unlock()
	return nil
}

// --- IPAM ---

func (b *liveBackend) netAndXML(id string) (*libvirt.Libvirt, libvirt.Network, networkXML, error) {
	var nx networkXML
	network, err := b.networkHandle(id)
	if err != nil {
		return nil, network, nx, err
	}
	l, err := b.lv()
	if err != nil {
		return nil, network, nx, err
	}
	raw, err := l.NetworkGetXMLDesc(network, 0)
	if err != nil {
		b.fail(err)
		return nil, network, nx, mapLibvirtErr(err)
	}
	if err := xml.Unmarshal([]byte(raw), &nx); err != nil {
		return nil, network, nx, fmt.Errorf("kvm: parse network XML: %w", err)
	}
	return l, network, nx, nil
}

func (b *liveBackend) listDHCPLeases(id string) ([]vp.DHCPLease, error) {
	network, err := b.networkHandle(id)
	if err != nil {
		return nil, err
	}
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	leases, _, err := l.NetworkGetDhcpLeases(network, nil, 1, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	out := make([]vp.DHCPLease, 0, len(leases))
	for _, le := range leases {
		dl := vp.DHCPLease{IP: le.Ipaddr, Interface: le.Iface}
		if len(le.Mac) > 0 {
			dl.MAC = le.Mac[0]
		}
		if len(le.Hostname) > 0 {
			dl.Hostname = le.Hostname[0]
		}
		if le.Expirytime > 0 {
			dl.ExpiresAt = time.Unix(le.Expirytime, 0).UTC()
		}
		out = append(out, dl)
	}
	return out, nil
}

func (b *liveBackend) listDHCPReservations(id string) ([]vp.DHCPHost, error) {
	_, _, nx, err := b.netAndXML(id)
	if err != nil {
		return nil, err
	}
	out := []vp.DHCPHost{}
	for _, ip := range nx.IPs {
		for _, h := range ip.DHCP.Hosts {
			out = append(out, vp.DHCPHost{MAC: strings.ToLower(h.MAC), IP: h.IP, Name: h.Name})
		}
	}
	return out, nil
}

// networkUpdateFlags targets the persistent config and, when the network is
// running, the live dnsmasq too.
func networkUpdateFlags(l *libvirt.Libvirt, network libvirt.Network) libvirt.NetworkUpdateFlags {
	flags := libvirt.NetworkUpdateAffectConfig
	if act, err := l.NetworkIsActive(network); err == nil && act != 0 {
		flags |= libvirt.NetworkUpdateAffectLive
	}
	return flags
}

func (b *liveBackend) reserveDHCPHost(id string, host vp.DHCPHost) error {
	if _, err := net.ParseMAC(host.MAC); err != nil {
		return invalid("bad MAC address %q", host.MAC)
	}
	ip := net.ParseIP(host.IP).To4()
	if ip == nil {
		return invalid("bad IPv4 address %q", host.IP)
	}
	if host.Name != "" && !nameRe.MatchString(host.Name) {
		return invalid("bad host name %q", host.Name)
	}
	l, network, nx, err := b.netAndXML(id)
	if err != nil {
		return err
	}
	// Find the IPv4 block that holds the address (and has DHCP).
	idx, cmd := -1, libvirt.NetworkUpdateCommandAddLast
	for i, blk := range nx.IPs {
		a := net.ParseIP(blk.Address).To4()
		if a == nil {
			continue
		}
		var mask net.IPMask
		if blk.Prefix != "" {
			mask = net.CIDRMask(atoiSafe(blk.Prefix), 32)
		} else if m := net.ParseIP(blk.Netmask).To4(); m != nil {
			mask = net.IPMask(m)
		}
		if mask == nil || !(&net.IPNet{IP: a.Mask(mask), Mask: mask}).Contains(ip) {
			continue
		}
		if a.Equal(ip) {
			return invalid("%s is the gateway address of the network", host.IP)
		}
		idx = i
		for _, h := range blk.DHCP.Hosts {
			sameMAC := strings.EqualFold(h.MAC, host.MAC)
			if h.IP == host.IP && !sameMAC {
				return fmt.Errorf("%w: %s is already reserved for %s", vp.ErrConflict, host.IP, h.MAC)
			}
			if sameMAC {
				cmd = libvirt.NetworkUpdateCommandModify
			}
		}
		break
	}
	if idx < 0 {
		return invalid("%s is not inside a managed subnet of this network", host.IP)
	}
	if err := l.NetworkUpdateCompat(network, cmd, libvirt.NetworkSectionIPDhcpHost, int32(idx), renderDHCPHost(host), networkUpdateFlags(l, network)); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

func (b *liveBackend) releaseDHCPHost(id, mac string) error {
	l, network, nx, err := b.netAndXML(id)
	if err != nil {
		return err
	}
	for i, blk := range nx.IPs {
		for _, h := range blk.DHCP.Hosts {
			if !strings.EqualFold(h.MAC, mac) {
				continue
			}
			x := renderDHCPHost(vp.DHCPHost{MAC: h.MAC, IP: h.IP, Name: h.Name})
			if err := l.NetworkUpdateCompat(network, libvirt.NetworkUpdateCommandDelete, libvirt.NetworkSectionIPDhcpHost, int32(i), x, networkUpdateFlags(l, network)); err != nil {
				b.fail(err)
				return mapLibvirtErr(err)
			}
			return nil
		}
	}
	return vp.ErrNotFound
}

// --- nwfilter firewall ---

var (
	fwActions    = map[string]bool{"accept": true, "drop": true, "reject": true}
	fwDirections = map[string]bool{"in": true, "out": true, "inout": true}
	fwProtocols  = map[string]bool{"tcp": true, "udp": true, "icmp": true, "all": true}
)

func validateFirewallFilter(f vp.FirewallFilter) error {
	if !nameRe.MatchString(f.Name) {
		return invalid("bad firewall filter name %q", f.Name)
	}
	for i, r := range f.Rules {
		if !fwActions[strings.ToLower(r.Action)] {
			return invalid("rule %d: unknown action %q (accept, drop, reject)", i+1, r.Action)
		}
		if !fwDirections[strings.ToLower(r.Direction)] {
			return invalid("rule %d: unknown direction %q (in, out, inout)", i+1, r.Direction)
		}
		p := strings.ToLower(r.Protocol)
		if !fwProtocols[p] {
			return invalid("rule %d: unknown protocol %q (tcp, udp, icmp, all)", i+1, r.Protocol)
		}
		if r.PortStart < 0 || r.PortStart > 65535 || r.PortEnd < 0 || r.PortEnd > 65535 || (r.PortEnd != 0 && r.PortEnd < r.PortStart) {
			return invalid("rule %d: bad port range %d-%d", i+1, r.PortStart, r.PortEnd)
		}
		if (r.PortStart != 0 || r.PortEnd != 0) && p != "tcp" && p != "udp" {
			return invalid("rule %d: a port only applies to tcp or udp", i+1)
		}
		if r.Priority < -1000 || r.Priority > 1000 {
			return invalid("rule %d: priority must be within -1000..1000", i+1)
		}
		if r.RemoteCIDR != "" {
			if _, n, err := net.ParseCIDR(r.RemoteCIDR); err != nil || n.IP.To4() == nil {
				return invalid("rule %d: bad IPv4 CIDR %q", i+1, r.RemoteCIDR)
			}
		}
	}
	return nil
}

// renderNWFilterXML builds an nwfilter. Rule ports are DESTINATION ports (the VM's
// port for inbound traffic, the peer's for outbound); RemoteCIDR is the peer
// (source of inbound, destination of outbound). An "inout" rule with a peer or a
// port becomes one inbound + one outbound rule.
func renderNWFilterXML(f vp.FirewallFilter, uuid string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "<filter name='%s' chain='root'>\n", xmlEscape(f.Name))
	if uuid != "" {
		fmt.Fprintf(&sb, "  <uuid>%s</uuid>\n", xmlEscape(uuid))
	}
	rule := func(r vp.FirewallRule, dir string) {
		prio := r.Priority
		if prio == 0 {
			prio = 500
		}
		fmt.Fprintf(&sb, "  <rule action='%s' direction='%s' priority='%d'>\n", strings.ToLower(r.Action), dir, prio)
		fmt.Fprintf(&sb, "    <%s", strings.ToLower(r.Protocol))
		if r.RemoteCIDR != "" {
			ip, n, _ := net.ParseCIDR(r.RemoteCIDR)
			ones, _ := n.Mask.Size()
			side := "src"
			if dir == "out" {
				side = "dst"
			}
			fmt.Fprintf(&sb, " %sipaddr='%s' %sipmask='%d'", side, ip.Mask(n.Mask).String(), side, ones)
		}
		if r.PortStart > 0 {
			end := r.PortEnd
			if end == 0 {
				end = r.PortStart
			}
			fmt.Fprintf(&sb, " dstportstart='%d' dstportend='%d'", r.PortStart, end)
		}
		fmt.Fprintf(&sb, "/>\n  </rule>\n")
	}
	for _, r := range f.Rules {
		dir := strings.ToLower(r.Direction)
		if dir == "inout" && (r.RemoteCIDR != "" || r.PortStart > 0) {
			rule(r, "in")
			rule(r, "out")
			continue
		}
		rule(r, dir)
	}
	fmt.Fprintf(&sb, "</filter>\n")
	return sb.String()
}

// nwfilterXML reads a filter back.
type nwfilterXML struct {
	Name  string `xml:"name,attr"`
	UUID  string `xml:"uuid"`
	Rules []struct {
		Action    string `xml:"action,attr"`
		Direction string `xml:"direction,attr"`
		Priority  int    `xml:"priority,attr"`
		Protos    []struct {
			XMLName   xml.Name
			SrcIP     string `xml:"srcipaddr,attr"`
			SrcMask   string `xml:"srcipmask,attr"`
			DstIP     string `xml:"dstipaddr,attr"`
			DstMask   string `xml:"dstipmask,attr"`
			PortStart string `xml:"dstportstart,attr"`
			PortEnd   string `xml:"dstportend,attr"`
		} `xml:",any"`
	} `xml:"rule"`
}

func parseNWFilter(raw string) (vp.FirewallFilter, string, error) {
	var fx nwfilterXML
	if err := xml.Unmarshal([]byte(raw), &fx); err != nil {
		return vp.FirewallFilter{}, "", err
	}
	f := vp.FirewallFilter{Name: fx.Name, Rules: []vp.FirewallRule{}}
	for _, r := range fx.Rules {
		for _, p := range r.Protos {
			fr := vp.FirewallRule{Action: r.Action, Direction: r.Direction, Priority: r.Priority, Protocol: p.XMLName.Local,
				PortStart: atoiSafe(p.PortStart), PortEnd: atoiSafe(p.PortEnd)}
			ip, mask := p.SrcIP, p.SrcMask
			if ip == "" {
				ip, mask = p.DstIP, p.DstMask
			}
			if ip != "" {
				if mask == "" {
					mask = "32"
				}
				fr.RemoteCIDR = ip + "/" + mask
			}
			f.Rules = append(f.Rules, fr)
		}
	}
	return f, fx.UUID, nil
}

func (b *liveBackend) listFirewallFilters() ([]vp.FirewallFilter, error) {
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	filters, _, err := l.ConnectListAllNwfilters(1, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	out := make([]vp.FirewallFilter, 0, len(filters))
	for _, nf := range filters {
		raw, err := l.NwfilterGetXMLDesc(nf, 0)
		if err != nil {
			continue
		}
		if f, _, perr := parseNWFilter(raw); perr == nil {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (b *liveBackend) setFirewallFilter(f vp.FirewallFilter) error {
	if err := validateFirewallFilter(f); err != nil {
		return err
	}
	l, err := b.lv()
	if err != nil {
		return err
	}
	// Replacing an existing filter must keep its UUID (libvirt refuses a second
	// filter with the same name).
	uuid := ""
	if existing, err := l.NwfilterLookupByName(f.Name); err == nil {
		uuid = uuidString(existing.UUID)
	}
	if _, err := l.NwfilterDefineXML(renderNWFilterXML(f, uuid)); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

func (b *liveBackend) deleteFirewallFilter(name string) error {
	l, err := b.lv()
	if err != nil {
		return err
	}
	nf, err := l.NwfilterLookupByName(name)
	if err != nil {
		if isTransportError(err) {
			b.fail(err)
			return b.connErr()
		}
		var le libvirt.Error
		if errorAs(err, &le) && libvirt.ErrorNumber(le.Code) == libvirt.ErrNoNwfilter {
			return vp.ErrNotFound
		}
		return mapLibvirtErr(err)
	}
	if err := l.NwfilterUndefine(nf); err != nil {
		b.fail(err)
		var le libvirt.Error
		if errorAs(err, &le) && strings.Contains(strings.ToLower(le.Message), "in use") {
			return fmt.Errorf("%w: firewall filter %q is still bound to a NIC", vp.ErrConflict, name)
		}
		return mapLibvirtErr(err)
	}
	return nil
}
