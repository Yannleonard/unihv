// live_migrate.go: migration of a VM to ANOTHER libvirt host (HostMigrator). One
// provider is one libvirt connection, so the destination is addressed by its
// libvirt URI and the source libvirtd drives the move itself (peer-to-peer,
// DomainMigratePerform3Params).
//
// STATUS: the parameter building and the pre-flight checks are tested; the
// migration itself can only be validated with a second host and has NOT been — so
// the provider does not advertise CapHostMigrate (see LiveCaps).
package kvm

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// migrateDest is a parsed destination libvirt URI.
type migrateDest struct {
	uri       string // as given: what the source libvirtd connects to
	transport string // tls | tcp | ssh | ...
	host      string
	// endpoint is the same destination in this package's endpoint syntax, when the
	// pure-Go client can reach it (tls / tcp); "" otherwise (ssh, ...).
	endpoint string
}

// parseMigrateDest validates a destination URI such as qemu+tls://host2/system.
func parseMigrateDest(raw string) (migrateDest, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return migrateDest{}, invalid("the destination must be a libvirt URI with a host, e.g. qemu+tls://host2/system (got %q)", raw)
	}
	driver, transport := u.Scheme, "tls" // libvirt's default remote transport
	if i := strings.Index(u.Scheme, "+"); i >= 0 {
		driver, transport = u.Scheme[:i], u.Scheme[i+1:]
	}
	if driver != "qemu" {
		return migrateDest{}, invalid("only qemu/KVM destinations are supported, got driver %q", driver)
	}
	if u.Path != "/system" {
		return migrateDest{}, invalid("the destination must be the system instance (…/system), got path %q", u.Path)
	}
	md := migrateDest{uri: u.String(), transport: transport, host: u.Hostname()}
	port := u.Port()
	switch transport {
	case "tls":
		if port == "" {
			port = "16514"
		}
		md.endpoint = "tls://" + joinHostPort(md.host, port)
	case "tcp":
		if port == "" {
			port = "16509"
		}
		md.endpoint = "tcp://" + joinHostPort(md.host, port)
	case "ssh", "libssh", "libssh2", "unix", "ext":
	default:
		return migrateDest{}, invalid("unknown libvirt transport %q in the destination URI", transport)
	}
	return md, nil
}

func joinHostPort(host, port string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}

// migratePlan is what a migration will send to libvirt.
type migratePlan struct {
	flags  libvirt.DomainMigrateFlags
	params []libvirt.TypedParam
}

// buildMigratePlan turns the options into libvirt flags + typed parameters.
// running is the VM's current state.
func buildMigratePlan(opts vp.HostMigrateOptions, running bool) (migratePlan, error) {
	var p migratePlan
	if opts.CopyStorage && opts.IncrementalStorage {
		return p, invalid("choose either a full storage copy or an incremental one, not both")
	}
	if opts.BandwidthMiBps < 0 {
		return p, invalid("bandwidth must not be negative")
	}
	if opts.DestName != "" && !nameRe.MatchString(opts.DestName) {
		return p, invalid("bad destination VM name %q", opts.DestName)
	}
	if opts.MigrateURI != "" {
		if u, err := url.Parse(opts.MigrateURI); err != nil || u.Host == "" {
			return p, invalid("bad migration data URI %q (e.g. tcp://10.0.0.2)", opts.MigrateURI)
		}
	}
	// Peer-to-peer: the source daemon connects to the destination daemon. The VM is
	// always made persistent on the destination.
	p.flags = libvirt.MigratePeer2peer | libvirt.MigratePersistDest
	if !opts.KeepSource {
		p.flags |= libvirt.MigrateUndefineSource
	}
	switch {
	case opts.Live && !running:
		return p, fmt.Errorf("%w: a live migration needs a running VM", vp.ErrConflict)
	case opts.Live:
		p.flags |= libvirt.MigrateLive | libvirt.MigrateAbortOnError
		if opts.AutoConverge {
			p.flags |= libvirt.MigrateAutoConverge
		}
		if opts.Compressed {
			p.flags |= libvirt.MigrateCompressed
		}
		if opts.CopyStorage {
			p.flags |= libvirt.MigrateNonSharedDisk
		}
		if opts.IncrementalStorage {
			p.flags |= libvirt.MigrateNonSharedInc
		}
	case running:
		return p, fmt.Errorf("%w: the VM is running: migrate it live, or stop it first for an offline migration", vp.ErrConflict)
	default:
		// Offline migration only moves the definition: disks must already be reachable
		// from the destination (shared storage).
		if opts.CopyStorage || opts.IncrementalStorage {
			return p, fmt.Errorf("%w: an offline migration cannot copy the disks (libvirt only copies storage of a running VM); migrate live, or use shared storage", vp.ErrUnsupported)
		}
		p.flags |= libvirt.MigrateOffline
	}
	if opts.MigrateURI != "" {
		p.params = append(p.params, libvirt.TypedParam{Field: libvirt.MigrateParamURI, Value: *libvirt.NewTypedParamValueString(opts.MigrateURI)})
	}
	if opts.DestName != "" {
		p.params = append(p.params, libvirt.TypedParam{Field: libvirt.MigrateParamDestName, Value: *libvirt.NewTypedParamValueString(opts.DestName)})
	}
	if opts.BandwidthMiBps > 0 {
		p.params = append(p.params, libvirt.TypedParam{Field: libvirt.MigrateParamBandwidth, Value: *libvirt.NewTypedParamValueUllong(uint64(opts.BandwidthMiBps))})
	}
	return p, nil
}

var hostCPURe = regexp.MustCompile(`(?s)<host>.*?(<cpu>.*?</cpu>)`)

// hostCPUXML extracts the <cpu> element of the host from a capabilities document.
func hostCPUXML(caps string) string {
	m := hostCPURe.FindStringSubmatch(caps)
	if m == nil {
		return ""
	}
	return m[1]
}

// cpuCompareReason maps a ConnectCompareCPU result to a blocking reason ("" = ok).
func cpuCompareReason(res int32) string {
	switch libvirt.CPUCompareResult(res) {
	case libvirt.CPUCompareIdentical, libvirt.CPUCompareSuperset:
		return ""
	case libvirt.CPUCompareIncompatible:
		return "the destination host CPU lacks features of the source host CPU; the VM may not run there (use a common CPU model, or skip the CPU check for a VM that does not use host-passthrough)"
	default:
		return "the destination could not compare the CPUs"
	}
}

// checkMigration runs the pre-flight checks. It never moves anything.
func (b *liveBackend) checkMigration(uuid, destURI string, opts vp.HostMigrateOptions) (*vp.MigrationCheck, migratePlan, migrateDest, error) {
	var plan migratePlan
	dest, err := parseMigrateDest(destURI)
	if err != nil {
		return nil, plan, dest, err
	}
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return nil, plan, dest, errNoConn
		}
		return nil, plan, dest, vp.ErrNotFound
	}
	st, _, err := l.DomainGetState(dom, 0)
	if err != nil {
		b.fail(err)
		return nil, plan, dest, mapLibvirtErr(err)
	}
	running := libvirtState(st) == domRunning || libvirtState(st) == domBlocked || libvirtState(st) == domPaused
	plan, err = buildMigratePlan(opts, running)
	if err != nil {
		return nil, plan, dest, err
	}
	check := &vp.MigrationCheck{Compatible: true}
	block := func(format string, a ...any) {
		check.Compatible = false
		check.Reasons = append(check.Reasons, fmt.Sprintf(format, a...))
	}
	model, _, err := b.domainModel(l, dom, 0)
	if err != nil {
		return nil, plan, dest, err
	}
	if model.HW != nil && len(model.HW.HostDevices) > 0 && opts.Live {
		block("the VM uses %d passthrough host device(s); those cannot be live-migrated", len(model.HW.HostDevices))
	}
	for _, n := range model.NICs {
		if n.SrcType == "hostdev" && opts.Live {
			block("NIC %s is an SR-IOV passthrough device and cannot be live-migrated", n.MAC)
		}
	}
	if snaps, _, serr := l.DomainListAllSnapshots(dom, 1, 0); serr == nil && len(snaps) > 0 && !opts.KeepSource {
		block("the VM has %d snapshot(s); libvirt does not migrate snapshot metadata, and the source definition cannot be removed while they exist (delete them, or keep the source)", len(snaps))
	}
	// Destination-side checks need a connection the pure-Go client can open.
	if dest.endpoint == "" {
		check.Reasons = append(check.Reasons, fmt.Sprintf("destination-side checks (CPU compatibility, name collision) were NOT run: UniHV cannot open a %q libvirt connection itself", dest.transport))
		return check, plan, dest, nil
	}
	cfg := b.cfg
	cfg.Endpoint = dest.endpoint
	cfg.VirtType, cfg.VNCListen = "", ""
	db, derr := newLiveBackendCfg(cfg)
	if derr != nil {
		block("the destination %s is not reachable from UniHV: %v", dest.endpoint, derr)
		return check, plan, dest, nil
	}
	defer db.close()
	dl := db.l
	name := firstNonEmpty(opts.DestName, dom.Name)
	if existing, lerr := dl.DomainLookupByName(name); lerr == nil {
		if uuidString(existing.UUID) != uuid {
			block("a different VM named %q already exists on the destination", name)
		} else {
			block("this VM is already defined on the destination (same UUID): source and destination are the same host, or a previous migration left it there")
		}
	}
	if db.virtType != b.virtType {
		block("the destination runs VMs as %q but this VM is a %q domain", db.virtType, b.virtType)
	}
	if !opts.SkipCPUCheck {
		caps, cerr := l.ConnectGetCapabilities()
		cpu := hostCPUXML(caps)
		switch {
		case cerr != nil || cpu == "":
			check.Reasons = append(check.Reasons, "CPU compatibility was NOT checked: the source host CPU description is unavailable")
		default:
			res, cmpErr := dl.ConnectCompareCPU(cpu, 0)
			if cmpErr != nil {
				check.Reasons = append(check.Reasons, "CPU compatibility was NOT checked: "+cmpErr.Error())
			} else if reason := cpuCompareReason(res); reason != "" {
				block("%s", reason)
			}
		}
	}
	return check, plan, dest, nil
}

// migrateToHost runs the pre-flight checks then the peer-to-peer migration.
func (b *liveBackend) migrateToHost(ctx context.Context, uuid, destURI string, opts vp.HostMigrateOptions) error {
	check, plan, dest, err := b.checkMigration(uuid, destURI, opts)
	if err != nil {
		return err
	}
	if !check.Compatible {
		return fmt.Errorf("%w: migration refused by the pre-flight checks: %s", vp.ErrConflict, strings.Join(check.Reasons, "; "))
	}
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		return vp.ErrNotFound
	}
	done := make(chan error, 1)
	go func() {
		_, err := l.DomainMigratePerform3Params(dom, libvirt.OptString{dest.uri}, plan.params, nil, plan.flags)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
	case <-ctx.Done():
		// Abort the migration job; the VM keeps running on the source.
		_ = l.DomainAbortJob(dom)
		<-done
		return ctx.Err()
	}
	b.mu.Lock()
	if !opts.KeepSource {
		delete(b.domHandles, uuid)
	}
	b.mu.Unlock()
	return nil
}
