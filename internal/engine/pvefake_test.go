package engine

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/battlewithbytes/pve-appstore/internal/pct"
)

// pveFake is a ContainerManager that models the Proxmox behaviour the
// lifecycle code depends on, including the parts that make naive volume
// "preservation" destructive:
//
//   - deleting mpN from a stopped CT's config turns it into unusedN
//     (PVE::LXC::Config::vmconfig_apply_pending); on a running CT the delete
//     stays pending and mpN remains;
//   - destroying a CT frees every volume it owns that its config references,
//     unused entries included (PVE::LXC::destroy_lxc_container), whatever
//     destroy-unreferenced-disks says;
//   - move_volume with target-vmid renames the volume for the target CT,
//     moves the config entry and refuses a running source, a taken target key,
//     a bind mount or a changed config digest. Each volume has a ZFS-like guid
//     that survives the rename.
//
// Volumes are "storage:subvol-<owner>-disk-<n>"; owner is parsed from the name.
type pveFake struct {
	mu       sync.Mutex
	nextID   int
	cts      map[int]*fakeCT
	volumes  map[string]bool   // existing volume IDs
	guids    map[string]string // volume ID -> guid
	nextGUID int
	// moveFault, if set, picks a fault point (move* constants) for each move.
	moveFault func(mv VolumeMove) string
	tasks     map[string]*fakeTask
	nextTask  int
	ha        map[int]bool      // HA-managed CTs
	haErr     error             // IsHAManaged fails
	updateErr map[int]error     // UpdateConfig of that CT fails
	onCreate  func(ctid int)    // called with f.mu held after a create
	storType  map[string]string // GetStorageInfo type; default zfspool
	startErr  map[int]error     // Start of that CT fails
	snapshots map[int][]string
	// snapshotVolumes lists volumes a CT's snapshots reference.
	snapshotVolumes map[int][]string
	noIdentity      map[string]bool // storages without volume identity
	calls           []string
	failExec        bool // provisioning commands fail

	// blockStorage, if set, makes GetStorageInfo wait until it is closed
	// (lets a test cancel a job during preflight).
	blockStorage   chan struct{}
	storageEntered chan struct{}
}

type fakeCT struct {
	running       bool
	config        map[string]string // applied config (what destroy acts on)
	pending       map[string]string // pending additions/changes
	pendingDelete map[string]bool   // keys whose deletion is pending
}

var fakeVolRe = regexp.MustCompile(`^[^:]+:subvol-(\d+)-disk-\d+$`)

func newPVEFake() *pveFake {
	return &pveFake{nextID: 200, cts: map[int]*fakeCT{}, volumes: map[string]bool{}, guids: map[string]string{}, nextGUID: 1000,
		tasks: map[string]*fakeTask{}, ha: map[int]bool{}, snapshots: map[int][]string{}, snapshotVolumes: map[int][]string{}, noIdentity: map[string]bool{}}
}

func (f *pveFake) record(format string, args ...interface{}) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

// addCT creates an existing container with the given config entries.
func (f *pveFake) addCT(ctid int, running bool, cfg map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &fakeCT{running: running, config: map[string]string{"net0": "name=eth0,bridge=vmbr0,hwaddr=BC:24:11:00:00:01,ip=dhcp"},
		pending: map[string]string{}, pendingDelete: map[string]bool{}}
	if cfg["rootfs"] == "" {
		c.config["rootfs"] = fmt.Sprintf("fast-pool:subvol-%d-disk-90,size=4G", ctid)
	}
	for k, v := range cfg {
		c.config[k] = v
	}
	for k, v := range c.config {
		if k != "rootfs" && !volumeKeyRe.MatchString(k) {
			continue
		}
		if src := strings.SplitN(v, ",", 2)[0]; !strings.HasPrefix(src, "/") {
			f.addVolume(src)
		}
	}
	f.cts[ctid] = c
}

func (f *pveFake) exists(ctid int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.cts[ctid]
	return ok
}

func (f *pveFake) volumeExists(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.volumes[id]
}

func (f *pveFake) called(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func gone(ctid int) error {
	return fmt.Errorf("proxmox API 500: Configuration file 'nodes/zeus/lxc/%d.conf' does not exist", ctid)
}

func (f *pveFake) AllocateCTID(ctx context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for f.cts[f.nextID] != nil {
		f.nextID++
	}
	return f.nextID, nil
}

func (f *pveFake) Create(ctx context.Context, opts CreateOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create %d", opts.CTID)
	// The appstore's API token is not root@pam, and PVE only lets root@pam
	// pass host paths at create time.
	for _, mp := range opts.MountPoints {
		if mp.Type == "bind" {
			return fmt.Errorf("mount point type bind is only allowed for root@pam")
		}
	}
	if f.cts[opts.CTID] != nil {
		return fmt.Errorf("CT %d already exists", opts.CTID)
	}
	c := &fakeCT{config: map[string]string{"rootfs": fmt.Sprintf("%s:subvol-%d-disk-0", opts.Storage, opts.CTID)},
		pending: map[string]string{}, pendingDelete: map[string]bool{}}
	f.addVolume(c.config["rootfs"])
	if opts.Tags != "" {
		c.config["tags"] = opts.Tags
	}
	for _, mp := range opts.MountPoints {
		key := fmt.Sprintf("mp%d", mp.Index)
		if mp.Type == "bind" {
			c.config[key] = mp.HostPath + ",mp=" + mp.MountPath
			continue
		}
		vol := mp.VolumeID
		if vol == "" {
			vol = fmt.Sprintf("%s:subvol-%d-disk-%d", mp.Storage, opts.CTID, mp.Index+1)
			f.addVolume(vol)
		}
		c.config[key] = vol + ",mp=" + mp.MountPath
	}
	f.cts[opts.CTID] = c
	if f.onCreate != nil {
		f.onCreate(opts.CTID)
	}
	return nil
}

func (f *pveFake) Start(ctx context.Context, ctid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start %d", ctid)
	if err := f.startErr[ctid]; err != nil {
		return err
	}
	c := f.cts[ctid]
	if c == nil {
		return gone(ctid)
	}
	c.running = true
	return nil
}

func (f *pveFake) stop(ctid int, verb string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("%s %d", verb, ctid)
	c := f.cts[ctid]
	if c == nil {
		return gone(ctid)
	}
	c.running = false
	return nil
}

func (f *pveFake) Stop(ctx context.Context, ctid int) error { return f.stop(ctid, "stop") }
func (f *pveFake) Shutdown(ctx context.Context, ctid int, timeout int) error {
	return f.stop(ctid, "shutdown")
}

func (f *pveFake) Destroy(ctx context.Context, ctid int, keepVolumes ...bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("destroy %d", ctid)
	c := f.cts[ctid]
	if c == nil {
		return gone(ctid)
	}
	// destroy_lxc_container: free every owned volume referenced by the config,
	// unused entries included. keepVolumes (destroy-unreferenced-disks=0) only
	// controls an extra scan and does not change this.
	for _, section := range []map[string]string{c.config, c.pending} {
		for k, v := range section {
			if k != "rootfs" && !volumeKeyRe.MatchString(k) {
				continue
			}
			src := strings.SplitN(v, ",", 2)[0]
			if m := fakeVolRe.FindStringSubmatch(src); m != nil {
				if owner, _ := strconv.Atoi(m[1]); owner == ctid {
					delete(f.volumes, src)
					delete(f.guids, src)
				}
			}
		}
	}
	delete(f.cts, ctid)
	return nil
}

func (f *pveFake) Status(ctx context.Context, ctid int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cts[ctid]
	if c == nil {
		return "", gone(ctid)
	}
	if c.running {
		return "running", nil
	}
	return "stopped", nil
}

func (f *pveFake) StatusDetail(ctx context.Context, ctid int) (*ContainerStatusDetail, error) {
	s, err := f.Status(ctx, ctid)
	if err != nil {
		return nil, err
	}
	return &ContainerStatusDetail{Status: s}, nil
}

func (f *pveFake) ResolveTemplate(ctx context.Context, name, storage string) string { return name }

func (f *pveFake) Exec(ctid int, command []string) (*pct.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &pct.ExecResult{ExitCode: 0}, nil
}

func (f *pveFake) ExecStream(ctid int, command []string, onLine func(line string)) (*pct.ExecResult, error) {
	f.mu.Lock()
	fail := f.failExec
	f.mu.Unlock()
	if fail {
		return &pct.ExecResult{ExitCode: 1}, nil
	}
	return &pct.ExecResult{ExitCode: 0}, nil
}

func (f *pveFake) ExecScript(ctid int, scriptPath string, env map[string]string) (*pct.ExecResult, error) {
	return f.ExecStream(ctid, nil, nil)
}

func (f *pveFake) Push(ctid int, src, dst, perms string) error { return nil }
func (f *pveFake) GetIP(ctid int) (string, error)              { return "10.0.0.5", nil }

func (f *pveFake) GetConfig(ctx context.Context, ctid int) (map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cts[ctid]
	if c == nil {
		return nil, gone(ctid)
	}
	// Like PVE's default /config: pending values overlaid, pending deletes hidden.
	out := map[string]interface{}{"digest": c.digest()}
	for k, v := range c.config {
		if !c.pendingDelete[k] {
			out[k] = v
		}
	}
	for k, v := range c.pending {
		out[k] = v
	}
	return out, nil
}

func (f *pveFake) GetConfigCurrent(ctx context.Context, ctid int) (map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cts[ctid]
	if c == nil {
		return nil, gone(ctid)
	}
	out := map[string]interface{}{"digest": c.digest()}
	for k, v := range c.config {
		out[k] = v
	}
	return out, nil
}

// UpdateConfig applies plain key=value settings and "delete" to the applied
// config (enough for onboot and similar options).
func (f *pveFake) UpdateConfig(ctx context.Context, ctid int, params url.Values) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("set %d %s", ctid, params.Encode())
	if err := f.updateErr[ctid]; err != nil {
		return err
	}
	c := f.cts[ctid]
	if c == nil {
		return gone(ctid)
	}
	for k, vals := range params {
		if k == "delete" {
			for _, d := range strings.Split(vals[0], ",") {
				delete(c.config, d)
			}
			continue
		}
		c.config[k] = vals[0]
	}
	return nil
}

// DetachMountPoints models update_pct_config: on a stopped CT mpN becomes
// unusedN; on a running CT the delete stays pending and mpN remains.
func (f *pveFake) DetachMountPoints(ctx context.Context, ctid int, indexes []int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("detach %d %v", ctid, indexes)
	c := f.cts[ctid]
	if c == nil {
		return gone(ctid)
	}
	if c.running {
		for _, idx := range indexes {
			c.pendingDelete[fmt.Sprintf("mp%d", idx)] = true
		}
		return nil
	}
	for _, idx := range indexes {
		key := fmt.Sprintf("mp%d", idx)
		v, ok := c.config[key]
		if !ok {
			continue
		}
		delete(c.config, key)
		if src := strings.SplitN(v, ",", 2)[0]; !strings.HasPrefix(src, "/") {
			for i := 0; ; i++ {
				uk := fmt.Sprintf("unused%d", i)
				if _, used := c.config[uk]; !used {
					c.config[uk] = src
					break
				}
			}
		}
	}
	return nil
}

func (f *pveFake) GetStorageInfo(ctx context.Context, storageID string) (*StorageInfo, error) {
	if f.blockStorage != nil {
		if f.storageEntered != nil {
			select {
			case f.storageEntered <- struct{}{}:
			default:
			}
		}
		<-f.blockStorage
	}
	if t := f.storType[storageID]; t != "" {
		return &StorageInfo{ID: storageID, Type: t}, nil
	}
	return &StorageInfo{ID: storageID, Type: "zfspool"}, nil
}

func (f *pveFake) ListStorages(ctx context.Context) ([]StorageInfo, error) {
	return []StorageInfo{{ID: "fast-pool", Type: "zfspool"}}, nil
}

func (f *pveFake) ListBridges(ctx context.Context) ([]BridgeInfo, error) {
	return []BridgeInfo{{Name: "vmbr0"}}, nil
}

func (f *pveFake) ConfigureDevices(ctid int, devices []DevicePassthrough) error { return nil }
func (f *pveFake) MountHostPath(ctid int, mpIndex int, hostPath, containerPath string, readOnly bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("bind %d mp%d %s", ctid, mpIndex, hostPath)
	c := f.cts[ctid]
	if c == nil {
		return gone(ctid)
	}
	c.config[fmt.Sprintf("mp%d", mpIndex)] = hostPath + ",mp=" + containerPath
	return nil
}
func (f *pveFake) AppendLXCConfig(ctid int, lines []string) error { return nil }
func (f *pveFake) ListOSTemplates(ctx context.Context) ([]OSTemplate, error) {
	return nil, nil
}
func (f *pveFake) ListPCIDevices(ctx context.Context) ([]PCIDevice, error) { return nil, nil }

// addVolume registers a volume with a fresh guid. Callers hold f.mu.
func (f *pveFake) addVolume(id string) {
	f.volumes[id] = true
	if f.guids[id] == "" {
		f.nextGUID++
		f.guids[id] = strconv.Itoa(f.nextGUID)
	}
}

// digest is a stand-in for PVE's config digest: it changes whenever the
// config or its pending section changes. Callers hold f.mu.
func (c *fakeCT) digest() string {
	var lines []string
	for k, v := range c.config {
		lines = append(lines, "c "+k+"="+v)
	}
	for k, v := range c.pending {
		lines = append(lines, "p "+k+"="+v)
	}
	for k := range c.pendingDelete {
		lines = append(lines, "d "+k)
	}
	sort.Strings(lines)
	sum := sha1.Sum([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// Fault points inside a fake move_volume, in PVE's order: the precondition
// checks, the backend rename, the source config write, the target config
// write. moveFault picks one per move.
const (
	moveOK              = ""
	moveRefused         = "refused"           // POST fails; nothing changes
	moveLostResponse    = "lost-response"     // task runs to completion, POST reports an error
	moveFailRename      = "fail-rename"       // task fails before the rename
	moveFailAfterRename = "fail-after-rename" // renamed; neither config updated
	moveFailAfterSource = "fail-after-source" // renamed; source entry removed; target not written
	moveFailAfterTarget = "fail-after-target" // fully moved, task still reports failure
	moveKeepRunning     = "keep-running"      // task stays running until finishTasks
)

type fakeTask struct {
	running bool
	exit    string
	finish  func() // completes a keep-running task; called with f.mu held
}

var fakeMountKeyRe = regexp.MustCompile(`^mp[0-9]+$`)

// moveChecks are move_volume's precondition checks
// ($load_and_check_reassign_configs). Callers hold f.mu.
func (f *pveFake) moveChecks(mv VolumeMove) (vol, opts string, err error) {
	src, dst := f.cts[mv.FromCTID], f.cts[mv.ToCTID]
	switch {
	case !fakeMountKeyRe.MatchString(mv.FromKey) || !fakeMountKeyRe.MatchString(mv.ToKey):
		return "", "", fmt.Errorf("only mpN keys can be moved: %q -> %q", mv.FromKey, mv.ToKey)
	case mv.FromCTID == mv.ToCTID:
		return "", "", fmt.Errorf("target is the same container")
	case src == nil:
		return "", "", gone(mv.FromCTID)
	case dst == nil:
		return "", "", gone(mv.ToCTID)
	case src.config["lock"] != "" || dst.config["lock"] != "":
		return "", "", fmt.Errorf("CT is locked")
	case src.config["template"] != "" || dst.config["template"] != "":
		return "", "", fmt.Errorf("Can't move volumes from or to template CT")
	case mv.FromDigest != "" && mv.FromDigest != src.digest():
		return "", "", fmt.Errorf("Container %d: detected modified configuration - file changed by other user? Try again.", mv.FromCTID)
	case mv.ToDigest != "" && mv.ToDigest != dst.digest():
		return "", "", fmt.Errorf("Container %d: detected modified configuration - file changed by other user? Try again.", mv.ToCTID)
	}
	entry, ok := src.config[mv.FromKey]
	if !ok {
		return "", "", fmt.Errorf("volume '%s' for container '%d' does not exist", mv.FromKey, mv.FromCTID)
	}
	if _, taken := dst.config[mv.ToKey]; taken {
		return "", "", fmt.Errorf("Target volume key '%s' is already in use for container '%d'", mv.ToKey, mv.ToCTID)
	}
	vol, opts, _ = strings.Cut(entry, ",")
	if strings.HasPrefix(vol, "/") {
		return "", "", fmt.Errorf("Cannot move a bindmount or device mount to another container")
	}
	for _, snapVol := range f.snapshotVolumes[mv.FromCTID] {
		if snapVol == vol {
			return "", "", fmt.Errorf("Cannot move volume used by a snapshot to another container")
		}
	}
	if src.running {
		return "", "", fmt.Errorf("Cannot move in-use volume while the source CT is running - detach or shutdown first")
	}
	return vol, opts, nil
}

// StartMoveVolume models move_volume with target-vmid (PVE::API2::LXC
// move_volume): the checks run before the task starts and again inside it
// under both config locks; the task then renames the volume for the target,
// removes the source entry and writes the target entry (to pending if the
// target is running). A check that fails inside the task fails the task
// without changing anything.
func (f *pveFake) StartMoveVolume(ctx context.Context, mv VolumeMove) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("move %d %s -> %d %s", mv.FromCTID, mv.FromKey, mv.ToCTID, mv.ToKey)
	fault := moveOK
	if f.moveFault != nil {
		fault = f.moveFault(mv)
	}
	if fault == moveRefused {
		return "", fmt.Errorf("%w: move refused (injected)", ErrTaskNotStarted)
	}
	if _, _, err := f.moveChecks(mv); err != nil {
		// PVE's checks die with HTTP 500, which does not prove that no
		// task started, so this is not ErrTaskNotStarted.
		return "", err
	}
	f.nextTask++
	upid := fmt.Sprintf("UPID:zeus:%08X:move:%d-%s>%d-%s", f.nextTask, mv.FromCTID, mv.FromKey, mv.ToCTID, mv.ToKey)
	task := &fakeTask{}
	f.tasks[upid] = task
	run := func() {
		vol, opts, err := f.moveChecks(mv)
		if err != nil {
			task.exit = err.Error()
			return
		}
		if fault == moveFailRename {
			task.exit = "rename failed (injected)"
			return
		}
		storage, _, _ := strings.Cut(vol, ":")
		var newVol string
		for n := 0; ; n++ {
			newVol = fmt.Sprintf("%s:subvol-%d-disk-%d", storage, mv.ToCTID, n)
			if !f.volumes[newVol] {
				break
			}
		}
		f.volumes[newVol] = true
		f.guids[newVol] = f.guids[vol]
		delete(f.volumes, vol)
		delete(f.guids, vol)
		if fault == moveFailAfterRename {
			task.exit = "failed after rename (injected)"
			return
		}
		delete(f.cts[mv.FromCTID].config, mv.FromKey)
		if fault == moveFailAfterSource {
			task.exit = "failed after source config write (injected)"
			return
		}
		if dst := f.cts[mv.ToCTID]; dst.running {
			dst.pending[mv.ToKey] = newVol + "," + opts
		} else {
			dst.config[mv.ToKey] = newVol + "," + opts
		}
		if fault == moveFailAfterTarget {
			task.exit = "failed after target config write (injected)"
			return
		}
		task.exit = "OK"
	}
	if fault == moveKeepRunning {
		task.running = true
		task.finish = func() { task.running = false; run() }
		return upid, nil
	}
	run()
	if fault == moveLostResponse {
		return "", fmt.Errorf("connection reset (injected)")
	}
	return upid, nil
}

// finishTasks completes every task left running by moveKeepRunning.
func (f *pveFake) finishTasks() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tasks {
		if t.running && t.finish != nil {
			t.finish()
		}
	}
}

func (f *pveFake) TaskStatus(ctx context.Context, upid string) (*TaskState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tasks[upid]
	if t == nil {
		return nil, fmt.Errorf("no such task %s", upid)
	}
	return &TaskState{Running: t.running, ExitStatus: t.exit}, nil
}

// WaitTask returns at once: a keep-running task reports that it is still
// running, as a real wait would time out or be cancelled.
func (f *pveFake) WaitTask(ctx context.Context, upid string) error {
	st, err := f.TaskStatus(ctx, upid)
	if err != nil {
		return err
	}
	if st.Running {
		return fmt.Errorf("task %s still running", upid)
	}
	if !st.Succeeded() {
		return fmt.Errorf("task %s failed: %s", upid, st.ExitStatus)
	}
	return nil
}

func (f *pveFake) FindVolumesByGUID(ctx context.Context, storage, guid string) ([]VolumeIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []VolumeIdentity
	for vol, g := range f.guids {
		st, name, _ := strings.Cut(vol, ":")
		if g == guid && st == storage {
			out = append(out, VolumeIdentity{VolumeID: vol, Storage: st, Dataset: st + "/" + name, GUID: g})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VolumeID < out[j].VolumeID })
	return out, nil
}

func (f *pveFake) IsHAManaged(ctx context.Context, ctid int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.haErr != nil {
		return false, f.haErr
	}
	return f.ha[ctid], nil
}

func (f *pveFake) ListSnapshots(ctx context.Context, ctid int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cts[ctid] == nil {
		return nil, gone(ctid)
	}
	return append([]string(nil), f.snapshots[ctid]...), nil
}

func (f *pveFake) VolumeIdentity(ctx context.Context, volumeID string) (*VolumeIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	storage0, _, _ := strings.Cut(volumeID, ":")
	if f.noIdentity[storage0] {
		return nil, fmt.Errorf("volume %q: %w", volumeID, ErrNoVolumeIdentity)
	}
	guid, ok := f.guids[volumeID]
	if !ok {
		return nil, fmt.Errorf("volume %q: dataset does not exist", volumeID)
	}
	storage, name, _ := strings.Cut(volumeID, ":")
	return &VolumeIdentity{VolumeID: volumeID, Storage: storage, Dataset: storage + "/" + name, GUID: guid}, nil
}
