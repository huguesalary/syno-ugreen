package main

// Talking to DSM's storage web API through synowebapi, the way Storage Manager
// does. Pools and volumes made this way are the same as the wizard's.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// webAPI runs one DSM web API method. synowebapi implements it on DSM; tests
// use a fake.
type webAPI interface {
	call(api, method string, params map[string]any) (json.RawMessage, error)
}

// synowebapi runs `synowebapi --exec`, which needs root.
type synowebapi struct{}

func (synowebapi) call(api, method string, params map[string]any) (json.RawMessage, error) {
	args := []string{"--exec", "api=" + api, "method=" + method, "version=1"}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b, err := json.Marshal(params[k])
		if err != nil {
			return nil, err
		}
		args = append(args, k+"="+string(b))
	}
	var stderr bytes.Buffer
	cmd := exec.Command("synowebapi", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	data, perr := parseWebAPI(out)
	if perr != nil {
		if err != nil {
			return nil, fmt.Errorf("%s %s: %v: %s", api, method, err, strings.TrimSpace(stderr.String()))
		}
		return nil, fmt.Errorf("%s %s: %w", api, method, perr)
	}
	return data, nil
}

// parseWebAPI reads synowebapi's output: a "[Line N] Exec WebAPI: ..." log line
// (which itself contains braces), then the JSON reply on lines of its own.
func parseWebAPI(out []byte) (json.RawMessage, error) {
	start := -1
	for i := 0; i < len(out); {
		if out[i] == '{' {
			start = i
			break
		}
		nl := bytes.IndexByte(out[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
	}
	if start < 0 {
		return nil, fmt.Errorf("no JSON reply in %q", truncate(string(out), 300))
	}
	var reply struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
		Error   *struct {
			Code   int             `json:"code"`
			Errors json.RawMessage `json:"errors"`
		} `json:"error"`
	}
	if err := json.NewDecoder(bytes.NewReader(out[start:])).Decode(&reply); err != nil {
		return nil, fmt.Errorf("bad JSON reply: %v", err)
	}
	if !reply.Success {
		if reply.Error != nil {
			msg := fmt.Sprintf("DSM error code %d", reply.Error.Code)
			if len(reply.Error.Errors) > 0 && string(reply.Error.Errors) != "null" {
				msg += " " + string(reply.Error.Errors)
			}
			return nil, errors.New(msg)
		}
		return nil, errors.New("DSM returned success=false")
	}
	return reply.Data, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// Disk is one drive in load_info.
type Disk struct {
	ID        string `json:"id"`
	Name      string `json:"longName"`
	Model     string `json:"model"`
	Serial    string `json:"serial"`
	SizeTotal string `json:"size_total"`
	IsSSD     bool   `json:"isSsd"`
	UsedBy    string `json:"used_by"`
	Status    string `json:"status"`
	SlotID    int    `json:"slot_id"`
	Container struct {
		Type string `json:"type"`
	} `json:"container"`
	Test     bool   `json:"-"` // named with `disks`: the suite may erase it
	Native   uint64 `json:"-"` // size in bytes without its HPA, if it has one
	ShrinkTo uint64 `json:"-"` // bytes the case makes it look like, if not 0
	System   bool   `json:"-"` // holds a working copy of DSM's system (md0)
}

// Size returns the disk size in bytes.
func (d Disk) Size() uint64 {
	n, _ := strconv.ParseUint(d.SizeTotal, 10, 64)
	return n
}

// NativeSize is the disk's real size, whatever its HPA makes it look like.
func (d Disk) NativeSize() uint64 {
	if d.Native > 0 {
		return d.Native
	}
	return d.Size()
}

func (d Disk) String() string {
	return fmt.Sprintf("%s (%s, %s, serial %s, %d GB)", d.Name, d.ID, d.Model, d.Serial, d.Size()/1e9)
}

// Pool is one storage pool in load_info.
type Pool struct {
	ID         string   `json:"id"`
	UUID       string   `json:"uuid"` // the LVM VG's UUID
	Desc       string   `json:"desc"`
	DeviceType string   `json:"device_type"`
	Status     string   `json:"status"`
	Disks      []string `json:"disks"`
	SpacePath  string   `json:"space_path"`
	RaidType   string   `json:"raidType"` // multiple (LVM) or single (no LVM)
	Raids      []struct {
		RaidPath string `json:"raidPath"`
	} `json:"raids"`
	Size struct {
		Total string `json:"total"`
	} `json:"size"`
}

// Volume is one volume in load_info.
type Volume struct {
	ID         string `json:"id"`
	PoolPath   string `json:"pool_path"`
	FSType     string `json:"fs_type"`
	VolPath    string `json:"vol_path"`
	Status     string `json:"status"`
	IsWritable bool   `json:"is_writable"`
}

// Storage is the part of load_info the suite uses.
type Storage struct {
	Disks        []Disk        `json:"disks"`
	Pools        []Pool        `json:"storagePools"`
	Volumes      []Volume      `json:"volumes"`
	MissingPools []MissingPool `json:"missing_pools"` // pools DSM knows whose disks were gone
}

// MissingPool is a pool DSM remembers but hasn't assembled, for example after
// its disks were pulled and put back.
type MissingPool struct {
	ID          string   `json:"id"`
	UUID        string   `json:"uuid"`
	Status      string   `json:"status"`
	CanAssemble bool     `json:"can_assemble"`
	Disks       []string `json:"disks"`
}

// reassemble assembles a pool DSM lists as missing, like Storage Manager's
// Online Assemble.
func reassemble(api webAPI, poolUUID string) error {
	_, err := api.call("SYNO.Storage.CGI.Pool", "reassemble", map[string]any{"space_uuid": poolUUID, "force": false})
	return err
}

// suitePrefix starts the description of every pool the suite creates. Only
// those pools are ever deleted.
const suitePrefix = "build-dsm-array:"

func (p Pool) ours() bool { return strings.HasPrefix(p.Desc, suitePrefix) }

// internalDisks returns the NAS's own drives, in bay order.
func (s *Storage) internalDisks() []Disk {
	var out []Disk
	for _, d := range s.Disks {
		if d.Container.Type == "" || d.Container.Type == "internal" {
			out = append(out, d)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SlotID < out[j].SlotID })
	return out
}

func (s *Storage) pool(id string) *Pool {
	for i := range s.Pools {
		if s.Pools[i].ID == id {
			return &s.Pools[i]
		}
	}
	return nil
}

func (s *Storage) poolVolumes(poolID string) []Volume {
	var out []Volume
	for _, v := range s.Volumes {
		if v.PoolPath == poolID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func loadInfo(api webAPI) (*Storage, error) {
	data, err := api.call("SYNO.Storage.CGI.Storage", "load_info", nil)
	if err != nil {
		return nil, err
	}
	var s Storage
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("load_info: %v", err)
	}
	return &s, nil
}

// estimateSize asks DSM how big a new pool on disks would be. It changes
// nothing; DSM refuses a device type it doesn't know or a disk count the
// level doesn't allow.
func estimateSize(api webAPI, deviceType string, disks []string) (uint64, error) {
	data, err := api.call("SYNO.Storage.CGI.Pool", "estimate_size", map[string]any{
		"estimate_for": "create",
		"disk_id":      disks,
		"device_type":  deviceType,
	})
	if err != nil {
		return 0, err
	}
	var r struct {
		Size string `json:"size"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(r.Size, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("estimate_size: size %q", r.Size)
	}
	return n, nil
}

// createPoolWithVolume creates a pool on disks and its first volume, as the
// Storage Manager wizard does. With lvm false it makes a single-volume pool,
// the volume directly on the array: the wizard's "single volume" pool type,
// which it only offers with allow_create_single_pool="yes" in synoinfo.conf.
func createPoolWithVolume(api webAPI, deviceType string, disks []string, desc, fsType string, sizeMiB uint64, lvm bool) error {
	_, err := api.call("SYNO.Storage.CGI.Volume", "create", map[string]any{
		"disk_id":          disks,
		"pool_path":        "",
		"fs_type":          fsType,
		"device_type":      deviceType,
		"is_disk_check":    false,
		"is_pool_child":    lvm,
		"allocate_size":    strconv.FormatUint(sizeMiB, 10),
		"vol_desc":         "build-dsm-array",
		"enable_dedupe":    false,
		"atime_opt":        "noatime",
		"spare_disk_count": "0",
		"desc":             desc,
		"force":            false,
		"limitNum":         "24",
		"blocking":         false,
	})
	return err
}

// createVolume adds a volume to an existing pool.
func createVolume(api webAPI, poolID, fsType string, sizeMiB uint64) error {
	_, err := api.call("SYNO.Storage.CGI.Volume", "create_on_existing_pool", map[string]any{
		"pool_path":     poolID,
		"allocate_size": strconv.FormatUint(sizeMiB, 10),
		"fs_type":       fsType,
		"vol_attr":      "generic",
		"vol_desc":      "build-dsm-array",
		"atime_opt":     "noatime",
		"force":         false,
		"enable_dedupe": false,
	})
	return err
}

// deletePool deletes a pool's volumes, then the pool, like Storage Manager.
func deletePool(api webAPI, s *Storage, poolID string) error {
	var ids []string
	for _, v := range s.poolVolumes(poolID) {
		ids = append(ids, v.ID)
	}
	if len(ids) > 0 {
		if _, err := api.call("SYNO.Storage.CGI.Volume", "pre_delete_check", map[string]any{"space_id": ids}); err != nil {
			return err
		}
		if _, err := api.call("SYNO.Storage.CGI.Volume", "delete", map[string]any{"space_id": ids, "force": true}); err != nil {
			return err
		}
		if err := waitFor(api, "volumes of "+poolID+" deleted", 10*time.Minute, func(s *Storage) (bool, string) {
			left := len(s.poolVolumes(poolID))
			return left == 0, fmt.Sprintf("%d volumes left", left)
		}); err != nil {
			return err
		}
	}
	if _, err := api.call("SYNO.Storage.CGI.Pool", "pre_delete_check", map[string]any{"space_id": poolID}); err != nil {
		return err
	}
	if _, err := api.call("SYNO.Storage.CGI.Pool", "delete", map[string]any{"space_id": poolID, "force": true}); err != nil {
		return err
	}
	return waitFor(api, poolID+" deleted", 10*time.Minute, func(s *Storage) (bool, string) {
		if p := s.pool(poolID); p != nil {
			return false, "status " + p.Status
		}
		return true, ""
	})
}

// pollInterval is how often waitFor reloads load_info.
var pollInterval = 5 * time.Second

// waitFor reloads load_info until cond is true, printing cond's status line
// when it changes.
func waitFor(api webAPI, what string, timeout time.Duration, cond func(*Storage) (bool, string)) error {
	fmt.Printf("    waiting for %s\n", what)
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		s, err := loadInfo(api)
		if err != nil {
			return err
		}
		ok, status := cond(s)
		if ok {
			return nil
		}
		if status == "" {
			return nil // cond gave up; the caller reports why
		}
		if status != last {
			fmt.Printf("      %s\n", status)
			last = status
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for %s (%s)", timeout, what, status)
		}
		time.Sleep(pollInterval)
	}
}

// volumeReady reports whether DSM has finished making the volume: it is
// writable and mounted. A pool may still be resyncing or optimizing; that
// carries on in the background.
func volumeReady(v Volume, mounts map[string]string) (bool, string) {
	if v.Status == "creating" || v.Status == "" {
		return false, v.ID + " creating"
	}
	if !v.IsWritable {
		return false, v.ID + " " + v.Status + ", not writable yet"
	}
	if _, ok := mounts[v.VolPath]; !ok {
		return false, v.ID + " " + v.Status + ", " + v.VolPath + " not mounted yet"
	}
	return true, ""
}

// readMounts returns mount point -> filesystem type from /proc/mounts. Only
// the first mount of each point counts (DSM mounts subvolumes over others).
func readMounts() map[string]string {
	out := map[string]string{}
	f, err := os.Open("/proc/mounts")
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 {
			continue
		}
		if _, seen := out[fields[1]]; !seen {
			out[fields[1]] = fields[2]
		}
	}
	return out
}
