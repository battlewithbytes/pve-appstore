package proxmox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/battlewithbytes/pve-appstore/internal/engine"
)

func TestStartMoveVolumeToCTDoesNotWait(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/nodes/pve/lxc/150/move_volume", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"data": "UPID:pve:move:9"})
	})
	mux.HandleFunc("/api2/json/nodes/pve/tasks/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("StartMoveVolumeToCT must not poll the task")
	})
	_, client := newTestServer(t, mux)
	upid, err := client.StartMoveVolumeToCT(context.Background(), 150, "mp0", 200, "mp0", "", "")
	if err != nil || upid != "UPID:pve:move:9" {
		t.Fatalf("got %q, %v", upid, err)
	}
}

func TestStartMoveVolumeToCTRejectsAnEmptyUPID(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/nodes/pve/lxc/150/move_volume", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"data": ""})
	})
	_, client := newTestServer(t, mux)
	if _, err := client.StartMoveVolumeToCT(context.Background(), 150, "mp0", 200, "mp0", "", ""); err == nil {
		t.Fatal("an empty task ID must be an error")
	}
}

func TestTaskStatus(t *testing.T) {
	status := map[string]interface{}{}
	fail := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/nodes/pve/tasks/", func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"data":null,"message":"no such task"}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"data": status})
	})
	_, client := newTestServer(t, mux)
	ctx := context.Background()

	status = map[string]interface{}{"status": "running"}
	if running, exit, err := client.TaskStatus(ctx, "UPID:a"); err != nil || !running || exit != "" {
		t.Errorf("running: %v %q %v", running, exit, err)
	}
	status = map[string]interface{}{"status": "stopped", "exitstatus": "OK"}
	if running, exit, err := client.TaskStatus(ctx, "UPID:a"); err != nil || running || exit != "OK" {
		t.Errorf("stopped OK: %v %q %v", running, exit, err)
	}
	status = map[string]interface{}{"status": "stopped", "exitstatus": "rename failed"}
	if _, exit, err := client.TaskStatus(ctx, "UPID:a"); err != nil || exit != "rename failed" {
		t.Errorf("stopped failed: %q %v", exit, err)
	}
	status = map[string]interface{}{"status": "weird"}
	if _, _, err := client.TaskStatus(ctx, "UPID:a"); err == nil {
		t.Error("an unknown status must be an error")
	}
	fail = true
	if _, _, err := client.TaskStatus(ctx, "UPID:a"); err == nil {
		t.Error("a failed lookup must be an error")
	}
	if _, _, err := client.TaskStatus(ctx, ""); err == nil {
		t.Error("an empty UPID must be an error")
	}
}

func TestIsHAManaged(t *testing.T) {
	var resources []map[string]string
	fail := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/cluster/ha/resources", func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"data":null}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"data": resources})
	})
	_, client := newTestServer(t, mux)
	ctx := context.Background()
	resources = []map[string]string{{"sid": "vm:150"}, {"sid": "ct:1500"}}
	if ha, err := client.IsHAManaged(ctx, 150); err != nil || ha {
		t.Errorf("vm:150 / ct:1500 must not match CT 150: %v %v", ha, err)
	}
	resources = []map[string]string{{"sid": "ct:150"}}
	if ha, err := client.IsHAManaged(ctx, 150); err != nil || !ha {
		t.Errorf("ct:150: %v %v", ha, err)
	}
	resources = []map[string]string{{"sid": "150"}}
	if ha, err := client.IsHAManaged(ctx, 150); err != nil || !ha {
		t.Errorf("bare 150: %v %v", ha, err)
	}
	fail = true
	if _, err := client.IsHAManaged(ctx, 150); err == nil {
		t.Error("a failed lookup must be an error")
	}
}

func TestListSnapshotsSkipsCurrent(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/nodes/pve/lxc/150/snapshot", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"data": []map[string]interface{}{
			{"name": "current", "running": 1}, {"name": "before-upgrade"},
		}})
	})
	_, client := newTestServer(t, mux)
	names, err := client.ListSnapshots(context.Background(), 150)
	if err != nil || len(names) != 1 || names[0] != "before-upgrade" {
		t.Fatalf("got %v, %v", names, err)
	}
}

func TestFindVolumesByGUID(t *testing.T) {
	_, client := newTestServer(t, storagesMux(t))
	listing := "fast-pool\t10595895608392337762\n" +
		"fast-pool/subvol-150-disk-1\t111\n" +
		"fast-pool/subvol-200-disk-0\t222\n" +
		"fast-pool/subvol-201-disk-0\t333\n" +
		"fast-pool/subvol-202-disk-0\t333\n" +
		"fast-pool/books\t444\n"
	var listed []string
	m := &Manager{client: client, zfsList: func(ctx context.Context, pool string) (string, error) {
		listed = append(listed, pool)
		if pool == "tank/pve" {
			return "tank/pve\t555\ntank/pve/subvol-7-disk-0\t222\n", nil
		}
		return listing, nil
	}}
	ctx := context.Background()
	found, err := m.FindVolumesByGUID(ctx, "fast-pool", "222")
	if err != nil || len(found) != 1 || found[0].VolumeID != "fast-pool:subvol-200-disk-0" || found[0].Dataset != "fast-pool/subvol-200-disk-0" {
		t.Fatalf("222: %+v %v", found, err)
	}
	if found, err := m.FindVolumesByGUID(ctx, "fast-pool", "333"); err != nil || len(found) != 2 {
		t.Errorf("333 should report both matches for the caller to reject: %+v %v", found, err)
	}
	if found, err := m.FindVolumesByGUID(ctx, "fast-pool", "999"); err != nil || len(found) != 0 {
		t.Errorf("999: %+v %v", found, err)
	}
	if _, err := m.FindVolumesByGUID(ctx, "fast-pool", "444"); err == nil {
		t.Error("a guid on a dataset that is not a container volume must be an error")
	}
	if _, err := m.FindVolumesByGUID(ctx, "fast-pool", "10595895608392337762"); err == nil {
		t.Error("the pool's own guid must be an error")
	}
	if _, err := m.FindVolumesByGUID(ctx, "fast-pool", "-d 9"); err == nil {
		t.Error("an invalid guid must be refused")
	}
	if _, err := m.FindVolumesByGUID(ctx, "local-lvm", "222"); !errors.Is(err, engine.ErrNoVolumeIdentity) {
		t.Errorf("lvmthin: %v", err)
	}
	if found, err := m.FindVolumesByGUID(ctx, "tank-ct", "222"); err != nil || len(found) != 1 || found[0].VolumeID != "tank-ct:subvol-7-disk-0" {
		t.Errorf("tank-ct: %+v %v", found, err)
	}
	if len(listed) == 0 || listed[len(listed)-1] != "tank/pve" {
		t.Errorf("listed pools %v", listed)
	}
}

func TestParseZFSListRejectsOddLines(t *testing.T) {
	for _, out := range []string{"fast-pool 123\n", "fast-pool\tabc\n", "fast-pool\t\n"} {
		if _, err := parseZFSList(out); err == nil {
			t.Errorf("%q: want an error", out)
		}
	}
	if got, err := parseZFSList(""); err != nil || len(got) != 0 {
		t.Errorf("empty: %v %v", got, err)
	}
}

// Only answers PVE gives before any handler code forks a task prove that no
// move started. A 500 can come from fork_worker after the worker was
// released, so it does not.
func TestRefusedBeforeTask(t *testing.T) {
	for code, want := range map[int]bool{400: true, 403: true, 500: false, 502: false, 595: false, 596: false} {
		if got := refusedBeforeTask(&ProxmoxError{StatusCode: code}); got != want {
			t.Errorf("HTTP %d: refusedBeforeTask = %v, want %v", code, got, want)
		}
	}
	if refusedBeforeTask(errors.New("connection reset")) {
		t.Error("a transport error must not count as refused")
	}
}
