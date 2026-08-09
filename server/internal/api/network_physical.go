package api

// network_physical.go wires the PHYSICAL network-device control surface into the
// REST API. It is the network-domain twin of container_endpoints.go: an enrolled
// REAL underlay device (Open vSwitch over OVSDB, a hardware switch over SNMPv2c,
// or a HAProxy load balancer over its Data Plane API) is persisted with its
// SECRET credential SEALED (AES-256-GCM, authz.SealSecret), a live
// network.PhysicalNetworkDevice is built from the network-package factory and
// registered in the in-memory device cache (s.netDevs) under the device id, then
// driven through the REST handlers (test / VLAN CRUD / centralized transactional
// VLAN provisioning / load-balancer server farm / aggregated LLDP topology).
//
// Credential rules (enforced here, never in the network package which is
// secret-free by design):
//   * switch  -> the SNMP community is the SECRET and is sealed into secret_enc
//   * haproxy -> the Data Plane API password is the SECRET and is sealed into secret_enc
//   * ovs     -> no credentials; the `community` column is REUSED to persist the
//                (non-secret) OVS bridge name VLAN ports attach to (br-int).
// The username column holds only the HAProxy Basic-auth USERNAME (a non-secret
// login handle). Creds are NEVER stored or returned in plaintext; the API
// surface exposes only hasSecret.
//
// The CRUD lives here (in the api package) rather than in storage/ to keep this
// module self-contained: it talks the DB through s.store.DB() exactly like
// provider.ContainerEndpoint does, with the same minimal column list / scan
// helpers. The router wires it via RegisterNetworkPhysicalRoutes (mirrors
// RegisterContainerRoutes).

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/network"
	"github.com/gtek-it/castor/server/internal/store"
)

// ---------------------------------------------------------------------------
// live device cache (the network-domain twin of provider.Registry)
// ---------------------------------------------------------------------------

// networkDeviceCache holds the LIVE physical-network device handles registered
// at boot (LoadNetworkDevices) and on enrollment (CreateNetworkDevice), keyed by
// device id. It is mounted on Server as s.netDevs; mutations are mutex-guarded
// and reads take an RLock so concurrent REST handlers can fan out safely.
type networkDeviceCache struct {
	mu      sync.RWMutex
	devices map[string]network.PhysicalNetworkDevice
}

func newNetworkDeviceCache() *networkDeviceCache {
	return &networkDeviceCache{devices: make(map[string]network.PhysicalNetworkDevice)}
}

func (c *networkDeviceCache) register(id string, d network.PhysicalNetworkDevice) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.devices[id] = d
}

func (c *networkDeviceCache) get(id string) (network.PhysicalNetworkDevice, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.devices[id]
	return d, ok
}

func (c *networkDeviceCache) deregister(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.devices, id)
}

// snapshot returns a shallow copy of the id->device map for fan-out operations
// (centralized VLAN provisioning, aggregated topology) that must not hold the
// lock across slow device calls.
func (c *networkDeviceCache) snapshot() map[string]network.PhysicalNetworkDevice {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]network.PhysicalNetworkDevice, len(c.devices))
	for k, v := range c.devices {
		out[k] = v
	}
	return out
}

// networkDevices returns the lazily-initialized physical-device cache. It is
// normally pre-initialized in NewServer; the lazy path keeps the cache usable
// even from contexts where NewServer has not run (tests).
func (s *Server) networkDevices() *networkDeviceCache {
	if s.netDevs == nil {
		s.netDevs = newNetworkDeviceCache()
	}
	return s.netDevs
}

// ---------------------------------------------------------------------------
// DB record + CRUD (mirrors provider.ContainerEndpoint, in-package)
// ---------------------------------------------------------------------------

// networkDeviceRecord is a row of network_devices. SecretEnc (sealed SNMP
// community / HAProxy password) is NEVER serialized by the view layer; only
// HasSecret is exposed. Community holds the OVS bridge name for ovs (a non-secret
// config) and is NULL otherwise (the real SNMP community is sealed in SecretEnc).
type networkDeviceRecord struct {
	ID          string
	Name        string
	Type        string // ovs | haproxy | switch
	Address     string
	Username    string // haproxy Basic-auth user (non-secret)
	Community   string // ovs: bridge name; switch/haproxy: "" (real community sealed)
	SecretEnc   []byte // sealed SNMP community (switch) / HAProxy password (haproxy)
	InsecureTLS bool   // haproxy: skip TLS verify
	Status      string // connected | disconnected | error
	LastError   string // sanitized, secret-free
	CreatedAt   time.Time
}

// ndCols is the canonical column list, used by every SELECT.
const ndCols = `id, name, type, address, username, community, secret_enc, insecure_tls, status, last_error, created_at`

func scanNetworkDevice(row interface{ Scan(...any) error }) (*networkDeviceRecord, error) {
	var rec networkDeviceRecord
	var secret []byte
	var insecure int
	var username, community, lastErr sql.NullString
	var createdAt sql.NullTime
	if err := row.Scan(&rec.ID, &rec.Name, &rec.Type, &rec.Address, &username, &community,
		&secret, &insecure, &rec.Status, &lastErr, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, authz.ErrNotFound
		}
		return nil, err
	}
	rec.Username = username.String
	rec.Community = community.String
	rec.SecretEnc = secret
	rec.InsecureTLS = insecure != 0
	rec.LastError = lastErr.String
	if createdAt.Valid {
		rec.CreatedAt = createdAt.Time
	}
	return &rec, nil
}

func listNetworkDevicesDB(ctx context.Context, db *sql.DB) ([]*networkDeviceRecord, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+ndCols+` FROM network_devices ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*networkDeviceRecord
	for rows.Next() {
		rec, err := scanNetworkDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func getNetworkDeviceDB(ctx context.Context, db *sql.DB, id string) (*networkDeviceRecord, error) {
	return scanNetworkDevice(db.QueryRowContext(ctx, `SELECT `+ndCols+` FROM network_devices WHERE id = ?`, id))
}

func createNetworkDeviceDB(ctx context.Context, db *sql.DB, rec *networkDeviceRecord) error {
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	if rec.Status == "" {
		rec.Status = "disconnected"
	}
	var secretArg any
	if len(rec.SecretEnc) > 0 {
		secretArg = rec.SecretEnc
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO network_devices
			(id, name, type, address, username, community, secret_enc, insecure_tls, status, last_error, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
		rec.ID, rec.Name, rec.Type, rec.Address, ndNullString(rec.Username), ndNullString(rec.Community),
		secretArg, ndBoolToInt(rec.InsecureTLS), rec.Status, rec.CreatedAt)
	return err
}

func deleteNetworkDeviceDB(ctx context.Context, db *sql.DB, id string) error {
	res, err := db.ExecContext(ctx, `DELETE FROM network_devices WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return authz.ErrNotFound
	}
	return nil
}

func updateNetworkDeviceStatusDB(ctx context.Context, db *sql.DB, id, status, lastErr string) error {
	_, err := db.ExecContext(ctx,
		`UPDATE network_devices SET status = ?, last_error = ? WHERE id = ?`,
		status, ndNullString(lastErr), id)
	return err
}

// ndNullString maps "" to SQL NULL (otherwise the raw string), matching the
// ceNullString convention used by container_endpoints.
func ndNullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ndBoolToInt maps a bool to the INTEGER column convention (0/1).
func ndBoolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// API view + input
// ---------------------------------------------------------------------------

// networkDeviceView is the API representation of an enrolled device. It NEVER
// includes the sealed credential — only hasSecret — and reports the OPTIONAL
// capabilities the live handle exposes (lb for HAProxy, topology for switches).
type networkDeviceView struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	Address      string   `json:"address"`
	Username     string   `json:"username,omitempty"`
	HasSecret    bool     `json:"hasSecret"`
	InsecureTLS  bool     `json:"insecureTls"`
	Status       string   `json:"status"`
	Error        string   `json:"error,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	CreatedAt    int64    `json:"createdAt"`
}

func (s *Server) toNetworkDeviceView(rec *networkDeviceRecord) networkDeviceView {
	v := networkDeviceView{
		ID: rec.ID, Name: rec.Name, Type: rec.Type, Address: rec.Address,
		Username: rec.Username, HasSecret: len(rec.SecretEnc) > 0,
		InsecureTLS: rec.InsecureTLS, Status: rec.Status, Error: rec.LastError,
		CreatedAt: rec.CreatedAt.Unix(),
	}
	if d, exists := s.networkDevices().get(rec.ID); exists {
		if _, ok := d.(network.LoadBalancer); ok {
			v.Capabilities = append(v.Capabilities, "lb")
		}
		if _, ok := d.(network.TopologyProvider); ok {
			v.Capabilities = append(v.Capabilities, "topology")
		}
	}
	return v
}

// networkDeviceCreds is the credential bag passed to the device factory. Secret
// is the SEALED-then-reopened material: the SNMP community (switch) or the
// HAProxy password (haproxy). Bridge is the OVS bridge name. Username is the
// HAProxy Basic-auth user.
type networkDeviceCreds struct {
	Username string
	Bridge   string
	Secret   string
}

// networkDeviceInput is the create request body.
type networkDeviceInput struct {
	Name        string `json:"name"`
	Type        string `json:"type"`        // ovs | haproxy | switch
	Address     string `json:"address"`     // tcp:host:6640 (ovs), host:port (haproxy), host:161 (snmp)
	Username    string `json:"username"`    // haproxy Basic-auth user (non-secret)
	Community   string `json:"community"`   // switch: SNMP community (SEALED); never stored plaintext
	Secret      string `json:"secret"`      // haproxy: Data Plane API password (SEALED)
	Bridge      string `json:"bridge"`      // ovs: bridge VLAN ports attach to (e.g. br-int)
	InsecureTLS bool   `json:"insecureTls"` // haproxy: skip TLS cert verification
}

func (in networkDeviceInput) validate() error {
	if strings.TrimSpace(in.Name) == "" {
		return authz.Errorf(authz.ErrValidation, "name is required")
	}
	if !network.ValidDeviceType(in.Type) {
		return authz.Errorf(authz.ErrValidation, "type must be one of ovs|haproxy|switch")
	}
	if strings.TrimSpace(in.Address) == "" {
		return authz.Errorf(authz.ErrValidation, "address is required")
	}
	switch network.DeviceType(in.Type) {
	case network.TypeHAProxy:
		if strings.TrimSpace(in.Username) == "" {
			return authz.Errorf(authz.ErrValidation, "username is required for haproxy")
		}
		if strings.TrimSpace(in.Secret) == "" {
			return authz.Errorf(authz.ErrValidation, "secret (password) is required for haproxy")
		}
	case network.TypeSwitch:
		if strings.TrimSpace(in.Community) == "" {
			return authz.Errorf(authz.ErrValidation, "community is required for switch")
		}
	}
	return nil
}

// secretMaterial returns the plaintext SECRET for this device (community for
// switch, password for haproxy, "" for ovs). It is what gets AES-GCM sealed.
func (in networkDeviceInput) secretMaterial() string {
	switch network.DeviceType(in.Type) {
	case network.TypeSwitch:
		return in.Community
	case network.TypeHAProxy:
		return in.Secret
	}
	return ""
}

// ---------------------------------------------------------------------------
// device factory (type -> network.PhysicalNetworkDevice)
// ---------------------------------------------------------------------------

// buildNetworkDevice constructs the live network.PhysicalNetworkDevice for a
// (type, address, creds) triple WITHOUT persisting anything. Used by test
// (transient) and connect (then registers). The community column's meaning is
// type-dependent: for ovs it carries the (non-secret) bridge name.
func buildNetworkDevice(typ, address string, creds networkDeviceCreds, insecureTLS bool) (network.PhysicalNetworkDevice, error) {
	switch network.DeviceType(typ) {
	case network.TypeOVS:
		// OVS has no credentials; creds.Bridge (from the community column) selects
		// the bridge VLAN ports attach to, required for CreateVLAN.
		return network.NewOVS(address).SetBridge(creds.Bridge), nil
	case network.TypeSwitch:
		host, port := ndSplitHostPort(address, 161) // default SNMP UDP port
		return network.NewSwitchSNMP(host, creds.Secret, port), nil // community = secret
	case network.TypeHAProxy:
		host, port := ndSplitHostPort(address, 5555) // default Data Plane API port
		return network.NewHAProxy(host, port, creds.Username, creds.Secret, insecureTLS), nil
	default:
		return nil, authz.Errorf(authz.ErrValidation, "unsupported network device type: "+typ)
	}
}

// ndSplitHostPort splits "host:port" with a type-specific default port. Accepts
// a bare host (default applied) and IPv6 literals via net.SplitHostPort.
func ndSplitHostPort(address string, defaultPort int) (string, int) {
	host, port := strings.TrimSpace(address), defaultPort
	if h, p, err := net.SplitHostPort(address); err == nil {
		host = h
		if pi, err := strconv.Atoi(p); err == nil && pi > 0 {
			port = pi
		}
	}
	return host, port
}

// ndBridgeForType reads the (non-secret) OVS bridge from the community column.
// It is empty for switch/haproxy (whose community is sealed in secret_enc).
func ndBridgeForType(typ, communityCol string) string {
	if typ == string(network.TypeOVS) {
		return communityCol
	}
	return ""
}

// buildDeviceFromRecord opens the sealed secret and builds the live device from a
// persisted row. Used by the test handler (reconnect path) and by startup.
func (s *Server) buildDeviceFromRecord(rec *networkDeviceRecord) (network.PhysicalNetworkDevice, error) {
	var secret string
	if len(rec.SecretEnc) > 0 {
		plain, err := authz.OpenSecret(s.cfg.SecretKey, rec.SecretEnc)
		if err != nil {
			return nil, err
		}
		secret = string(plain)
	}
	creds := networkDeviceCreds{
		Username: rec.Username,
		Bridge:   ndBridgeForType(rec.Type, rec.Community),
		Secret:   secret,
	}
	return buildNetworkDevice(rec.Type, rec.Address, creds, rec.InsecureTLS)
}

// connectNetworkDevice opens the sealed secret (or uses the provided plaintext on
// create), builds the LIVE device, health-checks it, registers it, and records
// status. Never logs the secret. Used on create and on startup.
func (s *Server) connectNetworkDevice(ctx context.Context, rec *networkDeviceRecord, plaintextSecret string) {
	secret := plaintextSecret
	if secret == "" && len(rec.SecretEnc) > 0 {
		if opened, err := authz.OpenSecret(s.cfg.SecretKey, rec.SecretEnc); err == nil {
			secret = string(opened)
		}
	}
	creds := networkDeviceCreds{
		Username: rec.Username,
		Bridge:   ndBridgeForType(rec.Type, rec.Community),
		Secret:   secret,
	}
	dev, err := buildNetworkDevice(rec.Type, rec.Address, creds, rec.InsecureTLS)
	if err != nil {
		_ = updateNetworkDeviceStatusDB(ctx, s.store.DB(), rec.ID, "error", err.Error())
		return
	}
	testCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := dev.Test(testCtx); err != nil {
		_ = updateNetworkDeviceStatusDB(ctx, s.store.DB(), rec.ID, "error", err.Error())
		return
	}
	s.networkDevices().register(rec.ID, dev)
	_ = updateNetworkDeviceStatusDB(ctx, s.store.DB(), rec.ID, "connected", "")
}

// LoadNetworkDevices connects + registers every persisted device at startup.
// Called once at boot (twin of LoadContainerEndpoints). Best-effort: a failing
// connection is recorded as 'error' and skipped, never blocking boot.
func (s *Server) LoadNetworkDevices(ctx context.Context) {
	recs, err := listNetworkDevicesDB(ctx, s.store.DB())
	if err != nil {
		return
	}
	for _, rec := range recs {
		s.connectNetworkDevice(ctx, rec, "")
	}
}

// ---------------------------------------------------------------------------
// handlers — device CRUD + test
// ---------------------------------------------------------------------------

// ListNetworkDevices returns all enrolled devices (no secrets).
func (s *Server) ListNetworkDevices(w http.ResponseWriter, r *http.Request) {
	recs, err := listNetworkDevicesDB(r.Context(), s.store.DB())
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	out := make([]networkDeviceView, 0, len(recs))
	for _, rec := range recs {
		out = append(out, s.toNetworkDeviceView(rec))
	}
	ok(w, out)
}

// CreateNetworkDevice persists a device (sealing the secret credential), builds
// the LIVE device, tests the connection and registers it. Per the contract, the
// enroll handler builds the device via the factory and tests the connection.
func (s *Server) CreateNetworkDevice(w http.ResponseWriter, r *http.Request) {
	var in networkDeviceInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := in.validate(); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	id := store.NewUUID()

	// Seal the SECRET credential (SNMP community for switch, password for haproxy).
	var sealed []byte
	if plain := in.secretMaterial(); plain != "" {
		s, err := authz.SealSecret(s.cfg.SecretKey, []byte(plain))
		if err != nil {
			authz.WriteError(w, r, err)
			return
		}
		sealed = s
	}

	rec := &networkDeviceRecord{
		ID: id, Name: in.Name, Type: in.Type, Address: in.Address,
		Username: in.Username, SecretEnc: sealed,
		InsecureTLS: in.InsecureTLS, Status: "disconnected",
	}
	// For OVS, reuse the community column to persist the (non-secret) bridge name.
	if in.Type == string(network.TypeOVS) {
		rec.Community = in.Bridge
	}
	if err := createNetworkDeviceDB(r.Context(), s.store.DB(), rec); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	// Build + connect now (best-effort; status reflects the result).
	s.connectNetworkDevice(r.Context(), rec, in.secretMaterial())
	if fresh, err := getNetworkDeviceDB(r.Context(), s.store.DB(), id); err == nil {
		rec = fresh
	}
	created(w, s.toNetworkDeviceView(rec))
}

// DeleteNetworkDevice deregisters the live device and removes the row.
func (s *Server) DeleteNetworkDevice(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	s.networkDevices().deregister(id)
	if err := deleteNetworkDeviceDB(r.Context(), s.store.DB(), id); err != nil {
		if errors.Is(err, authz.ErrNotFound) {
			authz.WriteError(w, r, authz.ErrNotFound)
			return
		}
		authz.WriteError(w, r, err)
		return
	}
	noContent(w)
}

// TestNetworkDevice health-checks a device. If the device is not currently
// connected it is rebuilt from its sealed row, tested, and REGISTERED on success
// — so /test also acts as "reconnect" after a device comes back online.
func (s *Server) TestNetworkDevice(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if dev, found := s.networkDevices().get(id); found {
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		if err := dev.Test(ctx); err != nil {
			_ = updateNetworkDeviceStatusDB(r.Context(), s.store.DB(), id, "error", err.Error())
			authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "connection test failed: "+err.Error()))
			return
		}
		_ = updateNetworkDeviceStatusDB(r.Context(), s.store.DB(), id, "connected", "")
		ok(w, map[string]any{"ok": true})
		return
	}
	// Not connected: rebuild from the sealed row, test, register on success.
	rec, err := getNetworkDeviceDB(r.Context(), s.store.DB(), id)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	dev, err := s.buildDeviceFromRecord(rec)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	if err := dev.Test(ctx); err != nil {
		_ = updateNetworkDeviceStatusDB(r.Context(), s.store.DB(), id, "error", err.Error())
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "connection test failed: "+err.Error()))
		return
	}
	s.networkDevices().register(id, dev)
	_ = updateNetworkDeviceStatusDB(r.Context(), s.store.DB(), id, "connected", "")
	ok(w, map[string]any{"ok": true})
}

// requireNetworkDevice fetches a CONNECTED device from the cache, or writes a
// 409 and returns false. VLAN / LB / server handlers need a live, tested handle.
func (s *Server) requireNetworkDevice(w http.ResponseWriter, r *http.Request) (network.PhysicalNetworkDevice, bool) {
	id := chi.URLParam(r, "id")
	dev, found := s.networkDevices().get(id)
	if !found {
		authz.WriteError(w, r, authz.Errorf(authz.ErrConflict,
			"network device is not connected; POST /network/devices/"+id+"/test to reconnect"))
		return nil, false
	}
	return dev, true
}

// ---------------------------------------------------------------------------
// handlers — per-device VLAN CRUD
// ---------------------------------------------------------------------------

// ListDeviceVLANs enumerates the VLANs configured on a device.
func (s *Server) ListDeviceVLANs(w http.ResponseWriter, r *http.Request) {
	dev, found := s.requireNetworkDevice(w, r)
	if !found {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	vlans, err := dev.ListVLANs(ctx)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if vlans == nil {
		vlans = []network.VLAN{}
	}
	ok(w, vlans)
}

// CreateDeviceVLAN provisions a VLAN on a single device.
func (s *Server) CreateDeviceVLAN(w http.ResponseWriter, r *http.Request) {
	dev, found := s.requireNetworkDevice(w, r)
	if !found {
		return
	}
	var body struct {
		VLANID int    `json:"vlanId"`
		Name   string `json:"name"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if body.VLANID <= 0 {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "vlanId is required (1-4094)"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := dev.CreateVLAN(ctx, body.VLANID, body.Name); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	created(w, network.VLAN{ID: body.VLANID, Name: body.Name, Status: "active"})
}

// DeleteDeviceVLAN removes a VLAN from a single device.
func (s *Server) DeleteDeviceVLAN(w http.ResponseWriter, r *http.Request) {
	dev, found := s.requireNetworkDevice(w, r)
	if !found {
		return
	}
	vlanID, err := strconv.Atoi(chi.URLParam(r, "vlanId"))
	if err != nil || vlanID <= 0 {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "invalid vlanId in path"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := dev.DeleteVLAN(ctx, vlanID); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	noContent(w)
}

// ---------------------------------------------------------------------------
// handler — centralized transactional VLAN provisioning
// ---------------------------------------------------------------------------

// provisionResultView enriches network.ProvisionResult with the device id/name
// (the seam-level result only carries the backend family + index).
type provisionResultView struct {
	network.ProvisionResult
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName,omitempty"`
}

// ProvisionVLAN creates a VLAN across a set of connected devices transactionally
// via network.VLANManager. The manager is REBUILT on every call from the
// connected devices (or a requested subset); if any device fails the manager
// rolls the VLAN back on every previously-succeeded device. Devices that cannot
// manage VLANs (HAProxy) are SKIPPED, not failed.
func (s *Server) ProvisionVLAN(w http.ResponseWriter, r *http.Request) {
	var body struct {
		VLANID    int      `json:"vlanId"`
		Name      string   `json:"name"`
		DeviceIDs []string `json:"deviceIds"` // optional subset; empty = all connected
	}
	if err := decodeJSON(w, r, &body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if body.VLANID <= 0 {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "vlanId is required (1-4094)"))
		return
	}

	snap := s.networkDevices().snapshot()

	// Resolve device names for the response (the seam handle carries no name).
	recs, _ := listNetworkDevicesDB(r.Context(), s.store.DB())
	nameByID := make(map[string]string, len(recs))
	for _, rec := range recs {
		nameByID[rec.ID] = rec.Name
	}

	// Build an ORDERED (id, device) entry list so ProvisionResult indices map
	// back to a stable device id/name.
	type devEntry struct {
		id  string
		dev network.PhysicalNetworkDevice
	}
	var entries []devEntry
	if len(body.DeviceIDs) > 0 {
		seen := make(map[string]bool, len(body.DeviceIDs))
		for _, id := range body.DeviceIDs {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			if d, ok := snap[id]; ok {
				entries = append(entries, devEntry{id, d})
			}
		}
	} else {
		for id, d := range snap {
			entries = append(entries, devEntry{id, d})
		}
		// Deterministic order (map iteration is randomized) for stable rollback logs.
		sort.Slice(entries, func(i, j int) bool { return entries[i].id < entries[j].id })
	}
	if len(entries) == 0 {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "no connected devices to provision"))
		return
	}

	devs := make([]network.PhysicalNetworkDevice, 0, len(entries))
	for _, e := range entries {
		devs = append(devs, e.dev)
	}
	mgr := network.NewVLANManager(devs...) // rebuilt per call from connected devices

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	results, err := mgr.ProvisionVLAN(ctx, body.VLANID, body.Name)

	views := make([]provisionResultView, 0, len(results))
	for i, res := range results {
		v := provisionResultView{ProvisionResult: res}
		if i < len(entries) {
			v.DeviceID = entries[i].id
			v.DeviceName = nameByID[entries[i].id]
		}
		views = append(views, v)
	}
	resp := map[string]any{
		"vlanId":  body.VLANID,
		"name":    body.Name,
		"results": views,
	}
	if err != nil {
		resp["ok"] = false
		resp["error"] = err.Error()
		authz.WriteJSON(w, http.StatusUnprocessableEntity, resp)
		return
	}
	resp["ok"] = true
	ok(w, resp)
}

// ---------------------------------------------------------------------------
// handlers — load-balancer (HAProxy) control surface
// ---------------------------------------------------------------------------

// requireLoadBalancer type-asserts a connected device to network.LoadBalancer,
// or writes a 405 and returns false (a switch/OVS cannot load-balance).
func (s *Server) requireLoadBalancer(w http.ResponseWriter, r *http.Request) (network.LoadBalancer, bool) {
	dev, found := s.requireNetworkDevice(w, r)
	if !found {
		return nil, false
	}
	lb, ok := dev.(network.LoadBalancer)
	if !ok {
		authz.WriteError(w, r, authz.Errorf(authz.ErrMethodNotAllowed, "device does not provide load-balancing"))
		return nil, false
	}
	return lb, true
}

// ListDeviceBackends returns the configured backends (server farms) of a LB.
func (s *Server) ListDeviceBackends(w http.ResponseWriter, r *http.Request) {
	lb, found := s.requireLoadBalancer(w, r)
	if !found {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	bes, err := lb.ListBackends(ctx)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if bes == nil {
		bes = []network.Backend{}
	}
	ok(w, bes)
}

// ListDeviceServers returns the members of a backend.
func (s *Server) ListDeviceServers(w http.ResponseWriter, r *http.Request) {
	lb, found := s.requireLoadBalancer(w, r)
	if !found {
		return
	}
	backend := chi.URLParam(r, "backend")
	if backend == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "backend is required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	srvs, err := lb.ListServers(ctx, backend)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if srvs == nil {
		srvs = []network.Server{}
	}
	ok(w, srvs)
}

// AddDeviceServer adds a member to a backend. The write is version-gated inside
// the HAProxy backend (HAProxyBackend.AddServer).
func (s *Server) AddDeviceServer(w http.ResponseWriter, r *http.Request) {
	lb, found := s.requireLoadBalancer(w, r)
	if !found {
		return
	}
	backend := chi.URLParam(r, "backend")
	var body struct {
		Name    string `json:"name"`
		Address string `json:"address"`
		Port    int    `json:"port"`
		Weight  int    `json:"weight"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if backend == "" || strings.TrimSpace(body.Name) == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "backend and server.name are required"))
		return
	}
	srv := network.Server{Name: body.Name, Address: body.Address, Port: body.Port, Weight: body.Weight}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := lb.AddServer(ctx, backend, srv); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	created(w, srv)
}

// RemoveDeviceServer removes a member (by server name) from a backend.
func (s *Server) RemoveDeviceServer(w http.ResponseWriter, r *http.Request) {
	lb, found := s.requireLoadBalancer(w, r)
	if !found {
		return
	}
	backend := chi.URLParam(r, "backend")
	server := chi.URLParam(r, "server")
	if backend == "" || server == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "backend and server are required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := lb.RemoveServer(ctx, backend, server); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	noContent(w)
}

// ---------------------------------------------------------------------------
// handler — aggregated physical topology (LLDP/CDP)
// ---------------------------------------------------------------------------

// GetNetworkTopology aggregates the LLDP/CDP neighbor graphs of every connected
// switch into a single topology view. Switches implement TopologyProvider; OVS
// and HAProxy are silently skipped (no Topology capability).
func (s *Server) GetNetworkTopology(w http.ResponseWriter, r *http.Request) {
	snap := s.networkDevices().snapshot()
	topo := &network.Topology{Devices: []network.DeviceNode{}, Links: []network.Link{}}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	for _, dev := range snap {
		tp, ok := dev.(network.TopologyProvider)
		if !ok {
			continue
		}
		sub, err := tp.Topology(ctx)
		if err != nil || sub == nil {
			continue
		}
		topo.Devices = append(topo.Devices, sub.Devices...)
		topo.Links = append(topo.Links, sub.Links...)
	}
	ok(w, topo)
}

// ---------------------------------------------------------------------------
// route registration (the router mounts this; mirrors RegisterContainerRoutes)
// ---------------------------------------------------------------------------

// RegisterNetworkPhysicalRoutes wires the physical-network-device control
// surface. Reads use network.device.read; create/test use network.device.create;
// delete uses network.device.delete; VLAN mutations use network.vlan.write; LB
// mutations use network.lb.write — all configure underlay infrastructure and
// handle sealed credentials, so mutations require AAL2 step-up + audit.
func (s *Server) RegisterNetworkPhysicalRoutes(pr chi.Router) {
	az := s.authz

	// Device CRUD + test.
	pr.With(az.RequirePermission("network.device.read", nil)).
		Get("/network/devices", s.ListNetworkDevices)
	pr.With(az.AuditWrap("network.device.create"), az.RequireAAL, az.RequirePermission("network.device.create", nil)).
		Post("/network/devices", s.CreateNetworkDevice)
	pr.With(az.AuditWrap("network.device.delete"), az.RequireAAL, az.RequirePermission("network.device.delete", nil)).
		Delete("/network/devices/{id}", s.DeleteNetworkDevice)
	pr.With(az.AuditWrap("network.device.test"), az.RequireAAL, az.RequirePermission("network.device.create", nil)).
		Post("/network/devices/{id}/test", s.TestNetworkDevice)

	// Per-device VLAN CRUD.
	pr.With(az.RequirePermission("network.device.read", nil)).
		Get("/network/devices/{id}/vlans", s.ListDeviceVLANs)
	pr.With(az.AuditWrap("network.vlan.create"), az.RequireAAL, az.RequirePermission("network.vlan.write", nil)).
		Post("/network/devices/{id}/vlans", s.CreateDeviceVLAN)
	pr.With(az.AuditWrap("network.vlan.delete"), az.RequireAAL, az.RequirePermission("network.vlan.write", nil)).
		Delete("/network/devices/{id}/vlans/{vlanId}", s.DeleteDeviceVLAN)

	// Centralized transactional VLAN provisioning (fleet-wide).
	pr.With(az.AuditWrap("network.vlan.provision"), az.RequireAAL, az.RequirePermission("network.vlan.write", nil)).
		Post("/network/vlan/provision", s.ProvisionVLAN)

	// Load-balancer (HAProxy) control surface.
	pr.With(az.RequirePermission("network.device.read", nil)).
		Get("/network/devices/{id}/backends", s.ListDeviceBackends)
	pr.With(az.RequirePermission("network.device.read", nil)).
		Get("/network/devices/{id}/servers/{backend}", s.ListDeviceServers)
	pr.With(az.AuditWrap("network.lb.addserver"), az.RequireAAL, az.RequirePermission("network.lb.write", nil)).
		Post("/network/devices/{id}/servers/{backend}", s.AddDeviceServer)
	pr.With(az.AuditWrap("network.lb.removeserver"), az.RequireAAL, az.RequirePermission("network.lb.write", nil)).
		Delete("/network/devices/{id}/servers/{backend}/{server}", s.RemoveDeviceServer)

	// Aggregated physical topology (LLDP/CDP of all connected switches).
	pr.With(az.RequirePermission("network.device.read", nil)).
		Get("/network/topology", s.GetNetworkTopology)
}
