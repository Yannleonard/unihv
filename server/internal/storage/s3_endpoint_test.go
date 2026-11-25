package storage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestS3CustomEndpointPathStyle: the backend's `endpoint` field must reach an
// S3-compatible server (it used to be ignored, so everything went to AWS), with
// path-style addressing (/bucket/key) and a SigV4 Authorization header.
func TestS3CustomEndpointPathStyle(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			http.Error(w, "unsigned", http.StatusForbidden)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/backups") {
			http.Error(w, "not path-style", http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objects[r.URL.Path] = b
		case http.MethodGet:
			if r.URL.Path == "/backups" { // ListObjectsV2
				_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`))
				return
			}
			b, ok := objects[r.URL.Path]
			if !ok {
				http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		}
	}))
	defer srv.Close()

	// The API/UI send the custom endpoint in `endpoint` (Config.Endpoint).
	be, err := New(Config{Type: TypeS3, Endpoint: srv.URL, Target: "backups", Username: "AKID", Secret: "secret", Region: "us-east-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if err := be.Test(ctx); err != nil {
		t.Fatalf("Test against the custom endpoint: %v", err)
	}
	os, ok := AsObjectStore(be)
	if !ok {
		t.Fatal("s3 backend is not an ObjectStore")
	}
	payload := []byte("disk-bytes")
	if _, err := os.PutObject(ctx, "vm/a/disk-0.qcow2", bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	rc, err := os.GetObject(ctx, "vm/a/disk-0.qcow2")
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("round trip = %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := objects["/backups/vm/a/disk-0.qcow2"]; !ok {
		t.Fatalf("object not stored path-style; requests: %v", paths)
	}
}

func TestS3EndpointNormalisation(t *testing.T) {
	base := Config{Type: TypeS3, Target: "b", Username: "k", Secret: "s", Region: "eu-west-3"}

	be, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	if got := be.(*s3Backend).endpoint; got != "https://s3.eu-west-3.amazonaws.com" {
		t.Errorf("default endpoint = %q", got)
	}
	c := base
	c.Endpoint = "minio.lab.local:9000/"
	be, err = New(c)
	if err != nil {
		t.Fatal(err)
	}
	if got := be.(*s3Backend).endpoint; got != "https://minio.lab.local:9000" {
		t.Errorf("scheme-less endpoint = %q", got)
	}
	c.Endpoint, c.ServiceURL = "ignored.example", "http://override:9000"
	be, _ = New(c)
	if got := be.(*s3Backend).endpoint; got != "http://override:9000" {
		t.Errorf("ServiceURL must win: %q", got)
	}
	c.ServiceURL, c.Endpoint = "", "ftp://nope"
	if _, err := New(c); err == nil {
		t.Error("an ftp:// endpoint must be rejected")
	}
}
