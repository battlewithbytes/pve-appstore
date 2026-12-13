package engine

import (
	"context"
	"strings"
	"testing"
)

// The fake's move_volume model is what the build-beside tests rely on, so
// check it against the PVE behaviour it claims to model.

func moveFixture() *pveFake {
	f := newPVEFake()
	f.addCT(150, false, map[string]string{"mp0": "fast-pool:subvol-150-disk-1,mp=/data,size=8G",
		"mp1": "/host/path,mp=/bind"})
	f.addCT(200, false, map[string]string{"mp2": "fast-pool:subvol-200-disk-3,mp=/x"})
	return f
}

func cfgEntry(t *testing.T, f *pveFake, ctid int, key string) string {
	t.Helper()
	cfg, err := f.GetConfigCurrent(context.Background(), ctid)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := cfg[key].(string)
	return s
}

func TestFakeMoveVolumeKeepsTheDataAndItsIdentity(t *testing.T) {
	f := moveFixture()
	ctx := context.Background()
	before, err := f.VolumeIdentity(ctx, "fast-pool:subvol-150-disk-1")
	if err != nil {
		t.Fatal(err)
	}
	src, _ := f.GetConfigCurrent(ctx, 150)
	dst, _ := f.GetConfigCurrent(ctx, 200)
	upid, err := f.StartMoveVolume(ctx, VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0",
		FromDigest: src["digest"].(string), ToDigest: dst["digest"].(string)})
	if err != nil || upid == "" {
		t.Fatalf("move: %q %v", upid, err)
	}
	if err := f.WaitTask(ctx, upid); err != nil {
		t.Fatal(err)
	}
	if st, err := f.TaskStatus(ctx, upid); err != nil || !st.Succeeded() {
		t.Fatalf("task status %+v %v", st, err)
	}
	vol, opts, _ := strings.Cut(cfgEntry(t, f, 200, "mp0"), ",")
	if vol != "fast-pool:subvol-200-disk-0" || opts != "mp=/data,size=8G" {
		t.Fatalf("target mp0 = %q,%q", vol, opts)
	}
	after, err := f.VolumeIdentity(ctx, vol)
	if err != nil || after.GUID != before.GUID {
		t.Fatalf("identity after move = %+v, %v; want guid %s", after, err, before.GUID)
	}
	if cfgEntry(t, f, 150, "mp0") != "" {
		t.Error("source still has mp0")
	}
	// The source no longer owns it, so retiring the source keeps the data.
	if err := f.Destroy(ctx, 150); err != nil {
		t.Fatal(err)
	}
	if !f.volumeExists(vol) {
		t.Fatal("destroying the old CT freed the moved volume")
	}
	if err := f.Destroy(ctx, 200); err != nil {
		t.Fatal(err)
	}
	if f.volumeExists(vol) {
		t.Fatal("destroying the new CT should free the volume it owns")
	}
}

func TestFakeMoveVolumeRefusesLikePVE(t *testing.T) {
	ctx := context.Background()
	mv := func(from, to string, target int) VolumeMove {
		return VolumeMove{FromCTID: 150, FromKey: from, ToCTID: target, ToKey: to}
	}
	cases := map[string]struct {
		mv     VolumeMove
		before func(f *pveFake)
	}{
		"running source":   {mv("mp0", "mp0", 200), func(f *pveFake) { f.cts[150].running = true }},
		"taken target key": {mv("mp0", "mp2", 200), nil},
		"bind mount":       {mv("mp1", "mp1", 200), nil},
		"missing key":      {mv("mp5", "mp5", 200), nil},
		"stale digest":     {VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0", FromDigest: "old"}, nil},
		"stale target":     {VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0", ToDigest: "old"}, nil},
		"no target":        {mv("mp0", "mp0", 999), nil},
		"same CT":          {mv("mp0", "mp3", 150), nil},
		"rootfs":           {mv("rootfs", "mp0", 200), nil},
		"unused":           {mv("mp0", "unused0", 200), nil},
		"odd key":          {mv("mp0", "mp0x", 200), nil},
		"locked source":    {mv("mp0", "mp0", 200), func(f *pveFake) { f.cts[150].config["lock"] = "backup" }},
		"locked target":    {mv("mp0", "mp0", 200), func(f *pveFake) { f.cts[200].config["lock"] = "create" }},
		"template":         {mv("mp0", "mp0", 200), func(f *pveFake) { f.cts[200].config["template"] = "1" }},
		"snapshot uses it": {mv("mp0", "mp0", 200), func(f *pveFake) { f.snapshotVolumes[150] = []string{"fast-pool:subvol-150-disk-1"} }},
		"injected":         {mv("mp0", "mp0", 200), func(f *pveFake) { f.moveFault = func(VolumeMove) string { return moveRefused } }},
	}
	for name, c := range cases {
		f := moveFixture()
		if c.before != nil {
			c.before(f)
		}
		if upid, err := f.StartMoveVolume(ctx, c.mv); err == nil || upid != "" {
			t.Errorf("%s: want refusal, got %q %v", name, upid, err)
		}
		if !f.volumeExists("fast-pool:subvol-150-disk-1") || cfgEntry(t, f, 150, "mp0") == "" {
			t.Errorf("%s: a refused move changed something", name)
		}
	}
}

// Each fault point leaves the state PVE would leave at that step, and the
// volume can always be found again by its guid.
func TestFakeMoveVolumeFaultPoints(t *testing.T) {
	ctx := context.Background()
	const oldVol, newVol = "fast-pool:subvol-150-disk-1", "fast-pool:subvol-200-disk-0"
	cases := []struct {
		fault                   string
		wantVol, srcKey, dstKey string // where the volume is; config entries left
		startErr, taskSucceeded bool
	}{
		{moveFailRename, oldVol, oldVol, "", false, false},
		{moveFailAfterRename, newVol, oldVol, "", false, false},
		{moveFailAfterSource, newVol, "", "", false, false},
		{moveFailAfterTarget, newVol, "", newVol, false, false},
		{moveLostResponse, newVol, "", newVol, true, true},
	}
	for _, c := range cases {
		f := moveFixture()
		guid := f.guids[oldVol]
		f.moveFault = func(VolumeMove) string { return c.fault }
		upid, err := f.StartMoveVolume(ctx, VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0"})
		if (err != nil) != c.startErr {
			t.Errorf("%s: start err = %v", c.fault, err)
		}
		if !c.startErr {
			if st, _ := f.TaskStatus(ctx, upid); st == nil || st.Running || st.Succeeded() != c.taskSucceeded {
				t.Errorf("%s: task state %+v", c.fault, st)
			}
			if err := f.WaitTask(ctx, upid); err == nil {
				t.Errorf("%s: WaitTask should report the failure", c.fault)
			}
		}
		found, _ := f.FindVolumesByGUID(ctx, "fast-pool", guid)
		if len(found) != 1 || found[0].VolumeID != c.wantVol {
			t.Errorf("%s: found by guid %+v, want %s", c.fault, found, c.wantVol)
		}
		if got := strings.SplitN(cfgEntry(t, f, 150, "mp0"), ",", 2)[0]; got != c.srcKey {
			t.Errorf("%s: source mp0 = %q, want %q", c.fault, got, c.srcKey)
		}
		if got := strings.SplitN(cfgEntry(t, f, 200, "mp0"), ",", 2)[0]; got != c.dstKey {
			t.Errorf("%s: target mp0 = %q, want %q", c.fault, got, c.dstKey)
		}
	}
}

func TestFakeMoveVolumeTaskCanOutliveTheCaller(t *testing.T) {
	ctx := context.Background()
	f := moveFixture()
	f.moveFault = func(VolumeMove) string { return moveKeepRunning }
	upid, err := f.StartMoveVolume(ctx, VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0"})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := f.TaskStatus(ctx, upid); !st.Running {
		t.Fatal("task should still be running")
	}
	if err := f.WaitTask(ctx, upid); err == nil {
		t.Fatal("WaitTask must not report success while the task runs")
	}
	if cfgEntry(t, f, 150, "mp0") == "" {
		t.Fatal("nothing should have moved yet")
	}
	f.finishTasks()
	if st, _ := f.TaskStatus(ctx, upid); !st.Succeeded() {
		t.Fatalf("task after finish: %+v", st)
	}
	if !strings.HasPrefix(cfgEntry(t, f, 200, "mp0"), "fast-pool:subvol-200-disk-0,") {
		t.Fatal("finished task should have moved the volume")
	}
	if _, err := f.TaskStatus(ctx, "UPID:zeus:unknown"); err == nil {
		t.Error("an unknown task must be an error, not a state")
	}
}

func TestFakeMoveVolumeToARunningTargetGoesToPending(t *testing.T) {
	ctx := context.Background()
	f := moveFixture()
	f.cts[200].running = true
	upid, err := f.StartMoveVolume(ctx, VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0"})
	if err != nil || f.WaitTask(ctx, upid) != nil {
		t.Fatalf("move: %v", err)
	}
	if cfgEntry(t, f, 200, "mp0") != "" {
		t.Error("a running target's applied config must not show the mount yet")
	}
	if cfg, _ := f.GetConfig(ctx, 200); cfg["mp0"] == nil {
		t.Error("the mount should be pending on the running target")
	}
}

func TestFakeHAAndSnapshots(t *testing.T) {
	ctx := context.Background()
	f := moveFixture()
	f.ha[150] = true
	f.snapshots[150] = []string{"before-upgrade"}
	if ha, err := f.IsHAManaged(ctx, 150); err != nil || !ha {
		t.Errorf("IsHAManaged(150) = %v, %v", ha, err)
	}
	if ha, err := f.IsHAManaged(ctx, 200); err != nil || ha {
		t.Errorf("IsHAManaged(200) = %v, %v", ha, err)
	}
	if s, err := f.ListSnapshots(ctx, 150); err != nil || len(s) != 1 {
		t.Errorf("ListSnapshots(150) = %v, %v", s, err)
	}
	if _, err := f.ListSnapshots(ctx, 999); err == nil {
		t.Error("ListSnapshots of a missing CT should fail")
	}
}

// PVE checks again inside the task, under both config locks, so a change
// made while the task waited fails it before anything is renamed.
func TestFakeQueuedMoveRechecksInsideTheTask(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(f *pveFake){
		"source config changed": func(f *pveFake) { f.cts[150].config["memory"] = "1024" },
		"target config changed": func(f *pveFake) { f.cts[200].config["memory"] = "1024" },
		"source started":        func(f *pveFake) { f.cts[150].running = true },
		"snapshot uses it":      func(f *pveFake) { f.snapshotVolumes[150] = []string{"fast-pool:subvol-150-disk-1"} },
		"target key taken":      func(f *pveFake) { f.cts[200].config["mp0"] = "fast-pool:subvol-200-disk-5,mp=/y" },
		"source locked":         func(f *pveFake) { f.cts[150].config["lock"] = "backup" },
		"target destroyed":      func(f *pveFake) { delete(f.cts, 200) },
		"source destroyed":      func(f *pveFake) { delete(f.cts, 150) },
	}
	for name, change := range cases {
		f := moveFixture()
		f.moveFault = func(VolumeMove) string { return moveKeepRunning }
		src, _ := f.GetConfigCurrent(ctx, 150)
		dst, _ := f.GetConfigCurrent(ctx, 200)
		upid, err := f.StartMoveVolume(ctx, VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0",
			FromDigest: src["digest"].(string), ToDigest: dst["digest"].(string)})
		if err != nil || upid == "" {
			t.Fatalf("%s: submit: %q %v", name, upid, err)
		}
		f.mu.Lock()
		change(f)
		f.mu.Unlock()
		f.finishTasks()
		st, err := f.TaskStatus(ctx, upid)
		if err != nil || st.Running || st.Succeeded() {
			t.Errorf("%s: task %+v %v; want a failed task", name, st, err)
		}
		if !f.volumeExists("fast-pool:subvol-150-disk-1") {
			t.Errorf("%s: the volume was renamed", name)
		}
		if f.volumeExists("fast-pool:subvol-200-disk-0") {
			t.Errorf("%s: a target volume appeared", name)
		}
	}
}
