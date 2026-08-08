package agentgateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// maxEnrollBody caps the enrollment HTTP request body. Enrollment carries a
// one-time token plus a PEM CSR — a few kilobytes — so 1 MiB is already generous.
// It is deliberately NOT the WebSocket frame budget below: an unauthenticated POST
// must not be allowed to allocate what an authenticated agent session may.
const maxEnrollBody = 1 << 20

// maxAgentFrame caps ONE WebSocket message read from an agent session.
//
// It used to be 1 MiB, which the inventory policy below silently contradicted: the
// frame carrying the 10 000 VMs this gateway accepts is several megabytes, and a
// message over the read limit does not surface as an error on either side — the read
// fails, handleConnect returns, and the SESSION IS DROPPED. A large host therefore
// reconnected, pushed, and was dropped again, forever, with nothing in the log naming
// the size as the cause. The console.frame response, which inlines a base64 PNG, had
// the same latent ceiling.
//
// 8 MiB covers the 10 000-VM policy ceiling for the shapes this gateway receives
// (roughly 600 bytes of JSON for a VM with one disk and one NIC). It is NOT a promise
// that every conceivable inventory fits: an agent that cannot fit its snapshot in the
// budget now sends an "inventory_error" frame instead of an oversized one, and a frame
// that still exceeds the count policy is reported rather than silently disconnected.
// The agent keeps its own copy of this budget (maxInventoryFrameBytes in
// server/cmd/hyperv-agent/main_windows.go); the two MUST be changed together.
const maxAgentFrame = 8 << 20

// Inventory frame policy. An agent may describe at most this many hosts and VMs in
// one frame; exceeding it no longer closes the session (see handleConnect).
const (
	maxInventoryHosts = 64
	maxInventoryVMs   = 10000
)

// ErrAgentDisconnected is returned by Call when no live mTLS WebSocket session
// owns the target agent id, i.e. the request was NOT attempted. It is a sentinel
// rather than a formatted string so the API layer can answer 503 with a truthful
// "the Hyper-V agent is disconnected" instead of a generic 500: nothing is broken
// inside Castor, and retrying once the agent reconnects is the correct advice.
var ErrAgentDisconnected = errors.New("the Hyper-V agent is not connected")

type agentHello struct {
	Type         string   `json:"type"`
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
}

type agentFrame struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Error string `json:"error,omitempty"`
	// Code is the MACHINE-READABLE classification of Error, sent by agents that
	// know about it (see agentErrorSentinel for the accepted values). Agents
	// built before this field existed leave it empty and are classified from
	// their message text instead — a documented, deliberately conservative
	// fallback, not a guess dressed up as a fact.
	Code     string                  `json:"code,omitempty"`
	Result   json.RawMessage         `json:"result,omitempty"`
	Hosts    []vprovider.Host        `json:"hosts,omitempty"`
	VMs      []vprovider.VM          `json:"vms,omitempty"`
	Storage  []vprovider.StoragePool `json:"storage,omitempty"`
	Networks []vprovider.Network     `json:"networks,omitempty"`
}

// RPCError is a failure REPORTED BY THE AGENT over its mTLS session (an "error"
// response frame), as opposed to a transport failure of the session itself.
//
// It exists because the previous fmt.Errorf("Hyper-V agent: %s") shape destroyed
// every bit of structure in transit: api.vmProviderError only matches errors.Is
// sentinels, so an untyped string fell through to the default branch and
// authz.WriteError turned it into HTTP 500 "An internal error occurred." — the
// customer host reported "VM not found" and "VM is running; enable force removal"
// as identical, unactionable 500s.
//
// RPCError keeps three things: the agent's own message verbatim (for the
// operator), the RPC method + agent id (for correlation in the server log), and a
// vprovider sentinel in Unwrap() so the API maps the failure to the right status.
type RPCError struct {
	AgentID string
	Method  string
	// Code is the agent-supplied machine-readable code, or "" when the agent did
	// not send one (the message is then classified by text instead).
	Code string
	// Message is the agent's human-readable text, exactly as it sent it.
	Message string
}

// Error keeps the historical "Hyper-V agent: <message>" prefix so existing logs
// and operator muscle memory still match.
func (e *RPCError) Error() string { return "Hyper-V agent: " + e.Message }

// Unwrap resolves the vprovider sentinel this failure maps onto and exposes it to
// errors.Is in the API error mapper. It is derived from Code/Message rather than
// stored, so an RPCError stays a plain value with nothing hidden in unexported
// state. nil (unclassified) is a legitimate answer: an agent failure we do not
// model becomes a logged 500 rather than a confidently wrong 404/409.
func (e *RPCError) Unwrap() error { return agentErrorSentinel(e.Code, e.Message) }

// Classified reports whether this error maps to a specific HTTP status. False
// means "the agent said something this build does not model".
func (e *RPCError) Classified() bool { return e.Unwrap() != nil }

// newRPCError builds the typed error for one agent "error" response frame.
func newRPCError(agentID, method, code, message string) *RPCError {
	message = strings.TrimSpace(message)
	if message == "" {
		// An error frame with no text at all: say so instead of returning an
		// error whose message is the empty string.
		message = "the agent reported a failure without a message"
	}
	return &RPCError{AgentID: agentID, Method: method, Code: strings.TrimSpace(code), Message: message}
}

// agentErrorSentinel maps one agent failure onto the vprovider sentinel that
// api.vmProviderError understands (ErrNotFound -> 404, ErrConflict -> 409,
// ErrInvalidSpec -> 422, ErrUnsupported -> 405).
//
// PREFERRED PATH: the "code" field of the response frame. It is machine-readable
// and unambiguous, so an agent that sends it gets an exact mapping. An UNKNOWN
// code returns nil rather than falling back to text matching — a code we do not
// model is a protocol mismatch, and inventing a status for it would be a guess.
//
// FALLBACK PATH (code empty): agents built before the code field send only human
// text. classifyAgentMessage matches a small, explicit list of phrases those
// agents actually produce (server/cmd/hyperv-agent/main_windows.go). Anything
// outside that list stays unclassified on purpose.
func agentErrorSentinel(code, message string) error {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "":
		// No code: fall through to the message-text fallback below.
	case "not_found":
		return vprovider.ErrNotFound
	case "conflict":
		return vprovider.ErrConflict
	case "invalid_spec", "invalid_params":
		return vprovider.ErrInvalidSpec
	case "unsupported":
		return vprovider.ErrUnsupported
	case "unavailable":
		return ErrAgentDisconnected
	default:
		return nil
	}
	return classifyAgentMessage(message)
}

// agentMessagePhrases is the ordered fallback table for agents that do not send a
// machine-readable code. First match wins, so the more specific phrases come
// first. Every entry is justified by a literal string produced by the Windows
// agent or by the PowerShell it runs on the host:
//
//	"VM not found"                                            -> 404
//	"VM '<id>' was not found"                                  -> 404
//	"VM is running; enable force removal to power it off first" -> 409
//	"Source VHDX not found: <path>" / "Virtual switch not found: <id>"
//	                                                           -> 422 (the SPEC
//	  references a host object that does not exist; it is not the VM that is
//	  missing, so 404 would point the UI at the wrong resource)
//	"invalid vm.power parameters", "disk provisioning must be thin or thick",
//	"at least one VHDX disk is required"                        -> 422
//	"... are not supported by this Hyper-V agent version"        -> 405
var agentMessagePhrases = []struct {
	phrase   string
	sentinel error
}{
	{"vm not found", vprovider.ErrNotFound},
	{"was not found", vprovider.ErrNotFound},
	{"does not exist", vprovider.ErrNotFound},
	{"enable force removal", vprovider.ErrConflict},
	{"already exists", vprovider.ErrConflict},
	{"not supported", vprovider.ErrUnsupported},
	{"unsupported ", vprovider.ErrUnsupported},
	{"not found:", vprovider.ErrInvalidSpec},
	{"does not match this agent", vprovider.ErrInvalidSpec},
	{"invalid ", vprovider.ErrInvalidSpec},
	{"is required", vprovider.ErrInvalidSpec},
	{"must be ", vprovider.ErrInvalidSpec},
	{"verification failed", vprovider.ErrInvalidSpec},
}

// classifyAgentMessage returns the sentinel for a known agent phrase, or nil.
// Returning nil is the honest answer for an unrecognised message: the API then
// logs the text against the request id and answers 500 instead of pretending to
// know that the VM was missing or that the caller sent a bad spec.
func classifyAgentMessage(message string) error {
	lower := strings.ToLower(message)
	for _, entry := range agentMessagePhrases {
		if strings.Contains(lower, entry.phrase) {
			return entry.sentinel
		}
	}
	return nil
}

type Inventory struct {
	Hosts     []vprovider.Host        `json:"hosts"`
	VMs       []vprovider.VM          `json:"vms"`
	Storage   []vprovider.StoragePool `json:"storage"`
	Networks  []vprovider.Network     `json:"networks"`
	UpdatedAt time.Time               `json:"updatedAt"`
}

type agentSession struct {
	conn         *websocket.Conn
	cancel       context.CancelFunc
	writeMu      sync.Mutex
	pending      map[string]chan agentFrame
	capabilities map[string]bool
}

type Gateway struct {
	manager   *Manager
	server    *http.Server
	mu        sync.Mutex
	sessions  map[string]*agentSession
	inventory map[string]Inventory
	// inventoryErrors records, per agent, why the LAST inventory push did not
	// produce a usable snapshot (frame policy exceeded, or the agent said it could
	// not build one). It is cleared by the next accepted inventory frame and when
	// the session ends. It exists so an unusable inventory is a reportable fact
	// rather than a dropped socket — see handleConnect and InventoryError.
	inventoryErrors map[string]string
	onConnect       func(string)
	onDisconnect    func(string)
	openISO         func(context.Context, string) (*store.ISOArtifact, io.ReadCloser, error)
}

func (g *Gateway) SetOnConnect(fn func(agentID string)) { g.onConnect = fn }

// SetOnDisconnect registers the callback fired when an agent's mTLS session ends
// AND no newer session has taken its place. It is the mirror of SetOnConnect and
// exists so the caller can deregister the hypervisor provider it registered on
// connect: without it a dropped agent stays listed in the provider registry as a
// ghost that answers every read with an error and silently loses its console
// capability bits (see server/cmd/castor/main.go).
func (g *Gateway) SetOnDisconnect(fn func(agentID string)) { g.onDisconnect = fn }
func (g *Gateway) SetISOOpener(fn func(context.Context, string) (*store.ISOArtifact, io.ReadCloser, error)) {
	g.openISO = fn
}

func (m *Manager) NewGateway() (*Gateway, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(m.pki.caPEM) {
		return nil, fmt.Errorf("agent gateway: load client CA")
	}
	g := &Gateway{manager: m, sessions: make(map[string]*agentSession), inventory: make(map[string]Inventory), inventoryErrors: make(map[string]string)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/agent/enroll", g.handleEnroll)
	mux.HandleFunc("GET /agent/connect", g.handleConnect)
	mux.HandleFunc("GET /agent/isos/{id}", g.handleISO)
	g.server = &http.Server{
		Addr: m.cfg.AgentGatewayAddr, Handler: mux,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, ClientAuth: tls.VerifyClientCertIfGiven,
			ClientCAs: pool,
		},
	}
	return g, nil
}

func (g *Gateway) authenticatedAgent(r *http.Request) (string, bool) {
	cert := peerLeaf(r)
	agentID := agentIDFromCertificate(cert)
	if cert == nil || agentID == "" {
		return "", false
	}
	a, err := g.manager.store.GetHyperVAgent(r.Context(), agentID)
	return agentID, err == nil && a.RevokedAt == 0 && a.CertFingerprint == certificateFingerprint(cert) && a.CertExpiresAt > time.Now().Unix()
}

func (g *Gateway) handleISO(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.authenticatedAgent(r); !ok || g.openISO == nil {
		http.Error(w, "valid agent certificate required", http.StatusUnauthorized)
		return
	}
	a, reader, err := g.openISO(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, "ISO artifact unavailable", http.StatusNotFound)
		return
	}
	defer reader.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprint(a.SizeBytes))
	w.Header().Set("ETag", `"sha256:`+a.SHA256+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", a.Name))
	_, _ = io.Copy(w, reader)
}

func (g *Gateway) ListenAndServe() error {
	log.Printf("castor: Hyper-V agent gateway listening with mTLS on %s", g.server.Addr)
	return g.server.ListenAndServeTLS(g.manager.pki.serverCert, g.manager.pki.serverKey)
}

// Shutdown closes every agent session and stops the listener. It does NOT fire
// onDisconnect: the process is exiting, so deregistering providers one by one
// would only race the shutdown of the API server that reads them.
func (g *Gateway) Shutdown(ctx context.Context) error {
	g.mu.Lock()
	for _, s := range g.sessions {
		s.cancel()
		_ = s.conn.Close(websocket.StatusGoingAway, "gateway shutdown")
	}
	g.sessions = make(map[string]*agentSession)
	g.inventory = make(map[string]Inventory)
	g.inventoryErrors = make(map[string]string)
	g.mu.Unlock()
	return g.server.Shutdown(ctx)
}

func (g *Gateway) handleEnroll(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxEnrollBody)
	var in struct {
		Token string `json:"token"`
		CSR   string `json:"csr"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || strings.TrimSpace(in.Token) == "" || strings.TrimSpace(in.CSR) == "" {
		http.Error(w, "invalid enrollment request", http.StatusBadRequest)
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "invalid enrollment request", http.StatusBadRequest)
		return
	}
	out, err := g.manager.Enroll(r.Context(), in.Token, in.CSR)
	if err != nil {
		// Deliberately do not reveal whether the token or CSR failed.
		http.Error(w, "enrollment denied", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(out)
}

func (g *Gateway) handleConnect(w http.ResponseWriter, r *http.Request) {
	agentID, authenticated := g.authenticatedAgent(r)
	if !authenticated {
		http.Error(w, "valid agent certificate required", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxAgentFrame)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var hello agentHello
	helloCtx, helloCancel := context.WithTimeout(ctx, 15*time.Second)
	err = wsjson.Read(helloCtx, conn, &hello)
	helloCancel()
	if err != nil || hello.Type != "hello" || strings.TrimSpace(hello.Version) == "" {
		_ = conn.Close(websocket.StatusPolicyViolation, "hello required")
		return
	}
	capJSON, _ := json.Marshal(hello.Capabilities)
	if err := g.manager.store.TouchHyperVAgent(ctx, agentID, hello.Version, string(capJSON)); err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "agent unavailable")
		return
	}
	g.replaceSession(agentID, conn, cancel, hello.Capabilities)
	if g.onConnect != nil {
		g.onConnect(agentID)
	}
	defer func() {
		// onDisconnect fires ONLY when this connection still owned the session.
		// A reconnect calls replaceSession first, so the superseded goroutine
		// gets false here and must not deregister the provider that the NEW
		// session just registered.
		owned := g.removeSession(agentID, conn)
		_ = g.manager.store.SetHyperVAgentDisconnected(context.Background(), agentID, "connection closed")
		_ = conn.CloseNow()
		if owned && g.onDisconnect != nil {
			g.onDisconnect(agentID)
		}
	}()

	for {
		var frame agentFrame
		readCtx, readCancel := context.WithTimeout(ctx, 75*time.Second)
		err := wsjson.Read(readCtx, conn, &frame)
		readCancel()
		if err != nil {
			return
		}
		switch frame.Type {
		case "heartbeat":
		case "inventory":
			if len(frame.Hosts) > maxInventoryHosts || len(frame.VMs) > maxInventoryVMs {
				// Do NOT close the session. Closing here is exactly what turned an
				// oversized inventory into an endless connect/push/drop loop with no
				// diagnostic: the agent is healthy and its RPCs (power, console,
				// metrics, snapshots) still work — only this snapshot is unusable.
				// Record the reason so it can be reported, log it, and keep serving.
				reason := fmt.Sprintf("the agent reported %d host(s) and %d VM(s); this gateway accepts at most %d host(s) and %d VM(s) per inventory frame",
					len(frame.Hosts), len(frame.VMs), maxInventoryHosts, maxInventoryVMs)
				g.setInventoryError(agentID, reason)
				log.Printf("castor: agent %s inventory refused: %s", agentID, reason)
				break
			}
			g.mu.Lock()
			g.inventory[agentID] = Inventory{Hosts: frame.Hosts, VMs: frame.VMs, Storage: frame.Storage, Networks: frame.Networks, UpdatedAt: time.Now().UTC()}
			delete(g.inventoryErrors, agentID)
			g.mu.Unlock()
		case "inventory_error":
			// The agent explicitly reported that it could NOT publish an inventory
			// (its frame would have exceeded the budget both sides agree on, or the
			// local hypervisor read failed). Sending this instead of an oversized or
			// truncated frame is the point: a truncated inventory would have been
			// served as if it were the whole host. Any previously cached snapshot is
			// left in place — it is what the session last published — but it is now
			// known-stale, which is what InventoryError reports.
			reason := strings.TrimSpace(frame.Error)
			if reason == "" {
				reason = "the agent reported an inventory failure without a message"
			}
			g.setInventoryError(agentID, reason)
			log.Printf("castor: agent %s cannot publish its inventory: %s", agentID, reason)
		case "response":
			g.mu.Lock()
			session := g.sessions[agentID]
			var response chan agentFrame
			if session != nil {
				response = session.pending[frame.ID]
			}
			g.mu.Unlock()
			if response != nil {
				select {
				case response <- frame:
				default:
				}
			}
		default:
			_ = conn.Close(websocket.StatusPolicyViolation, "unsupported frame")
			return
		}
		if err := g.manager.store.TouchHyperVAgent(ctx, agentID, hello.Version, string(capJSON)); err != nil {
			return
		}
	}
}

// Inventory returns the latest authoritative inventory reported by the agent's
// CURRENT session. The boolean is false until a real inventory frame has been
// received, and false again once that session ends: a snapshot belonging to a
// session that no longer exists is not authoritative and is never served.
func (g *Gateway) Inventory(agentID string) (Inventory, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	inv, ok := g.inventory[agentID]
	return inv, ok
}

// setInventoryError records why the agent's last inventory push produced no usable
// snapshot. The map is lazily created so a Gateway built by a test literal (which
// only fills sessions/inventory) cannot panic on a nil map.
func (g *Gateway) setInventoryError(agentID, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inventoryErrors == nil {
		g.inventoryErrors = make(map[string]string)
	}
	g.inventoryErrors[agentID] = reason
}

// InventoryError returns the reason the agent's last inventory push was unusable,
// and false when the last push was accepted (or none has happened yet). It is the
// difference between "this agent published nothing yet" and "this agent has more
// VMs than one frame can carry" — two situations that used to be indistinguishable
// because the second one simply dropped the socket.
//
// Inventory() is deliberately left untouched: a caller that only wants the snapshot
// keeps the same signature, and a caller that wants to explain an empty or stale one
// asks here.
func (g *Gateway) InventoryError(agentID string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	reason, ok := g.inventoryErrors[agentID]
	return reason, ok
}

// Connected reports whether the authenticated agent currently owns a live mTLS
// WebSocket session.
func (g *Gateway) Connected(agentID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessions[agentID] != nil
}

// HasCapability reports a capability declared by the currently authenticated
// live session. Stale database metadata can never enable a provider feature.
func (g *Gateway) HasCapability(agentID, capability string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[agentID]
	return s != nil && s.capabilities[capability]
}

// Call sends one allowlisted command and waits for its correlated response. No
// generic shell or PowerShell operation can be represented by this API.
//
// Every failure it returns is typed or attributed: ErrAgentDisconnected (wrapped)
// when there is no live session, *RPCError when the agent itself refused, and a
// method/agent-qualified wrap for transport, timeout and decode failures.
func (g *Gateway) Call(ctx context.Context, agentID, method string, params any, result any) error {
	// ALLOWLIST. Every method the agent implements must appear here or the call is
	// refused before it leaves the server — a method missing from this list fails as
	// "not allowed" no matter how complete the agent-side handler is. The comments
	// name the hello capability token that gates each family in
	// server/internal/vprovider/hypervagent/provider.go, so the three layers can be
	// checked against each other by reading one place.
	switch method {
	// inventory + VM lifecycle — tokens inventory.read (vm.get), vm.power,
	// vm.create, vm.delete, iso.cache.
	case "vm.power", "vm.create", "vm.delete", "vm.get", "iso.cache":
	// native VMConnect console — token console.native.
	case "console.frame", "console.key", "console.mouse", "console.ctrl_alt_del":
	// real Hyper-V perf counters (Win32_PerfFormattedData_HyperV_*) — token metrics.
	case "metrics.get":
	// checkpoints — token vm.snapshot.
	case "snapshot.list", "snapshot.create", "snapshot.revert", "snapshot.delete":
	// virtual switches (Msvm_VirtualEthernetSwitchManagementService) — token network.write.
	case "net.create", "net.delete":
	// Failover Clustering reads (MSCluster_Cluster / MSCluster_Node) — token cluster.read.
	case "cluster.list", "node.state":
	default:
		return fmt.Errorf("agent gateway: RPC method %q is not allowed", method)
	}
	g.mu.Lock()
	session := g.sessions[agentID]
	if session == nil {
		g.mu.Unlock()
		// Nothing was sent to any host: wrap the sentinel so the API answers 503
		// ("the agent is disconnected, the request was not attempted") instead of
		// a 500 that would imply Castor itself failed.
		return fmt.Errorf("agent gateway: %s rpc %q: %w", agentID, method, ErrAgentDisconnected)
	}
	id := store.NewUUID()
	response := make(chan agentFrame, 1)
	session.pending[id] = response
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(session.pending, id)
		g.mu.Unlock()
	}()

	session.writeMu.Lock()
	err := wsjson.Write(ctx, session.conn, map[string]any{"type": "request", "id": id, "method": method, "params": params})
	session.writeMu.Unlock()
	if err != nil {
		// The socket broke while sending. Name the method and the agent so the
		// server log says which call died; %w keeps errors.Is(ctx.Err()) working
		// for a caller-cancelled request.
		return fmt.Errorf("agent gateway: send %q to agent %s: %w", method, agentID, err)
	}
	select {
	case <-ctx.Done():
		// Distinguish "the agent never answered" from "our caller went away":
		// both used to surface as a bare context error with no attribution.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("agent gateway: agent %s did not answer %q before the deadline: %w", agentID, method, ctx.Err())
		}
		return fmt.Errorf("agent gateway: %q to agent %s was cancelled: %w", method, agentID, ctx.Err())
	case frame := <-response:
		if frame.Error != "" || frame.Code != "" {
			// Typed: carries the agent's text AND a vprovider sentinel, so the
			// API can answer 404/409/422/405 with the agent's own explanation.
			return newRPCError(agentID, method, frame.Code, frame.Error)
		}
		if result != nil && len(frame.Result) > 0 {
			if err := json.Unmarshal(frame.Result, result); err != nil {
				return fmt.Errorf("agent gateway: decode %q result from agent %s: %w", method, agentID, err)
			}
			return nil
		}
		return nil
	}
}

func (g *Gateway) replaceSession(agentID string, conn *websocket.Conn, cancel context.CancelFunc, declared []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if old := g.sessions[agentID]; old != nil {
		old.cancel()
		_ = old.conn.Close(websocket.StatusPolicyViolation, "superseded")
	}
	capabilities := make(map[string]bool, len(declared))
	for _, capability := range declared {
		capabilities[strings.TrimSpace(capability)] = true
	}
	g.sessions[agentID] = &agentSession{conn: conn, cancel: cancel, pending: make(map[string]chan agentFrame), capabilities: capabilities}
}

// removeSession drops the session owned by conn and reports whether it actually
// owned it (false when a newer session has already superseded this one). The
// cached inventory is dropped with it: once the session is gone that snapshot is
// no longer authoritative, and keeping it would let a freshly reconnected agent
// serve the PREVIOUS connection's VM list as if it were current. The recorded
// inventory error goes the same way — it described that session's last push.
func (g *Gateway) removeSession(agentID string, conn *websocket.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if current := g.sessions[agentID]; current != nil && current.conn == conn {
		delete(g.sessions, agentID)
		delete(g.inventory, agentID)
		delete(g.inventoryErrors, agentID)
		return true
	}
	return false
}

func peerLeaf(r *http.Request) *x509.Certificate {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || len(r.TLS.VerifiedChains) == 0 {
		return nil
	}
	return r.TLS.PeerCertificates[0]
}

func agentIDFromCertificate(cert *x509.Certificate) string {
	if cert == nil || len(cert.URIs) != 1 {
		return ""
	}
	const prefix = "urn:unihv:agent:"
	raw := cert.URIs[0].String()
	if !strings.HasPrefix(raw, prefix) {
		return ""
	}
	return strings.TrimPrefix(raw, prefix)
}

func isServerClosed(err error) bool {
	return errors.Is(err, http.ErrServerClosed)
}
