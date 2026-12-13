package engine

// Regression tests for the destructive-path findings from review round 1 of
// the lifecycle-safety change (reproductions originally written by the Codex
// reviewer, adapted to the shared pveFake).

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/battlewithbytes/pve-appstore/internal/catalog"
	"github.com/battlewithbytes/pve-appstore/internal/pct"
)

func reviewStack(t *testing.T, e *Engine) *Stack {
	t.Helper()
	s := &Stack{
		ID: "review-stack", Name: "review", CTID: 150, Node: "zeus", Pool: "appstore",
		Storage: "fast-pool", Bridge: "vmbr0", OSTemplate: "debian-12", Cores: 1, MemoryMB: 512, DiskGB: 4,
		Status: "running", CreatedAt: time.Now(), Unprivileged: true,
		Apps: []StackApp{{AppID: "hello-world", AppName: "Hello World", AppVersion: "0.9.0", Inputs: helloInstall(150).Inputs}},
	}
	if err := e.store.CreateStack(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReplaceRefusesManagedVolumesEvenWithoutKeepList(t *testing.T) {
	f := newPVEFake()
	vol := "fast-pool:subvol-108-disk-1"
	f.addCT(108, true, map[string]string{"mp0": vol + ",mp=/etc/gitlab"})
	e := newSafetyEngine(t, t.TempDir(), f)
	seedInstall(t, e, gitlabInstall(108))

	_, err := e.StartInstall(InstallRequest{AppID: "gitlab", ReplaceExisting: true, AcknowledgeDataLoss: true})
	asRefused(t, err)
	if !f.exists(108) || !f.volumeExists(vol) || len(f.called("")) != 0 {
		t.Fatalf("replace touched the managed-volume install: %v", f.called(""))
	}
}

func TestReplaceRefusesUnrecordedLiveVolume(t *testing.T) {
	f := newPVEFake()
	vol := "fast-pool:subvol-150-disk-3"
	f.addCT(150, true, map[string]string{"mp0": vol + ",mp=/data"}) // not in the record
	e := newSafetyEngine(t, t.TempDir(), f)
	seedInstall(t, e, helloInstall(150))

	_, err := e.StartInstall(InstallRequest{AppID: "hello-world", ReplaceExisting: true, AcknowledgeDataLoss: true})
	asRefused(t, err)
	if !f.exists(150) || !f.volumeExists(vol) || len(f.called("destroy")) != 0 {
		t.Fatalf("replace destroyed a CT with a live volume: %v", f.called(""))
	}
}

// A pending deletion hides mp0 from the default /config view, but destroying
// the CT still frees it.
func TestRebuildSeesVolumeHiddenByPendingDelete(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	vol := "fast-pool:subvol-150-disk-1"
	f.addCT(150, true, map[string]string{"mp0": vol + ",mp=/data"})
	if err := f.DetachMountPoints(context.Background(), 150, []int{0}); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := f.GetConfig(context.Background(), 150); cfg["mp0"] != nil {
		t.Fatal("fake should hide a pending-deleted mp0 from the default config view")
	}
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed || !strings.Contains(job.Error, vol) {
		t.Fatalf("job = %s %q, want refusal naming %s", job.State, job.Error, vol)
	}
	if !f.exists(150) || !f.volumeExists(vol) {
		t.Fatalf("pending-hidden volume was destroyed: %v", f.called(""))
	}
}

type blockedConfigRead struct {
	*pveFake
	entered chan struct{}
	release chan struct{}
}

func (f *blockedConfigRead) GetConfigCurrent(ctx context.Context, ct int) (map[string]interface{}, error) {
	if ct == 150 {
		close(f.entered)
		<-f.release
	}
	return f.pveFake.GetConfigCurrent(ctx, ct)
}

func TestCancelWhileReadingConfigBeforeDestroyKeepsOldCT(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, dir, f)
	w := &blockedConfigRead{pveFake: f, entered: make(chan struct{}), release: make(chan struct{})}
	e.cm = w
	seedInstall(t, e, helloInstall(150))

	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("retire never read the config")
	}
	if err := e.CancelJob(snap.ID); err != nil {
		t.Fatal(err)
	}
	close(w.release)
	job := waitJob(t, e, snap.ID)
	if job.State != StateCancelled {
		t.Fatalf("job %s %q, want cancelled", job.State, job.Error)
	}
	if !f.exists(150) || len(f.called("shutdown")) != 0 || len(f.called("destroy")) != 0 {
		t.Fatalf("cancelled job touched the old CT: %v", f.called(""))
	}
	got, _ := reopen(t, dir).GetInstall("inst-hello")
	if got.CTID != 150 || got.Status != "running" {
		t.Fatalf("install changed: %+v", got)
	}
}

func TestInvalidExtraConfigFailsBeforeDestroy(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, t.TempDir(), f)
	seedInstall(t, e, helloInstall(150))
	m, _ := e.catalog.Get("hello-world")
	m.LXC.ExtraConfig = []string{"lxc.hook.pre-start: /tmp/unsafe"}
	if err := ValidateExtraConfig(m.LXC.ExtraConfig); err == nil {
		t.Fatal("test requires invalid extra config")
	}
	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err == nil {
		if j := waitJob(t, e, snap.ID); j.State != StateFailed {
			t.Fatalf("job %s, want failed", j.State)
		}
	}
	if !f.exists(150) || len(f.called("destroy")) != 0 || len(f.called("create")) != 0 {
		t.Fatalf("invalid recipe touched containers: %v", f.called(""))
	}
}

func TestStackEditBadBridgeFailsBeforeDestroy(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, t.TempDir(), f)
	reviewStack(t, e)
	snap, err := e.EditStack("review-stack", EditRequest{Bridge: "vmbr9", AcknowledgeDataLoss: true})
	if err == nil {
		if j := waitJob(t, e, snap.ID); j.State != StateFailed || !strings.Contains(j.Error, "vmbr9") {
			t.Fatalf("job %s %q, want failure on vmbr9", j.State, j.Error)
		}
	}
	if !f.exists(150) || len(f.called("destroy")) != 0 {
		t.Fatalf("old stack CT destroyed before detecting bad placement: %v", f.called(""))
	}
}

func TestStackEditKeepsDevicesAndRecordsAppliedVersions(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	s := reviewStack(t, e)
	s.Devices = []DevicePassthrough{{Path: "/dev/net/tun", Mode: "0666"}}
	if err := e.store.UpdateStack(s); err != nil {
		t.Fatal(err)
	}
	snap, err := e.EditStack(s.ID, EditRequest{Cores: 2, AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, e, snap.ID); got.State != StateCompleted {
		t.Fatalf("job %s %q", got.State, got.Error)
	}
	got, err := reopen(t, dir).GetStack(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Devices) != 1 || got.Devices[0].Path != "/dev/net/tun" {
		t.Errorf("saved devices lost: %v", got.Devices)
	}
	if got.Apps[0].AppVersion != "1.0.1" {
		t.Errorf("applied recipe version stale: %s", got.Apps[0].AppVersion)
	}
	if got.Cores != 2 {
		t.Errorf("cores = %d, want 2 persisted", got.Cores)
	}
}

type blockedProvision struct {
	*pveFake
	entered chan struct{}
	resume  chan struct{}
	stopped chan struct{}
}

func (f *blockedProvision) ExecStream(ct int, cmd []string, onLine func(string)) (*pct.ExecResult, error) {
	if strings.Contains(strings.Join(cmd, " "), "appstore.runner") {
		close(f.entered)
		<-f.resume
		return &pct.ExecResult{ExitCode: 1}, nil // process killed by Stop
	}
	return f.pveFake.ExecStream(ct, cmd, onLine)
}

func (f *blockedProvision) Stop(ctx context.Context, ct int) error {
	err := f.pveFake.Stop(ctx, ct)
	select {
	case <-f.stopped:
	default:
		close(f.stopped)
	}
	return err
}

func TestCancelledStackEditDoesNotCommit(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	w := &blockedProvision{pveFake: f, entered: make(chan struct{}), resume: make(chan struct{}), stopped: make(chan struct{})}
	e.cm = w
	reviewStack(t, e)
	snap, err := e.EditStack("review-stack", EditRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provision did not start")
	}
	if err := e.CancelJob(snap.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop the replacement CT")
	}
	close(w.resume)
	got := waitJob(t, e, snap.ID)
	if got.State != StateCancelled {
		t.Errorf("cancelled stack job ended %s %q", got.State, got.Error)
	}
	if got.CreatedCTID <= 0 || f.exists(got.CreatedCTID) {
		t.Errorf("replacement CT %d should be cleaned up", got.CreatedCTID)
	}
	st, _ := reopen(t, dir).GetStack("review-stack")
	if st.Status == "running" {
		t.Errorf("cancelled rebuild persisted as running")
	}
}

func TestStackEditMemberFailureIsNotSuccess(t *testing.T) {
	f := newPVEFake()
	f.failExec = true
	f.addCT(150, true, nil)
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	reviewStack(t, e)
	snap, err := e.EditStack("review-stack", EditRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatal(err)
	}
	got := waitJob(t, e, snap.ID)
	if got.State != StateFailed || !strings.Contains(got.Error, "hello-world") {
		t.Fatalf("job %s %q, want failure naming the member", got.State, got.Error)
	}
	st, _ := reopen(t, dir).GetStack("review-stack")
	if st.Status != "error" || st.CTID != 0 {
		t.Fatalf("stack %s/CT %d, want error/0", st.Status, st.CTID)
	}
}

// Review round 2.

type bridgeInventoryDown struct{ *pveFake }

func (f bridgeInventoryDown) ListBridges(context.Context) ([]BridgeInfo, error) {
	return nil, errors.New("network inventory unavailable")
}

func TestBridgeLookupFailureStopsRebuildBeforeDestroy(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, t.TempDir(), f)
	e.cm = bridgeInventoryDown{f}
	seedInstall(t, e, helloInstall(150))
	snap, err := e.Update("inst-hello", ReinstallRequest{Bridge: "vmbr9", AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if j := waitJob(t, e, snap.ID); j.State != StateFailed || !strings.Contains(j.Error, "cannot verify bridge") {
		t.Fatalf("job %s %q", j.State, j.Error)
	}
	if !f.exists(150) || len(f.called("destroy")) != 0 {
		t.Fatalf("old CT touched: %v", f.called(""))
	}
}

func TestBridgeLookupFailureStopsStackEditBeforeDestroy(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, t.TempDir(), f)
	e.cm = bridgeInventoryDown{f}
	reviewStack(t, e)
	snap, err := e.EditStack("review-stack", EditRequest{Bridge: "vmbr9", AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("EditStack: %v", err)
	}
	if j := waitJob(t, e, snap.ID); j.State != StateFailed {
		t.Fatalf("job %s %q", j.State, j.Error)
	}
	if !f.exists(150) || len(f.called("destroy")) != 0 {
		t.Fatalf("old stack CT touched: %v", f.called(""))
	}
}

func TestStackEditReappliesBindMountsAfterCreate(t *testing.T) {
	f := newPVEFake()
	hostPath := t.TempDir()
	f.addCT(150, true, map[string]string{"mp0": hostPath + ",mp=/data"})
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	s := reviewStack(t, e)
	s.MountPoints = []MountPoint{{Index: 0, Name: "data", Type: "bind", HostPath: hostPath, MountPath: "/data"}}
	if err := e.store.UpdateStack(s); err != nil {
		t.Fatal(err)
	}
	snap, err := e.EditStack(s.ID, EditRequest{Cores: 2, AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("EditStack: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateCompleted {
		t.Fatalf("job %s %q", job.State, job.Error)
	}
	cfg, _ := f.GetConfigCurrent(context.Background(), job.CreatedCTID)
	if cfg["mp0"] != hostPath+",mp=/data" {
		t.Fatalf("bind mount not re-applied on CT %d: %v", job.CreatedCTID, cfg)
	}
	got, _ := reopen(t, dir).GetStack(s.ID)
	if got.CTID != job.CreatedCTID || len(got.MountPoints) != 1 || got.MountPoints[0].HostPath != hostPath {
		t.Fatalf("stack record: CT %d mounts %+v", got.CTID, got.MountPoints)
	}
}

// Review round 3.

func TestStackEditKeepsSharedHostPathOwnership(t *testing.T) {
	f := newPVEFake()
	shared, owned := t.TempDir(), t.TempDir()
	f.addCT(150, true, map[string]string{"mp0": shared + ",mp=/src", "mp1": owned + ",mp=/data"})
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	var chowned []MountPointOption
	chownBindMounts = func(mounts []MountPointOption, info, warn func(string, ...interface{})) error {
		chowned = append(chowned, mounts...)
		return nil
	}
	s := reviewStack(t, e)
	s.MountPoints = []MountPoint{
		{Index: 0, Name: "src", Type: "bind", HostPath: shared, MountPath: "/src", SharedHostPath: true},
		{Index: 1, Name: "data", Type: "bind", HostPath: owned, MountPath: "/data"},
	}
	if err := e.store.UpdateStack(s); err != nil {
		t.Fatal(err)
	}
	snap, err := e.EditStack(s.ID, EditRequest{Cores: 2, AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("EditStack: %v", err)
	}
	if job := waitJob(t, e, snap.ID); job.State != StateCompleted {
		t.Fatalf("job %s %q", job.State, job.Error)
	}
	byPath := map[string]bool{}
	for _, m := range chowned {
		byPath[m.HostPath] = m.SharedHostPath
	}
	if shared, ok := byPath[shared]; !ok || !shared {
		t.Errorf("shared host path reached the ownership step without its flag: %+v", chowned)
	}
	if flag, ok := byPath[owned]; !ok || flag {
		t.Errorf("ordinary bind mount should be chowned normally: %+v", chowned)
	}
	got, _ := reopen(t, dir).GetStack(s.ID)
	if !got.MountPoints[0].SharedHostPath {
		t.Errorf("stack record lost shared_host_path: %+v", got.MountPoints)
	}
}

func TestStackMountRecordsKeepSharedHostPath(t *testing.T) {
	create, binds := stackMountOptions(&Job{Storage: "fast-pool", MountPoints: []MountPoint{
		{Index: 0, Type: "bind", HostPath: "/srv/src", MountPath: "/src", SharedHostPath: true},
		{Index: 1, Type: "volume", MountPath: "/data", SizeGB: 1},
	}})
	if len(binds) != 1 || !binds[0].SharedHostPath {
		t.Fatalf("binds %+v", binds)
	}
	if len(create) != 1 || create[0].Storage != "fast-pool" {
		t.Fatalf("create %+v", create)
	}
}

// Review of the upstreamed start/stop, onboot and output-masking change.

func TestEditOnbootIsNotAppliedWhenRebuildIsRefused(t *testing.T) {
	f := newPVEFake()
	f.addCT(108, true, map[string]string{"mp0": "fast-pool:subvol-108-disk-1,mp=/etc/gitlab"})
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	inst := gitlabInstall(108)
	inst.OnBoot = true
	seedInstall(t, e, inst)
	off := false
	_, err := e.EditInstall("inst-gitlab", EditRequest{OnBoot: &off, Cores: 4, AcknowledgeDataLoss: true})
	asRefused(t, err)
	if got, _ := reopen(t, dir).GetInstall("inst-gitlab"); !got.OnBoot {
		t.Fatal("onboot changed although the rebuild was refused")
	}
	if len(f.called("")) != 0 {
		t.Fatalf("refused edit touched Proxmox: %v", f.called(""))
	}
}

func TestEditOnbootIsSavedWithTheRebuild(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	inst := helloInstall(150)
	inst.OnBoot = true
	seedInstall(t, e, inst)
	off := false
	snap, err := e.EditInstall("inst-hello", EditRequest{OnBoot: &off, AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("EditInstall: %v", err)
	}
	if j := waitJob(t, e, snap.ID); j.State != StateCompleted || j.OnBoot {
		t.Fatalf("job %s %q onboot=%v", j.State, j.Error, j.OnBoot)
	}
	if got, _ := reopen(t, dir).GetInstall("inst-hello"); got.OnBoot {
		t.Fatal("onboot from the edit was not saved")
	}
}

func TestReconfigureReportsAFailedSave(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	inst := helloInstall(150)
	inst.OnBoot = true
	seedInstall(t, e, inst)
	if _, err := e.store.db.Exec(`CREATE TRIGGER block_install_update BEFORE UPDATE ON installs BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	off := false
	if _, err := e.ReconfigureInstall("inst-hello", ReconfigureRequest{OnBoot: &off}); err == nil || !strings.Contains(err.Error(), "could not be saved") {
		t.Fatalf("err = %v, want a save failure", err)
	}
}

func TestRenderOutputTemplateDoesNotRescanValues(t *testing.T) {
	inputs := map[string]string{"pw": "prefix{{literal_token}}suffix", "host": "{{pw}}"}
	cases := map[string]string{
		"{{pw}}":                 "prefix{{literal_token}}suffix",
		"http://{{ip}}:{{port}}": "http://10.0.0.5:",
		"{{host}}":               "{{pw}}",
		"{{IP}}/{{missing}}/x":   "10.0.0.5//x",
	}
	for tmpl, want := range cases {
		if got := renderOutputTemplate(tmpl, "10.0.0.5", 126, inputs); got != want {
			t.Errorf("render(%q) = %q, want %q", tmpl, got, want)
		}
	}
}

func TestSecretOutputIsSavedExactlyAndNotLogged(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))
	m, _ := e.catalog.Get("hello-world")
	m.Outputs = append(m.Outputs, catalog.OutputSpec{Key: "pw", Label: "Admin password", Value: "{{subtitle}}", Secret: true})
	const secret = "s3cr3t{{ip}}x"
	snap, err := e.Update("inst-hello", ReinstallRequest{Inputs: map[string]string{"subtitle": secret}, AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if j := waitJob(t, e, snap.ID); j.State != StateCompleted {
		t.Fatalf("job %s %q", j.State, j.Error)
	}
	if got, _ := reopen(t, dir).GetInstall("inst-hello"); got.Outputs["pw"] != secret {
		t.Fatalf("saved secret = %q, want %q", got.Outputs["pw"], secret)
	}
	logs, _ := e.store.GetLogs(snap.ID)
	for _, l := range logs {
		if strings.Contains(l.Message, "s3cr3t") {
			t.Fatalf("secret written to job log: %q", l.Message)
		}
	}
}
