package proxmox

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// TaskStatus reads a task's state by UPID. An error means the state is
// unknown; it never means the task did not run.
func (c *Client) TaskStatus(ctx context.Context, upid string) (running bool, exitStatus string, err error) {
	if upid == "" {
		return false, "", fmt.Errorf("task status: empty UPID")
	}
	var ts taskStatus
	path := fmt.Sprintf("/nodes/%s/tasks/%s/status", c.node, url.PathEscape(upid))
	if err := c.doRequest(ctx, "GET", path, nil, &ts); err != nil {
		return false, "", fmt.Errorf("reading task %s: %w", upid, err)
	}
	switch ts.Status {
	case "running":
		return true, "", nil
	case "stopped":
		return false, ts.ExitStatus, nil
	default:
		return false, "", fmt.Errorf("reading task %s: unknown status %q", upid, ts.Status)
	}
}

// haResource is one entry of GET /cluster/ha/resources.
type haResource struct {
	SID string `json:"sid"`
}

// IsHAManaged reports whether container ctid is an HA resource. Any error
// leaves the answer unknown, and callers must treat that as managed.
func (c *Client) IsHAManaged(ctx context.Context, ctid int) (bool, error) {
	var res []haResource
	if err := c.doRequest(ctx, "GET", "/cluster/ha/resources", nil, &res); err != nil {
		return false, fmt.Errorf("listing HA resources: %w", err)
	}
	id := strconv.Itoa(ctid)
	for _, r := range res {
		// "ct:N" for containers; a bare "N" is ambiguous, so count it too.
		if r.SID == "ct:"+id || r.SID == id {
			return true, nil
		}
	}
	return false, nil
}

// snapshotEntry is one entry of GET /nodes/{node}/lxc/{vmid}/snapshot.
type snapshotEntry struct {
	Name string `json:"name"`
}

// ListSnapshots returns the names of container ctid's snapshots, without the
// "current" pseudo-entry PVE adds.
func (c *Client) ListSnapshots(ctx context.Context, ctid int) ([]string, error) {
	var entries []snapshotEntry
	path := fmt.Sprintf("/nodes/%s/lxc/%d/snapshot", c.node, ctid)
	if err := c.doRequest(ctx, "GET", path, nil, &entries); err != nil {
		return nil, fmt.Errorf("listing snapshots of container %d: %w", ctid, err)
	}
	var names []string
	for _, e := range entries {
		if e.Name != "" && e.Name != "current" {
			names = append(names, e.Name)
		}
	}
	return names, nil
}

// zfsDatasetGUID is one line of zfs list -H -p -o name,guid.
type zfsDatasetGUID struct {
	Name string
	GUID string
}

// parseZFSList parses zfs list -H -p -o name,guid output.
func parseZFSList(out string) ([]zfsDatasetGUID, error) {
	var res []zfsDatasetGUID
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		name, guid, ok := strings.Cut(line, "\t")
		if !ok || !zfsGUIDRe.MatchString(guid) {
			return nil, fmt.Errorf("unexpected zfs list line %q", line)
		}
		res = append(res, zfsDatasetGUID{Name: name, GUID: guid})
	}
	return res, nil
}
