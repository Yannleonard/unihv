package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

func TestSanitizeHVMessage(t *testing.T) {
	long := strings.Repeat("x", 2*maxHVMessageLen)
	cases := []struct {
		name    string
		in      string
		secrets []string
		want    string   // exact, when non-empty
		absent  []string // must not appear
		present []string // must appear
	}{
		{name: "url userinfo with password", in: `Post "https://root:S3cr3t!@xcp1.lab:443/": dial tcp: i/o timeout`,
			absent: []string{"S3cr3t!", "root:", "@xcp1"}, present: []string{"https://xcp1.lab:443/", "i/o timeout"}},
		{name: "url userinfo user only", in: "cannot open qemu+ssh://admin@kvm1/system",
			want: "cannot open qemu+ssh://kvm1/system"},
		{name: "key=value", in: "login failed for user=bob password=hunter2 host=h1",
			want: "login failed for user=bob password=[redacted] host=h1"},
		{name: "json-ish secret", in: `{"username":"u","password":"p@ss w0rd","x":1}`,
			absent: []string{"p@ss w0rd"}, present: []string{`"username":"u"`, "[redacted]"}},
		{name: "token colon", in: "session rejected: token: abcDEF123",
			absent: []string{"abcDEF123"}},
		{name: "known secret literal", in: "XAPI SESSION_AUTHENTICATION_FAILED [root, Tr0ub4dor&3]", secrets: []string{"Tr0ub4dor&3"},
			absent: []string{"Tr0ub4dor&3"}, present: []string{"SESSION_AUTHENTICATION_FAILED", "[redacted]"}},
		{name: "short secret is not substring-replaced", in: "domain is running", secrets: []string{"is"},
			want: "domain is running"},
		{name: "whitespace collapsed", in: "libvirt:\n  operation failed:\tdomain 'vm1'   is not running",
			want: "libvirt: operation failed: domain 'vm1' is not running"},
		{name: "plain operational text untouched", in: "Requested operation is not valid: domain is already running",
			want: "Requested operation is not valid: domain is already running"},
		{name: "capped", in: long, present: []string{"..."}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeHVMessage(tc.in, tc.secrets...)
			if tc.want != "" && got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			for _, a := range tc.absent {
				if strings.Contains(got, a) {
					t.Errorf("%q leaked in %q", a, got)
				}
			}
			for _, p := range tc.present {
				if !strings.Contains(got, p) {
					t.Errorf("%q missing from %q", p, got)
				}
			}
			if len(got) > maxHVMessageLen+3 {
				t.Errorf("not capped: %d chars", len(got))
			}
		})
	}
}

func TestVMProviderErrorMapping(t *testing.T) {
	dnsErr := &net.DNSError{Err: "no such host", Name: "xcp1.lab", IsNotFound: true}
	opErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	cases := []struct {
		name      string
		err       error
		status    int
		code      string
		msgHas    []string
		msgExact  string
		msgHasNot []string
	}{
		{name: "unsupported bare", err: vprovider.ErrUnsupported, status: 405, code: "method_not_allowed",
			msgExact: authz.ErrMethodNotAllowed.Message},
		{name: "unsupported with reason", err: fmt.Errorf("%w: performance metrics are not available on this Hyper-V connection", vprovider.ErrUnsupported),
			status: 405, code: "method_not_allowed", msgHas: []string{"performance metrics are not available"}, msgHasNot: []string{"vprovider:"}},
		{name: "not found", err: fmt.Errorf("vm x: %w", vprovider.ErrNotFound), status: 404, code: "not_found"},
		{name: "conflict bare", err: vprovider.ErrConflict, status: 409, code: "conflict", msgExact: authz.ErrConflict.Message},
		{name: "conflict with reason", err: fmt.Errorf("%w: the VM is running", vprovider.ErrConflict), status: 409, code: "conflict",
			msgHas: []string{"the VM is running"}},
		{name: "invalid spec bare", err: vprovider.ErrInvalidSpec, status: 422, code: "validation_failed",
			msgExact: "Invalid specification for this hypervisor."},
		{name: "invalid spec carries the provider reason (suffix)", err: fmt.Errorf("%w: unknown network type \"vxlan\" for Hyper-V (private, internal)", vprovider.ErrInvalidSpec),
			status: 422, code: "validation_failed", msgExact: `Invalid specification for this hypervisor: unknown network type "vxlan" for Hyper-V (private, internal)`},
		{name: "invalid spec carries the provider reason (prefix)", err: fmt.Errorf("kvm: disk 0 has no capacity: %w", vprovider.ErrInvalidSpec),
			status: 422, code: "validation_failed", msgExact: "Invalid specification for this hypervisor: kvm: disk 0 has no capacity"},
		{name: "deadline", err: fmt.Errorf("list vms: %w", context.DeadlineExceeded), status: 503, code: codeHypervisorUnreachable,
			msgHas: []string{"Hypervisor unreachable: ", "deadline exceeded"}},
		{name: "dns", err: fmt.Errorf("xapi login: %w", dnsErr), status: 503, code: codeHypervisorUnreachable, msgHas: []string{"no such host"}},
		{name: "refused", err: fmt.Errorf("libvirt: %w", opErr), status: 503, code: codeHypervisorUnreachable, msgHas: []string{"Hypervisor unreachable: "}},
		{name: "eof", err: io.ErrUnexpectedEOF, status: 503, code: codeHypervisorUnreachable},
		{name: "wmi rpc text", err: errors.New("wmi: ConnectServer: The RPC server is unavailable. (0x800706BA)"), status: 503, code: codeHypervisorUnreachable,
			msgHas: []string{"RPC server is unavailable"}},
		{name: "generic hypervisor failure", err: errors.New("libvirt: Requested operation is not valid: domain is already running"),
			status: 502, code: codeHypervisorError, msgExact: "Hypervisor error: libvirt: Requested operation is not valid: domain is already running"},
		{name: "credentials never leak (502)", err: errors.New(`xapi: call to https://root:hunter2@10.0.0.5/ failed: HOST_IS_SLAVE password=hunter2`),
			status: 502, code: codeHypervisorError, msgHas: []string{"HOST_IS_SLAVE", "https://10.0.0.5/"}, msgHasNot: []string{"hunter2", "root:"}},
		{name: "credentials never leak (503)", err: fmt.Errorf(`Post "https://admin:pw12345@esx/sdk": %w`, opErr),
			status: 503, code: codeHypervisorUnreachable, msgHasNot: []string{"pw12345", "admin:"}},
		{name: "api error passes through", err: authz.Errorf(authz.ErrForbidden, "nope"), status: 403, code: "forbidden", msgExact: "nope"},
	}
	if got := vmProviderError(nil); got != nil {
		t.Fatalf("nil error must map to nil, got %v", got)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := vmProviderError(tc.err)
			var ae *authz.APIError
			if !errors.As(got, &ae) {
				t.Fatalf("not an *authz.APIError: %T %v (every provider error must map to an explicit API error)", got, got)
			}
			if ae.Status != tc.status || ae.Code != tc.code {
				t.Errorf("got %d %s, want %d %s (message %q)", ae.Status, ae.Code, tc.status, tc.code, ae.Message)
			}
			if tc.msgExact != "" && ae.Message != tc.msgExact {
				t.Errorf("message = %q, want %q", ae.Message, tc.msgExact)
			}
			for _, s := range tc.msgHas {
				if !strings.Contains(ae.Message, s) {
					t.Errorf("message %q lacks %q", ae.Message, s)
				}
			}
			for _, s := range tc.msgHasNot {
				if strings.Contains(ae.Message, s) {
					t.Errorf("message %q must not contain %q", ae.Message, s)
				}
			}
		})
	}
}

// TestVMErrorsThroughRouter checks the mapping end to end on real routes: a
// mutation that fails on the hypervisor is a 502/503/422 with the reason, never
// an opaque 500.
func TestVMErrorsThroughRouter(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	f := &fakeHV{id: "hv-err"}
	e.srv.vreg.Register(f)
	spec := map[string]any{"name": "vm1"}

	cases := []struct {
		name   string
		err    error
		status int
		code   string
		msg    string
	}{
		{"invalid spec reason reaches the client", fmt.Errorf("%w: generation 3 is not a Hyper-V generation", vprovider.ErrInvalidSpec),
			http.StatusUnprocessableEntity, "validation_failed", "generation 3 is not a Hyper-V generation"},
		{"hypervisor failure is a 502 with its text", errors.New("wmi: DefineSystem failed: 32773 (invalid parameter)"),
			http.StatusBadGateway, codeHypervisorError, "DefineSystem failed: 32773"},
		{"unreachable is a 503", fmt.Errorf("dial: %w", syscall.ECONNREFUSED),
			http.StatusServiceUnavailable, codeHypervisorUnreachable, "Hypervisor unreachable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.createFn = func() (*vprovider.Task, error) { return nil, tc.err }
			rec := e.do(t, http.MethodPost, "/api/v1/vm/providers/hv-err/vms", spec, cookies, csrf)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.status, rec.Body.String())
			}
			code, msg := errBody(t, decodeBody(t, rec))
			if code != tc.code || !strings.Contains(msg, tc.msg) {
				t.Errorf("got %s %q, want %s containing %q", code, msg, tc.code, tc.msg)
			}
		})
	}

	// A list read against an unreachable hypervisor is a 503 too (not a 500).
	f.vmsErr = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ETIMEDOUT}
	rec := e.do(t, http.MethodGet, "/api/v1/vm/providers/hv-err/vms", nil, cookies, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("list vms on unreachable hypervisor = %d %s", rec.Code, rec.Body.String())
	}
}
