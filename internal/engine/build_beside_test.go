package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/battlewithbytes/pve-appstore/internal/catalog"
)

// GitLab in the test catalog has three data volumes.
func gitlab3Install(ctid int) *Install {
	return &Install{
		ID: "inst-gitlab", AppID: "gitlab", AppName: "GitLab", AppVersion: "0.9.0", CTID: ctid, OnBoot: true,
		MountPoints: []MountPoint{
			{Index: 0, Name: "config", Type: "volume", MountPath: "/etc/gitlab", SizeGB: 1, VolumeID: "fast-pool:subvol-108-disk-1"},
			{Index: 1, Name: "data", Type: "volume", MountPath: "/var/opt/gitlab", SizeGB: 50, VolumeID: "fast-pool:subvol-108-disk-2"},
			{Index: 2, Name: "logs", Type: "volume", MountPath: "/var/log/gitlab", SizeGB: 5, VolumeID: "fast-pool:subvol-108-disk-3"},
		},
	}
}

// gitlabFixture is CT 108 running GitLab with its three volumes.
func gitlabFixture(t *testing.T) (*Engine, *pveFake, string, map[string]string) {
	t.Helper()
	f := newPVEFake()
	f.addCT(108, true, map[string]string{
		"onboot": "1",
		"mp0":    "fast-pool:subvol-108-disk-1,mp=/etc/gitlab,size=1G",
		"mp1":    "fast-pool:subvol-108-disk-2,mp=/var/opt/gitlab,size=50G",
		"mp2":    "fast-pool:subvol-108-disk-3,mp=/var/log/gitlab,size=5G",
	})
	guids := map[string]string{}
	for i, name := range []string{"config", "data", "logs"} {
		guids[name] = f.guids[[]string{"fast-pool:subvol-108-disk-1", "fast-pool:subvol-108-disk-2", "fast-pool:subvol-108-disk-3"}[i]]
	}
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, gitlab3Install(108))
	return e, f, dir, guids
}

// volumeAt returns the volume ID that ctid's config has under key.
func volumeAt(f *pveFake, ctid int, key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cts[ctid]
	if c == nil {
		return ""
	}
	return strings.SplitN(c.config[key], ",", 2)[0]
}

// rootOf is the ZFS guid of ctid's root disk.
func rootOf(f *pveFake, ctid int) string {
	return guidOf(f, volumeAt(f, ctid, "rootfs"))
}

func guidOf(f *pveFake, vol string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.guids[vol]
}

func running(f *pveFake, ctid int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cts[ctid] != nil && f.cts[ctid].running
}

func journalOf(t *testing.T, dir, jobID string) *rebuildJournal {
	t.Helper()
	j, err := reopen(t, dir).GetRebuildJournal(jobID)
	if err != nil || j == nil {
		t.Fatalf("journal of %s: %v %v", jobID, j, err)
	}
	return j
}

// indexOf returns the position of the first call starting with prefix.
func indexOf(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestBuildBesideUpdateCarriesTheDataVolumesAcross(t *testing.T) {
	e, f, dir, guids := gitlabFixture(t)
	snap, err := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateCompleted {
		logs, _ := e.store.GetLogs(job.ID)
		for _, l := range logs {
			t.Log(l.Level, l.Message)
		}
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	newCT := job.CreatedCTID
	got, _ := reopen(t, dir).GetInstall("inst-gitlab")
	if got.CTID != newCT || got.Status != "running" || got.AppVersion != "1.0.0" {
		t.Fatalf("install = CT %d %s v%s, want CT %d running v1.0.0", got.CTID, got.Status, got.AppVersion, newCT)
	}
	for i, mp := range got.MountPoints {
		key := []string{"mp0", "mp1", "mp2"}[i]
		vol := volumeAt(f, newCT, key)
		if vol == "" || vol != mp.VolumeID {
			t.Errorf("%s: CT %d %s = %q, install records %q", mp.Name, newCT, key, vol, mp.VolumeID)
		}
		if guidOf(f, vol) != guids[mp.Name] {
			t.Errorf("%s: %s is not the original data", mp.Name, vol)
		}
	}
	if f.exists(108) {
		t.Error("the old container should be removed after the commit")
	}
	if !running(f, newCT) {
		t.Error("the new container should be running")
	}
	if !strings.Contains(f.cts[newCT].config["onboot"], "1") {
		t.Error("start-at-boot should be turned on once the rebuild committed")
	}
	if j := journalOf(t, dir, job.ID); j.Phase != bbPhaseDone {
		t.Errorf("journal phase %s, want done", j.Phase)
	}
	// Order: build beside, then fence, then move, then start, then retire.
	calls := f.called("")
	create, stop, move, start, destroy := indexOf(calls, "create "), indexOf(calls, "shutdown 108"), indexOf(calls, "move 108"),
		indexOf(calls, "start "), indexOf(calls, "destroy 108")
	if !(create >= 0 && create < stop && stop < move && move < start && start < destroy) {
		t.Errorf("unexpected order: %v", calls)
	}
}

func TestBuildBesideRefusesInPreflightWithoutChangingAnything(t *testing.T) {
	cases := map[string]func(f *pveFake){
		"HA managed":       func(f *pveFake) { f.ha[108] = true },
		"HA unknown":       func(f *pveFake) { f.haErr = errorString("HA status unavailable") },
		"snapshots":        func(f *pveFake) { f.snapshots[108] = []string{"pre-upgrade"} },
		"locked":           func(f *pveFake) { f.cts[108].config["lock"] = "backup" },
		"unrecorded":       func(f *pveFake) { f.cts[108].config["mp5"] = "fast-pool:subvol-108-disk-9,mp=/x" },
		"unused":           func(f *pveFake) { f.cts[108].config["unused0"] = "fast-pool:subvol-108-disk-8" },
		"pending change":   func(f *pveFake) { f.cts[108].pendingDelete["mp1"] = true },
		"wrong volume":     func(f *pveFake) { f.cts[108].config["mp2"] = "fast-pool:subvol-108-disk-7,mp=/var/log/gitlab" },
		"not ZFS":          func(f *pveFake) { f.noIdentity["fast-pool"] = true },
		"now unprivileged": func(f *pveFake) { f.cts[108].config["unprivileged"] = "1" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			e, f, dir, _ := gitlabFixture(t)
			f.mu.Lock()
			change(f)
			f.mu.Unlock()
			snap, err := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
			if err != nil {
				t.Fatalf("Update: %v", err)
			}
			job := waitJob(t, e, snap.ID)
			if job.State != StateFailed {
				t.Fatalf("job %s, want failed", job.State)
			}
			for _, verb := range []string{"create", "shutdown", "stop", "move", "destroy", "set"} {
				if c := f.called(verb + " "); len(c) != 0 {
					t.Fatalf("a refused rebuild changed Proxmox: %v", c)
				}
			}
			got, _ := reopen(t, dir).GetInstall("inst-gitlab")
			if got.CTID != 108 || got.Status != "running" || got.MountPoints[1].VolumeID != "fast-pool:subvol-108-disk-2" {
				t.Fatalf("install changed: %+v", got)
			}
			if j, _ := reopen(t, dir).GetRebuildJournal(job.ID); j != nil {
				t.Errorf("a refused rebuild left a journal: %+v", j)
			}
		})
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

func TestBuildBesideRefusesALayoutChange(t *testing.T) {
	f := newPVEFake()
	f.addCT(108, true, map[string]string{
		"mp0": "fast-pool:subvol-108-disk-1,mp=/etc/gitlab",
		"mp1": "fast-pool:subvol-108-disk-2,mp=/var/opt/gitlab",
	})
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, gitlabInstall(108)) // two volumes; the catalog version has three
	snap, err := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed || !strings.Contains(job.Error, "adds data volume logs") {
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	if len(f.called("create ")) != 0 {
		t.Fatal("refused rebuild created a container")
	}
}

// A refused move of the second volume rolls everything back: the first
// volume returns (under a new name), the replacement goes, the old container
// runs again with start-at-boot restored, and the install records the names.
func TestBuildBesideRollsBackWhenAMoveIsRefused(t *testing.T) {
	e, f, dir, guids := gitlabFixture(t)
	f.moveFault = func(mv VolumeMove) string {
		if mv.FromKey == "mp1" && mv.FromCTID == 108 {
			return moveRefused
		}
		return moveOK
	}
	snap, _ := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed || !strings.Contains(job.Error, "rolled back") {
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	if f.exists(job.CreatedCTID) {
		t.Error("the replacement should be removed")
	}
	if !running(f, 108) || f.cts[108].config["onboot"] != "1" {
		t.Error("the old container should run again with start-at-boot")
	}
	got, _ := reopen(t, dir).GetInstall("inst-gitlab")
	if got.CTID != 108 || got.Status != "running" || got.AppVersion != "0.9.0" {
		t.Fatalf("install = %+v", got)
	}
	for i, mp := range got.MountPoints {
		vol := volumeAt(f, 108, []string{"mp0", "mp1", "mp2"}[i])
		if vol != mp.VolumeID || guidOf(f, vol) != guids[mp.Name] {
			t.Errorf("%s: CT 108 has %s, install records %s", mp.Name, vol, mp.VolumeID)
		}
	}
	if j := journalOf(t, dir, job.ID); j.Phase != bbPhaseDone {
		t.Errorf("journal %s", j.Phase)
	}
}

// Ambiguous outcomes stop for a human: nothing destroyed, both stopped.
func TestBuildBesideStopsForAHumanWhenAMoveIsAmbiguous(t *testing.T) {
	for _, fault := range []string{moveLostResponse, moveKeepRunning, moveFailAfterRename} {
		t.Run(fault, func(t *testing.T) {
			e, f, dir, guids := gitlabFixture(t)
			f.moveFault = func(mv VolumeMove) string {
				if mv.FromKey == "mp1" && mv.FromCTID == 108 {
					return fault
				}
				return moveOK
			}
			snap, _ := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
			job := waitJob(t, e, snap.ID)
			if job.State != StateFailed {
				t.Fatalf("job %s", job.State)
			}
			if !f.exists(108) || !f.exists(job.CreatedCTID) {
				t.Fatal("nothing may be destroyed when a volume's location is unknown")
			}
			if running(f, 108) || running(f, job.CreatedCTID) {
				t.Fatal("both containers must be stopped")
			}
			for _, g := range guids {
				if found, _ := f.FindVolumesByGUID(context.Background(), "fast-pool", g); len(found) != 1 {
					t.Fatalf("a volume was lost: guid %s found %d times", g, len(found))
				}
			}
			j := journalOf(t, dir, job.ID)
			if j.Phase != bbPhaseNeedsAttention {
				t.Fatalf("journal %s", j.Phase)
			}
			got, _ := reopen(t, dir).GetInstall("inst-gitlab")
			if got.Status != "error" {
				t.Fatalf("install %s, want error", got.Status)
			}
			// The install is blocked until a human resolves it.
			if _, err := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true}); err == nil {
				t.Error("update should be refused")
			}
			if err := e.StartContainer("inst-gitlab"); err == nil {
				t.Error("start should be refused")
			}
			if _, err := e.Uninstall("inst-gitlab", nil, nil); err == nil {
				t.Error("uninstall should be refused")
			}
		})
	}
}

// After the replacement started with the data, a failure never restarts the
// old software.
func TestBuildBesideFailureAfterStartLeavesBothStopped(t *testing.T) {
	e, f, dir, guids := gitlabFixture(t)
	f.failExec = true
	snap, _ := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed {
		t.Fatalf("job %s", job.State)
	}
	newCT := job.CreatedCTID
	if !f.exists(108) || !f.exists(newCT) {
		t.Fatal("both containers must be kept")
	}
	if running(f, 108) || running(f, newCT) {
		t.Fatal("both containers must be stopped")
	}
	for i, name := range []string{"config", "data", "logs"} {
		if vol := volumeAt(f, newCT, []string{"mp0", "mp1", "mp2"}[i]); guidOf(f, vol) != guids[name] {
			t.Errorf("%s should stay in the new container, got %q", name, vol)
		}
	}
	if j := journalOf(t, dir, job.ID); j.Phase != bbPhaseNeedsAttention || !j.MayHaveWritten {
		t.Fatalf("journal %+v", j)
	}
	if got, _ := reopen(t, dir).GetInstall("inst-gitlab"); got.Status != "error" {
		t.Fatalf("install %s", got.Status)
	}
}

// With no data volumes and no writable bind mounts nothing is shared, so even
// a failure after the replacement started is rolled back.
func TestBuildBesideWithoutSharedDataRollsBackAfterStart(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.failExec = true
	f.addCT(150, true, map[string]string{"onboot": "1"})
	f.addCT(151, true, nil) // unrelated
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))

	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed || !strings.Contains(job.Error, "rolled back") {
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	if job.CreatedCTID <= 0 || f.exists(job.CreatedCTID) {
		t.Fatalf("replacement CT %d should have been created and removed", job.CreatedCTID)
	}
	if !running(f, 150) || f.cts[150].config["onboot"] != "1" {
		t.Fatal("the old container should run again")
	}
	if !f.exists(151) || !running(f, 151) {
		t.Fatal("unrelated container touched")
	}
	got, _ := reopen(t, dir).GetInstall("inst-hello")
	if got.Status != "running" || got.CTID != 150 {
		t.Fatalf("install = %s/CT %d", got.Status, got.CTID)
	}
}

func TestEditOnbootIsNotAppliedWhenRebuildIsRefused(t *testing.T) {
	e, f, dir, _ := gitlabFixture(t)
	f.snapshots[108] = []string{"keep"}
	off := false
	snap, err := e.EditInstall("inst-gitlab", EditRequest{OnBoot: &off, Cores: 4, AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatalf("EditInstall: %v", err)
	}
	if job := waitJob(t, e, snap.ID); job.State != StateFailed || !strings.Contains(job.Error, "snapshots") {
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	if got, _ := reopen(t, dir).GetInstall("inst-gitlab"); !got.OnBoot || got.Cores == 4 {
		t.Fatal("the install changed although the rebuild was refused")
	}
	if c := f.called("set "); len(c) != 0 {
		t.Fatalf("refused edit changed a config: %v", c)
	}
}

func TestEditOnbootIsSavedWithTheBuildBesideRebuild(t *testing.T) {
	e, f, dir, _ := gitlabFixture(t)
	off := false
	snap, _ := e.EditInstall("inst-gitlab", EditRequest{OnBoot: &off, AcknowledgeDataLoss: true})
	job := waitJob(t, e, snap.ID)
	if job.State != StateCompleted {
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	got, _ := reopen(t, dir).GetInstall("inst-gitlab")
	if got.OnBoot {
		t.Error("onboot should be off after the edit")
	}
	if v := f.cts[got.CTID].config["onboot"]; v == "1" {
		t.Error("the new container must not start at boot")
	}
}

// retireOld refuses an old container that someone started again, keeps the
// debt, and a later attempt (here: at the next start of the service) removes
// it once it is stopped.
func TestBuildBesideRetireWaitsForAStoppedOldContainer(t *testing.T) {
	e, f, dir, _ := gitlabFixture(t)
	snap, _ := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	job := waitJob(t, e, snap.ID)
	if job.State != StateCompleted {
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	// Simulate a commit whose retire could not run: put the old CT back and
	// reopen the journal as retire_pending.
	j := journalOf(t, dir, job.ID)
	f.addCT(108, true, map[string]string{"onboot": "0"})
	j.OldRootGUID = guidOf(f, volumeAt(f, 108, "rootfs"))
	j.Phase = bbPhaseRetirePending
	if err := e.store.PutRebuildJournal(j); err != nil {
		t.Fatal(err)
	}
	lg := func(string, string, ...interface{}) {}
	if err := e.retireOld(context.Background(), j, lg); err == nil {
		t.Fatal("a running old container must not be destroyed")
	}
	if !f.exists(108) {
		t.Fatal("old container destroyed while running")
	}
	f.mu.Lock()
	f.cts[108].running = false
	f.mu.Unlock()
	e.Close()
	newSafetyEngine(t, dir, f) // restart recovery retries the removal
	if f.exists(108) {
		t.Fatal("recovery should remove the stopped old container")
	}
	if j := journalOf(t, dir, job.ID); j.Phase != bbPhaseDone {
		t.Fatalf("journal %s", j.Phase)
	}
}

func TestRetireRefusesAnOldContainerThatStillHoldsData(t *testing.T) {
	e, f, _, _ := gitlabFixture(t)
	f.mu.Lock()
	f.cts[108].running = false
	f.mu.Unlock()
	j := &rebuildJournal{JobID: "j", InstallID: "inst-gitlab", Phase: bbPhaseRetirePending, OldCTID: 108, OldRootGUID: rootOf(f, 108),
		Volumes: []journalVolume{{Name: "data", GUID: guidOf(f, "fast-pool:subvol-108-disk-2"), Storage: "fast-pool"}}}
	if err := e.retireOld(context.Background(), j, func(string, string, ...interface{}) {}); err == nil {
		t.Fatal("must refuse to destroy a container that holds a preserved volume")
	}
	if !f.exists(108) || !f.volumeExists("fast-pool:subvol-108-disk-2") {
		t.Fatal("data destroyed")
	}
}

// Restart recovery of an interrupted rebuild: one volume already moved, the
// job still "running". The replacement must not be destroyed with the data
// in it; the volume goes back first.
func TestRestartDuringMovesRollsBack(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(108, false, map[string]string{
		"mp1": "fast-pool:subvol-108-disk-2,mp=/var/opt/gitlab",
		"mp2": "fast-pool:subvol-108-disk-3,mp=/var/log/gitlab",
	})
	f.addCT(200, false, map[string]string{"mp0": "fast-pool:subvol-200-disk-0,mp=/etc/gitlab"})
	dataGUID := guidOf(f, "fast-pool:subvol-200-disk-0")

	st, err := NewStore(dir + "/jobs.db")
	if err != nil {
		t.Fatal(err)
	}
	inst := gitlab3Install(108)
	inst.Node, inst.Pool, inst.Storage, inst.Bridge, inst.Status = "zeus", "appstore", "fast-pool", "vmbr0", "running"
	inst.CreatedAt = time.Now()
	if err := st.CreateInstall(inst); err != nil {
		t.Fatal(err)
	}
	job := &Job{ID: "job-x", Type: JobTypeUpdate, State: StateProvision, InstallID: inst.ID, AppID: "gitlab",
		CTID: 200, CreatedCTID: 200, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := st.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	j := &rebuildJournal{JobID: "job-x", InstallID: inst.ID, Phase: bbPhaseMoving, OldCTID: 108, NewCTID: 200,
		OldRootGUID: rootOf(f, 108), NewRootGUID: rootOf(f, 200),
		FenceRecorded: true, OldOnBoot: true, OldWasRunning: true, OldOnBootCleared: true,
		Volumes: []journalVolume{
			{Name: "config", OldKey: "mp0", NewKey: "mp0", Storage: "fast-pool", GUID: dataGUID,
				OrigVolumeID: "fast-pool:subvol-108-disk-1", VolumeID: "fast-pool:subvol-200-disk-0", Location: volAtNew},
			{Name: "data", OldKey: "mp1", NewKey: "mp1", Storage: "fast-pool", GUID: guidOf(f, "fast-pool:subvol-108-disk-2"),
				OrigVolumeID: "fast-pool:subvol-108-disk-2", VolumeID: "fast-pool:subvol-108-disk-2", Location: volAtOld},
			{Name: "logs", OldKey: "mp2", NewKey: "mp2", Storage: "fast-pool", GUID: guidOf(f, "fast-pool:subvol-108-disk-3"),
				OrigVolumeID: "fast-pool:subvol-108-disk-3", VolumeID: "fast-pool:subvol-108-disk-3", Location: volAtOld},
		}}
	if err := st.PutRebuildJournal(j); err != nil {
		t.Fatal(err)
	}
	st.Close()

	newSafetyEngine(t, dir, f)
	if f.exists(200) {
		t.Fatal("the replacement should be removed once it is empty")
	}
	back := volumeAt(f, 108, "mp0")
	if guidOf(f, back) != dataGUID {
		t.Fatalf("config volume not moved back: CT 108 mp0 = %q", back)
	}
	if !running(f, 108) || f.cts[108].config["onboot"] != "1" {
		t.Fatal("old container should run again with start-at-boot")
	}
	got, _ := reopen(t, dir).GetInstall("inst-gitlab")
	if got.MountPoints[0].VolumeID != back {
		t.Fatalf("install records %s, volume is %s", got.MountPoints[0].VolumeID, back)
	}
	if j := journalOf(t, dir, "job-x"); j.Phase != bbPhaseDone {
		t.Fatalf("journal %s", j.Phase)
	}
}

// A move whose task ID was never saved could still be running: stop for a
// human and destroy nothing.
func TestRestartWithAnUnconfirmedMoveStopsForAHuman(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(108, false, map[string]string{"mp0": "fast-pool:subvol-108-disk-1,mp=/etc/gitlab"})
	f.addCT(200, false, nil)
	st, _ := NewStore(dir + "/jobs.db")
	inst := gitlab3Install(108)
	inst.Node, inst.Pool, inst.Storage, inst.Bridge, inst.Status = "zeus", "appstore", "fast-pool", "vmbr0", "running"
	inst.CreatedAt = time.Now()
	st.CreateInstall(inst)
	st.CreateJob(&Job{ID: "job-y", Type: JobTypeUpdate, State: StateProvision, InstallID: inst.ID, AppID: "gitlab",
		CTID: 200, CreatedCTID: 200, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	st.PutRebuildJournal(&rebuildJournal{JobID: "job-y", InstallID: inst.ID, Phase: bbPhaseMoving, OldCTID: 108, NewCTID: 200,
		OldRootGUID: rootOf(f, 108), NewRootGUID: rootOf(f, 200),
		Volumes: []journalVolume{{Name: "config", OldKey: "mp0", NewKey: "mp0", Storage: "fast-pool",
			GUID: guidOf(f, "fast-pool:subvol-108-disk-1"), VolumeID: "fast-pool:subvol-108-disk-1", Location: volToNew}}})
	st.Close()

	newSafetyEngine(t, dir, f)
	if !f.exists(200) || !f.exists(108) {
		t.Fatal("nothing may be destroyed")
	}
	if j := journalOf(t, dir, "job-y"); j.Phase != bbPhaseNeedsAttention {
		t.Fatalf("journal %s", j.Phase)
	}
	if got, _ := reopen(t, dir).GetInstall("inst-gitlab"); got.Status != "error" {
		t.Fatalf("install %s", got.Status)
	}
}

// After the write boundary a restart never restarts the old software.
func TestRestartAfterTheWriteBoundaryStopsForAHuman(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(108, false, nil)
	f.addCT(200, true, map[string]string{"mp0": "fast-pool:subvol-200-disk-0,mp=/etc/gitlab"})
	st, _ := NewStore(dir + "/jobs.db")
	inst := gitlab3Install(108)
	inst.Node, inst.Pool, inst.Storage, inst.Bridge, inst.Status = "zeus", "appstore", "fast-pool", "vmbr0", "running"
	inst.CreatedAt = time.Now()
	st.CreateInstall(inst)
	st.CreateJob(&Job{ID: "job-z", Type: JobTypeUpdate, State: StateProvision, InstallID: inst.ID, AppID: "gitlab",
		CTID: 200, CreatedCTID: 200, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	st.PutRebuildJournal(&rebuildJournal{JobID: "job-z", InstallID: inst.ID, Phase: bbPhaseWritten, OldCTID: 108, NewCTID: 200,
		OldRootGUID: rootOf(f, 108), NewRootGUID: rootOf(f, 200),
		FenceRecorded: true, OldWasRunning: true, MayHaveWritten: true,
		Volumes: []journalVolume{{Name: "config", OldKey: "mp0", NewKey: "mp0", Storage: "fast-pool",
			GUID: guidOf(f, "fast-pool:subvol-200-disk-0"), VolumeID: "fast-pool:subvol-200-disk-0", Location: volAtNew}}})
	st.Close()

	newSafetyEngine(t, dir, f)
	if !f.exists(200) || running(f, 200) || running(f, 108) {
		t.Fatal("both containers must be kept and stopped")
	}
	if j := journalOf(t, dir, "job-z"); j.Phase != bbPhaseNeedsAttention {
		t.Fatalf("journal %s", j.Phase)
	}
}

// Even if the journal says every volume is back, rollback proves the
// replacement holds none of them before destroying it.
func TestRollbackDoesNotTrustTheJournalBeforeDestroying(t *testing.T) {
	e, f, _, _ := gitlabFixture(t)
	f.addCT(200, false, map[string]string{"mp0": "fast-pool:subvol-200-disk-0,mp=/etc/gitlab"})
	guid := guidOf(f, "fast-pool:subvol-200-disk-0")
	j := &rebuildJournal{JobID: "j", InstallID: "inst-gitlab", Phase: bbPhaseMoving, OldCTID: 108, NewCTID: 200,
		OldRootGUID: rootOf(f, 108), NewRootGUID: rootOf(f, 200),
		Volumes: []journalVolume{{Name: "config", OldKey: "mp0", NewKey: "mp0", Storage: "fast-pool", GUID: guid,
			VolumeID: "fast-pool:subvol-108-disk-1", Location: volAtOld}}} // stale: it is in CT 200
	if err := e.rollBack(context.Background(), j, func(string, string, ...interface{}) {}); err == nil {
		t.Fatal("rollback must refuse to destroy a container holding a preserved volume")
	}
	if !f.exists(200) || !f.volumeExists("fast-pool:subvol-200-disk-0") {
		t.Fatal("data destroyed")
	}
}

func nopLog(string, string, ...interface{}) {}

// Every operation that could start or destroy the old software is refused
// while a rebuild needs a human.
func TestUnfinishedRebuildBlocksEveryEntryPoint(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, false, nil)
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	inst := helloInstall(150)
	inst.Status = "error"
	seedInstall(t, e, inst)
	if err := e.store.PutRebuildJournal(&rebuildJournal{JobID: "blocked", InstallID: inst.ID, Phase: bbPhaseNeedsAttention,
		OldCTID: 150, MayHaveWritten: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.RestartContainer(context.Background(), inst.ID); err == nil {
		t.Error("restart should be refused")
	}
	if err := e.StartContainer(inst.ID); err == nil {
		t.Error("start should be refused")
	}
	if _, err := e.Reinstall(inst.ID, ReinstallRequest{AcknowledgeDataLoss: true}); err == nil {
		t.Error("reinstall should be refused")
	}
	snap, err := e.StartInstall(InstallRequest{AppID: "hello-world", ReplaceExisting: true, AcknowledgeDataLoss: true})
	if snap != nil {
		waitJob(t, e, snap.ID)
	}
	if err == nil || !strings.Contains(err.Error(), "unfinished") {
		t.Errorf("replace should be refused, got %v", err)
	}
	if !f.exists(150) || running(f, 150) || len(f.called("start ")) != 0 {
		t.Fatalf("the old container was touched: %v", f.called(""))
	}
}

// The old container is identified by the rebuild's tag and root disk, not
// by its ID and MAC, which a new container can reuse.
func TestRetireRefusesAReusedCTIDWithTheSameMAC(t *testing.T) {
	e, f, _, _ := gitlabFixture(t)
	mac := "net0"
	f.mu.Lock()
	f.cts[108].running = false
	f.cts[108].config[mac] = "name=eth0,hwaddr=AA:BB:CC:DD:EE:FF"
	f.mu.Unlock()
	j := &rebuildJournal{JobID: "j", InstallID: "inst-gitlab", Phase: bbPhaseRetirePending, OldCTID: 108,
		OldHWAddr: "AA:BB:CC:DD:EE:FF", OldRootGUID: guidOf(f, volumeAt(f, 108, "rootfs"))}
	// The old container goes; another, with the same MAC, is created
	// under its ID (a restore would also keep its tags).
	if err := f.Destroy(context.Background(), 108); err != nil {
		t.Fatal(err)
	}
	f.addCT(108, false, map[string]string{mac: "name=eth0,hwaddr=AA:BB:CC:DD:EE:FF",
		"mp0": "fast-pool:subvol-108-disk-7,mp=/unrelated"})
	if err := e.retireOld(context.Background(), j, nopLog); err == nil {
		t.Fatal("a different container under the old ID must not be destroyed")
	}
	if !f.exists(108) || !f.volumeExists("fast-pool:subvol-108-disk-7") {
		t.Fatal("unrelated container destroyed")
	}
}

// A destroy whose reply was lost may have worked; the ID can belong to
// another container by the retry, so the proof is repeated first.
type lostDestroyReply struct {
	*pveFake
	done bool
}

func (c *lostDestroyReply) Destroy(ctx context.Context, ctid int, keep ...bool) error {
	if ctid == 108 && !c.done {
		c.done = true
		if err := c.pveFake.Destroy(ctx, ctid, keep...); err != nil {
			return err
		}
		c.pveFake.addCT(108, false, map[string]string{"mp0": "fast-pool:subvol-108-disk-7,mp=/unrelated"})
		return errorString("connection reset")
	}
	return c.pveFake.Destroy(ctx, ctid, keep...)
}

func TestRetireProvesTheContainerAgainBeforeRetrying(t *testing.T) {
	e, f, _, _ := gitlabFixture(t)
	f.mu.Lock()
	f.cts[108].running = false
	for _, k := range []string{"mp0", "mp1", "mp2"} {
		delete(f.cts[108].config, k)
	}
	f.mu.Unlock()
	e.cm = &lostDestroyReply{pveFake: f}
	j := &rebuildJournal{JobID: "j", InstallID: "inst-gitlab", Phase: bbPhaseRetirePending, OldCTID: 108, OldRootGUID: rootOf(f, 108)}
	if err := e.retireOld(context.Background(), j, nopLog); err == nil {
		t.Fatal("the retry must not destroy the new container under the old ID")
	}
	if !f.exists(108) || !f.volumeExists("fast-pool:subvol-108-disk-7") {
		t.Fatal("unrelated container destroyed by the retry")
	}
}

// A rollback that cannot record the volumes' new names keeps its journal
// open instead of finishing with an install that names missing volumes.
func TestRollbackThatCannotRecordTheNewNamesStaysOpen(t *testing.T) {
	e, f, _, _ := gitlabFixture(t)
	f.mu.Lock()
	f.cts[108].running = false
	f.mu.Unlock()
	f.addCT(200, false, nil)
	v := "fast-pool:subvol-108-disk-1"
	guid := guidOf(f, v)
	upid, err := f.StartMoveVolume(context.Background(), VolumeMove{FromCTID: 108, FromKey: "mp0", ToCTID: 200, ToKey: "mp0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WaitTask(context.Background(), upid); err != nil {
		t.Fatal(err)
	}
	j := &rebuildJournal{JobID: "j", InstallID: "inst-gitlab", Phase: bbPhaseMoving, OldCTID: 108, NewCTID: 200,
		OldRootGUID: rootOf(f, 108), NewRootGUID: rootOf(f, 200),
		Volumes: []journalVolume{{Name: "config", OldKey: "mp0", NewKey: "mp0", Storage: "fast-pool", GUID: guid,
			OrigVolumeID: v, VolumeID: volumeAt(f, 200, "mp0"), Location: volAtNew}}}
	if err := e.store.PutRebuildJournal(j); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`CREATE TRIGGER block_install BEFORE UPDATE ON installs BEGIN SELECT RAISE(FAIL, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if err := e.rollBack(context.Background(), j, nopLog); err == nil {
		t.Fatal("rollback reported success without recording the new names")
	}
	disk, _ := e.store.GetRebuildJournal("j")
	if disk.Phase == bbPhaseDone || disk.Phase == bbPhaseRestoring {
		t.Fatalf("journal %s; the rollback is not recorded", disk.Phase)
	}
	if running(f, 108) {
		t.Fatal("the old container must not be started before the rollback is recorded")
	}
	back := volumeAt(f, 108, "mp0")
	if guidOf(f, back) != guid || disk.Volumes[0].VolumeID != back {
		t.Fatalf("the journal must name the volume's actual name %s, has %+v", back, disk.Volumes[0])
	}
}

// A committed replacement whose start-at-boot could not be set keeps that
// as debt, and the debt is settled later.
func TestCommittedStartAtBootIsRetried(t *testing.T) {
	e, f, dir, _ := gitlabFixture(t)
	f.updateErr = map[int]error{}
	var newCT int
	f.onCreate = func(ctid int) { newCT = ctid; f.updateErr[ctid] = errorString("lock timeout") }
	snap, _ := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	job := waitJob(t, e, snap.ID)
	if job.State != StateCompleted {
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	j := journalOf(t, dir, job.ID)
	if j.Phase != bbPhaseRetirePending || !j.ActivatePending {
		t.Fatalf("journal %s activate=%v, want the activation kept as debt", j.Phase, j.ActivatePending)
	}
	if !f.exists(108) {
		t.Fatal("the old container is removed only after the new one is activated")
	}
	f.mu.Lock()
	delete(f.updateErr, newCT)
	f.mu.Unlock()
	e.Close()
	newSafetyEngine(t, dir, f)
	if v := f.cts[newCT].config["onboot"]; v != "1" {
		t.Errorf("start-at-boot not applied at recovery: %q", v)
	}
	if f.exists(108) {
		t.Error("the old container should be removed once the new one is activated")
	}
	if j := journalOf(t, dir, job.ID); j.Phase != bbPhaseDone {
		t.Errorf("journal %s", j.Phase)
	}
}

// Create is sent only once the allocated ID is recorded where restart
// recovery looks for it.
func TestCreateWaitsForTheCandidateIDToBeRecorded(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, nil)
	e := newSafetyEngine(t, t.TempDir(), f)
	seedInstall(t, e, helloInstall(150))
	if _, err := e.store.db.Exec(`CREATE TRIGGER no_candidate BEFORE UPDATE ON jobs WHEN NEW.ctid > 0 AND NEW.created_ctid = 0 BEGIN SELECT RAISE(FAIL, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatal(err)
	}
	if job := waitJob(t, e, snap.ID); job.State != StateFailed {
		t.Fatalf("job %s", job.State)
	}
	if c := f.called("create "); len(c) != 0 {
		t.Fatalf("Create was sent without a recorded candidate: %v", c)
	}
	if !running(f, 150) {
		t.Fatal("the old container should be untouched")
	}
}

// After a restart, a replacement whose create was never confirmed is
// reported, not removed: nothing proves it is the rebuild's.
func TestRestartLeavesAnUnconfirmedCandidate(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(150, true, map[string]string{"onboot": "1"})
	f.addCT(200, false, nil)
	st, _ := NewStore(dir + "/jobs.db")
	inst := helloInstall(150)
	inst.Node, inst.Pool, inst.Storage, inst.Bridge, inst.Status = "zeus", "appstore", "fast-pool", "vmbr0", "running"
	inst.CreatedAt = time.Now()
	st.CreateInstall(inst)
	st.CreateJob(&Job{ID: "job-c", Type: JobTypeUpdate, State: StateCreateContainer, InstallID: inst.ID, AppID: "hello-world",
		CTID: 200, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	st.PutRebuildJournal(&rebuildJournal{JobID: "job-c", InstallID: inst.ID, Phase: bbPhasePrepared, OldCTID: 150,
		OldRootGUID: rootOf(f, 150), CandidateCTID: 200})
	st.Close()

	newSafetyEngine(t, dir, f)
	if !f.exists(200) {
		t.Error("an unconfirmed candidate must not be destroyed")
	}
	if !running(f, 150) {
		t.Error("the old container was not fenced and must keep running")
	}
	if j := journalOf(t, dir, "job-c"); j.Phase != bbPhaseDone {
		t.Errorf("journal %s", j.Phase)
	}
}

// A cancel accepted while the replacement is being finished stops the
// commit; the old container is not removed.
type cancelDuringOutputs struct {
	*pveFake
	e     *Engine
	fired bool
}

func (c *cancelDuringOutputs) GetIP(ctid int) (string, error) {
	if !c.fired {
		jobs, _ := c.e.store.ListJobs()
		for _, j := range jobs {
			if j.State == StateCollectOutputs {
				c.fired = true
				if err := c.e.CancelJob(j.ID); err != nil {
					return "", err
				}
			}
		}
	}
	return c.pveFake.GetIP(ctid)
}

func TestCancelAcceptedBeforeTheCommitIsHonoured(t *testing.T) {
	e, f, _, _ := gitlabFixture(t)
	cm := &cancelDuringOutputs{pveFake: f, e: e}
	e.cm = cm
	snap, _ := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	job := waitJob(t, e, snap.ID)
	if !cm.fired {
		t.Fatal("never reached output collection")
	}
	if job.State != StateCancelled {
		t.Fatalf("job %s, want cancelled", job.State)
	}
	if !f.exists(108) {
		t.Fatal("old container removed after an accepted cancel")
	}
}

// Read-only bind mounts are not re-owned: chown would change the host
// folder even though the container cannot write to it.
func TestReadOnlyBindMountsAreNotReowned(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, map[string]string{"unprivileged": "1"})
	e := newSafetyEngine(t, t.TempDir(), f)
	inst := helloInstall(150)
	inst.Unprivileged = true
	inst.MountPoints = []MountPoint{{Index: 0, Name: "ro", Type: "bind", HostPath: "/srv/ro", MountPath: "/data", ReadOnly: true}}
	seedInstall(t, e, inst)
	var got []MountPointOption
	saved := chownBindMounts
	t.Cleanup(func() { chownBindMounts = saved })
	chownBindMounts = func(mps []MountPointOption, info, warn func(string, ...interface{})) error {
		got = append(got, mps...)
		return nil
	}
	ictx := &installContext{ctx: context.Background(), engine: e, job: &Job{Unprivileged: true, MountPoints: inst.MountPoints}}
	if err := e.reownBindMounts(ictx); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("read-only bind mounts were re-owned: %+v", got)
	}
}

// Preflight compares the live mounts and the new version's volume layout
// with the record.
func TestPreflightRefusesChangedMountsAndLayouts(t *testing.T) {
	for _, tc := range []string{"live path", "live read-only", "all volumes removed", "size", "order", "becomes bind"} {
		t.Run(tc, func(t *testing.T) {
			e, f, _, _ := gitlabFixture(t)
			inst, _ := e.store.GetInstall("inst-gitlab")
			base, _ := e.catalog.Get("gitlab")
			app := *base
			app.Volumes = append([]catalog.VolumeSpec(nil), base.Volumes...)
			switch tc {
			case "live path":
				f.cts[108].config["mp0"] = "fast-pool:subvol-108-disk-1,mp=/wrong,size=1G"
			case "live read-only":
				f.cts[108].config["mp0"] = "fast-pool:subvol-108-disk-1,mp=/etc/gitlab,size=1G,ro=1"
			case "all volumes removed":
				app.Volumes = nil
			case "size":
				app.Volumes[0].SizeGB = 999
			case "order":
				app.Volumes[0], app.Volumes[1] = app.Volumes[1], app.Volumes[0]
			case "becomes bind":
				app.Volumes[2].Type = "bind"
			}
			job := e.newUpdateJob(inst, &app, ReinstallRequest{})
			if _, err := e.buildBesidePreflight(context.Background(), inst, job, &app, nopLog); err == nil {
				t.Errorf("preflight accepted: %s", tc)
			}
		})
	}
	// Unchanged passes.
	e, _, _, _ := gitlabFixture(t)
	inst, _ := e.store.GetInstall("inst-gitlab")
	app, _ := e.catalog.Get("gitlab")
	if _, err := e.buildBesidePreflight(context.Background(), inst, e.newUpdateJob(inst, app, ReinstallRequest{}), app, nopLog); err != nil {
		t.Fatalf("unchanged layout refused: %v", err)
	}
}

// A configuration failure right after the replacement was created goes
// through the proven rollback: a lost destroy reply is not retried against
// a container that took the ID meanwhile.
type configFailsDestroyReplyLost struct {
	*pveFake
	lost bool
}

func (c *configFailsDestroyReplyLost) AppendLXCConfig(ctid int, lines []string) error {
	return errorString("config write failed")
}

func (c *configFailsDestroyReplyLost) Destroy(ctx context.Context, ctid int, keep ...bool) error {
	if ctid == 200 && !c.lost {
		c.lost = true
		if err := c.pveFake.Destroy(ctx, ctid, keep...); err != nil {
			return err
		}
		c.addCT(ctid, false, map[string]string{"mp0": "fast-pool:subvol-200-disk-7,mp=/unrelated"})
		return errorString("connection reset")
	}
	return c.pveFake.Destroy(ctx, ctid, keep...)
}

func TestEarlyFailureCleanupIsProvenToo(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, true, map[string]string{"onboot": "1"})
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))
	app, _ := e.catalog.Get("hello-world")
	saved := app.LXC.ExtraConfig
	t.Cleanup(func() { app.LXC.ExtraConfig = saved })
	app.LXC.ExtraConfig = []string{"lxc.cgroup2.devices.allow: c 10:200 rwm"}
	cm := &configFailsDestroyReplyLost{pveFake: f}
	e.cm = cm
	snap, err := e.Update("inst-hello", ReinstallRequest{AcknowledgeDataLoss: true})
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, e, snap.ID)
	if job.CreatedCTID != 200 || !cm.lost {
		t.Fatalf("did not reach the cleanup: created %d", job.CreatedCTID)
	}
	if !f.exists(200) || !f.volumeExists("fast-pool:subvol-200-disk-7") {
		t.Fatal("cleanup destroyed a container that reused the ID")
	}
	if !running(f, 150) {
		t.Fatal("the old container was never touched and must keep running")
	}
}

// A rebuild needs ZFS for the new root disk, because that is how it later
// proves which container is which.
func TestBuildBesideRefusesARootDiskWithoutIdentity(t *testing.T) {
	e, f, _, _ := gitlabFixture(t)
	f.storType = map[string]string{"fast-pool": "lvmthin"}
	snap, _ := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	job := waitJob(t, e, snap.ID)
	if job.State != StateFailed || !strings.Contains(job.Error, "ZFS") {
		t.Fatalf("job %s: %s", job.State, job.Error)
	}
	if len(f.called("create ")) != 0 {
		t.Fatal("refused rebuild created a container")
	}
}

// restoringJournal is a rolled-back rebuild of gitlabFixture's CT 108 that
// still has to restart it.
func restoringJournal(f *pveFake) *rebuildJournal {
	j := &rebuildJournal{JobID: "j", InstallID: "inst-gitlab", Phase: bbPhaseRestoring, OldCTID: 108,
		OldRootGUID: rootOf(f, 108), FenceRecorded: true, OldOnBoot: true, OldWasRunning: true, OldOnBootCleared: true}
	for i, name := range []string{"config", "data", "logs"} {
		key := []string{"mp0", "mp1", "mp2"}[i]
		vol := volumeAt(f, 108, key)
		j.Volumes = append(j.Volumes, journalVolume{Name: name, OldKey: key, NewKey: key, Storage: "fast-pool",
			GUID: guidOf(f, vol), OrigVolumeID: vol, VolumeID: vol, Location: volAtOld})
	}
	return j
}

// Restoring touches only the proven old container.
func TestRestoreRefusesAReusedCTID(t *testing.T) {
	e, f, dir, _ := gitlabFixture(t)
	f.mu.Lock()
	f.cts[108].running = false
	f.cts[108].config["onboot"] = "0"
	f.mu.Unlock()
	j := restoringJournal(f)
	if err := e.store.PutRebuildJournal(j); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(context.Background(), 108); err != nil {
		t.Fatal(err)
	}
	f.addCT(108, false, map[string]string{"onboot": "0"})
	e.Close()
	newSafetyEngine(t, dir, f)
	if running(f, 108) || f.cts[108].config["onboot"] != "0" || len(f.called("set 108")) != 0 {
		t.Fatalf("a different container under the old ID was changed or started: %v", f.called(""))
	}
	if j := journalOf(t, dir, "j"); j.Phase != bbPhaseNeedsAttention {
		t.Fatalf("journal %s; a different container under the old ID is for a human", j.Phase)
	}
}

// A restore that fails stays open and is retried until the old container
// runs with its start-at-boot again.
func TestRestoreFailureIsRetried(t *testing.T) {
	for _, fault := range []string{"settings", "start"} {
		t.Run(fault, func(t *testing.T) {
			e, f, dir, _ := gitlabFixture(t)
			f.mu.Lock()
			f.cts[108].running = false
			f.cts[108].config["onboot"] = "0"
			f.mu.Unlock()
			j := restoringJournal(f)
			if err := e.store.PutRebuildJournal(j); err != nil {
				t.Fatal(err)
			}
			if fault == "settings" {
				f.updateErr = map[int]error{108: errorString("lock timeout")}
			} else {
				f.startErr = map[int]error{108: errorString("start failed")}
			}
			err := e.rollBack(context.Background(), j, nopLog)
			if !errors.Is(err, errRestorePending) {
				t.Fatalf("rollBack = %v, want a pending restore", err)
			}
			if j := journalOf(t, dir, "j"); j.Phase != bbPhaseRestoring {
				t.Fatalf("journal %s", j.Phase)
			}
			f.mu.Lock()
			f.updateErr, f.startErr = nil, nil
			f.mu.Unlock()
			e.Close()
			newSafetyEngine(t, dir, f)
			if !running(f, 108) || f.cts[108].config["onboot"] != "1" {
				t.Fatal("the retry should restart the old container with start-at-boot")
			}
			if j := journalOf(t, dir, "j"); j.Phase != bbPhaseDone {
				t.Fatalf("journal %s", j.Phase)
			}
		})
	}
}

// A start-at-boot change saved after the commit wins over the rebuild's.
func TestActivationAppliesTheLatestStartAtBoot(t *testing.T) {
	e, f, dir, _ := gitlabFixture(t)
	f.updateErr = map[int]error{}
	var newCT int
	f.onCreate = func(ctid int) { newCT = ctid; f.updateErr[ctid] = errorString("lock timeout") }
	snap, _ := e.Update("inst-gitlab", ReinstallRequest{AcknowledgeDataLoss: true})
	job := waitJob(t, e, snap.ID)
	if job.State != StateCompleted || !journalOf(t, dir, job.ID).ActivatePending {
		t.Fatalf("job %s, want completed with the activation pending", job.State)
	}
	f.mu.Lock()
	delete(f.updateErr, newCT)
	f.mu.Unlock()
	off := false
	if _, err := e.ReconfigureInstall("inst-gitlab", ReconfigureRequest{OnBoot: &off}); err != nil {
		t.Fatalf("reconfigure: %v", err)
	}
	e.Close()
	newSafetyEngine(t, dir, f)
	if v := f.cts[newCT].config["onboot"]; v == "1" {
		t.Fatalf("the activation overwrote the later setting: onboot=%q", v)
	}
	if got, _ := reopen(t, dir).GetInstall("inst-gitlab"); got.OnBoot {
		t.Fatal("install onboot changed")
	}
}

// Without data volumes only the root disk proves which container it is.
func TestRestoreWithoutVolumesRefusesAReusedCTID(t *testing.T) {
	f := newPVEFake()
	f.addCT(150, false, map[string]string{"onboot": "0"})
	dir := t.TempDir()
	e := newSafetyEngine(t, dir, f)
	seedInstall(t, e, helloInstall(150))
	if err := e.store.PutRebuildJournal(&rebuildJournal{JobID: "j", InstallID: "inst-hello", Phase: bbPhaseRestoring, OldCTID: 150,
		OldRootGUID: rootOf(f, 150), FenceRecorded: true, OldOnBoot: true, OldWasRunning: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(context.Background(), 150); err != nil {
		t.Fatal(err)
	}
	f.addCT(150, false, map[string]string{"onboot": "0"})
	e.Close()
	e = newSafetyEngine(t, dir, f)
	if running(f, 150) || f.cts[150].config["onboot"] != "0" {
		t.Fatal("a different container under the old ID was changed or started")
	}
	// Nor through the API.
	if err := e.StartContainer("inst-hello"); err == nil {
		t.Error("start should be refused")
	}
	if err := e.RestartContainer(context.Background(), "inst-hello"); err == nil {
		t.Error("restart should be refused")
	}
	if running(f, 150) {
		t.Fatal("the API started a container that is not the install's")
	}
}

// Stopping for a human stops only containers proven to be the rebuild's.
func TestStopForAHumanLeavesAReusedCTIDRunning(t *testing.T) {
	dir := t.TempDir()
	f := newPVEFake()
	f.addCT(108, false, nil)
	f.addCT(200, true, nil)
	newRoot := rootOf(f, 200)
	if err := f.Destroy(context.Background(), 200); err != nil {
		t.Fatal(err)
	}
	f.addCT(200, true, nil) // someone else's container under the same ID
	st, _ := NewStore(dir + "/jobs.db")
	inst := gitlab3Install(108)
	inst.Node, inst.Pool, inst.Storage, inst.Bridge, inst.Status = "zeus", "appstore", "fast-pool", "vmbr0", "running"
	inst.CreatedAt = time.Now()
	st.CreateInstall(inst)
	st.PutRebuildJournal(&rebuildJournal{JobID: "job-w", InstallID: inst.ID, Phase: bbPhaseWritten, OldCTID: 108, NewCTID: 200,
		OldRootGUID: rootOf(f, 108), NewRootGUID: newRoot, FenceRecorded: true, MayHaveWritten: true})
	st.Close()

	newSafetyEngine(t, dir, f)
	if !running(f, 200) {
		t.Fatal("an unrelated container was stopped")
	}
	if j := journalOf(t, dir, "job-w"); j.Phase != bbPhaseNeedsAttention {
		t.Fatalf("journal %s", j.Phase)
	}
}

// A pending restore is settled before another operation on the install,
// so the operation's settings win: a later Reconfigure or Stop is not
// undone by the restore.
func TestOperationsDuringAPendingRestoreWin(t *testing.T) {
	t.Run("reconfigure", func(t *testing.T) {
		e, f, dir, _ := gitlabFixture(t)
		f.mu.Lock()
		f.cts[108].running = false
		f.cts[108].config["onboot"] = "0"
		f.mu.Unlock()
		if err := e.store.PutRebuildJournal(restoringJournal(f)); err != nil {
			t.Fatal(err)
		}
		off := false
		if _, err := e.ReconfigureInstall("inst-gitlab", ReconfigureRequest{OnBoot: &off}); err != nil {
			t.Fatalf("reconfigure: %v", err)
		}
		if j := journalOf(t, dir, "j"); j.Phase != bbPhaseDone {
			t.Fatalf("journal %s; the restore should be settled first", j.Phase)
		}
		e.Close()
		newSafetyEngine(t, dir, f)
		if f.cts[108].config["onboot"] == "1" {
			t.Fatal("the restore overwrote the later start-at-boot setting")
		}
	})
	t.Run("stop", func(t *testing.T) {
		e, f, dir, _ := gitlabFixture(t)
		f.mu.Lock()
		f.cts[108].running = false
		f.mu.Unlock()
		f.startErr = map[int]error{108: errorString("start failed")}
		if err := e.store.PutRebuildJournal(restoringJournal(f)); err != nil {
			t.Fatal(err)
		}
		if err := e.StopContainer("inst-gitlab"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		f.mu.Lock()
		f.startErr = nil
		f.mu.Unlock()
		e.Close()
		newSafetyEngine(t, dir, f)
		if running(f, 108) {
			t.Fatal("the restore started a container the user stopped")
		}
		if j := journalOf(t, dir, "j"); j.Phase != bbPhaseDone {
			t.Fatalf("journal %s", j.Phase)
		}
	})
}

// PVE applies pending changes when it starts a container, so a restore
// checks the pending view too: a queued detach of a data volume stops it.
func TestRestoreRefusesAPendingVolumeChange(t *testing.T) {
	e, f, dir, _ := gitlabFixture(t)
	f.mu.Lock()
	f.cts[108].running = false
	f.mu.Unlock()
	j := restoringJournal(f)
	f.mu.Lock()
	f.cts[108].pendingDelete["mp1"] = true
	f.mu.Unlock()
	err := e.rollBack(context.Background(), j, nopLog)
	if err == nil || !errors.Is(err, errAmbiguous) {
		t.Fatalf("rollBack = %v, want a refusal for a human", err)
	}
	if len(f.called("start 108")) != 0 || len(f.called("set 108")) != 0 {
		t.Fatalf("the restore changed or started CT 108: %v", f.called(""))
	}
	_ = dir
}
