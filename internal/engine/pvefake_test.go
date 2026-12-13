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
	// moveErr, if set, is called before each move; a non-nil error fails the
	// move before anything changes, as a PVE precondition check would.
	moveErr  func(mv VolumeMove) error
	calls    []string
	failExec bool // provisioning commands fail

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
	return &pveFake{nextID: 200, cts: map[int]*fakeCT{}, volumes: map[string]bool{}, guids: map[string]string{}, nextGUID: 1000}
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
	for k, v := range cfg {
		c.config[k] = v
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
	return nil
}

func (f *pveFake) Start(ctx context.Context, ctid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start %d", ctid)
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

func (f *pveFake) UpdateConfig(ctx context.Context, ctid int, params url.Values) error { return nil }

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

// MoveVolume models move_volume with target-vmid (PVE::API2::LXC
// move_volume, $load_and_check_reassign_configs and $volume_reassignfn).
func (f *pveFake) MoveVolume(ctx context.Context, mv VolumeMove) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("move %d %s -> %d %s", mv.FromCTID, mv.FromKey, mv.ToCTID, mv.ToKey)
	if f.moveErr != nil {
		if err := f.moveErr(mv); err != nil {
			return "", err
		}
	}
	src, dst := f.cts[mv.FromCTID], f.cts[mv.ToCTID]
	switch {
	case src == nil:
		return "", gone(mv.FromCTID)
	case dst == nil:
		return "", gone(mv.ToCTID)
	case mv.FromKey == "rootfs" || mv.ToKey == "rootfs":
		return "", fmt.Errorf("Cannot move to/from 'rootfs'")
	case mv.FromDigest != "" && mv.FromDigest != src.digest():
		return "", fmt.Errorf("Container %d: detected modified configuration - file changed by other user? Try again.", mv.FromCTID)
	case mv.ToDigest != "" && mv.ToDigest != dst.digest():
		return "", fmt.Errorf("Container %d: detected modified configuration - file changed by other user? Try again.", mv.ToCTID)
	}
	entry, ok := src.config[mv.FromKey]
	if !ok {
		return "", fmt.Errorf("volume '%s' for container '%d' does not exist", mv.FromKey, mv.FromCTID)
	}
	if _, taken := dst.config[mv.ToKey]; taken {
		return "", fmt.Errorf("Target volume key '%s' is already in use for container '%d'", mv.ToKey, mv.ToCTID)
	}
	vol, opts, _ := strings.Cut(entry, ",")
	if strings.HasPrefix(vol, "/") {
		return "", fmt.Errorf("Cannot move a bindmount or device mount to another container")
	}
	if src.running {
		return "", fmt.Errorf("Cannot move in-use volume while the source CT is running - detach or shutdown first")
	}
	storage, _, _ := strings.Cut(vol, ":")
	n := 0
	var newVol string
	for {
		newVol = fmt.Sprintf("%s:subvol-%d-disk-%d", storage, mv.ToCTID, n)
		if !f.volumes[newVol] {
			break
		}
		n++
	}
	f.volumes[newVol] = true
	f.guids[newVol] = f.guids[vol]
	delete(f.volumes, vol)
	delete(f.guids, vol)
	delete(src.config, mv.FromKey)
	dst.config[mv.ToKey] = newVol + "," + opts
	return fmt.Sprintf("UPID:zeus:move:%d-%s>%d-%s", mv.FromCTID, mv.FromKey, mv.ToCTID, mv.ToKey), nil
}

func (f *pveFake) VolumeIdentity(ctx context.Context, volumeID string) (*VolumeIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	guid, ok := f.guids[volumeID]
	if !ok {
		return nil, fmt.Errorf("volume %q: dataset does not exist", volumeID)
	}
	storage, name, _ := strings.Cut(volumeID, ":")
	return &VolumeIdentity{VolumeID: volumeID, Storage: storage, Dataset: storage + "/" + name, GUID: guid}, nil
}
