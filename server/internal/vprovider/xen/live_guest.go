// live_guest.go holds the guest-facing operations of the live XAPI backend:
//
//   - guest info (vp.GuestAgentProvider) from the VM_guest_metrics record the Xen
//     guest tools (PV drivers + agent) publish: os_version, networks,
//     PV_drivers_version;
//   - resource control (vp.ResourceController): the credit scheduler weight / cap in
//     VM.VCPUs_params and the memory dynamic range;
//   - the VNC console tunnel XAPI serves over an HTTP CONNECT.
//
// XAPI messages used:
//
//	VM_guest_metrics.get_record(gm)
//	VM.remove_from_VCPUs_params(vm, key)  VM.add_to_VCPUs_params(vm, key, value)
//	VM.set_memory_dynamic_range(vm, min, max)
//	console.get_record(console)   + CONNECT /console?uuid=<console uuid>
package xen

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// --- guest info ---

// guestToolsAbsent is the Note of a running VM whose guest publishes nothing.
const guestToolsAbsent = "Xen guest tools not connected: the guest has published no metrics " +
	"(PV drivers / guest agent not installed, or not started yet)"

// guestInfo reports what the Xen guest tools publish for a VM. A VM that is not
// running, or whose guest publishes nothing, is the soft "not connected" state (a
// GuestInfo with AgentConnected=false and a Note), never an error.
func (b *liveBackend) guestInfo(ctx context.Context, vm string) (*vp.GuestInfo, error) {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return nil, err
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return nil, vp.ErrNotFound
	}
	gi := &vp.GuestInfo{}
	if state := xapiPowerState(rec.field("power_state").text()); state != psRunning {
		gi.Note = fmt.Sprintf("the VM is %s: the guest tools report only while it runs", strings.ToLower(string(state)))
		return gi, nil
	}
	gmRef := nonNullRef(rec.field("guest_metrics").text())
	if gmRef == "" {
		gi.Note = guestToolsAbsent
		return gi, nil
	}
	gm, err := b.record(ctx, "VM_guest_metrics", gmRef)
	if err != nil {
		if isNotFound(err) { // dropped between the two reads
			gi.Note = guestToolsAbsent
			return gi, nil
		}
		return nil, err
	}
	osv := gm.field("os_version").stringMap()
	gi.OS = osv["name"]
	if gi.OS == "" {
		gi.OS = strings.TrimSpace(osv["distro"] + " " + osv["major"])
	}
	gi.Hostname = gm.field("netbios_name").stringMap()["host_name"]
	for _, ip := range guestIPs(gm) {
		if parsed := net.ParseIP(ip); parsed != nil && parsed.IsLoopback() {
			continue
		}
		gi.IPAddresses = append(gi.IPAddresses, ip)
	}
	pv := gm.field("PV_drivers_version").stringMap()
	pvVersion := ""
	if pv["major"] != "" {
		pvVersion = pv["major"] + "." + pv["minor"]
		if pv["micro"] != "" {
			pvVersion += "." + pv["micro"]
		}
		if pv["build"] != "" {
			pvVersion += "-" + pv["build"]
		}
	}
	detected := xapiBool(gm.field("PV_drivers_detected").text())
	gi.AgentConnected = detected || pvVersion != "" || len(osv) > 0 || len(gi.IPAddresses) > 0
	switch {
	case !gi.AgentConnected:
		gi.Note = guestToolsAbsent
	case pvVersion != "":
		gi.Note = "Xen guest tools (PV drivers) " + pvVersion
	case detected:
		gi.Note = "Xen PV drivers detected (version not reported)"
	}
	return gi, nil
}

// --- resource control ---

// hostCPUMHz returns the clock speed XAPI reports for a host's CPUs (0 = unknown).
// host "" means the pool master.
func (b *liveBackend) hostCPUMHz(ctx context.Context, host string) (int64, error) {
	if host == "" {
		pool, err := b.fetchPool(ctx)
		if err != nil {
			return 0, err
		}
		if pool == nil || pool.MasterRef == "" {
			return 0, nil
		}
		host = pool.MasterRef
	}
	rec, err := b.record(ctx, "host", host)
	if err != nil {
		return 0, err
	}
	return int64(parseMHz(rec.field("cpu_info").field("speed").text())), nil
}

// parseMHz parses XAPI's cpu_info speed, a decimal string such as "2893.212".
func parseMHz(s string) int {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0
	}
	return int(f + 0.5)
}

// setVCPUsParam replaces one key of VM.VCPUs_params (add_to faults on an existing
// key, so it is removed first; removing an absent key is a no-op).
func (b *liveBackend) setVCPUsParam(ctx context.Context, vm, key, value string) error {
	if err := b.void(ctx, "VM.remove_from_VCPUs_params", xmlrpcString(vm), xmlrpcString(key)); err != nil {
		return err
	}
	return b.void(ctx, "VM.add_to_VCPUs_params", xmlrpcString(vm), xmlrpcString(key), xmlrpcString(value))
}

// setResources maps the contract's resource allocation onto what Xen has:
//
//	CPUShares            -> VCPUs_params "weight" (credit scheduler, 1..65535, default 256)
//	CPULimitMHz          -> VCPUs_params "cap", a percentage of ONE physical CPU
//	                        (100 = one full CPU), computed from the host CPU speed
//	MemoryReservationMB  -> memory_dynamic_min (what the VM always keeps)
//	MemoryLimitMB        -> memory_dynamic_max (what it may balloon up to)
//
// A zero field is left unchanged. A CPU reservation and memory shares have no Xen
// equivalent and are refused with ErrUnsupported rather than approximated. XAPI
// applies VCPUs_params when the VM starts: on a running VM the weight / cap are
// stored and take effect at its next start; the memory range applies immediately.
// Everything is validated (planResources) before the first change.
func (b *liveBackend) setResources(ctx context.Context, vm string, spec vp.ResourceSpec) error {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return err
	}
	plan, err := b.planResources(ctx, rec, spec, 0)
	if err != nil {
		return err
	}
	return b.applyResources(ctx, vm, plan)
}

// resourcePlan is a validated ResourceSpec in XAPI terms.
type resourcePlan struct {
	weight, capPct int64 // 0 = leave unchanged
	setMem         bool
	dmin, dmax     int64
}

// planResources validates spec against the VM record without changing anything.
// staticB > 0 is the static memory size the VM is about to be given by the same
// reconfigure (it then replaces the record's memory figures).
func (b *liveBackend) planResources(ctx context.Context, rec *xmlrpcValue, spec vp.ResourceSpec, staticB int64) (resourcePlan, error) {
	var plan resourcePlan
	err := b.fillResourcePlan(ctx, rec, spec, staticB, &plan)
	return plan, err
}

func (b *liveBackend) fillResourcePlan(ctx context.Context, rec *xmlrpcValue, spec vp.ResourceSpec, staticB int64, plan *resourcePlan) error {
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return vp.ErrNotFound
	}
	if xapiBool(rec.field("is_control_domain").text()) {
		return conflict("the control domain's resources are not managed here")
	}
	switch {
	case spec.CPUShares < 0, spec.CPUReservationMHz < 0, spec.CPULimitMHz < 0,
		spec.MemoryShares < 0, spec.MemoryReservationMB < 0, spec.MemoryLimitMB < 0:
		return invalidSpec("resource values cannot be negative")
	case spec.CPUReservationMHz > 0:
		return unsupported("Xen has no CPU reservation; use CPU shares (scheduler weight) and a CPU limit (cap)")
	case spec.MemoryShares > 0:
		return unsupported("Xen has no memory shares; use the memory reservation / limit (dynamic range)")
	case spec.CPUShares > 65535:
		return invalidSpec("CPU shares (Xen scheduler weight) must be between 1 and 65535")
	}
	capPct := int64(0)
	if spec.CPULimitMHz > 0 {
		host := nonNullRef(rec.field("resident_on").text())
		if host == "" {
			host = nonNullRef(rec.field("affinity").text())
		}
		mhz, err := b.hostCPUMHz(ctx, host)
		if err != nil {
			return err
		}
		if mhz <= 0 {
			return unsupported("XAPI does not report the host CPU speed, so a limit in MHz cannot be turned into a scheduler cap")
		}
		capPct = (spec.CPULimitMHz*100 + mhz/2) / mhz
		if capPct < 1 {
			capPct = 1
		}
		// The VM cannot use more than all of its vCPUs: a higher cap means the same.
		if most := atoi64Safe(rec.field("VCPUs_max").text()) * 100; most > 0 && capPct > most {
			capPct = most
		}
	}
	smin := atoi64Safe(rec.field("memory_static_min").text())
	smax := atoi64Safe(rec.field("memory_static_max").text())
	dmin := atoi64Safe(rec.field("memory_dynamic_min").text())
	dmax := atoi64Safe(rec.field("memory_dynamic_max").text())
	setMem := spec.MemoryReservationMB > 0 || spec.MemoryLimitMB > 0
	if spec.MemoryReservationMB > 0 {
		dmin = spec.MemoryReservationMB << 20
	}
	if spec.MemoryLimitMB > 0 {
		dmax = spec.MemoryLimitMB << 20
	}
	if staticB > 0 {
		smin, smax = staticB, staticB
		if spec.MemoryReservationMB <= 0 {
			dmin = staticB
		}
		if spec.MemoryLimitMB <= 0 {
			dmax = staticB
		}
	}
	if setMem && !(smin <= dmin && dmin <= dmax && dmax <= smax) {
		return invalidSpec("memory reservation %d MB / limit %d MB must satisfy %d MB <= reservation <= limit <= %d MB (the VM's static memory range)",
			dmin>>20, dmax>>20, smin>>20, smax>>20)
	}
	*plan = resourcePlan{weight: spec.CPUShares, capPct: capPct, setMem: setMem, dmin: dmin, dmax: dmax}
	return nil
}

// applyResources sends a validated plan to XAPI.
func (b *liveBackend) applyResources(ctx context.Context, vm string, plan resourcePlan) error {
	if plan.weight > 0 {
		if err := b.setVCPUsParam(ctx, vm, "weight", strconv.FormatInt(plan.weight, 10)); err != nil {
			return err
		}
	}
	if plan.capPct > 0 {
		if err := b.setVCPUsParam(ctx, vm, "cap", strconv.FormatInt(plan.capPct, 10)); err != nil {
			return err
		}
	}
	if plan.setMem {
		return b.void(ctx, "VM.set_memory_dynamic_range", xmlrpcString(vm), xmlrpcInt64(plan.dmin), xmlrpcInt64(plan.dmax))
	}
	return nil
}

// --- console ---

// consoleStream opens the VM's graphical console: XAPI serves the RFB (VNC) stream
// of a running VM through an HTTP CONNECT on the URL of its "rfb" console object
// (VM.consoles -> console.location, ".../console?uuid=<console uuid>"), authenticated
// by the session. The returned stream carries the raw RFB protocol; the caller
// closes it. There is no host:port a VNC client could dial directly, which is why
// this is not exposed through vp.ConsoleProvider.
func (b *liveBackend) consoleStream(ctx context.Context, vm string) (io.ReadWriteCloser, error) {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return nil, err
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return nil, vp.ErrNotFound
	}
	if state := xapiPowerState(rec.field("power_state").text()); state != psRunning && state != psPaused {
		return nil, conflict("the VM is %s: it has no console until it is started", strings.ToLower(string(state)))
	}
	location := ""
	for _, c := range refArray(rec.field("consoles")) {
		crec, err := b.record(ctx, "console", c)
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, err
		}
		if strings.EqualFold(crec.field("protocol").text(), "rfb") {
			location = crec.field("location").text()
			break
		}
	}
	if location == "" {
		return nil, conflict("the VM has no VNC (rfb) console")
	}
	u, err := url.Parse(location)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("xen: unusable console location %q", location)
	}
	sess := b.currentSession()
	if sess == "" {
		return nil, errNoSession
	}
	conn, err := b.consoleConnect(ctx, u, sess)
	var he *httpError
	if errors.As(err, &he) && he.refused() {
		// The session may simply have expired: one re-login, one retry.
		fresh, lerr := b.relogin(ctx, sess)
		if lerr != nil {
			return nil, fmt.Errorf("xen: XAPI session refused and re-login failed: %w", lerr)
		}
		conn, err = b.consoleConnect(ctx, u, fresh)
	}
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// consoleConnect dials the console host and performs the CONNECT handshake.
func (b *liveBackend) consoleConnect(ctx context.Context, u *url.URL, sess string) (*consoleConn, error) {
	secure := u.Scheme == "https"
	addr := u.Host
	if u.Port() == "" {
		port := "80"
		if secure {
			port = "443"
		}
		addr = net.JoinHostPort(u.Hostname(), port)
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	var conn net.Conn
	var err error
	if secure {
		cfg := &tls.Config{}
		if tr, ok := b.rpc.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			cfg = tr.TLSClientConfig.Clone() // same trust decision as the XML-RPC client
		}
		if cfg.ServerName == "" {
			cfg.ServerName = u.Hostname()
		}
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: cfg}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("xen: console: %w", err)
	}
	// The handshake is bounded; the stream itself lives until the caller closes it.
	deadline := time.Now().Add(rpcTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	target := u.Path
	if u.RawQuery != "" {
		target += "?" + u.RawQuery
	}
	// The session travels as a cookie, not in the request line (it stays out of logs).
	req := "CONNECT " + target + " HTTP/1.0\r\nHost: " + u.Host + "\r\nCookie: session_id=" + sess + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, fmt.Errorf("xen: console: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("xen: console: reading the CONNECT answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		conn.Close()
		return nil, &httpError{path: u.Path, status: resp.StatusCode, body: snippet(raw)}
	}
	_ = conn.SetDeadline(time.Time{})
	return &consoleConn{Conn: conn, r: br}, nil
}

// consoleConn is the tunnelled console: reads go through the handshake's buffered
// reader (it may already hold the first RFB bytes).
type consoleConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *consoleConn) Read(p []byte) (int, error) { return c.r.Read(p) }
