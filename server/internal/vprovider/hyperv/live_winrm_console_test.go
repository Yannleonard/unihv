//go:build !windows

package hyperv

import (
	"strings"
	"testing"
)

// TestPSConsolePreambleNeutralizesQuoteInjection covers the two NESTED literals the VM
// id crosses on the WinRM console path: a PowerShell single-quoted string that carries
// a WQL/CIM filter. Escaping only the PowerShell layer (an earlier revision) still let
// a quote terminate the WQL literal, so an operator-chosen VM NAME — getVM resolves a
// VM by name too — could broaden the filter and reach ANOTHER VM's framebuffer and
// keyboard.
func TestPSConsolePreambleNeutralizesQuoteInjection(t *testing.T) {
	const hostile = `a' OR Name LIKE '%`
	script := psConsolePreamble(hostile)

	line := ""
	for _, l := range strings.Split(script, "\n") {
		if strings.HasPrefix(l, "$vmFilter=") {
			line = strings.TrimPrefix(l, "$vmFilter=")
		}
	}
	if line == "" {
		t.Fatalf("no $vmFilter assignment in preamble:\n%s", script)
	}
	if !strings.HasPrefix(line, "'") || !strings.HasSuffix(line, "'") {
		t.Fatalf("$vmFilter is not a PowerShell single-quoted literal: %s", line)
	}
	// Evaluate the PowerShell literal the way PowerShell does: strip the delimiters and
	// collapse each doubled quote back to one. What remains is the WQL filter.
	wql := strings.ReplaceAll(line[1:len(line)-1], "''", "'")
	if !strings.HasPrefix(wql, "Name='") || !strings.HasSuffix(wql, "'") {
		t.Fatalf("WQL filter is malformed: %s", wql)
	}
	// Inside the WQL string literal every quote must be backslash-escaped, otherwise it
	// closes the literal early and the rest becomes filter syntax.
	inner := wql[len("Name='") : len(wql)-1]
	for i, r := range inner {
		if r != '\'' {
			continue
		}
		if i == 0 || inner[i-1] != '\\' {
			t.Fatalf("unescaped quote at %d closes the WQL literal early: %s", i, wql)
		}
	}
}

// TestSafeVMIDGuardsTheConsolePath documents the defense in depth in front of the
// escaping: only a real Hyper-V GUID may reach a remote script.
func TestSafeVMIDGuardsTheConsolePath(t *testing.T) {
	if !safeVMID.MatchString("5B3D0B2E-4F1A-4C0E-9A11-7C2F6D8E1A23") {
		t.Fatal("safeVMID rejected a valid Hyper-V VM GUID")
	}
	for _, bad := range []string{"", "my-vm", `a' OR Name LIKE '%`, "5B3D0B2E-4F1A-4C0E-9A11"} {
		if safeVMID.MatchString(bad) {
			t.Fatalf("safeVMID accepted %q", bad)
		}
	}
}
