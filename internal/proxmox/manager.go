package proxmox

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"strings"

	"github.com/battlewithbytes/pve-appstore/internal/engine"
	"github.com/battlewithbytes/pve-appstore/internal/pct"
)

// Manager adapts the Proxmox API Client to the engine.ContainerManager interface.
// API-backed operations delegate to *Client; shell-only operations (Exec, Push, GetIP)
// delegate to the pct package since they have no REST API equivalent.
type Manager struct {
	client *Client
	// zfsGUID and zfsList read ZFS; replaced in tests.
	zfsGUID func(ctx context.Context, dataset string) (string, error)
	zfsList func(ctx context.Context, pool string) (string, error)
}

// compile-time check that Manager implements engine.ContainerManager
var _ engine.ContainerManager = (*Manager)(nil)

// NewManager creates a new Manager wrapping the given Client.
func NewManager(client *Client) *Manager {
	return &Manager{client: client, zfsGUID: readZFSGUID, zfsList: readZFSList}
}

func (m *Manager) AllocateCTID(ctx context.Context) (int, error) {
	return m.client.AllocateCTID(ctx)
}

func (m *Manager) Create(ctx context.Context, opts engine.CreateOptions) error {
	return m.client.Create(ctx, ContainerCreateOptions{
		CTID:         opts.CTID,
		OSTemplate:   opts.OSTemplate,
		Storage:      opts.Storage,
		RootFSSize:   opts.RootFSSize,
		Cores:        opts.Cores,
		MemoryMB:     opts.MemoryMB,
		Bridge:       opts.Bridge,
		HWAddr:       opts.HWAddr,
		Hostname:     opts.Hostname,
		IPAddress:    opts.IPAddress,
		Unprivileged: opts.Unprivileged,
		Pool:         opts.Pool,
		Features:     opts.Features,
		OnBoot:       opts.OnBoot,
		Tags:         opts.Tags,
		MountPoints:  opts.MountPoints,
	})
}

func (m *Manager) Start(ctx context.Context, ctid int) error {
	return m.client.Start(ctx, ctid)
}

func (m *Manager) Stop(ctx context.Context, ctid int) error {
	return m.client.Stop(ctx, ctid)
}

func (m *Manager) Shutdown(ctx context.Context, ctid int, timeout int) error {
	return m.client.Shutdown(ctx, ctid, timeout)
}

func (m *Manager) Destroy(ctx context.Context, ctid int, keepVolumes ...bool) error {
	return m.client.Destroy(ctx, ctid, keepVolumes...)
}

func (m *Manager) Status(ctx context.Context, ctid int) (string, error) {
	return m.client.Status(ctx, ctid)
}

func (m *Manager) StatusDetail(ctx context.Context, ctid int) (*engine.ContainerStatusDetail, error) {
	cs, err := m.client.StatusDetail(ctx, ctid)
	if err != nil {
		if IsNotFound(err) {
			return nil, fmt.Errorf("%w: CTID %d", engine.ErrContainerNotFound, ctid)
		}
		return nil, err
	}
	return &engine.ContainerStatusDetail{
		Status:  cs.Status,
		Uptime:  cs.Uptime,
		CPU:     cs.CPU,
		CPUs:    cs.CPUs,
		Mem:     cs.Mem,
		MaxMem:  cs.MaxMem,
		Disk:    cs.Disk,
		MaxDisk: cs.MaxDisk,
		NetIn:   cs.NetIn,
		NetOut:  cs.NetOut,
	}, nil
}

func (m *Manager) ResolveTemplate(ctx context.Context, name, storage string) string {
	return m.client.ResolveTemplate(ctx, name, storage)
}

// Shell-based operations — no API equivalent.

func (m *Manager) Exec(ctid int, command []string) (*pct.ExecResult, error) {
	return pct.Exec(ctid, command)
}

func (m *Manager) ExecStream(ctid int, command []string, onLine func(line string)) (*pct.ExecResult, error) {
	return pct.ExecStream(ctid, command, onLine)
}

func (m *Manager) ExecScript(ctid int, scriptPath string, env map[string]string) (*pct.ExecResult, error) {
	return pct.ExecScript(ctid, scriptPath, env)
}

func (m *Manager) Push(ctid int, src, dst, perms string) error {
	return pct.Push(ctid, src, dst, perms)
}

func (m *Manager) GetIP(ctid int) (string, error) {
	return pct.GetIP(ctid)
}

func (m *Manager) GetConfig(ctx context.Context, ctid int) (map[string]interface{}, error) {
	return m.client.GetConfig(ctx, ctid)
}

func (m *Manager) GetConfigCurrent(ctx context.Context, ctid int) (map[string]interface{}, error) {
	return m.client.GetConfigCurrent(ctx, ctid)
}

func (m *Manager) UpdateConfig(ctx context.Context, ctid int, params url.Values) error {
	return m.client.UpdateConfig(ctx, ctid, params)
}

func (m *Manager) DetachMountPoints(ctx context.Context, ctid int, indexes []int) error {
	return m.client.DetachMountPoints(ctx, ctid, indexes)
}

func (m *Manager) ConfigureDevices(ctid int, devices []engine.DevicePassthrough) error {
	for i, dev := range devices {
		val := dev.Path
		if dev.GID > 0 {
			val += fmt.Sprintf(",gid=%d", dev.GID)
		}
		if dev.Mode != "" {
			val += fmt.Sprintf(",mode=%s", dev.Mode)
		}
		if err := pct.Set(ctid, fmt.Sprintf("-dev%d", i), val); err != nil {
			return fmt.Errorf("configuring device %d (%s): %w", i, dev.Path, err)
		}
	}
	return nil
}

func (m *Manager) MountHostPath(ctid int, mpIndex int, hostPath, containerPath string, readOnly bool) error {
	val := fmt.Sprintf("%s,mp=%s", hostPath, containerPath)
	if readOnly {
		val += ",ro=1"
	}
	return pct.Set(ctid, fmt.Sprintf("-mp%d", mpIndex), val)
}

func (m *Manager) AppendLXCConfig(ctid int, lines []string) error {
	return pct.AppendConf(ctid, lines)
}

func (m *Manager) ListOSTemplates(ctx context.Context) ([]engine.OSTemplate, error) {
	available, err := m.client.ListAvailableTemplates(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var result []engine.OSTemplate
	for _, a := range available {
		short := extractShortName(a.Template)
		if short == "" || seen[short] {
			continue
		}
		seen[short] = true
		result = append(result, engine.OSTemplate{
			ShortName: short,
			Template:  a.Template,
			Section:   a.Section,
		})
	}
	return result, nil
}

func (m *Manager) ListBridges(ctx context.Context) ([]engine.BridgeInfo, error) {
	ifaces, err := m.client.ListNodeNetworks(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing bridges: %w", err)
	}
	var result []engine.BridgeInfo
	for _, iface := range ifaces {
		if iface.Type != "bridge" || !strings.HasPrefix(iface.Iface, "vmbr") {
			continue
		}
		result = append(result, engine.BridgeInfo{
			Name:      iface.Iface,
			CIDR:      iface.CIDR,
			Gateway:   iface.Gateway,
			Ports:     iface.BridgePorts,
			Comment:   iface.Comments,
			Active:    iface.Active == 1,
			VLANAware: iface.BridgeVLANAware == 1,
			VLANs:     iface.BridgeVIDs,
		})
	}
	return result, nil
}

func (m *Manager) ListStorages(ctx context.Context) ([]engine.StorageInfo, error) {
	// Use the node endpoint to get capacity data alongside config
	nodeStorages, err := m.client.ListNodeStorages(ctx)
	if err != nil {
		// Fall back to config-only endpoint if node endpoint fails
		return m.listStoragesFallback(ctx)
	}
	// Also fetch config endpoint for path/mountpoint info (node endpoint doesn't have these)
	configStorages, _ := m.client.ListStorages(ctx)
	configMap := make(map[string]StorageInfo, len(configStorages))
	for _, cs := range configStorages {
		configMap[cs.ID] = cs
	}

	var result []engine.StorageInfo
	for _, ns := range nodeStorages {
		if !strings.Contains(ns.Content, "rootdir") && !strings.Contains(ns.Content, "images") {
			continue
		}
		if ns.Active == 0 || ns.Enabled == 0 {
			continue
		}
		info := engine.StorageInfo{
			ID:         ns.ID,
			Type:       ns.Type,
			Content:    ns.Content,
			TotalBytes: ns.Total,
			UsedBytes:  ns.Used,
			AvailBytes: ns.Avail,
		}
		// Resolve path from config endpoint data
		if cs, ok := configMap[ns.ID]; ok {
			switch ns.Type {
			case "zfspool":
				info.Path = cs.Mountpoint
				info.Browsable = cs.Mountpoint != ""
			case "dir", "nfs", "nfs4", "cifs":
				info.Path = cs.Path
				info.Browsable = cs.Path != ""
			default:
				info.Browsable = false
			}
		}
		result = append(result, info)
	}
	return result, nil
}

// listStoragesFallback uses the config-only endpoint (no capacity data).
func (m *Manager) listStoragesFallback(ctx context.Context) ([]engine.StorageInfo, error) {
	storages, err := m.client.ListStorages(ctx)
	if err != nil {
		return nil, err
	}
	var result []engine.StorageInfo
	for _, si := range storages {
		if !strings.Contains(si.Content, "rootdir") && !strings.Contains(si.Content, "images") {
			continue
		}
		info := engine.StorageInfo{
			ID:      si.ID,
			Type:    si.Type,
			Content: si.Content,
		}
		switch si.Type {
		case "zfspool":
			info.Path = si.Mountpoint
			info.Browsable = si.Mountpoint != ""
		case "dir", "nfs", "nfs4", "cifs":
			info.Path = si.Path
			info.Browsable = si.Path != ""
		default:
			info.Browsable = false
		}
		result = append(result, info)
	}
	return result, nil
}

func (m *Manager) GetStorageInfo(ctx context.Context, storageID string) (*engine.StorageInfo, error) {
	si, err := m.client.GetStorageInfo(ctx, storageID)
	if err != nil {
		return nil, err
	}

	info := &engine.StorageInfo{
		ID:   si.ID,
		Type: si.Type,
	}

	// Resolve filesystem path based on storage type
	switch si.Type {
	case "zfspool":
		info.Path = si.Mountpoint
		info.Browsable = si.Mountpoint != ""
	case "dir", "nfs", "nfs4", "cifs":
		info.Path = si.Path
		info.Browsable = si.Path != ""
	default:
		// lvmthin, lvm, iscsi, etc. — block storage, not browsable
		info.Browsable = false
	}

	return info, nil
}

func (m *Manager) ListPCIDevices(ctx context.Context) ([]engine.PCIDevice, error) {
	devices, err := m.client.ListPCIDevices(ctx)
	if err != nil {
		return nil, err
	}
	var result []engine.PCIDevice
	for _, d := range devices {
		result = append(result, engine.PCIDevice{
			ID:         d.ID,
			Class:      d.Class,
			Vendor:     d.Vendor,
			VendorName: d.VendorName,
			DeviceName: d.DeviceName,
		})
	}
	return result, nil
}

// zfsSubvolRe matches the volume names PVE gives container volumes on a
// zfspool storage. Anything else is refused rather than passed to zfs.
var zfsSubvolRe = regexp.MustCompile(`^subvol-[0-9]+-disk-[0-9]+$`)

// zfsPoolRe matches a zfspool storage's pool setting (a pool or dataset path).
var zfsPoolRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*(/[A-Za-z0-9][A-Za-z0-9_.:-]*)*$`)

// VolumeIdentity reads the ZFS guid of a container volume on a zfspool
// storage. The guid does not change when PVE renames the dataset during a
// move_volume reassignment, so it identifies the data wherever it ends up.
func (m *Manager) VolumeIdentity(ctx context.Context, volumeID string) (*engine.VolumeIdentity, error) {
	storage, volname, ok := strings.Cut(volumeID, ":")
	if !ok || storage == "" {
		return nil, fmt.Errorf("volume %q: not a storage:volume ID", volumeID)
	}
	pool, err := m.zfsPool(ctx, storage)
	if err != nil {
		return nil, fmt.Errorf("volume %q: %w", volumeID, err)
	}
	if !zfsSubvolRe.MatchString(volname) {
		return nil, fmt.Errorf("volume %q: unexpected ZFS volume name", volumeID)
	}
	dataset := pool + "/" + volname
	guid, err := m.zfsGUID(ctx, dataset)
	if err != nil {
		return nil, fmt.Errorf("volume %q: reading ZFS guid of %s: %w", volumeID, dataset, err)
	}
	return &engine.VolumeIdentity{VolumeID: volumeID, Storage: storage, Dataset: dataset, GUID: guid}, nil
}

// zfsGUIDRe matches a ZFS guid as printed by zfs get -p (an unsigned 64-bit
// decimal).
var zfsGUIDRe = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

// readZFSGUID runs zfs get for one filesystem dataset. Reading properties does
// not need root.
func readZFSGUID(ctx context.Context, dataset string) (string, error) {
	out, err := exec.CommandContext(ctx, "zfs", "get", "-H", "-p", "-o", "value", "guid", dataset).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	guid := strings.TrimSpace(string(out))
	if !zfsGUIDRe.MatchString(guid) {
		return "", fmt.Errorf("unexpected guid %q", guid)
	}
	return guid, nil
}

func (m *Manager) StartMoveVolume(ctx context.Context, mv engine.VolumeMove) (string, error) {
	upid, err := m.client.StartMoveVolumeToCT(ctx, mv.FromCTID, mv.FromKey, mv.ToCTID, mv.ToKey, mv.FromDigest, mv.ToDigest)
	if err != nil && refusedBeforeTask(err) {
		return "", fmt.Errorf("%w: %w", engine.ErrTaskNotStarted, err)
	}
	return upid, err
}

// refusedBeforeTask reports whether err is PVE's answer to a request that
// starts a task, given before any handler code ran: a parameter error (400,
// schema validation) or a permission error (403). A 500 does not count:
// PVE's own checks die with 500, but so can fork_worker after the worker
// was released (RESTEnvironment active_workers), so the task may be running.
// Transport and proxy errors (e.g. 502, 595, 596) do not count either.
func refusedBeforeTask(err error) bool {
	var pErr *ProxmoxError
	if !errors.As(err, &pErr) {
		return false
	}
	switch pErr.StatusCode {
	case 400, 403:
		return true
	}
	return false
}

func (m *Manager) WaitTask(ctx context.Context, upid string) error {
	return m.client.WaitForTask(ctx, upid, defaultTaskTimeout)
}

func (m *Manager) TaskStatus(ctx context.Context, upid string) (*engine.TaskState, error) {
	running, exit, err := m.client.TaskStatus(ctx, upid)
	if err != nil {
		return nil, err
	}
	return &engine.TaskState{Running: running, ExitStatus: exit}, nil
}

func (m *Manager) IsHAManaged(ctx context.Context, ctid int) (bool, error) {
	return m.client.IsHAManaged(ctx, ctid)
}

func (m *Manager) ListSnapshots(ctx context.Context, ctid int) ([]string, error) {
	return m.client.ListSnapshots(ctx, ctid)
}

// zfsPool returns the pool setting of a zfspool storage.
func (m *Manager) zfsPool(ctx context.Context, storage string) (string, error) {
	storages, err := m.client.ListStorages(ctx)
	if err != nil {
		return "", err
	}
	for _, si := range storages {
		if si.ID != storage {
			continue
		}
		if si.Type != "zfspool" {
			return "", fmt.Errorf("%s storage %q: %w", si.Type, storage, engine.ErrNoVolumeIdentity)
		}
		if !zfsPoolRe.MatchString(si.Pool) {
			return "", fmt.Errorf("storage %q: unexpected pool %q", storage, si.Pool)
		}
		return si.Pool, nil
	}
	return "", fmt.Errorf("storage %q not found", storage)
}

// FindVolumesByGUID lists the container volumes directly under a zfspool
// storage's pool whose guid is guid. It finds a volume whose new name was
// never recorded, e.g. after PVE renamed it during a move and then failed.
// It only reads. Callers must treat anything but exactly one match as
// ambiguous.
func (m *Manager) FindVolumesByGUID(ctx context.Context, storage, guid string) ([]engine.VolumeIdentity, error) {
	if !zfsGUIDRe.MatchString(guid) {
		return nil, fmt.Errorf("invalid guid %q", guid)
	}
	pool, err := m.zfsPool(ctx, storage)
	if err != nil {
		return nil, err
	}
	out, err := m.zfsList(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("listing datasets of %s: %w", pool, err)
	}
	datasets, err := parseZFSList(out)
	if err != nil {
		return nil, fmt.Errorf("listing datasets of %s: %w", pool, err)
	}
	var found []engine.VolumeIdentity
	for _, d := range datasets {
		if d.GUID != guid {
			continue
		}
		volname, ok := strings.CutPrefix(d.Name, pool+"/")
		if !ok || !zfsSubvolRe.MatchString(volname) {
			return nil, fmt.Errorf("guid %s belongs to %s, which is not a container volume of storage %q", guid, d.Name, storage)
		}
		found = append(found, engine.VolumeIdentity{VolumeID: storage + ":" + volname, Storage: storage, Dataset: d.Name, GUID: guid})
	}
	return found, nil
}

// readZFSList lists a pool's filesystems one level deep with their guids.
func readZFSList(ctx context.Context, pool string) (string, error) {
	out, err := exec.CommandContext(ctx, "zfs", "list", "-H", "-p", "-o", "name,guid", "-t", "filesystem", "-d", "1", pool).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return string(out), nil
}
