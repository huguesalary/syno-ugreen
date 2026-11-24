package main

// "syno-ugreen simulate" builds a throwaway Synology-style array from loop
// devices and runs every step on it with --simulation. After each step it
// checks each filesystem and compares the SHA-256 of every file.
//
// It can build three layouts:
//
//	btrfs  btrfs directly on the array
//	ext4   ext4 directly on the array
//	lvm    LVM on the array, with a btrfs volume, an ext4 volume and DSM's
//	       syno_vg_reserved_area
//	shr    the lvm layout over two arrays, like SHR on disks of different
//	       sizes: a RAID10 on all 4 disks and a RAID5 on 3 of them. The btrfs
//	       volume spans both arrays and the ext4 volume is on the second, so
//	       consolidate must shrink the btrfs volume and move both.
//	shr3   the same over three arrays, like SHR on disks of three sizes: a
//	       third array, RAID1 on 2 of the disks, which the btrfs volume also
//	       spans.

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
)

const (
	simulationMD     = "/dev/md90"
	simulationVG     = "simulation_vg1"                       // the test array's volume group, in the lvm layout
	simulationMarker = ".syno-ugreen-simulation"              // cleanup only deletes a folder that has this file
	raidGUID         = "A19D880F-05FC-4D3B-A006-743F0F84911E" // "Linux RAID" partition type, as DSM uses

	// The test array's original name, which rollback must restore.
	simulationOrigMDName = "simulation:2" // DSM style: <host>:<n>
)

// simExtra is one more array in the shr layouts: SHR's next size layer, on
// partition Part of the first Disks disks.
type simExtra struct {
	MD      string
	Name    string // original md name
	Level   string // mdadm --level
	Part    int
	Disks   int
	Members []string
	UUID    string
}

// simExtraMDs are every md device the extra arrays can use.
var simExtraMDs = []string{"/dev/md91", "/dev/md92"}

// extrasFor returns the extra arrays of a layout.
func extrasFor(layout string) []simExtra {
	second := simExtra{MD: "/dev/md91", Name: "simulation:3", Level: "5", Part: 4, Disks: 3}
	third := simExtra{MD: "/dev/md92", Name: "simulation:4", Level: "1", Part: 5, Disks: 2}
	switch layout {
	case "shr":
		return []simExtra{second}
	case "shr3":
		return []simExtra{second, third}
	}
	return nil
}

// simulationLayouts are the layouts "simulate" can build, in the order
// --simulate-layout all runs them.
var simulationLayouts = []string{"btrfs", "ext4", "lvm", "shr", "shr3"}

// simulation is one test run. Its methods use h ("harness") as the receiver.
type simulation struct {
	R       *Runner
	Dir     string                  // work folder: disk images, state, mount points
	Layout  string                  // btrfs, ext4 or lvm
	DiskMiB int                     // size of each loop disk
	Keep    bool                    // leave everything in place after a pass
	Tool    func(args []string) int // the tool's own command dispatcher, run()

	Loops   []string // /dev/loopN
	Members []string // /dev/loopNp3
	UUID    string   // array UUID
	Volumes []simVolume

	// The other arrays, in the shr layouts
	Extras []simExtra
}

// multiArray reports whether the layout has several arrays.
func (h *simulation) multiArray() bool { return h.Layout == "shr" || h.Layout == "shr3" }

// lvmLayout reports whether the layout holds LVM.
func (h *simulation) lvmLayout() bool { return h.Layout == "lvm" || h.multiArray() }

// allMDs returns the test arrays' md devices, the first one first.
func (h *simulation) allMDs() []string {
	mds := []string{simulationMD}
	for _, x := range h.Extras {
		mds = append(mds, x.MD)
	}
	return mds
}

// simVolume is one filesystem of the test array, as setup made it.
type simVolume struct {
	LV            string            // LVM volume name in the lvm layout, "" otherwise
	LVBytes       uint64            // its size after setup
	FSType        string            // btrfs or ext4
	Label         string            // filesystem label
	FSUUID        string            // filesystem UUID
	Files         map[string]string // every file's relative path -> SHA-256
	MissingBefore []string          // UGOS features that were off after setup
}

func (v simVolume) fs() Filesystem { return mustFilesystem(v.FSType, "") }

func (h *simulation) path(elem ...string) string {
	return filepath.Join(append([]string{h.Dir}, elem...)...)
}

// sh runs a command, logs it, and returns its output.
func (h *simulation) sh(stdin, name string, args ...string) (string, error) {
	h.R.Logf("    $ %s", shellJoin(name, args))
	cmd := exec.Command(name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w\n%s", shellJoin(name, args), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// runTool runs one step of the tool on the test array, in simulation mode.
func (h *simulation) runTool(step string) error {
	h.R.Step("syno-ugreen --simulation %s (%s layout)", step, h.Layout)
	args := []string{
		"--simulation", "--yes",
		"--array-uuid", h.UUID,
		"--state-dir", h.path("state"),
		"--mnt", h.path("tool-mnt"),
		"--shrink-mib", "64",
		step,
	}
	if exitCode := h.Tool(args); exitCode != 0 {
		return fmt.Errorf("syno-ugreen %s exited %d", step, exitCode)
	}
	return nil
}

// Run builds the test array, runs every step and rollback on it, and checks
// the result after each one.
func (h *simulation) Run() error {
	if err := h.checkReady(); err != nil {
		return err
	}
	if err := os.MkdirAll(h.path("mnt"), 0o755); err != nil {
		return err
	}
	os.WriteFile(h.path(simulationMarker), nil, 0o600)

	if err := h.setup(); err != nil {
		return err
	}
	stateDir := stateDirFor(h.path("state"), h.UUID)

	if h.multiArray() {
		if err := h.runTool("consolidate"); err != nil {
			return err
		}
		if err := h.checkConsolidated(); err != nil {
			return err
		}
		if err := h.verifyAll(h.devices(nil, false), "after consolidate"); err != nil {
			return err
		}
	}

	// preflight to phase3: after each, check every volume. From phase2 on, the
	// volumes have their UGOS names.
	for _, step := range []string{"preflight", "phase1", "phase2", "phase3"} {
		if err := h.runTool(step); err != nil {
			return err
		}
		st, err := loadState(stateDir)
		if err != nil || st == nil {
			return fmt.Errorf("state: %v", err)
		}
		converted := step == "phase2" || step == "phase3"
		if err := h.verifyAll(h.devices(st, converted), "after "+step); err != nil {
			return err
		}
	}

	st, err := loadState(stateDir)
	if err != nil || st == nil {
		return fmt.Errorf("state: %v", err)
	}
	if err := h.checkPhase3(st); err != nil {
		return err
	}

	if err := h.runTool("phase4"); err != nil {
		return err
	}
	if st, err = loadState(stateDir); err != nil || st == nil {
		return fmt.Errorf("state: %v", err)
	}
	if err := h.checkPhase4(st, stateDir); err != nil {
		return err
	}
	for _, v := range mountedVolumes(st) {
		if _, err := h.sh("", "umount", v.MountPt); err != nil {
			return err
		}
	}
	if err := h.verifyAll(h.devices(st, true), "after phase4"); err != nil {
		return err
	}

	if err := h.runTool("rollback"); err != nil {
		return err
	}
	if err := h.checkRollback(); err != nil {
		return err
	}
	if err := h.verifyAll(h.devices(st, false), "after rollback"); err != nil {
		return err
	}

	h.R.Step("\033[1;32mSimulation PASSED (%s layout)\033[0m", h.Layout)
	if h.Keep {
		h.R.Logf("    --keep: left in place. Tear down with: syno-ugreen simulate-cleanup")
		return nil
	}
	return h.Cleanup()
}

func (h *simulation) checkReady() error {
	if err := needRoot(); err != nil {
		return err
	}
	if !slices.Contains(simulationLayouts, h.Layout) {
		return fmt.Errorf("unknown layout %q (%s)", h.Layout, strings.Join(simulationLayouts, ", "))
	}
	if _, err := os.Stat(h.Dir); err == nil {
		return fmt.Errorf("%s exists - run: syno-ugreen simulate-cleanup", h.Dir)
	}
	for _, md := range append([]string{simulationMD}, simExtraMDs...) {
		if mdInUse(md) {
			return fmt.Errorf("%s is in use", md)
		}
	}
	tools := []string{
		"mdadm", "mkfs.btrfs", "btrfs", "btrfstune", "mkfs.ext4", "e2fsck", "tune2fs", "dumpe2fs",
		"chattr", "lsattr", "pvcreate", "vgcreate", "lvcreate", "lvextend", "losetup", "sfdisk", "udevadm", "blkid",
	}
	for _, tool := range tools {
		if _, err := lookPath(tool); err != nil {
			return fmt.Errorf("missing tool %s", tool)
		}
	}
	if !btrfstuneHasUgacl() {
		return errors.New("btrfstune has no --ugacl (not UGOS's btrfs-progs?)")
	}
	return nil
}

// devices returns each volume's device: under the original names (before
// phase2 and after rollback), or under the UGOS names (converted).
func (h *simulation) devices(st *State, converted bool) []string {
	var devs []string
	for _, v := range h.Volumes {
		switch {
		case v.LV == "" && converted:
			devs = append(devs, st.LVPath())
		case v.LV == "":
			devs = append(devs, simulationMD)
		case converted:
			for _, sv := range st.Volumes {
				if sv.OrigName == v.LV {
					devs = append(devs, lvPath(st.VG, sv.Name))
				}
			}
		default:
			devs = append(devs, lvPath(simulationVG, v.LV))
		}
	}
	return devs
}

// mountedVolumes returns the volumes phase4 mounted.
func mountedVolumes(st *State) []Volume {
	if st.IsLVM() {
		return st.Volumes
	}
	return []Volume{{Name: st.Volume, MountPt: st.MountPt, FSType: st.FSType}}
}

// ---------------------------------------------------------------- setup

// setup creates the test disks, the array and its filesystems, and fills them
// with test files.
func (h *simulation) setup() error {
	if err := h.makeDisks(); err != nil {
		return err
	}
	if err := h.createArray(); err != nil {
		return err
	}
	if err := h.createFilesystems(); err != nil {
		return err
	}
	for i := range h.Volumes {
		if err := h.fillLikeDSM(&h.Volumes[i]); err != nil {
			return err
		}
	}
	return nil
}

// makeDisks creates 4 disk images, partitions them like DSM and attaches
// them as loop devices.
func (h *simulation) makeDisks() error {
	r := h.R
	r.Step("Setup: 4 loop disks partitioned like Synology (p1 system, p2 swap, p3 data)")
	h.Extras = extrasFor(h.Layout)
	partitionTable := simPartitionTable(h.DiskMiB, len(h.Extras))

	for i := range 4 {
		image := h.path(fmt.Sprintf("disk%d.img", i))
		if err := os.WriteFile(image, nil, 0o600); err != nil {
			return err
		}
		if err := os.Truncate(image, int64(h.DiskMiB)<<20); err != nil {
			return err
		}
		if _, err := h.sh(partitionTable, "sfdisk", "-q", image); err != nil {
			return err
		}
		out, err := h.sh("", "losetup", "--find", "--show", "--partscan", image)
		if err != nil {
			return err
		}

		loop := strings.TrimSpace(out)
		h.Loops = append(h.Loops, loop)
		h.Members = append(h.Members, loop+"p3")
		for x := range h.Extras {
			if i < h.Extras[x].Disks {
				h.Extras[x].Members = append(h.Extras[x].Members, fmt.Sprintf("%sp%d", loop, h.Extras[x].Part))
			}
		}
		// Cleanup reads this list, also after a failure.
		os.WriteFile(h.path("loops"), []byte(strings.Join(h.Loops, "\n")+"\n"), 0o600)
	}

	h.sh("", "udevadm", "settle")
	members := slices.Clone(h.Members)
	for _, x := range h.Extras {
		members = append(members, x.Members...)
	}
	for _, member := range members {
		if _, err := os.Stat(member); err != nil {
			return fmt.Errorf("%s did not appear", member)
		}
	}
	r.OK("members %v", h.Members)
	return nil
}

// createArray creates the RAID10 array.
func (h *simulation) createArray() error {
	r := h.R
	r.Step("Array: RAID10 near=2 64K metadata 1.2 named %s", simulationOrigMDName)

	create := []string{
		"--create", simulationMD, "--run", "--assume-clean",
		"--metadata=1.2", "--level=10", "--layout=n2", "--chunk=64",
		"--raid-devices=4", "--name=" + simulationOrigMDName,
	}
	if _, err := h.sh("", "mdadm", append(create, h.Members...)...); err != nil {
		return err
	}

	detail, err := mdDetail(r, simulationMD)
	if err != nil {
		return err
	}
	h.UUID = detail["MD_UUID"]
	os.WriteFile(h.path("array-uuid"), []byte(h.UUID+"\n"), 0o600) // for cleanup
	r.OK("md %s (%s)", simulationMD, h.UUID)

	for i := range h.Extras {
		x := &h.Extras[i]
		r.Step("Next array: RAID%s on %d disks named %s", x.Level, x.Disks, x.Name)
		create = []string{
			"--create", x.MD, "--run", "--assume-clean", "--metadata=1.2", "--level=" + x.Level,
			fmt.Sprintf("--raid-devices=%d", x.Disks), "--name=" + x.Name,
		}
		if x.Level != "1" {
			create = append(create, "--chunk=64")
		}
		if _, err := h.sh("", "mdadm", append(create, x.Members...)...); err != nil {
			return err
		}
		if detail, err = mdDetail(r, x.MD); err != nil {
			return err
		}
		x.UUID = detail["MD_UUID"]
		os.WriteFile(h.path("array-uuid-"+filepath.Base(x.MD)), []byte(x.UUID+"\n"), 0o600) // for cleanup
		r.OK("md %s (%s)", x.MD, x.UUID)
	}
	return nil
}

// simPartitionTable partitions a loop disk like DSM: p1 system, p2 swap, then
// one data partition per array. With extra arrays the data space is split as
// if the disks had different sizes: 80/20 for two arrays, 70/20/10 for three.
func simPartitionTable(diskMiB, extras int) string {
	table := fmt.Sprintf("label: gpt\nsize=64MiB, type=%s\nsize=64MiB, type=%s\n", raidGUID, raidGUID)
	dataMiB := diskMiB - 130
	var shares []int
	switch extras {
	case 1:
		shares = []int{80}
	case 2:
		shares = []int{70, 20}
	}
	for _, pct := range shares {
		table += fmt.Sprintf("size=%dMiB, type=%s\n", dataMiB*pct/100, raidGUID)
	}
	return table + fmt.Sprintf("type=%s\n", raidGUID)
}

// createFilesystems creates the layout's filesystems: one on the array, or an
// LVM volume group with a btrfs volume, an ext4 volume and DSM's reserved
// volume.
func (h *simulation) createFilesystems() error {
	h.R.Step("Filesystems: %s layout", h.Layout)

	if !h.lvmLayout() {
		h.Volumes = []simVolume{{FSType: h.Layout, Label: "simulation-vol"}}
		return h.mkfs(simulationMD, h.Volumes[0])
	}
	if h.multiArray() {
		if err := h.createSHRVolumes(); err != nil {
			return err
		}
		return h.mkfsVolumes()
	}

	onlyThisArray := "--devices=" + simulationMD
	commands := [][]string{
		{"pvcreate", onlyThisArray, simulationMD},
		{"vgcreate", onlyThisArray, simulationVG, simulationMD},
		{"lvcreate", onlyThisArray, "-y", "-L", "12M", "-n", synoReservedLV, simulationVG},
		{"lvcreate", onlyThisArray, "-y", "-l", "50%FREE", "-n", "volume_1", simulationVG},
		{"lvcreate", onlyThisArray, "-y", "-l", "100%FREE", "-n", "volume_2", simulationVG},
	}
	for _, command := range commands {
		if _, err := h.sh("", command[0], command[1:]...); err != nil {
			return err
		}
	}
	return h.mkfsVolumes()
}

// mkfsVolumes creates the btrfs volume_1 and the ext4 volume_2 and records
// their sizes.
func (h *simulation) mkfsVolumes() error {
	h.Volumes = []simVolume{
		{LV: "volume_1", FSType: "btrfs", Label: "simulation-vol1"},
		{LV: "volume_2", FSType: "ext4", Label: "simulation-vol2"},
	}
	for i := range h.Volumes {
		v := &h.Volumes[i]
		if err := h.mkfs(lvPath(simulationVG, v.LV), *v); err != nil {
			return err
		}
		lvs, err := lvmReport(h.R, "lvs", h.lvmDevices(), "-o", "lv_size", simulationVG+"/"+v.LV)
		if err != nil || len(lvs) != 1 {
			return fmt.Errorf("lvs %s: %v", v.LV, err)
		}
		v.LVBytes = atou(lvs[0]["lv_size"])
	}
	return nil
}

// lvmDevices returns the --devices option for the test arrays.
func (h *simulation) lvmDevices() string {
	if h.multiArray() {
		return joinDevices(h.allMDs())
	}
	return "--devices=" + simulationMD
}

// createSHRVolumes creates the volume group over all the arrays, like DSM's
// SHR: the reserved volume and volume_1 fill the first array, volume_1
// continues over half of each other array, and volume_2 takes the rest.
func (h *simulation) createSHRVolumes() error {
	devices := h.lvmDevices()
	mds := h.allMDs()
	commands := [][]string{
		append([]string{"pvcreate", devices}, mds...),
		append([]string{"vgcreate", devices, simulationVG}, mds...),
		{"lvcreate", devices, "-y", "-L", "12M", "-n", synoReservedLV, simulationVG, simulationMD},
	}
	for _, command := range commands {
		if _, err := h.sh("", command[0], command[1:]...); err != nil {
			return err
		}
	}
	freeExtents := func(md string) (uint64, error) {
		pvs, err := lvmReport(h.R, "pvs", devices, "-o", "pv_pe_count,pv_pe_alloc_count", md)
		if err != nil || len(pvs) != 1 {
			return 0, fmt.Errorf("pvs %s: %v", md, err)
		}
		return atou(pvs[0]["pv_pe_count"]) - atou(pvs[0]["pv_pe_alloc_count"]), nil
	}
	first, err := freeExtents(simulationMD)
	if err != nil {
		return err
	}
	commands = [][]string{{"lvcreate", devices, "-y", "-l", fmt.Sprint(first), "-n", "volume_1", simulationVG, simulationMD}}
	for _, md := range mds[1:] {
		free, err := freeExtents(md)
		if err != nil {
			return err
		}
		commands = append(commands, []string{"lvextend", devices, "-l", fmt.Sprintf("+%d", free/2), simulationVG + "/volume_1", md})
	}
	commands = append(commands, append([]string{"lvcreate", devices, "-y", "-l", "100%FREE", "-n", "volume_2", simulationVG}, mds[1:]...))
	for _, command := range commands {
		if _, err := h.sh("", command[0], command[1:]...); err != nil {
			return err
		}
	}
	return nil
}

func (h *simulation) mkfs(dev string, v simVolume) error {
	var err error
	if v.FSType == "ext4" {
		// Without dir_index, like DSM's ext4 volumes.
		_, err = h.sh("", "mkfs.ext4", "-q", "-F", "-O", "^dir_index", "-L", v.Label, dev)
	} else {
		_, err = h.sh("", "mkfs.btrfs", "-q", "-f", "-L", v.Label, dev)
	}
	return err
}

// fillLikeDSM sets the filesystem up the way DSM does, writes test files, and
// records every file's SHA-256, the filesystem UUID and which UGOS features
// are off. btrfs gets quota, a default @syno subvolume, lzo compression and a
// read-only snapshot.
func (h *simulation) fillLikeDSM(v *simVolume) error {
	dev := simulationMD
	if v.LV != "" {
		dev = lvPath(simulationVG, v.LV)
	}
	mountPoint := h.path("mnt")

	options := "rw"
	if v.FSType == "btrfs" {
		options = "compress=lzo"
	}
	if _, err := h.sh("", "mount", "-o", options, dev, mountPoint); err != nil {
		return err
	}

	dataDir := mountPoint
	if v.FSType == "btrfs" {
		dataDir = filepath.Join(mountPoint, "@syno")
		commands := [][]string{
			{"btrfs", "quota", "enable", mountPoint},       // DSM volumes have quota on
			{"btrfs", "subvolume", "create", dataDir},      // DSM keeps everything in @syno
			{"btrfs", "subvolume", "set-default", dataDir}, // and mounts it by default
		}
		for _, command := range commands {
			if _, err := h.sh("", command[0], command[1:]...); err != nil {
				h.sh("", "umount", mountPoint)
				return err
			}
		}
	}

	writeTestFiles(mountPoint, dataDir)

	if v.FSType == "btrfs" {
		snapshot := filepath.Join(mountPoint, "@syno-snap")
		if _, err := h.sh("", "btrfs", "subvolume", "snapshot", "-r", dataDir, snapshot); err != nil {
			h.sh("", "umount", mountPoint)
			return err
		}
	}
	syscall.Sync()

	files, err := hashTree(mountPoint)
	used := usedPercent(mountPoint)
	h.sh("", "umount", mountPoint)
	if err != nil {
		return err
	}
	v.Files = files
	v.FSUUID = blkidProbe(h.R, dev)["UUID"]
	if v.MissingBefore, err = v.fs().MissingUGOSFeatures(h.R, dev); err != nil {
		return err
	}
	h.R.OK("%s (%s): %d files checksummed, %d%% used", dev, v.FSType, len(v.Files), used)
	return nil
}

// writeTestFiles fills the filesystem to about 85% with large random files in
// dataDir and deletes every other one, then writes small files, a
// compressible file, and a file at the top of mountPoint.
func writeTestFiles(mountPoint, dataDir string) {
	photos := filepath.Join(dataDir, "@Photos@")
	share := filepath.Join(dataDir, "share1")
	os.MkdirAll(photos, 0o755)
	os.MkdirAll(share, 0o755)
	rng := rand.New(rand.NewChaCha8([32]byte{7}))

	var large []string
	for i := 0; usedPercent(mountPoint) < 85; i++ {
		file := filepath.Join(photos, fmt.Sprintf("f%d.bin", i))
		size := (8 + rng.IntN(24)) << 20 // 8 to 31 MiB
		if err := writeRandom(file, size, rng); err != nil {
			break // full
		}
		large = append(large, file)
	}
	for i := 0; i < len(large); i += 2 {
		os.Remove(large[i])
	}

	for i := range 200 {
		writeRandom(filepath.Join(share, fmt.Sprintf("small%d", i)), rng.IntN(32768), rng)
	}
	text := strings.Repeat("compressible text\n", 8<<20/18) // about 8 MiB
	os.WriteFile(filepath.Join(share, "text.log"), []byte(text), 0o644)
	os.WriteFile(filepath.Join(mountPoint, "toplevel.txt"), []byte("top-level marker\n"), 0o644)
}

func usedPercent(path string) int {
	var stats syscall.Statfs_t
	if syscall.Statfs(path, &stats) != nil || stats.Blocks == 0 {
		return 100
	}
	return int(100 - uint64(stats.Bavail)*100/uint64(stats.Blocks))
}

// writeRandom writes size random bytes to path. On error it removes the file.
func writeRandom(path string, size int, rng *rand.Rand) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}

	buffer := make([]byte, 1<<20)
	for size > 0 {
		chunk := min(size, len(buffer))
		for i := range chunk / 8 {
			word := rng.Uint64()
			for j := range 8 {
				buffer[i*8+j] = byte(word >> (8 * j))
			}
		}
		if _, err := file.Write(buffer[:chunk]); err != nil {
			file.Close()
			os.Remove(path)
			return err
		}
		size -= chunk
	}
	return file.Close()
}

// hashTree returns the SHA-256 of every regular file under root.
func hashTree(root string) (map[string]string, error) {
	sums := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		sum, err := hashFile(path)
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(root, path)
		sums[relative] = sum
		return nil
	})
	return sums, err
}

// ---------------------------------------------------------------- checks

// verifyAll runs verify on each volume; devs are their devices, in order.
func (h *simulation) verifyAll(devs []string, when string) error {
	if len(devs) != len(h.Volumes) {
		return fmt.Errorf("found %d of %d volumes (%s)", len(devs), len(h.Volumes), when)
	}
	for i, v := range h.Volumes {
		if err := h.verify(v, devs[i], when); err != nil {
			return err
		}
	}
	return nil
}

// verify runs the filesystem's check, compares every file's SHA-256 with the
// ones taken at setup, and checks that the filesystem UUID is unchanged.
func (h *simulation) verify(v simVolume, dev, when string) error {
	fs := v.fs()
	if err := fs.Check(h.R, dev); err != nil {
		return fmt.Errorf("%s check of %s failed (%s): %w", v.FSType, dev, when, err)
	}

	mountPoint := h.path("mnt")
	if _, err := h.sh("", "mount", "-o", fs.MountOptions(false), dev, mountPoint); err != nil {
		return err
	}
	current, err := hashTree(mountPoint)
	h.sh("", "umount", mountPoint)
	if err != nil {
		return err
	}

	var differences []string
	for path, sum := range v.Files {
		if current[path] != sum {
			differences = append(differences, path)
		}
	}
	for path := range current {
		if _, known := v.Files[path]; !known {
			differences = append(differences, "+"+path) // a new file
		}
	}
	if len(differences) > 0 {
		sort.Strings(differences)
		return fmt.Errorf("%s: %d files differ (%s): %v", dev, len(differences), when, differences[:min(len(differences), 10)])
	}

	if uuid := blkidProbe(h.R, dev)["UUID"]; uuid != v.FSUUID {
		return fmt.Errorf("%s: fs UUID is %s, expected %s (%s)", dev, uuid, v.FSUUID, when)
	}
	h.R.OK("%s: %s check clean, all %d files match, fs UUID unchanged (%s)", dev, v.FSType, len(v.Files), when)
	return nil
}

// checkPhase3 checks the new md name, the partition names, and each volume's
// label and UGOS features.
func (h *simulation) checkPhase3(st *State) error {
	r := h.R
	r.Step("Checks after phase3")

	detail, err := mdDetail(r, simulationMD)
	if err != nil {
		return err
	}
	if detail["MD_NAME"] != simulationMDName || !strings.EqualFold(detail["MD_UUID"], h.UUID) {
		return fmt.Errorf("md name %q uuid %s", detail["MD_NAME"], detail["MD_UUID"])
	}
	r.OK("md name %s, array UUID unchanged", detail["MD_NAME"])

	if err := h.checkPartNames("primary"); err != nil {
		return err
	}
	r.OK("partition names 'primary'")

	for i, dev := range h.devices(st, true) {
		v := h.Volumes[i]
		missing, err := v.fs().MissingUGOSFeatures(r, dev)
		if err != nil || len(missing) > 0 {
			return fmt.Errorf("%s: UGOS features %v still off (err=%v)", dev, missing, err)
		}
		if label := blkidProbe(r, dev)["LABEL"]; label != st.Pool {
			return fmt.Errorf("%s: label %q, expected %s", dev, label, st.Pool)
		}
		r.OK("%s: UGOS features on, label %s", dev, st.Pool)
	}
	return nil
}

// checkPhase4 checks that each volume is mounted with UGOS's options, that the
// database copy has the new rows, and that UGOS's real database does not.
func (h *simulation) checkPhase4(st *State, stateDir string) error {
	r := h.R
	r.Step("Checks after phase4")

	for _, v := range mountedVolumes(st) {
		options := "," + mountOptions(v.MountPt) + ","
		for _, want := range strings.Split(volumeFS(v).UGOSMountOptions(), ",") {
			if !strings.Contains(options, ","+want+",") {
				return fmt.Errorf("%s not mounted with %s (%q)", v.MountPt, want, options)
			}
		}
		r.OK("%s mounted with %s", v.MountPt, volumeFS(v).UGOSMountOptions())
	}

	rows, err := h.countRows(filepath.Join(stateDir, simulationDB),
		"SELECT count(*) FROM pool p JOIN volume v ON v.pool_id = p.id WHERE p.md_uuid = ? AND v.vg_name = ?",
		h.UUID, st.VG)
	if err != nil || rows != len(h.Volumes) {
		return fmt.Errorf("DB copy: %d volume rows (err=%v), want %d", rows, err, len(h.Volumes))
	}
	rows, err = h.countRows("/etc/nas_storage/storage_db.db",
		"SELECT count(*) FROM pool WHERE md_uuid = ?", h.UUID)
	if err != nil || rows != 0 {
		return fmt.Errorf("REAL database has %d rows for the simulation array (err=%v)", rows, err)
	}
	r.OK("rows in the DB copy; real storage_db.db untouched")
	return nil
}

// countRows runs a count query on a copy of a database.
func (h *simulation) countRows(dbPath, query string, args ...any) (int, error) {
	snapshot := h.path("db-check.db")
	if err := copyDB(dbPath, snapshot); err != nil {
		return 0, err
	}
	db, err := sql.Open("sqlite", "file:"+snapshot+"?mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()

	var count int
	err = db.QueryRow(query, args...).Scan(&count)
	return count, err
}

// checkRollback checks that the md name and partition names are the original
// ones, and that each volume has its original name, label and features. In the
// lvm layout it activates the volume group, so the volumes can be checked.
func (h *simulation) checkRollback() error {
	r := h.R
	r.Step("Checks after rollback")

	detail, err := mdDetail(r, simulationMD)
	if err != nil {
		return err
	}
	if detail["MD_NAME"] != simulationOrigMDName {
		return fmt.Errorf("md name %q after rollback, expected %q", detail["MD_NAME"], simulationOrigMDName)
	}
	if err := h.checkPartNames(""); err != nil {
		return fmt.Errorf("after rollback: %w", err)
	}
	r.OK("md name %s and empty partition names restored", simulationOrigMDName)

	if h.lvmLayout() {
		if vg, err := volumeGroupOn(r, simulationMD); err != nil || vg != simulationVG {
			return fmt.Errorf("volume group is %q after rollback, expected %s (err=%v)", vg, simulationVG, err)
		}
		if err := h.checkPVCount(h.lvmDevices(), len(h.allMDs()), "after rollback"); err != nil {
			return err
		}
		if _, err := h.sh("", "vgchange", h.lvmDevices(), "-ay", simulationVG); err != nil {
			return err
		}
		for _, v := range h.Volumes {
			lvs, err := lvmReport(r, "lvs", h.lvmDevices(), "-o", "lv_size", simulationVG+"/"+v.LV)
			if err != nil || len(lvs) != 1 || atou(lvs[0]["lv_size"]) != v.LVBytes {
				return fmt.Errorf("%s is %v after rollback, expected %d bytes (err=%v)", v.LV, lvs, v.LVBytes, err)
			}
		}
		r.OK("volume group %s and volume sizes as before", simulationVG)
	}

	for i, dev := range h.devices(nil, false) {
		v := h.Volumes[i]
		probe := blkidProbe(r, dev)
		if probe["TYPE"] != v.FSType || probe["LABEL"] != v.Label {
			return fmt.Errorf("%s is %s labelled %q after rollback, expected %s labelled %q",
				dev, probe["TYPE"], probe["LABEL"], v.FSType, v.Label)
		}
		missing, err := v.fs().MissingUGOSFeatures(r, dev)
		if err != nil || !slices.Equal(missing, v.MissingBefore) {
			return fmt.Errorf("%s: UGOS features off are %v after rollback, expected %v (err=%v)",
				dev, missing, v.MissingBefore, err)
		}
		r.OK("%s: %s, label %q, features as before", dev, v.FSType, v.Label)
	}
	return nil
}

// checkConsolidated checks that the volume group is on the first array only.
func (h *simulation) checkConsolidated() error {
	h.R.Step("Checks after consolidate")
	// The second array is stopped now.
	if err := h.checkPVCount("--devices="+simulationMD, 1, "after consolidate"); err != nil {
		return err
	}
	if _, err := h.sh("", "vgchange", "--devices="+simulationMD, "-ay", simulationVG); err != nil {
		return err
	}
	h.R.OK("volume group %s is on %s only", simulationVG, simulationMD)
	return nil
}

// checkPVCount checks how many arrays the test volume group is on.
func (h *simulation) checkPVCount(devices string, want int, when string) error {
	vgs, err := lvmReport(h.R, "vgs", devices, "-o", "pv_count", simulationVG)
	if err != nil || len(vgs) != 1 || vgs[0]["pv_count"] != fmt.Sprint(want) {
		return fmt.Errorf("volume group %s: %v physical volumes %s, expected %d (err=%v)", simulationVG, vgs, when, want, err)
	}
	return nil
}

// checkPartNames checks that every member partition has the given GPT name.
func (h *simulation) checkPartNames(want string) error {
	blockDevs, err := lsblkAll(h.R)
	if err != nil {
		return err
	}
	for _, member := range h.Members {
		dev := findDev(blockDevs, member)
		if dev == nil || dev.PartLabel != want {
			return fmt.Errorf("%s partition name is not %q", member, want)
		}
	}
	return nil
}

// ---------------------------------------------------------------- cleanup

// Cleanup unmounts, stops and removes everything a simulation created. It
// refuses a folder without the simulation marker file.
func (h *simulation) Cleanup() error {
	if err := needRoot(); err != nil {
		return err
	}
	if _, err := os.Stat(h.path(simulationMarker)); err != nil {
		return fmt.Errorf("%s has no %s marker - not a simulation dir, not touching it", h.Dir, simulationMarker)
	}
	h.R.Step("Cleaning up %s", h.Dir)

	// Unmount the deepest mounts first.
	mounts := mountsInside(h.Dir)
	sort.Sort(sort.Reverse(sort.StringSlice(mounts)))
	for _, mountPoint := range mounts {
		h.sh("", "umount", mountPoint)
	}

	var mds []string
	files, _ := filepath.Glob(h.path("array-uuid*"))
	for _, file := range files {
		if uuid, err := os.ReadFile(file); err == nil {
			if md := findAssembled(h.R, strings.TrimSpace(string(uuid))); md != "" {
				mds = append(mds, md)
			}
		}
	}
	if len(mds) > 0 {
		h.sh("", "vgchange", joinDevices(mds), "-an")
	}
	for _, md := range mds {
		h.sh("", "mdadm", "--stop", md)
	}
	h.sh("", "udevadm", "settle")

	if loops, err := os.ReadFile(h.path("loops")); err == nil {
		for _, loop := range strings.Fields(string(loops)) {
			h.sh("", "losetup", "-d", loop)
		}
	}

	if err := os.RemoveAll(h.Dir); err != nil {
		return err
	}
	h.R.OK("removed %s, the test array and its loop devices", h.Dir)
	return nil
}

// mountsInside lists the mount points inside dir, from /proc/mounts.
func mountsInside(dir string) []string {
	procMounts, _ := os.ReadFile("/proc/mounts")
	var mounts []string
	for _, line := range strings.Split(string(procMounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[1], dir+"/") {
			mounts = append(mounts, fields[1])
		}
	}
	return mounts
}

// ================================================================ phase4 stand-in

// simulationPhase4 mounts the test volumes as ugvolume would, creates a test
// shared folder on each as the file manager would, and prints the rows in the
// database copy.
func (a *App) simulationPhase4() error {
	if err := a.simulationMount(); err != nil {
		return err
	}

	for _, v := range a.volumes() {
		fs := volumeFS(v)
		fs.AfterUGOSMount(a.R, v.MountPt)
		a.R.Step("[simulation] what the file manager does for a new shared folder on %s", v.MountPt)
		if err := fs.SimulateSharedFolder(a.R, v.MountPt); err != nil {
			return err
		}
		a.R.OK("shared folder created, written to and removed on %s", v.MountPt)
	}

	a.R.Step("[simulation] rows now in the database copy %s", a.Opt.DB)
	DumpRows(a.Opt.DB, a.St.Pool, a.R.Out)
	return a.finishStep(Phase4, fmt.Sprintf("Simulation phase4 done. %s stay mounted until rollback or cleanup",
		strings.Join(mountPoints(a.volumes()), ", ")))
}

// simulationMount stops the array, assembles it again by UUID, and mounts each
// volume with UGOS's mount options.
func (a *App) simulationMount() error {
	r, st := a.R, a.St
	onlyThisArray := "--devices=" + st.MD

	r.Step("[simulation] what ugvolume does: stop, reassemble by UUID, activate, mount")
	if _, err := r.Do("vgchange", onlyThisArray, "-an", st.VG); err != nil {
		return err
	}
	if _, err := r.Do("mdadm", "--stop", st.MD); err != nil {
		return err
	}
	parts, err := membersByUUID(r, st.ArrayUUID)
	if err != nil {
		return err
	}
	if _, err := r.Do("mdadm", append([]string{"--assemble", st.MD}, parts...)...); err != nil {
		return err
	}
	if _, err := r.Do("vgchange", onlyThisArray, "-ay", st.VG); err != nil {
		return err
	}

	for _, v := range a.volumes() {
		if err := os.MkdirAll(v.MountPt, 0o755); err != nil {
			return err
		}
		options := volumeFS(v).UGOSMountOptions()
		if _, err := r.Do("mount", "-o", options, lvPath(st.VG, v.Name), v.MountPt); err != nil {
			return fmt.Errorf("mount -o %s failed: %w", options, err)
		}
		r.OK("mounted %s at %s (%s)", v.Name, v.MountPt, mountOptions(v.MountPt))
	}
	return nil
}

// simulationUnmountAll unmounts everything mounted inside the state folder.
func (a *App) simulationUnmountAll() {
	for _, mountPoint := range mountsInside(a.Dir) {
		a.R.Do("umount", mountPoint)
	}
}
