// live_pools.go: storage-pool management (StoragePoolManager) — define / build /
// start / stop / delete pools of type dir, netfs (NFS), iscsi, logical (LVM), rbd
// (Ceph) and zfs through StoragePoolDefineXML — and the helpers that let volume
// operations work on pools whose volumes are NOT files.
package kvm

import (
	"fmt"
	"net"
	"strings"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// isFilePoolType reports whether a pool's volumes are image FILES (so qcow2 and a
// host path make sense). Everything else exposes raw block/network volumes.
func isFilePoolType(t string) bool {
	switch t {
	case "", "dir", "fs", "netfs":
		return true
	}
	return false
}

func validatePoolSpec(s vp.StoragePoolSpec) error {
	if !nameRe.MatchString(s.Name) {
		return invalid("bad storage pool name %q", s.Name)
	}
	needTarget := func() error {
		if !strings.HasPrefix(s.TargetPath, "/") {
			return invalid("a %s pool needs an absolute target path on the host, got %q", s.Type, s.TargetPath)
		}
		return nil
	}
	needHosts := func(what string) error {
		if len(s.SourceHosts) == 0 {
			return invalid("a %s pool needs %s (sourceHosts)", s.Type, what)
		}
		for _, h := range s.SourceHosts {
			if strings.TrimSpace(h) == "" || strings.ContainsAny(h, " /") {
				return invalid("bad storage host %q", h)
			}
		}
		return nil
	}
	for _, d := range s.SourceDevices {
		if !strings.HasPrefix(d, "/dev/") {
			return invalid("source device %q is not a /dev path", d)
		}
	}
	if s.AuthSecretUUID != "" && !uuidRe.MatchString(s.AuthSecretUUID) {
		return invalid("bad secret UUID %q", s.AuthSecretUUID)
	}
	if (s.AuthUsername == "") != (s.AuthSecretUUID == "") {
		return invalid("storage authentication needs both a user name and a secret UUID")
	}
	switch strings.ToLower(s.Type) {
	case "dir":
		return needTarget()
	case "netfs", "nfs":
		if err := needHosts("the NFS server"); err != nil {
			return err
		}
		if !strings.HasPrefix(s.SourcePath, "/") {
			return invalid("an NFS pool needs the exported directory (sourcePath), got %q", s.SourcePath)
		}
		return needTarget()
	case "iscsi":
		if err := needHosts("the iSCSI portal"); err != nil {
			return err
		}
		if !strings.HasPrefix(strings.ToLower(s.SourceName), "iqn.") && !strings.HasPrefix(strings.ToLower(s.SourceName), "eui.") {
			return invalid("an iSCSI pool needs the target IQN (sourceName), got %q", s.SourceName)
		}
		return nil
	case "logical", "lvm":
		if !nameRe.MatchString(s.SourceName) {
			return invalid("an LVM pool needs the volume group name (sourceName), got %q", s.SourceName)
		}
		return nil
	case "rbd", "ceph":
		if err := needHosts("the Ceph monitors"); err != nil {
			return err
		}
		if !nameRe.MatchString(s.SourceName) {
			return invalid("a Ceph pool needs the RBD pool name (sourceName), got %q", s.SourceName)
		}
		return nil
	case "zfs":
		if s.SourceName == "" || strings.ContainsAny(s.SourceName, " '\"<>") {
			return invalid("a ZFS pool needs the zpool / dataset name (sourceName), got %q", s.SourceName)
		}
		return nil
	default:
		return invalid("unknown storage pool type %q (dir, netfs, iscsi, logical, rbd, zfs)", s.Type)
	}
}

// renderPoolXML builds the libvirt <pool> XML of a validated spec.
func renderPoolXML(s vp.StoragePoolSpec) string {
	typ := strings.ToLower(s.Type)
	switch typ {
	case "nfs":
		typ = "netfs"
	case "lvm":
		typ = "logical"
	case "ceph":
		typ = "rbd"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "<pool type='%s'>\n  <name>%s</name>\n", typ, xmlEscape(s.Name))
	hosts := func() {
		for _, h := range s.SourceHosts {
			name, port := h, ""
			if hn, p, err := net.SplitHostPort(h); err == nil {
				name, port = hn, p
			}
			if port != "" {
				fmt.Fprintf(&sb, "    <host name='%s' port='%s'/>\n", xmlEscape(name), xmlEscape(port))
			} else {
				fmt.Fprintf(&sb, "    <host name='%s'/>\n", xmlEscape(name))
			}
		}
	}
	devices := func() {
		for _, d := range s.SourceDevices {
			fmt.Fprintf(&sb, "    <device path='%s'/>\n", xmlEscape(d))
		}
	}
	auth := func(kind string) {
		if s.AuthUsername != "" {
			fmt.Fprintf(&sb, "    <auth type='%s' username='%s'>\n      <secret uuid='%s'/>\n    </auth>\n", kind, xmlEscape(s.AuthUsername), xmlEscape(s.AuthSecretUUID))
		}
	}
	target := func(path string) {
		if path != "" {
			fmt.Fprintf(&sb, "  <target>\n    <path>%s</path>\n  </target>\n", xmlEscape(path))
		}
	}
	switch typ {
	case "dir":
		target(s.TargetPath)
	case "netfs":
		fmt.Fprintf(&sb, "  <source>\n")
		hosts()
		fmt.Fprintf(&sb, "    <dir path='%s'/>\n    <format type='nfs'/>\n  </source>\n", xmlEscape(s.SourcePath))
		target(s.TargetPath)
	case "iscsi":
		fmt.Fprintf(&sb, "  <source>\n")
		hosts()
		fmt.Fprintf(&sb, "    <device path='%s'/>\n", xmlEscape(s.SourceName))
		auth("chap")
		fmt.Fprintf(&sb, "  </source>\n")
		target(firstNonEmpty(s.TargetPath, "/dev/disk/by-path"))
	case "logical":
		fmt.Fprintf(&sb, "  <source>\n")
		devices()
		fmt.Fprintf(&sb, "    <name>%s</name>\n    <format type='lvm2'/>\n  </source>\n", xmlEscape(s.SourceName))
		target(firstNonEmpty(s.TargetPath, "/dev/"+s.SourceName))
	case "rbd":
		fmt.Fprintf(&sb, "  <source>\n    <name>%s</name>\n", xmlEscape(s.SourceName))
		hosts()
		auth("ceph")
		fmt.Fprintf(&sb, "  </source>\n")
	case "zfs":
		fmt.Fprintf(&sb, "  <source>\n    <name>%s</name>\n", xmlEscape(s.SourceName))
		devices()
		fmt.Fprintf(&sb, "  </source>\n")
	}
	fmt.Fprintf(&sb, "</pool>\n")
	return sb.String()
}

// createPool defines a pool, optionally builds its target, starts it and sets its
// autostart flag. A pool that cannot be built or started is undefined again.
func (b *liveBackend) createPool(s vp.StoragePoolSpec) error {
	if err := validatePoolSpec(s); err != nil {
		return err
	}
	l, err := b.lv()
	if err != nil {
		return err
	}
	if _, err := l.StoragePoolLookupByName(s.Name); err == nil {
		return fmt.Errorf("%w: a storage pool named %q already exists", vp.ErrConflict, s.Name)
	}
	pool, err := l.StoragePoolDefineXML(renderPoolXML(s), 0)
	if err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	undo := func(e error) error {
		_ = l.StoragePoolUndefine(pool)
		b.fail(e)
		return mapLibvirtErr(e)
	}
	if s.Build {
		if err := l.StoragePoolBuild(pool, 0); err != nil {
			return undo(err)
		}
	}
	if err := l.StoragePoolCreate(pool, 0); err != nil {
		return undo(err)
	}
	if s.Autostart {
		if err := l.StoragePoolSetAutostart(pool, 1); err != nil {
			_ = l.StoragePoolDestroy(pool)
			return undo(err)
		}
	}
	b.mu.Lock()
	b.poolHandles[uuidString(pool.UUID)] = pool
	b.mu.Unlock()
	return nil
}

// poolUsers returns the names of the domains with a disk in the pool.
func (b *liveBackend) poolUsers(l *libvirt.Libvirt, pool libvirt.StoragePool) ([]string, error) {
	doms, err := b.listDomainsE()
	if err != nil {
		return nil, err
	}
	target := ""
	if raw, err := l.StoragePoolGetXMLDesc(pool, 0); err == nil {
		target = poolTargetPathFromXML(raw)
	}
	var users []string
	for _, d := range doms {
		for _, dk := range d.Disks {
			if dk.Pool == pool.Name || (target != "" && strings.HasPrefix(dk.Source, strings.TrimSuffix(target, "/")+"/")) {
				users = append(users, d.Name)
				break
			}
		}
	}
	return users, nil
}

// deletePool stops and undefines a pool. A pool still backing a VM disk is
// refused. deleteData additionally asks libvirt to delete the pool's storage
// (StoragePoolDelete; a non-empty directory pool is refused by libvirt).
func (b *liveBackend) deletePool(id string, deleteData bool) error {
	pool, err := b.poolHandleStrict(id)
	if err != nil {
		return err
	}
	l, err := b.lv()
	if err != nil {
		return err
	}
	users, err := b.poolUsers(l, pool)
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return fmt.Errorf("%w: storage pool %q still holds disks of VM(s) %s", vp.ErrConflict, pool.Name, strings.Join(users, ", "))
	}
	active := false
	if st, _, _, _, err := l.StoragePoolGetInfo(pool); err == nil {
		active = libvirt.StoragePoolState(st) == libvirt.StoragePoolRunning
	}
	if deleteData && active {
		if vols, _, err := l.StoragePoolListAllVolumes(pool, 1, 0); err == nil && len(vols) > 0 {
			return fmt.Errorf("%w: storage pool %q still contains %d volume(s); delete them first", vp.ErrConflict, pool.Name, len(vols))
		}
	}
	if active {
		if err := l.StoragePoolDestroy(pool); err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
	}
	if deleteData {
		if err := l.StoragePoolDelete(pool, libvirt.StoragePoolDeleteNormal); err != nil {
			b.fail(err)
			// The pool is stopped but intact: restart it so the failure changes nothing.
			if active {
				_ = l.StoragePoolCreate(pool, 0)
			}
			return mapLibvirtErr(err)
		}
	}
	if err := l.StoragePoolUndefine(pool); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	b.mu.Lock()
	delete(b.poolHandles, uuidString(pool.UUID))
	b.mu.Unlock()
	return nil
}

// setPoolActive starts or stops a pool.
func (b *liveBackend) setPoolActive(id string, active bool) error {
	pool, err := b.poolHandleStrict(id)
	if err != nil {
		return err
	}
	l, err := b.lv()
	if err != nil {
		return err
	}
	st, _, _, _, err := l.StoragePoolGetInfo(pool)
	if err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	running := libvirt.StoragePoolState(st) == libvirt.StoragePoolRunning
	if running == active {
		return nil
	}
	if active {
		err = l.StoragePoolCreate(pool, 0)
	} else {
		var users []string
		if users, err = b.poolUsers(l, pool); err == nil && len(users) > 0 {
			return fmt.Errorf("%w: storage pool %q still holds disks of VM(s) %s", vp.ErrConflict, pool.Name, strings.Join(users, ", "))
		}
		if err == nil {
			err = l.StoragePoolDestroy(pool)
		}
	}
	if err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

// poolHandleStrict resolves a pool by UUID or name with NO "default" fallback
// (destructive operations must never land on another pool).
func (b *liveBackend) poolHandleStrict(id string) (libvirt.StoragePool, error) {
	l, err := b.lv()
	if err != nil {
		return libvirt.StoragePool{}, err
	}
	if u, perr := parseUUID(id); perr == nil {
		if p, err := l.StoragePoolLookupByUUID(u); err == nil {
			return p, nil
		}
	}
	p, err := l.StoragePoolLookupByName(id)
	if err != nil {
		if isTransportError(err) {
			b.fail(err)
			return p, b.connErr()
		}
		return p, vp.ErrNotFound
	}
	return p, nil
}

// poolType returns the type attribute of a pool ("" when unknown).
func (b *liveBackend) poolType(l *libvirt.Libvirt, pool libvirt.StoragePool) string {
	raw, err := l.StoragePoolGetXMLDesc(pool, 0)
	if err != nil {
		return ""
	}
	return poolTypeFromXML(raw)
}
