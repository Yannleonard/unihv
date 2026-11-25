package api

import (
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
)

// pathParam returns the DECODED value of a chi URL parameter.
//
// chi matches routes against r.URL.RawPath when net/http kept one, and against
// the decoded r.URL.Path otherwise; chi.URLParam hands back the matched segment
// untouched. net/url keeps RawPath only when the path on the wire is not the
// canonical encoding of the decoded path, which is exactly the case of an id a
// client percent-encoded more than strictly needed: "OpaqueRef%3A1234" (Xen),
// "%2Fvar%2Flib%2Flibvirt%2Fimages%2Fa.qcow2" (a volume id that is a file path),
// "C%3A%5CVMs%5Ca.vhdx" (Hyper-V). There chi.URLParam returns the still-encoded
// text and the provider lookup misses (404).
//
// So: with a RawPath the segment is percent-encoded and is unescaped here once;
// without one chi already matched on the decoded path and the value is returned
// as is (unescaping it again would corrupt an id that contains a literal '%').
// An encoded slash stays inside its segment while routing ("%2F" is not a path
// separator in RawPath) and becomes '/' only in the returned value. A segment
// that is not valid percent-encoding is returned verbatim.
func pathParam(r *http.Request, name string) string {
	v := chi.URLParam(r, name)
	if v == "" || r.URL.RawPath == "" {
		return v
	}
	if dec, err := url.PathUnescape(v); err == nil {
		return dec
	}
	return v
}
