// live_define.go: defining a domain for real — backing volumes (file, encrypted,
// or block/network volumes of non-directory pools), seed ISOs pushed through the
// libvirt stream API, the console password, and the cleanup of everything a failed
// define or a deleted VM would otherwise leave behind.
package kvm

import (
	"bytes"
	"crypto/rand"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// diskFromSpec converts a normalized DiskSpec to the libvirt disk model.
func diskFromSpec(dk vp.DiskSpec) libvirtDisk {
	ld := libvirtDisk{
		Driver:       string(normalizeDiskFormat(string(dk.Format))),
		Source:       dk.SourcePath,
		Pool:         dk.StorageID,
		CapBytes:     int64(dk.CapacityGB * bytesPerGB),
		QoS:          dk.QoS,
		Provisioning: dk.Provisioning,
		Discard:      dk.Discard,
		Bus:          diskBuses[strings.ToLower(dk.Bus)],
		Cache:        strings.ToLower(dk.Cache),
		IO:           strings.ToLower(dk.IOMode),
		BootOrder:    dk.BootOrder,
	}
	if dk.Format == vp.DiskRaw {
		ld.Driver = "raw"
	}
	if dk.SourcePath != "" {
		ld.SrcType = diskSourceType(dk.SourcePath)
		if ld.SrcType != "file" && dk.Format == "" {
			ld.Driver = "raw" // block devices and network volumes are raw unless stated
		}
	}
	if dk.Encryption != nil {
		ld.Encrypted = true
		ld.EncPassphrase = dk.Encryption.Passphrase
	}
	return ld
}

// nicFromSpec converts a normalized NICSpec to the libvirt NIC model.
func nicFromSpec(n vp.NICSpec) libvirtNIC {
	return libvirtNIC{
		MAC:        n.MAC,
		Network:    n.NetworkID,
		Model:      strings.ToLower(n.Model),
		Link:       true,
		SrcType:    strings.ToLower(n.SourceType),
		DirectMode: strings.ToLower(n.DirectMode),
		HostDev:    n.HostDevice,
		VLAN:       n.VLAN,
		Trunk:      append([]int(nil), n.TrunkVLANs...),
		Bandwidth:  n.Bandwidth,
		FilterRef:  n.FilterRef,
		BootOrder:  n.BootOrder,
	}
}

// randomPassword returns n characters drawn from an unambiguous alphabet.
func randomPassword(n int) (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("kvm: cannot generate a console password: %w", err)
	}
	for i := range buf {
		buf[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return string(buf), nil
}

// materializeDisk makes sure dk points at real storage: an existing source is
// classified, a size-only disk gets a NEW volume (plain, encrypted, or a raw
// volume of a non-file pool). undo removes what was created.
func (b *liveBackend) materializeDisk(vmName string, dk *libvirtDisk) (undo func(), err error) {
	undo = func() {}
	if dk.Source != "" {
		if dk.SrcType == "" {
			dk.SrcType = diskSourceType(dk.Source)
		}
		if dk.SrcType == "network" {
			if _, ok := parseNetDiskURL(dk.Source); !ok {
				return undo, invalid("unsupported network disk URL %q", dk.Source)
			}
		}
		return undo, nil
	}
	if dk.CapBytes <= 0 {
		return undo, nil // a disk with neither source nor size is not rendered
	}
	l, err := b.lv()
	if err != nil {
		return undo, err
	}
	poolName := dk.Pool
	if poolName == "" {
		poolName = "default"
	}
	pool, err := b.poolHandle(poolName)
	if err != nil {
		return undo, err
	}
	ptype := b.poolType(l, pool)
	format := dk.Driver
	if format != "raw" {
		format = "qcow2"
	}
	base := fmt.Sprintf("%s-%s", safeVolBase(vmName), dk.Target)
	thick := strings.EqualFold(dk.Provisioning, "thick")

	switch {
	case dk.Encrypted:
		if !isFilePoolType(ptype) {
			return undo, invalid("disk encryption is only supported on file-backed pools (dir / NFS), not on a %s pool", ptype)
		}
		path, secretUUID, err := b.provisionEncryptedVolume(l, pool, base+".luks", dk.CapBytes, dk.EncPassphrase)
		if err != nil {
			return undo, err
		}
		dk.Source, dk.Driver, dk.SrcType, dk.SecretUUID = path, "raw", "file", secretUUID
		dk.EncPassphrase = ""
		return func() {
			_ = b.deleteVolumeByPath(path)
			_ = b.deleteSecret(secretUUID)
		}, nil
	case !isFilePoolType(ptype):
		// Block / network pool: a raw volume addressed as pool+volume (no host path).
		name := uniqueVolName(l, pool, base)
		vol, err := l.StorageVolCreateXML(pool, renderRawVolumeXML(name, uint64(dk.CapBytes)), 0)
		if err != nil {
			b.fail(err)
			return undo, mapLibvirtErr(err)
		}
		dk.Source, dk.Pool, dk.Driver, dk.SrcType = vol.Name, pool.Name, "raw", "volume"
		return func() { _ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal) }, nil
	default:
		path, err := b.provisionVolumeProv(poolName, base+"."+format, dk.CapBytes, format, thick)
		if err != nil {
			return undo, err
		}
		dk.Source, dk.Driver, dk.SrcType = path, format, "file"
		return func() { _ = b.deleteVolumeByPath(path) }, nil
	}
}

// renderRawVolumeXML is a volume with no <format>: what block / network pools take.
func renderRawVolumeXML(name string, sizeBytes uint64) string {
	return fmt.Sprintf("<volume>\n  <name>%s</name>\n  <capacity unit='bytes'>%d</capacity>\n</volume>\n", xmlEscape(name), sizeBytes)
}

// provisionEncryptedVolume creates a LUKS volume whose passphrase lives in a
// libvirt secret (private: libvirt never hands it back over the API).
func (b *liveBackend) provisionEncryptedVolume(l *libvirt.Libvirt, pool libvirt.StoragePool, wanted string, capBytes int64, passphrase string) (path, secretUUID string, err error) {
	if passphrase == "" {
		return "", "", invalid("disk encryption needs a passphrase")
	}
	name := uniqueVolName(l, pool, wanted)
	usage := ""
	if raw, xerr := l.StoragePoolGetXMLDesc(pool, 0); xerr == nil {
		if dir := poolTargetPathFromXML(raw); dir != "" {
			usage = fmt.Sprintf("  <usage type='volume'><volume>%s</volume></usage>\n", xmlEscape(strings.TrimSuffix(dir, "/")+"/"+name))
		}
	}
	secXML := fmt.Sprintf("<secret ephemeral='no' private='yes'>\n  <description>UniHV disk encryption key for %s</description>\n%s</secret>\n", xmlEscape(name), usage)
	secret, err := l.SecretDefineXML(secXML, 0)
	if err != nil {
		b.fail(err)
		return "", "", fmt.Errorf("disk encryption: cannot store the key in libvirt: %w", mapLibvirtErr(err))
	}
	secretUUID = uuidString(secret.UUID)
	fail := func(e error) (string, string, error) {
		_ = l.SecretUndefine(secret)
		b.fail(e)
		return "", "", mapLibvirtErr(e)
	}
	if err := l.SecretSetValue(secret, []byte(passphrase), 0); err != nil {
		return fail(err)
	}
	volXML := fmt.Sprintf("<volume>\n  <name>%s</name>\n  <capacity unit='bytes'>%d</capacity>\n  <target>\n    <format type='raw'/>\n    <encryption format='luks'>\n      <secret type='passphrase' uuid='%s'/>\n    </encryption>\n  </target>\n</volume>\n",
		xmlEscape(name), capBytes, secretUUID)
	vol, err := l.StorageVolCreateXML(pool, volXML, 0)
	if err != nil {
		return fail(err)
	}
	path, err = l.StorageVolGetPath(vol)
	if err != nil {
		_ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal)
		return fail(err)
	}
	return path, secretUUID, nil
}

// deleteSecret removes a libvirt secret by UUID (missing = already gone).
func (b *liveBackend) deleteSecret(uuid string) error {
	l, err := b.lv()
	if err != nil {
		return err
	}
	u, err := parseUUID(uuid)
	if err != nil {
		return err
	}
	secret, err := l.SecretLookupByUUID(u)
	if err != nil {
		return nil
	}
	return mapLibvirtErr(l.SecretUndefine(secret))
}

// --- seed ISOs (cloud-init / sysprep) ---

// buildISO packs files (name -> content) into an ISO9660 image with the given
// volume id using xorriso and returns its bytes. The image is built in a private
// temp directory of THIS process — never on the hypervisor's filesystem, which the
// app may not share (container talking to libvirt over TCP/TLS).
func buildISO(volID string, files map[string][]byte) ([]byte, error) {
	xorriso, err := exec.LookPath("xorriso")
	if err != nil {
		return nil, fmt.Errorf("%w: guest customization needs the xorriso tool to build the seed ISO, and it is not installed where UniHV runs (%v)", vp.ErrUnsupported, err)
	}
	stage, err := os.MkdirTemp(stagingDir(), "unihv-seed-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	src := filepath.Join(stage, "src")
	if err := os.Mkdir(src, 0o700); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(src, name), content, 0o600); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	out := filepath.Join(stage, "seed.iso")
	args := append([]string{"-as", "mkisofs", "-output", out, "-volid", volID, "-joliet", "-rock"}, names...)
	cmd := exec.Command(xorriso, args...)
	cmd.Dir = src
	if msg, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("kvm: xorriso seed build failed: %v: %s", err, strings.TrimSpace(string(msg)))
	}
	return os.ReadFile(out)
}

// stagingDir is where large temporary files go. It honours UNIHV_STAGING_DIR (the
// default temp dir is often a small RAM-backed tmpfs in containers).
func stagingDir() string { return os.Getenv("UNIHV_STAGING_DIR") }

// uploadSeed stores an ISO image as a new volume of poolName through
// StorageVolUpload and returns the path qemu reads it from.
func (b *liveBackend) uploadSeed(poolName, wanted string, iso []byte) (string, error) {
	l, err := b.lv()
	if err != nil {
		return "", err
	}
	if poolName == "" {
		poolName = "default"
	}
	pool, err := b.poolHandle(poolName)
	if err != nil {
		return "", err
	}
	if t := b.poolType(l, pool); !isFilePoolType(t) {
		// A seed is a small file; put it in the first active file-backed pool.
		pools, _, lerr := l.ConnectListAllStoragePools(1, libvirt.ConnectListStoragePoolsActive)
		found := false
		if lerr == nil {
			for _, p := range pools {
				if isFilePoolType(b.poolType(l, p)) {
					pool, found = p, true
					break
				}
			}
		}
		if !found {
			return "", fmt.Errorf("%w: no file-backed storage pool is available to hold the seed ISO", vp.ErrInvalidSpec)
		}
	}
	name := uniqueVolName(l, pool, wanted)
	vol, err := l.StorageVolCreateXML(pool, renderVolumeXML(name, "raw", uint64(len(iso))), 0)
	if err != nil {
		b.fail(err)
		return "", mapLibvirtErr(err)
	}
	if err := l.StorageVolUpload(vol, bytes.NewReader(iso), 0, uint64(len(iso)), 0); err != nil {
		b.fail(err)
		_ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal)
		return "", fmt.Errorf("seed ISO upload failed: %w", mapLibvirtErr(err))
	}
	path, err := l.StorageVolGetPath(vol)
	if err != nil {
		b.fail(err)
		_ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal)
		return "", mapLibvirtErr(err)
	}
	return path, nil
}

// buildSeedISO renders the NoCloud files for ci, packs them into a 'cidata' ISO
// and uploads it into the pool. Returns the volume path.
func (b *liveBackend) buildSeedISO(domName, poolName string, ci *vp.CloudInitSpec) (string, error) {
	if ci == nil {
		return "", nil
	}
	base := sanitizeFileToken(domName)
	files := map[string][]byte{
		"user-data": []byte(renderUserData(ci)),
		"meta-data": []byte(renderMetaData("iid-"+base+"-cidata", ci.Hostname)),
	}
	if strings.TrimSpace(ci.NetworkConfig) != "" {
		files["network-config"] = []byte(ci.NetworkConfig)
	}
	iso, err := buildISO("cidata", files)
	if err != nil {
		return "", err
	}
	return b.uploadSeed(poolName, base+"-seed.iso", iso)
}

// buildSysprepISO renders autounattend.xml for s, packs it into a 'sysprep' ISO
// and uploads it into the pool. Returns the volume path.
func (b *liveBackend) buildSysprepISO(domName, poolName string, s *vp.SysprepSpec) (string, error) {
	if s == nil {
		return "", nil
	}
	iso, err := buildISO("sysprep", map[string][]byte{"autounattend.xml": []byte(renderAutounattendXML(s))})
	if err != nil {
		return "", err
	}
	return b.uploadSeed(poolName, sanitizeFileToken(domName)+"-sysprep.iso", iso)
}

// unihvSeedsNS is the metadata namespace recording the seed volumes UniHV created
// for a domain, so deleting the VM removes exactly those.
const unihvSeedsNS = "https://unihv.gtek.it/metadata/seeds/1"

func renderSeedsMetadata(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "<unihvs:seeds xmlns:unihvs='%s'>\n", xmlEscape(unihvSeedsNS))
	for _, p := range paths {
		fmt.Fprintf(&sb, "  <seed>%s</seed>\n", xmlEscape(p))
	}
	sb.WriteString("</unihvs:seeds>\n")
	return sb.String()
}

// seedsFromXML reads the recorded seed volume paths of a domain.
func seedsFromXML(raw string) []string {
	var x struct {
		Metadata struct {
			Seeds struct {
				Seed []string `xml:"seed"`
			} `xml:"seeds"`
		} `xml:"metadata"`
	}
	if err := xml.Unmarshal([]byte(raw), &x); err != nil {
		return nil
	}
	return x.Metadata.Seeds.Seed
}

// --- define ---

// defineDomain defines (and optionally starts) a domain from a libvirtDomain: it
// provisions the missing volumes, pushes the seed ISOs, renders the XML and calls
// DomainDefineXML. Any failure removes everything created on the way.
func (b *liveBackend) defineDomain(d *libvirtDomain) error {
	l, err := b.lv()
	if err != nil {
		return err
	}
	d.VirtType = b.virtType
	if err := validateDomain(d); err != nil {
		return err
	}
	assignDiskTargets(d)
	if err := b.checkAgainstCaps(d); err != nil {
		return err
	}
	var undos []func()
	rollback := func() {
		for i := len(undos) - 1; i >= 0; i-- {
			undos[i]()
		}
	}
	for i := range d.Disks {
		undo, err := b.materializeDisk(d.Name, &d.Disks[i])
		if err != nil {
			rollback()
			return err
		}
		undos = append(undos, undo)
	}
	seedPool := "default"
	if len(d.Disks) > 0 && d.Disks[0].Pool != "" {
		seedPool = d.Disks[0].Pool
	}
	addSeed := func(path string, err error) error {
		if err != nil {
			return err
		}
		if path != "" {
			d.SeedVolumes = append(d.SeedVolumes, path)
			undos = append(undos, func() { _ = b.deleteVolumeByPath(path) })
		}
		return nil
	}
	if d.CloudInit != nil {
		seed, err := b.buildSeedISO(d.Name, seedPool, d.CloudInit)
		if err := addSeed(seed, err); err != nil {
			rollback()
			return err
		}
		d.SeedISO = seed
	}
	if d.Sysprep != nil {
		seed, err := b.buildSysprepISO(d.Name, seedPool, d.Sysprep)
		if err := addSeed(seed, err); err != nil {
			rollback()
			return err
		}
		d.SysprepISO = seed
	}
	// Console: listen where the proxy needs it, always behind a random password.
	d.VNCListen = b.vncListen
	if d.GraphicsPassword == "" {
		if d.GraphicsPassword, err = randomPassword(8); err != nil {
			rollback()
			return err
		}
	}
	for i := range d.NICs {
		d.NICs[i] = b.resolveNICNetwork(d.NICs[i])
	}
	xmlDesc := renderDomainXML(d)
	if seeds := renderSeedsMetadata(d.SeedVolumes); seeds != "" {
		xmlDesc = injectMetadata(xmlDesc, seeds)
	}
	dom, err := l.DomainDefineXML(xmlDesc)
	if err != nil {
		b.fail(err)
		rollback()
		return mapLibvirtErr(err)
	}
	undefine := func() {
		_ = l.DomainUndefineFlags(dom, libvirt.DomainUndefineNvram)
		_ = l.DomainUndefine(dom)
		b.mu.Lock()
		delete(b.domHandles, uuidString(dom.UUID))
		b.mu.Unlock()
	}
	// Reflect the real libvirt-assigned UUID back into the model.
	d.UUID = uuidString(dom.UUID)
	b.mu.Lock()
	b.domHandles[d.UUID] = dom
	b.mu.Unlock()
	if d.HW != nil && d.HW.Autostart {
		if err := l.DomainSetAutostart(dom, 1); err != nil {
			b.fail(err)
			undefine()
			rollback()
			return mapLibvirtErr(err)
		}
	}
	if d.State == domRunning {
		if err := l.DomainCreate(dom); err != nil {
			b.fail(err)
			// Roll back the persistent definition so a failed start leaves no orphan.
			undefine()
			rollback()
			return mapLibvirtErr(err)
		}
	}
	return nil
}

// injectMetadata adds children to the domain's <metadata> (creating it).
func injectMetadata(domXML, children string) string {
	children = indentLines(children, "    ")
	if i := strings.Index(domXML, "  </metadata>\n"); i >= 0 {
		return domXML[:i] + children + domXML[i:]
	}
	if i := strings.Index(domXML, "</name>\n"); i >= 0 {
		i += len("</name>\n")
		return domXML[:i] + "  <metadata>\n" + children + "  </metadata>\n" + domXML[i:]
	}
	return domXML
}

// undefineDomain deletes a domain definition (stopping it first) together with
// its NVRAM, managed-save image, snapshot/checkpoint metadata and the seed ISOs
// UniHV uploaded for it.
func (b *liveBackend) undefineDomain(uuid string) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	var seeds []string
	if raw, err := l.DomainGetXMLDesc(dom, libvirt.DomainXMLInactive); err == nil {
		seeds = seedsFromXML(raw)
	}
	// Best-effort destroy if running, then undefine.
	_ = l.DomainDestroy(dom)
	flags := libvirt.DomainUndefineManagedSave |
		libvirt.DomainUndefineSnapshotsMetadata |
		libvirt.DomainUndefineCheckpointsMetadata |
		libvirt.DomainUndefineNvram
	err := l.DomainUndefineFlags(dom, flags)
	if err != nil {
		// A driver that does not know some of these flags (older libvirt, the test
		// driver) rejects the call outright. Retry with fewer flags before giving up.
		if err = l.DomainUndefineFlags(dom, libvirt.DomainUndefineManagedSave|libvirt.DomainUndefineSnapshotsMetadata|libvirt.DomainUndefineNvram); err != nil {
			if err = l.DomainUndefineFlags(dom, libvirt.DomainUndefineSnapshotsMetadata); err != nil {
				err = l.DomainUndefine(dom)
			}
		}
	}
	if err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	b.mu.Lock()
	delete(b.domHandles, uuid)
	b.mu.Unlock()
	// The seeds belonged to this VM only; a seed that cannot be removed is reported.
	var leftover []string
	for _, s := range seeds {
		if _, lerr := l.StorageVolLookupByPath(s); lerr != nil {
			continue // already gone
		}
		if err := b.deleteVolumeByPath(s); err != nil {
			leftover = append(leftover, s)
		}
	}
	if len(leftover) > 0 {
		return fmt.Errorf("VM deleted, but its seed ISO(s) could not be removed: %s", strings.Join(leftover, ", "))
	}
	return nil
}
