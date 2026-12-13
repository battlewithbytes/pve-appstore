package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The fake's move_volume model is what the build-beside tests rely on, so
// check it against the PVE behaviour it claims to model.
func TestFakeMoveVolumeKeepsTheDataAndItsIdentity(t *testing.T) {
	f := newPVEFake()
	ctx := context.Background()
	f.addCT(150, false, map[string]string{"mp0": "fast-pool:subvol-150-disk-1,mp=/data,size=8G"})
	f.addCT(200, false, nil)
	before, err := f.VolumeIdentity(ctx, "fast-pool:subvol-150-disk-1")
	if err != nil {
		t.Fatal(err)
	}
	src, _ := f.GetConfigCurrent(ctx, 150)
	dst, _ := f.GetConfigCurrent(ctx, 200)
	upid, err := f.MoveVolume(ctx, VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0",
		FromDigest: src["digest"].(string), ToDigest: dst["digest"].(string)})
	if err != nil || upid == "" {
		t.Fatalf("move: %q %v", upid, err)
	}
	cfg, _ := f.GetConfigCurrent(ctx, 200)
	entry, _ := cfg["mp0"].(string)
	vol, opts, _ := strings.Cut(entry, ",")
	if !strings.HasPrefix(vol, "fast-pool:subvol-200-disk-") || opts != "mp=/data,size=8G" {
		t.Fatalf("target mp0 = %q", entry)
	}
	after, err := f.VolumeIdentity(ctx, vol)
	if err != nil || after.GUID != before.GUID {
		t.Fatalf("identity after move = %+v, %v; want guid %s", after, err, before.GUID)
	}
	if _, err := f.VolumeIdentity(ctx, "fast-pool:subvol-150-disk-1"); err == nil {
		t.Error("old name should no longer exist")
	}
	if old, _ := f.GetConfigCurrent(ctx, 150); old["mp0"] != nil {
		t.Errorf("source still has mp0: %v", old["mp0"])
	}
	// The source no longer owns it, so retiring the source keeps the data.
	if err := f.Destroy(ctx, 150); err != nil {
		t.Fatal(err)
	}
	if !f.volumeExists(vol) {
		t.Fatal("destroying the old CT freed the moved volume")
	}
	// The target now owns it.
	if err := f.Destroy(ctx, 200); err != nil {
		t.Fatal(err)
	}
	if f.volumeExists(vol) {
		t.Fatal("destroying the new CT should free the volume it owns")
	}
}

func TestFakeMoveVolumeRefusesLikePVE(t *testing.T) {
	ctx := context.Background()
	setup := func() *pveFake {
		f := newPVEFake()
		f.addCT(150, false, map[string]string{"mp0": "fast-pool:subvol-150-disk-1,mp=/data",
			"mp1": "/host/path,mp=/bind"})
		f.addCT(200, false, map[string]string{"mp2": "fast-pool:subvol-200-disk-3,mp=/x"})
		return f
	}
	cases := map[string]struct {
		mv     VolumeMove
		before func(f *pveFake)
	}{
		"running source":   {VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0"}, func(f *pveFake) { f.cts[150].running = true }},
		"taken target key": {VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp2"}, nil},
		"bind mount":       {VolumeMove{FromCTID: 150, FromKey: "mp1", ToCTID: 200, ToKey: "mp1"}, nil},
		"missing key":      {VolumeMove{FromCTID: 150, FromKey: "mp5", ToCTID: 200, ToKey: "mp5"}, nil},
		"stale digest":     {VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0", FromDigest: "old"}, nil},
		"stale target":     {VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0", ToDigest: "old"}, nil},
		"no target":        {VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 999, ToKey: "mp0"}, nil},
		"rootfs":           {VolumeMove{FromCTID: 150, FromKey: "rootfs", ToCTID: 200, ToKey: "mp0"}, nil},
		"injected":         {VolumeMove{FromCTID: 150, FromKey: "mp0", ToCTID: 200, ToKey: "mp0"}, func(f *pveFake) { f.moveErr = func(VolumeMove) error { return errors.New("boom") } }},
	}
	for name, c := range cases {
		f := setup()
		if c.before != nil {
			c.before(f)
		}
		if _, err := f.MoveVolume(ctx, c.mv); err == nil {
			t.Errorf("%s: want refusal", name)
		}
		if !f.volumeExists("fast-pool:subvol-150-disk-1") {
			t.Errorf("%s: a refused move changed the volume", name)
		}
		if cfg, _ := f.GetConfigCurrent(ctx, 150); cfg["mp0"] == nil {
			t.Errorf("%s: a refused move changed the source config", name)
		}
	}
}
