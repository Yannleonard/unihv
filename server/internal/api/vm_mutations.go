package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// VMPowerOp performs a power transition (start/stop/reset/suspend/resume).
func (s *Server) VMPowerOp(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	op := vprovider.PowerOp(pathParam(r, "op"))
	if !op.Valid() {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "Unknown power operation: "+string(op)))
		return
	}
	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()
	task, err := p.PowerOp(ctx, pathParam(r, "vmID"), op)
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	ok(w, task)
}

// VMCreate creates a VM from a normalized spec.
func (s *Server) VMCreate(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	var spec vprovider.VMSpec
	if err := decodeJSON(w, r, &spec); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 60*time.Second)
	defer cancel()
	task, err := p.CreateVM(ctx, spec)
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	created(w, task)
}

// VMReconfigure applies a partial reconfigure.
func (s *Server) VMReconfigure(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	var spec vprovider.VMReconfigureSpec
	if err := decodeJSON(w, r, &spec); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()
	task, err := p.ReconfigureVM(ctx, pathParam(r, "vmID"), spec)
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	ok(w, task)
}

// VMDelete deletes a VM.
func (s *Server) VMDelete(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	opts := vprovider.DeleteOptions{
		Force:       r.URL.Query().Get("force") == "true",
		DeleteDisks: r.URL.Query().Get("deleteDisks") == "true",
	}
	ctx, cancel := contextWithTimeout(r, 60*time.Second)
	defer cancel()
	if err := vmProtectedGuard(ctx, authz.UserFrom(r), p, pathParam(r, "vmID")); err != nil {
		writeVMError(w, r, err)
		return
	}
	task, err := p.DeleteVM(ctx, pathParam(r, "vmID"), opts)
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	ok(w, task)
}

// vmSnapshotBody is the create-snapshot request.
type vmSnapshotBody struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Memory      bool   `json:"memory"`
	Quiesce     bool   `json:"quiesce"`
}

// VMSnapshotCreate takes a snapshot of a VM.
func (s *Server) VMSnapshotCreate(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	var body vmSnapshotBody
	if err := decodeJSON(w, r, &body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 60*time.Second)
	defer cancel()
	task, err := p.Snapshot(ctx, pathParam(r, "vmID"), vprovider.SnapshotOptions{
		Name: body.Name, Description: body.Description, Memory: body.Memory, Quiesce: body.Quiesce,
	})
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	created(w, task)
}

// VMSnapshotRevert reverts a VM to a snapshot.
func (s *Server) VMSnapshotRevert(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 60*time.Second)
	defer cancel()
	task, err := p.RevertSnapshot(ctx, pathParam(r, "vmID"), pathParam(r, "snapID"))
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	ok(w, task)
}

// vmCloneBody is the clone request.
type vmCloneBody struct {
	Name      string `json:"name"`
	HostID    string `json:"hostId"`
	StorageID string `json:"storageId"`
	Linked    bool   `json:"linked"`
	PowerOn   bool   `json:"powerOn"`
}

// VMClone clones a VM.
func (s *Server) VMClone(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	var body vmCloneBody
	if err := decodeJSON(w, r, &body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 120*time.Second)
	defer cancel()
	task, err := p.Clone(ctx, pathParam(r, "vmID"), vprovider.CloneSpec{
		Name: body.Name, HostID: body.HostID, StorageID: body.StorageID, Linked: body.Linked, PowerOn: body.PowerOn,
	})
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	created(w, task)
}

// vmMigrateBody is the intra-hypervisor migrate request.
type vmMigrateBody struct {
	TargetHost    string `json:"targetHost"`
	Live          bool   `json:"live"`
	TargetStorage string `json:"targetStorage"`
}

// VMMigrate performs an intra-hypervisor migration.
func (s *Server) VMMigrate(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	var body vmMigrateBody
	if err := decodeJSON(w, r, &body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 120*time.Second)
	defer cancel()
	task, err := p.MigrateVM(ctx, pathParam(r, "vmID"), body.TargetHost, vprovider.MigrateOptions{
		Live: body.Live, TargetStorage: body.TargetStorage,
	})
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	ok(w, task)
}

// vmProtectedGuard enforces the VM `protected` flag SERVER-side: a protected
// (system/critical) VM can only be destroyed or stopped in bulk by a global
// superuser — the same override rule the UI applies. Without it the flag was a
// UI-only hint that any caller of the API could ignore. It returns nil when the
// action may proceed, a 409 protected_resource when it may not, and the provider
// error when the VM cannot be read (fail closed: an unreadable VM is not deleted).
func vmProtectedGuard(ctx context.Context, u *authz.User, p vprovider.HypervisorProvider, vmID string) error {
	// A global superuser may override protection (the UI rule); skip the read so an
	// administrator can still remove a VM whose definition can no longer be read.
	if u != nil && u.HasGlobalSuperuser() {
		return nil
	}
	vm, err := p.GetVM(ctx, vmID)
	if err != nil {
		return err
	}
	if vm == nil || !vm.Protected {
		return nil
	}
	return authz.Errorf(authz.ErrProtected, "This VM is protected: only an administrator can delete or stop it.")
}

// taskFailure returns the reason a provider task ended unsuccessfully, or "" when
// it did not fail. A provider may return a task (and a nil error) whose state is
// already failed/cancelled; reporting that as success would be a false success.
func taskFailure(t *vprovider.Task) string {
	if t == nil {
		return ""
	}
	switch t.State {
	case vprovider.TaskFailed, vprovider.TaskCancelled:
		msg := t.Error
		if msg == "" {
			msg = t.Message
		}
		if msg == "" {
			msg = "task " + string(t.State)
		}
		return sanitizeHVMessage(msg)
	}
	return ""
}
