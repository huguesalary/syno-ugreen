package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Phase names, in order.
const (
	PhaseNone        = ""
	PhaseConsolidate = "consolidate"
	PhasePreflight   = "preflight"
	Phase1           = "phase1"
	Phase2           = "phase2"
	Phase3           = "phase3"
	Phase4           = "phase4"
)

var phaseOrder = []string{PhaseNone, PhaseConsolidate, PhasePreflight, Phase1, Phase2, Phase3, Phase4}

func phaseIndex(p string) int {
	for i, x := range phaseOrder {
		if x == p {
			return i
		}
	}
	return -1
}

// Member is one partition of the array, in md role order.
type Member struct {
	Role   int    `json:"role"`
	Dev    string `json:"dev"`     // e.g. /dev/sdd3 when recorded; sdX letters can change
	Disk   string `json:"disk"`    // e.g. sdd
	DevExt string `json:"dev_ext"` // partition suffix: "3" or "p2"
	Serial string `json:"serial"`  // the disk's serial number
	DiskID int64  `json:"disk_id"` // UGOS's id for the disk

	// The GPT partition name before phase3 set it to "primary".
	OrigPartLabel string `json:"orig_part_label"`
}

// layoutLVM marks an array that already held LVM when preflight ran.
const layoutLVM = "lvm"

// Volume is one LVM volume of an array that already held LVM.
type Volume struct {
	OrigName  string `json:"orig_name"`   // e.g. volume_1
	Name      string `json:"name"`        // e.g. volume3
	MountPt   string `json:"mount_point"` // e.g. /volume3
	FSType    string `json:"fs_type"`     // btrfs or ext4
	OrigLabel string `json:"orig_label"`  // filesystem label before phase3
	DevID     string `json:"btrfs_devid"`
	FSUUID    string `json:"fs_uuid"`

	// Filesystem features phase3 turned on; rollback turns them off again.
	FSAdded []string `json:"fs_features_added,omitempty"`
}

// State is everything the steps record about one array's conversion. It is
// saved to state.json after every step.
type State struct {
	// The array, as preflight found it
	ArrayUUID string   `json:"array_uuid"` // colon form, as mdadm prints it
	MD        string   `json:"md"`         // e.g. /dev/md91
	Level     string   `json:"level"`
	Devices   int      `json:"devices"`
	Members   []Member `json:"members"`
	FSType    string   `json:"fs_type"` // btrfs, ext4, or LVM2_member when the array holds LVM
	FSAdded   []string `json:"fs_features_added,omitempty"`
	DevID     string   `json:"btrfs_devid"`

	// The names UGOS will use
	Unit    string `json:"unit"`    // storage_serv's systemd unit
	MDName  string `json:"md_name"` // UGREEN-DATA-<platform>-<6 chars>
	VG      string `json:"vg"`      // ug_<id>_<time>_poolN
	Pool    string `json:"pool"`    // poolN
	Volume  string `json:"volume"`  // volumeN
	MountPt string `json:"mount_point"`

	// Phase1 and phase2: shrinking and moving the first 4 MiB
	ShrinkB  uint64 `json:"shrink_bytes"`
	FSBytes  uint64 `json:"fs_bytes_after_shrink"`
	PEBytes  uint64 `json:"pe_bytes"`  // LVM extent size, 4 MiB
	N        uint64 `json:"pe_count"`  // number of extents; rollback needs it
	HeadFile string `json:"head_file"` // the saved first 4 MiB

	// Phase3 and phase4
	FSUUID   string `json:"fs_uuid"`
	DBBackup string `json:"db_backup"` // UGOS's database before phase4 changed it

	// What phase3 renames, as preflight found it. Rollback puts it back.
	OrigMDName  string `json:"orig_md_name,omitempty"`
	OrigFSLabel string `json:"orig_fs_label,omitempty"`

	// Set when the array already held LVM (e.g. an SHR pool). Empty means
	// btrfs directly on the array.
	Layout     string   `json:"layout,omitempty"` // "" or layoutLVM
	OrigVG     string   `json:"orig_vg,omitempty"`
	Volumes    []Volume `json:"volumes,omitempty"`
	OtherLVs   []string `json:"other_lvs,omitempty"` // LVs left as they are, e.g. syno_vg_reserved_area
	OrigVGTags []string `json:"orig_vg_tags,omitempty"`

	// Set by consolidate, for a volume group that spanned several arrays.
	Consolidation *Consolidation `json:"consolidation,omitempty"`

	Phase      string    `json:"phase_done"`           // the last completed step
	Simulation bool      `json:"simulation,omitempty"` // a test run on loop devices
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
}

// stateDirFor returns the state folder for an array.
func stateDirFor(base, arrayUUID string) string {
	return filepath.Join(base, strings.ReplaceAll(arrayUUID, ":", ""))
}

func loadState(dir string) (*State, error) {
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("parse state: %w", err)
	}
	return &s, nil
}

// saveState writes s to state.json in dir.
func saveState(dir string, s *State) error {
	s.Updated = time.Now()
	if s.Created.IsZero() {
		s.Created = s.Updated
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "state.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "state.json"))
}

// require checks that prev was the last completed step.
func (s *State) require(prev string) error {
	if s == nil {
		return errors.New("no state found - run preflight first")
	}
	if s.Phase != prev {
		return fmt.Errorf("expected last completed step %q, state says %q", prev, s.Phase)
	}
	return nil
}

// mergeFeatures returns recorded plus the features in added it does not
// have yet, so that running phase3 again keeps what the first run turned on.
func mergeFeatures(recorded, added []string) []string {
	for _, f := range added {
		if !slices.Contains(recorded, f) {
			recorded = append(recorded, f)
		}
	}
	return recorded
}

// featuresTurnedOn describes the features a step just turned on.
func featuresTurnedOn(added []string) string {
	if len(added) == 0 {
		return "all already on"
	}
	return strings.Join(added, ", ") + " turned on now"
}

// IsLVM reports whether the array already held LVM when preflight ran.
func (s *State) IsLVM() bool { return s.Layout == layoutLVM }

// LVPath returns the LVM volume's device path.
func (s *State) LVPath() string { return "/dev/" + s.VG + "/" + s.Volume }
