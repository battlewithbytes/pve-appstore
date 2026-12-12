package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/battlewithbytes/pve-appstore/internal/catalog"
	"github.com/battlewithbytes/pve-appstore/internal/config"
)

func noRetrySleep(t *testing.T) {
	t.Helper()
	old := retrySleep
	retrySleep = func(time.Duration) {}
	t.Cleanup(func() { retrySleep = old })
}

func safetyConfig() *config.Config {
	return &config.Config{
		NodeName: "zeus",
		Pool:     "appstore",
		Storages: []string{"fast-pool"},
		Bridges:  []string{"vmbr0"},
		Defaults: config.ResourceConfig{Cores: 1, MemoryMB: 512, DiskGB: 4},
		GPU:      config.GPUConfig{Policy: config.GPUPolicyNone},
	}
}

func safetyCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat := catalog.New("", "main", t.TempDir())
	if err := cat.LoadLocal("../../testdata/catalog"); err != nil {
		t.Fatalf("LoadLocal: %v", err)
	}
	return cat
}

// newSafetyEngine builds an engine through New (so restart recovery runs) on a
// database in dir.
func newSafetyEngine(t *testing.T, dir string, f *pveFake) *Engine {
	t.Helper()
	noRetrySleep(t)
	oldTmp := hostTmpDir
	hostTmpDir = t.TempDir()
	t.Cleanup(func() { hostTmpDir = oldTmp })
	oldMkdir, oldChown := hostMkdir, chownBindMounts
	hostMkdir = func(string) error { return nil }
	chownBindMounts = func([]MountPointOption, func(string, ...interface{}), func(string, ...interface{})) error { return nil }
	t.Cleanup(func() { hostMkdir, chownBindMounts = oldMkdir, oldChown })
	e, err := New(safetyConfig(), safetyCatalog(t), dir, f)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// reopen returns a fresh Store on the same database file, so assertions read
// what was really committed rather than in-memory structs.
func reopen(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := NewStore(filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func waitJob(t *testing.T, e *Engine, id string) *Job {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		j, err := e.store.GetJob(id)
		if err == nil && (j.State == StateCompleted || j.State == StateFailed || j.State == StateCancelled) {
			// wait for the goroutine to release its reservation too
			for time.Now().Before(deadline) {
				e.opMu.Lock()
				n := len(e.ops)
				e.opMu.Unlock()
				if n == 0 {
					return j
				}
				time.Sleep(5 * time.Millisecond)
			}
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", id)
	return nil
}

func seedInstall(t *testing.T, e *Engine, inst *Install) *Install {
	t.Helper()
	if inst.Node == "" {
		inst.Node = "zeus"
	}
	if inst.Pool == "" {
		inst.Pool = "appstore"
	}
	if inst.Storage == "" {
		inst.Storage = "fast-pool"
	}
	if inst.Bridge == "" {
		inst.Bridge = "vmbr0"
	}
	if inst.Status == "" {
		inst.Status = "running"
	}
	if inst.Cores == 0 {
		inst.Cores, inst.MemoryMB, inst.DiskGB = 1, 256, 1
	}
	inst.CreatedAt = time.Now()
	if err := e.store.CreateInstall(inst); err != nil {
		t.Fatalf("CreateInstall: %v", err)
	}
	return inst
}

func helloInstall(ctid int) *Install {
	return &Install{
		ID: "inst-hello", AppID: "hello-world", AppName: "Hello World", AppVersion: "1.0.0",
		AppSource: "official", CTID: ctid,
		Inputs: map[string]string{"greeting": "hi", "subtitle": "x", "http_port": "80"},
	}
}

func gitlabInstall(ctid int) *Install {
	return &Install{
		ID: "inst-gitlab", AppID: "gitlab", AppName: "GitLab", AppVersion: "0.9.0", CTID: ctid,
		MountPoints: []MountPoint{
			{Index: 0, Name: "config", Type: "volume", MountPath: "/etc/gitlab", VolumeID: "fast-pool:subvol-108-disk-1"},
			{Index: 1, Name: "data", Type: "volume", MountPath: "/var/opt/gitlab", VolumeID: "fast-pool:subvol-108-disk-2"},
		},
	}
}

func asRefused(t *testing.T, err error) {
	t.Helper()
	var r *ErrRefused
	if !errors.As(err, &r) {
		t.Fatalf("err = %v (%T), want *ErrRefused", err, err)
	}
}

// The fake must reproduce the destructive PVE behaviour, or the tests below
// would prove nothing: detach + destroy frees the volume.
func TestPVEFakeDetachThenDestroyFreesVolume(t *testing.T) {
	f := newPVEFake()
	vol := "fast-pool:subvol-114-disk-1"
	f.addCT(114, false, map[string]string{"mp0": vol + ",mp=/data"})
	if err := f.DetachMountPoints(context.Background(), 114, []int{0}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := f.GetConfig(context.Background(), 114)
	if cfg["unused0"] != vol {
		t.Fatalf("detach should leave unused0=%s, config=%v", vol, cfg)
	}
	if err := f.Destroy(context.Background(), 114, true); err != nil {
		t.Fatal(err)
	}
	if f.volumeExists(vol) {
		t.Fatalf("PVE frees owned unused volumes on destroy; fake kept %s", vol)
	}
}

func TestUpdateRefusesManagedVolumesBeforeTouchingAnything(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(108, true, map[string]string{
		"mp0": "fast-pool:subvol-108-disk-1,mp=/etc/gitlab",
		"mp1": "fast-pool:subvol-108-disk-2,mp=/var/opt/gitlab",
	})
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, gitlabInstall(108))

	_, err := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	asRefused(t, err)
	if !strings.Contains(err.Error(), "config, data") {
		t.Errorf("error should name the volumes: %v", err)
	}
	if calls := f.called(""); len(calls) != 0 {
		t.Fatalf("refused update touched Proxmox: %v", calls)
	}
	if jobs, _ := e.store.ListJobs(); len(jobs) != 0 {
		t.Fatalf("refused update created %d job(s)", len(jobs))
	}
	if _, err := e.EditInstall("inst-gitlab", EditRequest{AcknowledgeDataLoss: true}); err == nil {
		t.Fatal("edit of an install with managed volumes must be refused")
	} else {
		asRefused(t, err)
	}
}

func TestUpdateRequiresDataLossAcknowledgement(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	_, err := e.Update("inst-hello", ReinstallRequest{})
	asRefused(t, err)
	if !strings.Contains(err.Error(), "acknowledge_data_loss") {
		t.Errorf("error should say how to confirm: %v", err)
	}
	if !f.exists(150) || len(f.called("")) != 0 {
		t.Fatalf("unacknowledged update touched Proxmox: %v", f.called(""))
	}
	_, err = e.EditInstall("inst-hello", EditRequest{})
	asRefused(t, err)
}

func TestUpdateRebuildsAndPersistsInstall(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	snap, err := e.Update("inst-hello", ReinstallRequest{
		AcknowledgeDataLoss: true,
		Inputs:              map[string]string{"greeting": "updated"},
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateCompleted {
		t.Fatalf("job state %s, error %q", job.State, job.Error)
	}
	if f.exists(150) {
		t.Error("old container should be destroyed")
	}
	if job.CreatedCTID <= 0 || !f.exists(job.CreatedCTID) {
		t.Fatalf("replacement CT %d not recorded/created", job.CreatedCTID)
	}

	inst, err := reopen(t, dir).GetInstall("inst-hello")
	if err != nil {
		t.Fatal(err)
	}
	if inst.CTID != job.CreatedCTID || inst.Status != "running" {
		t.Errorf("install CTID/status = %d/%s, want %d/running", inst.CTID, inst.Status, job.CreatedCTID)
	}
	if inst.AppVersion != "1.0.1" {
		t.Errorf("app_version = %q, want 1.0.1 (persisted)", inst.AppVersion)
	}
	if inst.Inputs["greeting"] != "updated" {
		t.Errorf("merged inputs not persisted: %v", inst.Inputs)
	}
	if inst.AppSource == "" {
		t.Error("app_source not persisted")
	}
}

func TestUpdatePreflightFailureLeavesOldContainer(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, dir, f)
	inst := helloInstall(150)
	inst.Bridge = "vmbr9" // does not exist: placement check fails
	seedInstall(t, e, inst)

	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed || !strings.Contains(job.Error, "vmbr9") {
		t.Fatalf("job = %s %q, want failed on bridge", job.State, job.Error)
	}
	if !f.exists(150) || len(f.called("destroy")) != 0 || len(f.called("shutdown")) != 0 {
		t.Fatalf("preflight failure touched the old CT: %v", f.called(""))
	}
	got, _ := reopen(t, dir).GetInstall("inst-hello")
	if got.CTID != 150 || got.Status != "running" || got.AppVersion != "1.0.0" {
		t.Fatalf("install changed: %+v", got)
	}
}

func TestRebuildRefusesWhenLiveConfigHasUnrecordedVolume(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	// The record knows of no volumes, but the live CT has an unused one
	// (e.g. left by an earlier detach). Destroying the CT would free it.
	f.addCT(150, true, map[string]string{"unused0": "fast-pool:subvol-150-disk-3"})
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed || !strings.Contains(job.Error, "unused0") {
		t.Fatalf("job = %s %q, want refusal naming unused0", job.State, job.Error)
	}
	if !f.exists(150) || !f.volumeExists("fast-pool:subvol-150-disk-3") {
		t.Fatal("old CT or its unused volume was destroyed")
	}
	got, _ := reopen(t, dir).GetInstall("inst-hello")
	if got.CTID != 150 || got.Status != "running" {
		t.Fatalf("install changed: %+v", got)
	}
}

func TestRebuildFailureAfterDestroyMarksErrorAndCleansOnlyOwnedCT(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.failExec = true // provisioning fails
	f.addCT(150, true, nil)
	f.addCT(151, true, nil) // unrelated container that must survive
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed {
		t.Fatalf("job state %s, want failed", job.State)
	}
	if job.CreatedCTID <= 0 || f.exists(job.CreatedCTID) {
		t.Fatalf("replacement CT %d should have been created and cleaned up", job.CreatedCTID)
	}
	if !f.exists(151) {
		t.Fatal("unrelated CT destroyed")
	}
	got, _ := reopen(t, dir).GetInstall("inst-hello")
	if got.Status != "error" || got.CTID != 0 {
		t.Fatalf("install = %s/CT %d, want error/0", got.Status, got.CTID)
	}
}

func TestConcurrentRebuildIsRejected(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.blockStorage = make(chan struct{})
	f.storageEntered = make(chan struct{}, 1)
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	first, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("first Update: %v", err)
	}
	<-f.storageEntered // first job is in preflight and holds the install

	for name, try := range map[string]func() error{
		"update": func() error {
			_, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
			return err
		},
		"edit": func() error {
			_, err := e.EditInstall("inst-hello", EditRequest{AcknowledgeDataLoss: true})
			return err
		},
		"uninstall":   func() error { _, err := e.Uninstall("inst-hello", nil, nil); return err },
		"reconfigure": func() error { _, err := e.ReconfigureInstall("inst-hello", ReconfigureRequest{Cores: 2}); return err },
		"stop":        func() error { return e.StopContainer("inst-hello") },
	} {
		var busy *ErrBusy
		if err := try(); !errors.As(err, &busy) {
			t.Errorf("%s during a rebuild: err = %v, want *ErrBusy", name, err)
		}
	}
	close(f.blockStorage)
	if j := waitJob(t, e, first.ID); j.State != StateCompleted {
		t.Fatalf("first job %s %q", j.State, j.Error)
	}
	if n := len(f.called("create")); n != 1 {
		t.Fatalf("%d containers created, want 1", n)
	}
}

func TestCancelDuringPreflightLeavesOldContainer(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.blockStorage = make(chan struct{})
	f.storageEntered = make(chan struct{}, 1)
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	<-f.storageEntered
	if err := e.CancelJob(snap.ID); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	close(f.blockStorage)
	job := waitJob(t, e, snap.ID)
	if job.State != StateCancelled {
		t.Fatalf("job state %s %q, want cancelled", job.State, job.Error)
	}
	if !f.exists(150) || len(f.called("stop")) != 0 || len(f.called("destroy")) != 0 {
		t.Fatalf("cancel touched the old CT: %v", f.called(""))
	}
	got, _ := reopen(t, dir).GetInstall("inst-hello")
	if got.CTID != 150 || got.Status != "running" {
		t.Fatalf("install changed: %+v", got)
	}
}

func TestUninstallRefusesKeepingManagedVolumes(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(108, true, map[string]string{"mp0": "fast-pool:subvol-108-disk-1,mp=/etc/gitlab"})
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, gitlabInstall(108))

	_, err := e.Uninstall("inst-gitlab", []string{"config"}, nil)
	asRefused(t, err)
	if len(f.called("")) != 0 {
		t.Fatalf("refused uninstall touched Proxmox: %v", f.called(""))
	}

	snap, err := e.Uninstall("inst-gitlab", nil, nil)
	if err != nil {
		t.Fatalf("plain Uninstall: %v", err)
	}
	if j := waitJob(t, e, snap.ID); j.State != StateCompleted {
		t.Fatalf("uninstall %s %q", j.State, j.Error)
	}
	if len(f.called("detach")) != 0 {
		t.Error("uninstall should not pretend to preserve volumes by detaching")
	}
	if _, err := reopen(t, dir).GetInstall("inst-gitlab"); err == nil {
		t.Error("install record should be deleted")
	}
}

func TestReinstallRefusesUnverifiableVolumes(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	// CT 114 now belongs to another app and owns the volume name the stale
	// record points at (the jellyfin/checkmk case).
	f.addCT(114, true, map[string]string{"mp0": "fast-pool:subvol-114-disk-1,mp=/opt/omd/sites"})
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, &Install{
		ID: "inst-jf", AppID: "jellyfin", AppName: "Jellyfin", AppVersion: "10.10.1", Status: "uninstalled",
		MountPoints: []MountPoint{{Index: 0, Name: "config-data", Type: "volume", MountPath: "/var/lib/jellyfin", VolumeID: "fast-pool:subvol-114-disk-1"}},
	})
	_, err := e.Reinstall("inst-jf", ReinstallRequest{})
	asRefused(t, err)
	if len(f.called("")) != 0 {
		t.Fatalf("refused reinstall touched Proxmox: %v", f.called(""))
	}
}

func TestReplaceExistingNeedsAckAndValidatesFirst(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	_, err := e.StartInstall(InstallRequest{AppID: "hello-world", ReplaceExisting: true})
	asRefused(t, err)

	_, err = e.StartInstall(InstallRequest{AppID: "hello-world", ReplaceExisting: true, AcknowledgeDataLoss: true, Bridge: "vmbr9"})
	if err == nil {
		t.Fatal("replacement with a bad bridge should be rejected")
	}
	if !f.exists(150) || len(f.called("")) != 0 {
		t.Fatalf("rejected replacement touched the existing CT: %v", f.called(""))
	}
	if _, err := reopen(t, dir).GetInstall("inst-hello"); err != nil {
		t.Fatal("existing install record must survive a rejected replacement")
	}
}

func TestCancelJobNeverStopsContainerItDidNotCreate(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, dir, f)
	job := &Job{ID: "j1", Type: JobTypeUpdate, State: StateValidateRequest, CTID: 150, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := e.store.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	e.cancels["j1"] = func() {}
	if err := e.CancelJob("j1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if len(f.called("stop")) != 0 {
		t.Fatalf("CancelJob stopped CT 150 which the job did not create: %v", f.called(""))
	}
}

func TestRestartRecoveryDestroysOnlyOwnedContainers(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(150, true, nil) // allocated by a legacy job, ownership unknown
	f.addCT(160, true, nil) // allocated but never confirmed created
	f.addCT(170, true, nil) // created by the job
	// Interrupted update whose install's old CT is gone.
	{
		s := reopen(t, dir)
		now := time.Now()
		for _, j := range []*Job{
			{ID: "legacy", Type: JobTypeInstall, State: StateProvision, CTID: 150, CreatedCTID: -1},
			{ID: "unconfirmed", Type: JobTypeInstall, State: StateCreateContainer, CTID: 160},
			{ID: "owned", Type: JobTypeUpdate, State: StateProvision, CTID: 170, CreatedCTID: 170, InstallID: "inst-hello"},
		} {
			j.CreatedAt, j.UpdatedAt = now, now
			if err := s.CreateJob(j); err != nil {
				t.Fatal(err)
			}
		}
		inst := helloInstall(140) // CT 140 no longer exists
		inst.Node, inst.Pool, inst.Storage, inst.Bridge, inst.Status, inst.CreatedAt = "zeus", "appstore", "fast-pool", "vmbr0", "running", now
		if err := s.CreateInstall(inst); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}

	e := newSafetyEngine(t, dir, f)
	if !f.exists(150) || !f.exists(160) {
		t.Fatalf("recovery destroyed a container it did not own: %v", f.called(""))
	}
	if f.exists(170) {
		t.Fatal("recovery should destroy the container the job created")
	}
	got, _ := e.store.GetInstall("inst-hello")
	if got.Status != "error" || got.CTID != 0 {
		t.Fatalf("install = %s/CT %d, want error/0", got.Status, got.CTID)
	}
	for _, id := range []string{"legacy", "unconfirmed", "owned"} {
		if j, _ := e.store.GetJob(id); j.State != StateFailed {
			t.Errorf("job %s state %s, want failed", id, j.State)
		}
	}
}

func TestEditStackRefusesManagedVolumesAndNeedsAck(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	e := newSafetyEngine(t, dir, f)
	st := &Stack{
		ID: "st1", Name: "media", CTID: 115, Node: "zeus", Pool: "appstore", Storage: "fast-pool", Bridge: "vmbr0",
		Cores: 2, MemoryMB: 1024, DiskGB: 8, Status: "running", CreatedAt: time.Now(),
		Apps:        []StackApp{{AppID: "hello-world", AppName: "Hello World"}},
		MountPoints: []MountPoint{{Index: 0, Name: "db", Type: "volume", MountPath: "/db", VolumeID: "fast-pool:subvol-115-disk-1"}},
	}
	if err := e.store.CreateStack(st); err != nil {
		t.Fatal(err)
	}
	_, err := e.EditStack("st1", EditRequest{AcknowledgeDataLoss: true})
	asRefused(t, err)

	st.MountPoints = nil
	if err := e.store.UpdateStack(st); err != nil {
		t.Fatal(err)
	}
	_, err = e.EditStack("st1", EditRequest{})
	asRefused(t, err)
	if len(f.called("")) != 0 {
		t.Fatalf("refused stack edit touched Proxmox: %v", f.called(""))
	}
}

func TestStoreCommitAndUpdateInstallPersistEverything(t *testing.T) {
	dir := t.TempDir()
	s := reopen(t, dir)
	now := time.Now()
	inst := helloInstall(150)
	inst.Node, inst.Pool, inst.Status, inst.CreatedAt = "zeus", "appstore", "running", now
	if err := s.CreateInstall(inst); err != nil {
		t.Fatal(err)
	}
	job := &Job{ID: "j", Type: JobTypeUpdate, State: StateProvision, CreatedAt: now, UpdatedAt: now}
	if err := s.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	job.State, job.CreatedCTID = StateCompleted, 201
	inst.CTID, inst.AppVersion, inst.AppSource = 201, "1.0.1", "developer"
	if err := s.CommitJobAndInstall(job, inst); err != nil {
		t.Fatal(err)
	}
	s2 := reopen(t, dir)
	gi, _ := s2.GetInstall("inst-hello")
	gj, _ := s2.GetJob("j")
	if gi.CTID != 201 || gi.AppVersion != "1.0.1" || gi.AppSource != "developer" {
		t.Errorf("install not persisted: %+v", gi)
	}
	if gj.State != StateCompleted || gj.CreatedCTID != 201 {
		t.Errorf("job not persisted: %+v", gj)
	}
	if err := s2.UpdateInstall(&Install{ID: "missing"}); err == nil {
		t.Error("UpdateInstall of a missing record must fail, not silently succeed")
	}
}
