package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

const maxSharedISO = int64(16 << 30)

var safeISOName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ ()+-]{0,159}\.iso$`)

func (s *Server) isoLibraryDir() string {
	root := filepath.Dir(s.cfg.DBPath)
	if root == "" || root == "." {
		root = "/data"
	}
	return filepath.Join(root, "iso-library")
}

// ISOList returns one global catalog with truthful provider replica state.
func (s *Server) ISOList(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()
	items, err := s.store.ListISOArtifacts(ctx)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ok(w, items)
}

// ISOUpload stores one immutable, content-addressed master copy. Provider copies
// are made explicitly through ISOSync, avoiding browser re-uploads.
func (s *Server) ISOUpload(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name != filepath.Base(name) || !safeISOName.MatchString(name) {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "ISO name must end in .iso and contain only safe filename characters"))
		return
	}
	if r.ContentLength == 0 || r.ContentLength > maxSharedISO {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "ISO size must be between 1 byte and 16 GiB"))
		return
	}
	dir := s.isoLibraryDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		authz.WriteError(w, r, fmt.Errorf("create ISO library: %w", err))
		return
	}
	tmp, err := os.CreateTemp(dir, ".upload-*.part")
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		_ = tmp.Close()
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()

	hash := sha256.New()
	body := http.MaxBytesReader(w, r.Body, maxSharedISO)
	n, copyErr := io.Copy(io.MultiWriter(tmp, hash), body)
	_ = body.Close()
	if copyErr != nil || n == 0 {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "ISO upload is empty or incomplete"))
		return
	}
	if r.ContentLength > 0 && n != r.ContentLength {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "ISO upload size does not match Content-Length"))
		return
	}
	if err := tmp.Sync(); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := tmp.Close(); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()
	if existing, err := s.store.GetISOArtifactBySHA256(ctx, digest); err == nil {
		ok(w, existing)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		authz.WriteError(w, r, err)
		return
	}
	id := store.NewUUID()
	fileName := id + ".iso"
	finalPath := filepath.Join(dir, fileName)
	if err := os.Rename(tmpName, finalPath); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	committed = true
	a := &store.ISOArtifact{ID: id, Name: name, SizeBytes: n, SHA256: digest, FileName: fileName, CreatedAt: time.Now().Unix()}
	if err := s.store.CreateISOArtifact(ctx, a); err != nil {
		_ = os.Remove(finalPath)
		authz.WriteError(w, r, err)
		return
	}
	a.Replicas = []store.ISOReplica{}
	created(w, a)
}

// ISOSync copies the master image into one provider-native storage pool and
// records the exact mountable volume identity/path returned by that provider.
func (s *Server) ISOSync(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	// Two independent routes, each gated on ITS OWN capability + interface. Requiring
	// CapStorageWrite for both conflated them: a Hyper-V agent pulls the image itself
	// over the mTLS gateway (SharedISOProvider) and never implements StorageProvider,
	// so the shared bit silently disabled a working feature the moment the agent
	// provider stopped advertising a storage capability it could not honour.
	caps := p.Capabilities()
	sp, streamSupported := p.(vprovider.StorageProvider)
	streamOK := streamSupported && caps.Has(vprovider.CapStorageWrite)
	remote, remoteSupported := p.(vprovider.SharedISOProvider)
	remoteOK := remoteSupported && caps.Has(vprovider.CapSharedISO)
	if !streamOK && !remoteOK {
		authz.WriteError(w, r, authz.ErrMethodNotAllowed)
		return
	}
	storageID := strings.TrimSpace(r.URL.Query().Get("storageId"))
	if storageID == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "storageId query param is required"))
		return
	}
	ctx, cancel := contextWithTimeout(r, 30*time.Minute)
	defer cancel()
	a, err := s.store.GetISOArtifact(ctx, chi.URLParam(r, "isoID"))
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	replica := &store.ISOReplica{ISOID: a.ID, ProviderID: p.ID(), StorageID: storageID, Status: "syncing"}
	if err := s.store.UpsertISOReplica(ctx, replica); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	var vol *vprovider.Volume
	// Prefer the provider-pull route when it is genuinely available: it is the only
	// one that works for an outbound agent, and it verifies the digest on the host.
	if remoteOK {
		vol, err = remote.SyncSharedISO(ctx, storageID, vprovider.SharedISO{ID: a.ID, Name: a.Name, SizeBytes: a.SizeBytes, SHA256: a.SHA256})
	} else {
		var f *os.File
		f, err = os.Open(filepath.Join(s.isoLibraryDir(), a.FileName))
		if err == nil {
			defer f.Close()
			vol, err = sp.UploadISO(ctx, storageID, a.Name, a.SizeBytes, f)
		}
	}
	if err != nil {
		replica.Status, replica.LastError = "error", err.Error()
		_ = s.store.UpsertISOReplica(ctx, replica)
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	replica.Status, replica.LastError = "ready", ""
	replica.VolumeID, replica.NativePath = vol.ID, vol.Path
	if err := s.store.UpsertISOReplica(ctx, replica); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ok(w, replica)
}
