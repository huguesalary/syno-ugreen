package main

// The test matrix: every DSM pool layout with up to 4 disks, and which ones
// the test disks allow right now.

import (
	"fmt"
	"sort"
)

// Level is a DSM pool type.
type Level struct {
	Key    string // used in case names
	Name   string // as Storage Manager shows it
	Counts []int  // disk counts the matrix builds
	SHR    bool   // SHR or SHR-2: disk sizes change the layout
}

var levels = []Level{
	{Key: "basic", Name: "Basic", Counts: []int{1}},
	{Key: "jbod", Name: "JBOD", Counts: []int{1, 2, 3, 4}},
	{Key: "raid0", Name: "RAID 0", Counts: []int{2, 3, 4}},
	{Key: "raid1", Name: "RAID 1", Counts: []int{2, 3, 4}},
	{Key: "raid5", Name: "RAID 5", Counts: []int{3, 4}},
	{Key: "raid6", Name: "RAID 6", Counts: []int{4}},
	{Key: "raid10", Name: "RAID 10", Counts: []int{4}},
	{Key: "shr", Name: "SHR", Counts: []int{1, 2, 3, 4}, SHR: true},
	{Key: "shr2", Name: "SHR-2", Counts: []int{4}, SHR: true},
}

func levelByKey(key string) *Level {
	for i := range levels {
		if levels[i].Key == key {
			return &levels[i]
		}
	}
	return nil
}

// deviceTypeKey names the DSM device_type a level and disk count need. SHR on
// one disk has its own name.
func deviceTypeKey(level string, disks int) string {
	if level == "shr" && disks == 1 {
		return "shr@1"
	}
	return level
}

// deviceTypeCandidates are the device_type names probe tries for each key, in
// order. Only shr_with_1_disk_protect has been seen in Storage Manager's own
// requests.
var deviceTypeCandidates = map[string][]string{
	"basic":  {"basic"},
	"jbod":   {"jbod", "raid_linear", "linear"},
	"raid0":  {"raid_0", "raid0"},
	"raid1":  {"raid_1", "raid1"},
	"raid5":  {"raid_5", "raid5"},
	"raid6":  {"raid_6", "raid6"},
	"raid10": {"raid_10", "raid10"},
	"shr@1":  {"shr_without_disk_protect", "shr_with_1_disk_protect"},
	"shr":    {"shr_with_1_disk_protect"},
	"shr2":   {"shr_with_2_disk_protect"},
}

// probeDisks is how many disks probe estimates each key with: the fewest the
// matrix uses for it.
func probeDisks(key string) int {
	if key == "shr@1" {
		return 1
	}
	return levelByKey(key).Counts[0]
}

// Case is one pool to build.
type Case struct {
	Name     string
	Level    *Level
	Disks    int
	TwoSizes bool   // SHR over disks of two sizes, so the pool has two arrays
	NoLVM    string // a single-volume pool with this filesystem directly on the array
	Why      string // what the case covers (quick tier)
}

// quickCases test each distinct thing syno-ugreen meets once, with the fewest
// disks. A layout that is only a bigger version of one of them is left out:
//
//   - RAID 1 on 2-4 disks is Basic with more members (raid1 either way).
//   - JBOD, RAID 0, RAID 5 on more disks: the same md level, more members.
//   - SHR on 2-4 equal disks: SHR's partitions (shr-1) holding raid1 or raid5
//     (basic, raid5). SHR-2 on equal disks: SHR's partitions holding raid6.
//   - SHR over more arrays or other levels: shr-sizes-3 already has two
//     arrays of different levels with a volume across both.
//
// Every case has two volumes, btrfs and ext4, so each layout is tested with
// both filesystems and with more than one volume.
//
// Except the no-LVM cases: single-volume pools, the only kind DSM 6 made by
// default ("better performance"), with the filesystem directly on the array.
// syno-ugreen handles these differently (phase1 shrinks the filesystem), so
// both filesystems are tested; the level doesn't matter there either.
var quickCases = []struct{ name, why string }{
	{"basic-1", "raid1, one member"},
	{"jbod-1", "linear"},
	{"raid0-2", "raid0"},
	{"raid5-3", "raid5"},
	{"raid6-4", "raid6"},
	{"raid10-4", "raid10"},
	{"shr-1", "SHR's partitions"},
	{"shr-sizes-3", "two arrays (raid5 + raid1), a volume across both"},
	{"basic-1-nolvm-btrfs", "no LVM: btrfs directly on the array"},
	{"basic-1-nolvm-ext4", "no LVM: ext4 directly on the array"},
}

// twoSizeCases are SHR pools that need one disk smaller than the others.
func twoSizeCases() []Case {
	shr, shr2 := levelByKey("shr"), levelByKey("shr2")
	return []Case{
		{Name: "shr-sizes-4", Level: shr, Disks: 4, TwoSizes: true},
		{Name: "shr-sizes-3", Level: shr, Disks: 3, TwoSizes: true},
		{Name: "shr2-sizes-4", Level: shr2, Disks: 4, TwoSizes: true},
	}
}

// allCases returns the cases of a tier: quick (each distinct layout once) or
// full (every layout at every disk count, the two-size cases, then every
// non-SHR layout without LVM).
func allCases(tier string) ([]Case, error) {
	var full []Case
	for i := range levels {
		l := &levels[i]
		for _, n := range l.Counts {
			full = append(full, Case{Name: fmt.Sprintf("%s-%d", l.Key, n), Level: l, Disks: n})
		}
	}
	full = append(full, twoSizeCases()...)
	// Single-volume pools: every level but SHR, which always uses LVM.
	for i := range levels {
		l := &levels[i]
		if l.SHR {
			continue
		}
		for _, n := range l.Counts {
			for _, fs := range []string{"btrfs", "ext4"} {
				full = append(full, Case{Name: fmt.Sprintf("%s-%d-nolvm-%s", l.Key, n, fs), Level: l, Disks: n, NoLVM: fs})
			}
		}
	}
	switch tier {
	case "full":
		return full, nil
	case "quick":
		var out []Case
		for _, q := range quickCases {
			for _, c := range full {
				if c.Name == q.name {
					c.Why = q.why
					out = append(out, c)
				}
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("unknown tier %q (quick or full)", tier)
}

// findCase looks a case up by name in the full tier.
func findCase(name string) (Case, error) {
	cases, _ := allCases("full")
	for _, c := range cases {
		if c.Name == name {
			return c, nil
		}
	}
	return Case{}, fmt.Errorf("no case named %q - run `build-dsm-array cases --tier full`", name)
}

// minSizeGap is how much smaller a disk must be for SHR to give it a layer of
// its own.
const minSizeGap = 4 << 30

// usableDisks returns the disks the suite may use: test disks that are free
// or only in pools the suite made.
func usableDisks(s *Storage) []Disk {
	var out []Disk
	for _, d := range s.internalDisks() {
		if !d.Test {
			continue
		}
		if d.UsedBy == "" {
			out = append(out, d)
			continue
		}
		if p := s.pool(d.UsedBy); p != nil && p.ours() {
			out = append(out, d)
		}
	}
	return out
}

// chooseDisks picks the disks for a case, or says why the NAS can't build it.
// Disks holding DSM's system come last, so one stays out of the case if it
// can and DSM keeps its system while the case's disks are away.
func chooseDisks(c Case, s *Storage) ([]Disk, string) {
	disks := usableDisks(s)
	if len(disks) < c.Disks {
		return nil, fmt.Sprintf("needs %d test disks, %d are free or in build-dsm-array pools", c.Disks, len(disks))
	}
	sort.SliceStable(disks, func(i, j int) bool { return !disks[i].System && disks[j].System })
	out, why := chooseBySize(c, disks)
	sort.SliceStable(out, func(i, j int) bool { return out[i].SlotID < out[j].SlotID })
	return out, why
}

func chooseBySize(c Case, disks []Disk) ([]Disk, string) {
	if c.TwoSizes {
		return chooseTwoSizes(c, disks)
	}
	// Disks of one size, so SHR makes a single array. Prefer the size with
	// the most disks.
	bySize := map[uint64][]Disk{}
	for _, d := range disks {
		bySize[d.NativeSize()] = append(bySize[d.NativeSize()], d)
	}
	var best []Disk
	for _, group := range bySize {
		if len(group) > len(best) || (len(group) == len(best) && minSlot(group) < minSlot(best)) {
			best = group
		}
	}
	if len(best) >= c.Disks {
		return best[:c.Disks], ""
	}
	if c.Level.SHR {
		return nil, fmt.Sprintf("needs %d disks of the same size", c.Disks)
	}
	return disks[:c.Disks], ""
}

func minSlot(disks []Disk) int {
	m := disks[0].SlotID
	for _, d := range disks {
		m = min(m, d.SlotID)
	}
	return m
}

// chooseTwoSizes picks one small disk and c.Disks-1 bigger ones of the same
// size, so SHR builds two arrays. Without a disk that is really smaller, it
// marks one to be made smaller.
func chooseTwoSizes(c Case, disks []Disk) ([]Disk, string) {
	sorted := append([]Disk(nil), disks...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].NativeSize() < sorted[j].NativeSize() })
	small := sorted[0]
	bySize := map[uint64][]Disk{}
	for _, d := range sorted[1:] {
		if d.NativeSize() >= small.NativeSize()+minSizeGap {
			bySize[d.NativeSize()] = append(bySize[d.NativeSize()], d)
		}
	}
	for _, group := range bySize {
		if len(group) >= c.Disks-1 {
			out := append([]Disk{small}, group[:c.Disks-1]...)
			sort.SliceStable(out, func(i, j int) bool { return out[i].SlotID < out[j].SlotID })
			return out, ""
		}
	}
	// No disk is really smaller: make one look smaller than c.Disks-1 disks
	// of one size. Another disk first (a bigger HDD next to SSDs: HDDs
	// support HPA more often than SSDs), else one of those c.Disks-1.
	same := map[uint64][]Disk{}
	for _, d := range disks {
		same[d.NativeSize()] = append(same[d.NativeSize()], d)
	}
	for size, group := range same {
		if len(group) < c.Disks-1 {
			continue
		}
		for _, d := range disks {
			if d.NativeSize() != size {
				d.ShrinkTo = size / 100 * shrinkPercent
				out := append(append([]Disk(nil), group[:c.Disks-1]...), d)
				sort.SliceStable(out, func(i, j int) bool { return out[i].SlotID < out[j].SlotID })
				return out, ""
			}
		}
		if len(group) >= c.Disks {
			out := append([]Disk(nil), group[:c.Disks]...)
			out[len(out)-1].ShrinkTo = size / 100 * shrinkPercent
			return out, ""
		}
	}
	return nil, fmt.Sprintf("needs %d disks of the same size (one is made smaller), or 1 smaller and %d bigger ones of the same size", c.Disks, c.Disks-1)
}

// plannedVolume is one volume a case creates.
type plannedVolume struct {
	FS      string
	SizeMiB uint64
}

const (
	mib = 1 << 20
	gib = 1 << 30
)

// volumePlan sizes a case's two volumes, btrfs then ext4, from the pool size
// DSM estimated: 60% and 40%. It leaves 2% for DSM's own reserved space. In the two-size cases volume_1 is
// bigger than the first array, so it spans both; volume_2 sits on the second.
func volumePlan(c Case, poolBytes uint64) []plannedVolume {
	if c.NoLVM != "" {
		// The volume is the whole array.
		return []plannedVolume{{c.NoLVM, poolBytes / mib}}
	}
	usable := poolBytes / 100 * 98 / gib * gib
	if c.TwoSizes {
		return []plannedVolume{{"btrfs", (usable - 10*gib) / mib}, {"ext4", 8 * gib / mib}}
	}
	first := usable / 100 * 60 / gib * gib
	return []plannedVolume{{"btrfs", first / mib}, {"ext4", (usable - first) / mib}}
}

// diskIDs returns the disks' DSM ids (sda...).
func diskIDs(disks []Disk) []string {
	out := make([]string, len(disks))
	for i, d := range disks {
		out[i] = d.ID
	}
	return out
}

func (c Case) String() string {
	s := fmt.Sprintf("%s on %d disk", c.Level.Name, c.Disks)
	if c.Disks > 1 {
		s += "s"
	}
	if c.TwoSizes {
		s += " of two sizes"
	}
	if c.NoLVM != "" {
		return s + ", no LVM, one " + c.NoLVM + " volume"
	}
	return s + ", btrfs and ext4 volumes"
}
