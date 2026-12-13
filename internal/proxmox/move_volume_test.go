package proxmox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/battlewithbytes/pve-appstore/internal/engine"
)

func taskStatusHandler(exit string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/log") {
			json.NewEncoder(w).Encode(map[string]interface{}{"data": []interface{}{}})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{"status": "stopped", "exitstatus": exit},
		})
	}
}

func TestMoveVolumeToCTSendsReassignRequest(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/nodes/pve/lxc/150/move_volume", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"volume": "mp0", "target-vmid": "200", "target-volume": "mp1",
			"digest": "aaa", "target-digest": "bbb"}
		for k, v := range want {
			if got := r.PostForm.Get(k); got != v {
				t.Errorf("%s = %q, want %q", k, got, v)
			}
		}
		if r.PostForm.Has("storage") || r.PostForm.Has("delete") {
			t.Errorf("reassign must not send storage or delete: %v", r.PostForm)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"data": "UPID:pve:move:1"})
	})
	mux.HandleFunc("/api2/json/nodes/pve/tasks/", taskStatusHandler("OK"))

	_, client := newTestServer(t, mux)
	upid, err := client.MoveVolumeToCT(context.Background(), 150, "mp0", 200, "mp1", "aaa", "bbb")
	if err != nil {
		t.Fatalf("MoveVolumeToCT: %v", err)
	}
	if upid != "UPID:pve:move:1" {
		t.Errorf("upid = %q", upid)
	}
}

func TestMoveVolumeToCTOmitsEmptyDigests(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/nodes/pve/lxc/150/move_volume", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.PostForm.Has("digest") || r.PostForm.Has("target-digest") {
			t.Errorf("empty digests must not be sent: %v", r.PostForm)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"data": "UPID:pve:move:2"})
	})
	mux.HandleFunc("/api2/json/nodes/pve/tasks/", taskStatusHandler("OK"))
	_, client := newTestServer(t, mux)
	if _, err := client.MoveVolumeToCT(context.Background(), 150, "mp0", 200, "mp0", "", ""); err != nil {
		t.Fatalf("MoveVolumeToCT: %v", err)
	}
}

func TestMoveVolumeToCTReturnsUPIDWhenTheTaskFails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/nodes/pve/lxc/150/move_volume", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"data": "UPID:pve:move:3"})
	})
	mux.HandleFunc("/api2/json/nodes/pve/tasks/", taskStatusHandler("rename failed"))
	_, client := newTestServer(t, mux)
	upid, err := client.MoveVolumeToCT(context.Background(), 150, "mp0", 200, "mp0", "", "")
	if err == nil || !strings.Contains(err.Error(), "rename failed") {
		t.Fatalf("err = %v, want the task failure", err)
	}
	if upid != "UPID:pve:move:3" {
		t.Errorf("upid = %q, want it even on failure", upid)
	}
}

func TestMoveVolumeToCTRefusesOtherKeys(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	})
	_, client := newTestServer(t, mux)
	cases := []struct {
		from, to string
		target   int
	}{
		{"rootfs", "mp0", 200}, {"mp0", "rootfs", 200}, {"unused0", "mp0", 200},
		{"mp0", "unused0", 200}, {"mp0;x", "mp0", 200}, {"mp0", "mp0", 150},
	}
	for _, c := range cases {
		if _, err := client.MoveVolumeToCT(context.Background(), 150, c.from, c.target, c.to, "", ""); err == nil {
			t.Errorf("%s -> %d %s: want refusal", c.from, c.target, c.to)
		}
	}
}

func storagesMux(t *testing.T) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/storage", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"data": []map[string]interface{}{
			{"storage": "fast-pool", "type": "zfspool", "pool": "fast-pool"},
			{"storage": "tank-ct", "type": "zfspool", "pool": "tank/pve"},
			{"storage": "local-lvm", "type": "lvmthin"},
			{"storage": "odd", "type": "zfspool", "pool": "-o bad"},
		}})
	})
	return mux
}

func TestVolumeIdentityReadsTheZFSGUID(t *testing.T) {
	_, client := newTestServer(t, storagesMux(t))
	var asked []string
	m := &Manager{client: client, zfsGUID: func(ctx context.Context, dataset string) (string, error) {
		asked = append(asked, dataset)
		return "17472867499932632303", nil
	}}
	for volid, dataset := range map[string]string{
		"fast-pool:subvol-126-disk-1": "fast-pool/subvol-126-disk-1",
		"tank-ct:subvol-7-disk-0":     "tank/pve/subvol-7-disk-0",
	} {
		id, err := m.VolumeIdentity(context.Background(), volid)
		if err != nil {
			t.Fatalf("%s: %v", volid, err)
		}
		if id.Dataset != dataset || id.GUID != "17472867499932632303" || id.VolumeID != volid {
			t.Errorf("%s: got %+v", volid, id)
		}
	}
	if len(asked) != 2 {
		t.Errorf("zfs asked %v", asked)
	}
}

func TestVolumeIdentityRefusesWhatItCannotIdentify(t *testing.T) {
	_, client := newTestServer(t, storagesMux(t))
	m := &Manager{client: client, zfsGUID: func(ctx context.Context, dataset string) (string, error) {
		t.Errorf("zfs must not be run for %q", dataset)
		return "", errors.New("no")
	}}
	id, err := m.VolumeIdentity(context.Background(), "local-lvm:vm-150-disk-1")
	if !errors.Is(err, engine.ErrNoVolumeIdentity) || id != nil {
		t.Errorf("lvmthin: got %v, %v; want ErrNoVolumeIdentity", id, err)
	}
	for _, volid := range []string{
		"fast-pool:../etc", "fast-pool:subvol-1-disk-1@snap", "fast-pool:-o", "fast-pool:",
		"nosuch:subvol-1-disk-1", "subvol-1-disk-1", "odd:subvol-1-disk-1", "fast-pool:vm-1-disk-0",
	} {
		if _, err := m.VolumeIdentity(context.Background(), volid); err == nil {
			t.Errorf("%q: want an error", volid)
		}
	}
}

func TestZFSGUIDPattern(t *testing.T) {
	for _, s := range []string{"17472867499932632303", "1"} {
		if !zfsGUIDRe.MatchString(s) {
			t.Errorf("%q should match", s)
		}
	}
	for _, s := range []string{"", "0", "-", "12 34", "abc", "184467440737095516150"} {
		if zfsGUIDRe.MatchString(s) {
			t.Errorf("%q should not match", s)
		}
	}
}
