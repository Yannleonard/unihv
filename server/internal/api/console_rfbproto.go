package api

import (
	"crypto/des"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"strings"
)

// This file holds the two halves of the RFB (VNC, RFC 6143) opening handshake
// the native console bridge runs. The bridge terminates the handshake on both
// sides so that the VM display's credentials never reach the browser:
//
//	browser  <- "no authentication" handshake ->  UniHV  <- real handshake ->  VM display
//
// After both handshakes the two streams are at the same protocol point (the
// client is about to send ClientInit) and every later byte is relayed verbatim.

// RFB security types (RFC 6143 §7.1.2 and the IANA registry).
const (
	rfbSecInvalid = 0
	rfbSecNone    = 1
	rfbSecVNCAuth = 2
)

// rfbMaxReasonLen bounds a failure-reason string read from a server.
const rfbMaxReasonLen = 4096

// rfbProxyVersion is the protocol version the bridge announces to the browser.
const rfbProxyVersion = "RFB 003.008\n"

// errRFBRefused is returned by rfbServerHandshake after it told the client that
// the connection is refused (the caller passed a failure reason).
var errRFBRefused = errors.New("rfb: connection refused to the client")

// rfbParseVersion reads a 12-byte ProtocolVersion message ("RFB xxx.yyy\n") and
// returns the minor version to speak: 3 (3.3), 7 (3.7) or 8 (3.8 and anything
// newer, which the RFC says to treat as 3.8).
func rfbParseVersion(r io.Reader) (int, error) {
	var b [12]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, fmt.Errorf("rfb: read protocol version: %w", err)
	}
	var major, minor int
	if n, err := fmt.Sscanf(string(b[:]), "RFB %03d.%03d\n", &major, &minor); err != nil || n != 2 {
		return 0, fmt.Errorf("rfb: not an RFB endpoint (banner %q)", string(b[:]))
	}
	switch {
	case major < 3:
		return 0, fmt.Errorf("rfb: unsupported protocol version %d.%d", major, minor)
	case major == 3 && minor < 7:
		return 3, nil
	case major == 3 && minor == 7:
		return 7, nil
	default:
		return 8, nil
	}
}

// rfbReadReason reads a "reason-length, reason-string" pair.
func rfbReadReason(r io.Reader) string {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return ""
	}
	n := binary.BigEndian.Uint32(l[:])
	if n == 0 || n > rfbMaxReasonLen {
		return ""
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(buf), ""))
}

// rfbSecName names a security type for an error message.
func rfbSecName(t byte) string {
	switch t {
	case rfbSecNone:
		return "None"
	case rfbSecVNCAuth:
		return "VNC password"
	case 16:
		return "Tight"
	case 18:
		return "TLS"
	case 19:
		return "VeNCrypt"
	case 20:
		return "SASL"
	default:
		return fmt.Sprintf("type %d", t)
	}
}

// rfbClientHandshake runs the CLIENT side of the RFB version + security
// handshake on up (the VM display) and authenticates with password when the
// display asks for VNC authentication. On success the display is waiting for
// ClientInit. Nothing beyond the handshake is read from up.
//
// Supported security types: None and VNC authentication (what QEMU/libvirt and
// the XAPI console tunnel offer). A display that only offers TLS/VeNCrypt/SASL
// is refused with an error naming what it asked for.
func rfbClientHandshake(up io.ReadWriter, password string) error {
	ver, err := rfbParseVersion(up)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(up, fmt.Sprintf("RFB 003.%03d\n", ver)); err != nil {
		return fmt.Errorf("rfb: send protocol version: %w", err)
	}

	var sec byte
	if ver == 3 {
		// 3.3: the server decides and sends one 32-bit security type.
		var b [4]byte
		if _, err := io.ReadFull(up, b[:]); err != nil {
			return fmt.Errorf("rfb: read security type: %w", err)
		}
		t := binary.BigEndian.Uint32(b[:])
		if t == rfbSecInvalid {
			return fmt.Errorf("rfb: the display refused the connection: %s", rfbReadReason(up))
		}
		if t != rfbSecNone && t != rfbSecVNCAuth {
			return fmt.Errorf("rfb: the display requires an unsupported security type (%d)", t)
		}
		sec = byte(t)
	} else {
		var n [1]byte
		if _, err := io.ReadFull(up, n[:]); err != nil {
			return fmt.Errorf("rfb: read security types: %w", err)
		}
		if n[0] == 0 {
			return fmt.Errorf("rfb: the display refused the connection: %s", rfbReadReason(up))
		}
		types := make([]byte, n[0])
		if _, err := io.ReadFull(up, types); err != nil {
			return fmt.Errorf("rfb: read security types: %w", err)
		}
		hasNone, hasVNC := false, false
		names := make([]string, 0, len(types))
		for _, t := range types {
			names = append(names, rfbSecName(t))
			hasNone = hasNone || t == rfbSecNone
			hasVNC = hasVNC || t == rfbSecVNCAuth
		}
		switch {
		case hasNone:
			sec = rfbSecNone
		case hasVNC:
			sec = rfbSecVNCAuth
		default:
			return fmt.Errorf("rfb: the display only offers security types the built-in console does not support (%s)",
				strings.Join(names, ", "))
		}
		if _, err := up.Write([]byte{sec}); err != nil {
			return fmt.Errorf("rfb: select security type: %w", err)
		}
	}

	if sec == rfbSecVNCAuth {
		var challenge [16]byte
		if _, err := io.ReadFull(up, challenge[:]); err != nil {
			return fmt.Errorf("rfb: read authentication challenge: %w", err)
		}
		resp, err := rfbVNCAuthResponse(challenge, password)
		if err != nil {
			return err
		}
		if _, err := up.Write(resp[:]); err != nil {
			return fmt.Errorf("rfb: send authentication response: %w", err)
		}
	}

	// SecurityResult: always sent in 3.8; in 3.3/3.7 only after an authentication.
	if sec == rfbSecVNCAuth || ver == 8 {
		var res [4]byte
		if _, err := io.ReadFull(up, res[:]); err != nil {
			return fmt.Errorf("rfb: read security result: %w", err)
		}
		if code := binary.BigEndian.Uint32(res[:]); code != 0 {
			reason := ""
			if ver == 8 {
				reason = rfbReadReason(up)
			}
			if reason == "" {
				reason = "authentication failed"
				if code == 2 {
					reason = "too many authentication attempts"
				}
			}
			return fmt.Errorf("rfb: the display rejected the console credentials: %s", reason)
		}
	}
	return nil
}

// rfbVNCAuthResponse computes the VNC authentication response: the 16-byte
// challenge DES-encrypted (ECB, two blocks) with the password as the key. The
// key is the first 8 bytes of the password, zero padded, with the BIT ORDER OF
// EACH BYTE REVERSED (the historical quirk of the VNC DES key schedule).
func rfbVNCAuthResponse(challenge [16]byte, password string) ([16]byte, error) {
	var key [8]byte
	copy(key[:], password)
	for i := range key {
		key[i] = bits.Reverse8(key[i])
	}
	var out [16]byte
	block, err := des.NewCipher(key[:])
	if err != nil {
		return out, fmt.Errorf("rfb: authentication cipher: %w", err)
	}
	block.Encrypt(out[0:8], challenge[0:8])
	block.Encrypt(out[8:16], challenge[8:16])
	return out, nil
}

// rfbServerHandshake runs the SERVER side of the RFB version + security
// handshake on down (the browser), offering "no authentication": the user is
// already authenticated and authorized by the API, and the VM display's own
// credentials stay on the server.
//
// When failure is non-empty the client is instead told, in protocol, that the
// connection is refused and why (RFB reports a reason string where an HTTP
// status cannot be read by a browser once the WebSocket is open); the function
// then returns errRFBRefused.
func rfbServerHandshake(down io.ReadWriter, failure string) error {
	if _, err := io.WriteString(down, rfbProxyVersion); err != nil {
		return fmt.Errorf("rfb: send protocol version: %w", err)
	}
	ver, err := rfbParseVersion(down)
	if err != nil {
		return err
	}

	if failure != "" {
		reason := []byte(failure)
		msg := make([]byte, 0, 8+len(reason))
		if ver == 3 {
			msg = binary.BigEndian.AppendUint32(msg, rfbSecInvalid)
		} else {
			msg = append(msg, 0) // number-of-security-types = 0
		}
		msg = binary.BigEndian.AppendUint32(msg, uint32(len(reason)))
		msg = append(msg, reason...)
		if _, err := down.Write(msg); err != nil {
			return fmt.Errorf("rfb: send refusal: %w", err)
		}
		return errRFBRefused
	}

	if ver == 3 {
		// 3.3: the server dictates the type; None has no SecurityResult.
		_, err := down.Write(binary.BigEndian.AppendUint32(nil, rfbSecNone))
		return err
	}
	if _, err := down.Write([]byte{1, rfbSecNone}); err != nil {
		return fmt.Errorf("rfb: send security types: %w", err)
	}
	var sel [1]byte
	if _, err := io.ReadFull(down, sel[:]); err != nil {
		return fmt.Errorf("rfb: read selected security type: %w", err)
	}
	if sel[0] != rfbSecNone {
		return fmt.Errorf("rfb: the client selected security type %d, which was not offered", sel[0])
	}
	if ver == 8 {
		if _, err := down.Write([]byte{0, 0, 0, 0}); err != nil { // SecurityResult: OK
			return fmt.Errorf("rfb: send security result: %w", err)
		}
	}
	return nil
}
