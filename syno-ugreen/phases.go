package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// peBytes is the LVM extent size. It is also the size of the filesystem's
// first block that phase2 moves to the end of the array, to make room for
// LVM's header.
const peBytes = 4 << 20

// App holds everything a step needs.
//
// Throughout this file, r is the Runner (it runs and logs commands) and st is
// the saved state of this array's conversion.
type App struct {
	R   *Runner
	Opt Options
	Dir string // state folder for this array
	St  *State
}

// fs returns the Filesystem of the btrfs or ext4 directly on the array.
func (a *App) fs() Filesystem { return mustFilesystem(a.St.FSType, a.St.DevID) }

// volumeFS returns the Filesystem of one volume.
func volumeFS(v Volume) Filesystem { return mustFilesystem(v.FSType, v.DevID) }

// mib converts bytes to MiB.
func mib(bytes uint64) uint64 { return bytes >> 20 }

func (a *App) save() error {
	return saveState(a.Dir, a.St)
}

// startStep checks that we run as root and that the previous step is done.
func (a *App) startStep(previous string) error {
	if err := needRoot(); err != nil {
		return err
	}
	return a.St.require(previous)
}

// finishStep records phase as done, saves the state and prints message.
func (a *App) finishStep(phase, message string) error {
	a.St.Phase = phase
	if err := a.save(); err != nil {
		return err
	}
	a.R.Step("%s", message)
	return nil
}

// mountTmp mounts dev on the temporary mount point and returns a function
// that unmounts it.
func (a *App) mountTmp(dev, options string) (func(), error) {
	mountPoint := a.Opt.Mnt
	if err := os.MkdirAll(mountPoint, 0o755); err != nil {
		return nil, err
	}
	if _, err := a.R.Do("mount", "-o", options, dev, mountPoint); err != nil {
		return nil, err
	}
	unmount := func() { a.R.Do("umount", mountPoint) }
	return unmount, nil
}

// checkFiles mounts dev read-only and compares the sample files and the
// filesystem summary with what preflight recorded.
func (a *App) checkFiles(dev, when string) error {
	return a.checkVolumeFiles(dev, "", a.fs(), when)
}

// checkVolumeFiles is checkFiles for one volume of an LVM pool (volume is its
// original name), or for btrfs directly on the array (volume is "").
func (a *App) checkVolumeFiles(dev, volume string, fs Filesystem, when string) error {
	manifest, err := loadManifest(a.Dir, volume)
	if err != nil {
		return err
	}
	unmount, err := a.mountTmp(dev, fs.MountOptions(false))
	if err != nil {
		return err
	}
	defer unmount()
	return checkManifest(a.R, fs, a.Opt.Mnt, manifest, when)
}

// unit runs "systemctl <action>" on the storage service, except in a simulation.
func (a *App) unit(action string) error {
	if a.Opt.Simulation {
		a.R.Logf("    [simulation] not running: systemctl %s %s", action, a.St.Unit)
		return nil
	}
	_, err := a.R.Do("systemctl", action, a.St.Unit)
	return err
}

// diskID returns UGOS's id for disk. With --simulation it accepts only loop
// devices and returns 9000+role.
func (a *App) diskID(ugos *UGOS, disk *BlockDev, role int) (int64, error) {
	if a.Opt.Simulation {
		if !strings.HasPrefix(disk.Name, "loop") {
			return 0, fmt.Errorf("--simulation: member disk %s is not a loop device - refusing", disk.Name)
		}
		return int64(9000 + role), nil
	}

	id, ok := ugos.DiskIDs[disk.Serial]
	if !ok {
		return 0, fmt.Errorf("disk %s (serial %s) is not in UGOS's disk table - is it in an internal bay?",
			disk.Name, disk.Serial)
	}
	return id, nil
}

// membersInRoleOrder returns the array's member partitions in role order, each
// with its disk, partition suffix, disk serial and UGOS disk id.
func (a *App) membersInRoleOrder(ugos *UGOS, detail map[string]string) ([]Member, error) {
	roles, err := rolesFromDetail(detail)
	if err != nil {
		return nil, err
	}
	blockDevs, err := lsblkAll(a.R)
	if err != nil {
		return nil, err
	}

	var members []Member
	for _, role := range roles {
		part := findDev(blockDevs, role.Dev)
		if part == nil || part.PKName == "" {
			return nil, fmt.Errorf("cannot find the disk that %s is on", role.Dev)
		}
		disk := findDev(blockDevs, "/dev/"+part.PKName)
		if disk == nil {
			return nil, fmt.Errorf("cannot find disk %s", part.PKName)
		}
		suffix, err := devExt(part.Name, part.PKName)
		if err != nil {
			return nil, err
		}
		id, err := a.diskID(ugos, disk, role.Role)
		if err != nil {
			return nil, err
		}

		members = append(members, Member{
			Role:          role.Role,
			Dev:           role.Dev,
			Disk:          part.PKName,
			DevExt:        suffix,
			Serial:        disk.Serial,
			DiskID:        id,
			OrigPartLabel: part.PartLabel,
		})
	}
	return members, nil
}

func needRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("must run as root")
	}
	return nil
}

func indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

// ================================================================ inspect

// Inspect prints a read-only report: the array's member partitions, whether
// it is assembled, the existing UGOS pools, and the names a new pool would get.
func (a *App) Inspect() error {
	r := a.R

	r.Step("Array %s", a.Opt.ArrayUUID)
	parts, err := membersByUUID(r, a.Opt.ArrayUUID)
	if err != nil {
		return err
	}
	for _, part := range parts {
		info, _ := mdExamine(r, part)
		r.Logf("    %-12s name=%-32s level=%-7s devices=%-2s events=%s",
			part, info["MD_NAME"], info["MD_LEVEL"], info["MD_DEVICES"], info["MD_EVENTS"])
	}
	if md := findAssembled(r, a.Opt.ArrayUUID); md != "" {
		probe := blkidProbe(r, md)
		r.Logf("    assembled as %s (array_state %s), contains %s %s",
			md, arrayState(md), probe["TYPE"], probe["LABEL"])
	} else {
		r.Logf("    not assembled")
	}

	ugos, err := loadUGOS(a.Opt.DB, a.Opt.UGLog, a.Dir)
	if err != nil {
		return err
	}
	r.Step("UGOS")
	for _, pool := range ugos.Pools {
		r.Logf("    pool %-6s md_name=%s vg=%s md_uuid=%s", pool.Name, pool.MDName, pool.VGName, pool.MDUUID)
	}
	mdName, source, err := localMDName(r)
	if err == nil {
		r.OK("local md name: %s (%s)", mdName, source)
	} else {
		r.Warn("%v", err)
	}
	vgID, source, err := localVGID()
	if err == nil {
		r.OK("VG id: %s (%s)", vgID, source)
	} else {
		r.Warn("%v", err)
	}
	for _, m := range poolMismatches(ugos.Pools, mdName, vgID) {
		r.Warn("%s", m)
	}
	pool, volume, mountPoint := ugos.NextNames()
	r.Logf("    next free: %s / %s at %s", pool, volume, mountPoint)

	if saved, _ := loadState(a.Dir); saved != nil {
		r.Logf("    state: last completed step %q (%s)", saved.Phase, a.Dir)
	}
	return nil
}

// ================================================================ preflight

// Preflight checks that the array can be converted, assembles it read-write,
// chooses the UGOS names, and records sample files.
func (a *App) Preflight() error {
	if err := needRoot(); err != nil {
		return err
	}
	var consolidation *Consolidation
	if a.St != nil {
		switch {
		case a.St.Phase == PhaseConsolidate:
			consolidation = a.St.Consolidation
		case a.St.Phase != PhaseNone:
			return fmt.Errorf("state already exists in %s (last step %s); move it away to start over",
				a.Dir, a.St.Phase)
		case a.St.Consolidation != nil:
			return errors.New("consolidate did not finish - run consolidate again, or rollback")
		}
	}
	if err := checkTools(); err != nil {
		return err
	}

	st := &State{
		ArrayUUID:     strings.ToLower(a.Opt.ArrayUUID),
		ShrinkB:       a.Opt.Shrink,
		PEBytes:       peBytes,
		Simulation:    a.Opt.Simulation,
		Consolidation: consolidation,
	}
	a.St = st
	if st.Simulation {
		a.R.Warn("SIMULATION: loop devices only, database copy %s, storage_serv untouched", a.Opt.DB)
	}

	parts, err := a.findAllMembers()
	if err != nil {
		return err
	}
	if err := a.warnOtherArrays(parts); err != nil {
		return err
	}
	ugos, err := a.chooseNames()
	if err != nil {
		return err
	}
	if err := a.assembleReadWrite(parts); err != nil {
		return err
	}

	detail, err := mdDetail(a.R, st.MD)
	if err != nil {
		return err
	}
	if err := a.recordMembers(ugos, detail); err != nil {
		return err
	}
	if err := a.checkFilesystem(); err != nil {
		return err
	}
	if st.IsLVM() {
		if err := a.findVolumes(ugos); err != nil {
			return err
		}
	}

	st.OrigMDName = detail["MD_NAME"]
	if !st.IsLVM() {
		st.OrigFSLabel = blkidProbe(a.R, st.MD)["LABEL"]
	}
	if st.IsLVM() {
		a.R.Logf("    original names (rollback restores them): md %q, partition names %q, and the volume names and labels above",
			st.OrigMDName, origPartLabels(st.Members))
	} else {
		a.R.Logf("    original names (rollback restores them): md %q, btrfs label %q, partition names %q",
			st.OrigMDName, st.OrigFSLabel, origPartLabels(st.Members))
	}

	if st.IsLVM() {
		err = a.recordVolumeSamples()
	} else {
		err = a.recordSampleFiles()
	}
	if err != nil {
		return err
	}
	return a.finishStep(PhasePreflight, "Preflight done. Next: phase1")
}

func checkTools() error {
	tools := []string{
		"mdadm", "btrfs", "btrfstune", "pvcreate", "vgcreate", "lvcreate", "lvextend", "vgchange",
		"vgrename", "lvrename", "lvchange", "pvs", "vgs", "lvs", "blkid",
		"e2fsck", "resize2fs", "tune2fs", "dumpe2fs", "e2label", "blockdev", "lsblk", "sfdisk", "systemctl", "udevadm", "mount", "umount",
	}
	for _, tool := range tools {
		if _, err := lookPath(tool); err != nil {
			return fmt.Errorf("missing tool %s", tool)
		}
	}
	if !btrfstuneHasUgacl() {
		return errors.New("btrfstune has no --ugacl option (not UGOS's btrfs-progs?) - " +
			"phase3 needs it to set the ugacl feature UGOS's file manager requires")
	}
	return nil
}

// findAllMembers returns the array's member partitions, found by array UUID,
// after checking that all are present and have the same event count.
func (a *App) findAllMembers() ([]string, error) {
	r, st := a.R, a.St

	r.Step("Finding members of %s", st.ArrayUUID)
	parts, info, err := completeMembers(r, st.ArrayUUID)
	if err != nil {
		return nil, err
	}
	st.Level = info["MD_LEVEL"]
	r.OK("%d members %v, level %s, events %s", len(parts), parts, st.Level, info["MD_EVENTS"])
	return parts, nil
}

// completeMembers returns an array's member partitions, found by array UUID,
// and one member's superblock, after checking that all members are present
// and have the same event count.
func completeMembers(r *Runner, arrayUUID string) ([]string, map[string]string, error) {
	parts, err := membersByUUID(r, arrayUUID)
	if err != nil {
		return nil, nil, err
	}
	if len(parts) == 0 {
		return nil, nil, errors.New("no member partitions found for that array UUID")
	}

	var eventCounts []string
	var info map[string]string
	expected := 0
	for _, part := range parts {
		if info, err = mdExamine(r, part); err != nil {
			return nil, nil, err
		}
		eventCounts = append(eventCounts, info["MD_EVENTS"])
		expected, _ = strconv.Atoi(info["MD_DEVICES"])
	}
	if len(parts) != expected {
		return nil, nil, fmt.Errorf("found %d of %d members (%v) - all members must be present",
			len(parts), expected, parts)
	}
	// Members with different event counts were not all in the array the last
	// time it was written to.
	distinct := slices.Compact(slices.Sorted(slices.Values(eventCounts)))
	if len(distinct) != 1 {
		return nil, nil, fmt.Errorf("members have different event counts %v - array is not consistent", eventCounts)
	}
	return parts, info, nil
}

// chooseNames sets the storage service unit, the md name, the VG name, and the
// pool, volume and mount point names in the state.
func (a *App) chooseNames() (*UGOS, error) {
	r, st := a.R, a.St

	r.Step("UGOS side")
	ugos, err := loadUGOS(a.Opt.DB, a.Opt.UGLog, a.Dir)
	if err != nil {
		return nil, err
	}
	if ugos.HasPoolUUID(st.ArrayUUID) {
		return nil, errors.New("UGOS already has a pool with this md UUID")
	}

	st.Unit = a.Opt.Unit
	if st.Unit == "" && !st.Simulation {
		if st.Unit, err = detectUnit(r); err != nil {
			return nil, err
		}
	}

	// UGOS only takes over arrays named like its own.
	st.MDName = a.Opt.MDName
	if st.MDName == "" && !st.Simulation {
		var source string
		if st.MDName, source, err = localMDName(r); err != nil {
			return nil, err
		}
		r.OK("md name %s (%s)", st.MDName, source)
	}
	if !st.Simulation && !localNameRe.MatchString(st.MDName) {
		return nil, fmt.Errorf("md name %q does not look like UGREEN-DATA-<platform>-<6 chars>", st.MDName)
	}

	vgID := a.Opt.VGID
	if vgID == "" && !st.Simulation {
		var source string
		if vgID, source, err = localVGID(); err != nil {
			return nil, err
		}
		r.OK("VG id %s (%s)", vgID, source)
	}
	if !st.Simulation {
		for _, m := range poolMismatches(ugos.Pools, st.MDName, vgID) {
			r.Warn("%s - using the name worked out from this NAS", m)
		}
	}

	st.Pool, st.Volume, st.MountPt = ugos.NextNames()
	if a.Opt.Pool != "" {
		st.Pool = a.Opt.Pool
		st.Volume = "volume" + strings.TrimPrefix(st.Pool, "pool")
		st.MountPt = "/" + st.Volume
	}

	now := time.Now().Unix()
	st.VG = fmt.Sprintf("ug_%s_%d_%s", vgID, now, st.Pool)
	if st.Simulation {
		st.VG = fmt.Sprintf("simulation_%d_%s", now, st.Pool)
		st.MountPt = filepath.Join(a.Dir, st.Volume)
	}

	r.OK("unit %s, md name %s, VG %s, %s/%s at %s", st.Unit, st.MDName, st.VG, st.Pool, st.Volume, st.MountPt)
	return ugos, nil
}

// assembleReadWrite assembles the array read-write, or reuses it if it already
// is.
func (a *App) assembleReadWrite(parts []string) error {
	r, st := a.R, a.St

	r.Step("Assembling read-write")
	current := findAssembled(r, st.ArrayUUID)
	st.MD = a.Opt.MD

	if current != "" {
		blockDevs, err := lsblkAll(r)
		if err != nil {
			return err
		}
		if mounts := mountsUnder(blockDevs, current); len(mounts) > 0 {
			return fmt.Errorf("%s is mounted at %v - unmount everything on it first", current, mounts)
		}

		state := arrayState(current)
		readOnly := state == "readonly" || state == "read-auto"
		if (st.MD == "" || st.MD == current) && !readOnly {
			st.MD = current
			r.OK("already assembled read-write as %s (%s) - reusing", current, state)
			return nil
		}

		question := fmt.Sprintf("Array is assembled as %s (%s). Stop it so it can be reassembled read-write?",
			current, state)
		if err := r.Confirm(question); err != nil {
			return err
		}
		if _, err := r.Do("mdadm", "--stop", current); err != nil {
			return err
		}
	}

	if st.MD == "" {
		st.MD = freeMD()
	}
	if mdInUse(st.MD) {
		return fmt.Errorf("%s is in use by another array", st.MD)
	}
	if err := r.Confirm(fmt.Sprintf("Assemble %v as %s READ-WRITE?", parts, st.MD)); err != nil {
		return err
	}
	_, err := r.Do("mdadm", append([]string{"--assemble", st.MD}, parts...)...)
	return err
}

// recordMembers saves the member partitions, in role order and with UGOS's disk
// ids, in the state.
func (a *App) recordMembers(ugos *UGOS, detail map[string]string) error {
	st := a.St

	st.Devices, _ = strconv.Atoi(detail["MD_DEVICES"])
	members, err := a.membersInRoleOrder(ugos, detail)
	if err != nil {
		return err
	}
	if len(members) != st.Devices {
		return fmt.Errorf("%d active members, array has %d devices - not clean", len(members), st.Devices)
	}

	st.Members = members
	for _, m := range members {
		a.R.Logf("    role %d  %-10s disk %-8s serial %-14s -> disk_id %d, dev_ext %q",
			m.Role, m.Dev, m.Disk, m.Serial, m.DiskID, m.DevExt)
	}
	return nil
}

// checkFilesystem records what the array holds: LVM, or a btrfs or ext4 that
// the tool can convert.
func (a *App) checkFilesystem() error {
	st := a.St

	st.FSType = blkidProbe(a.R, st.MD)["TYPE"]
	switch st.FSType {
	case "LVM2_member":
		st.Layout = layoutLVM
		return nil
	case "":
		return fmt.Errorf("no filesystem signature on %s", st.MD)
	}

	fs, err := filesystemFor(st.FSType, "")
	if err != nil {
		return fmt.Errorf("%s directly on the array: %w", st.MD, err)
	}
	st.DevID, err = fs.Validate(a.R, st.MD)
	return err
}

// recordSampleFiles hashes a random sample of files and saves the result as
// manifest.json.
func (a *App) recordSampleFiles() error {
	r, st := a.R, a.St

	r.Step("Recording manifest (%d random files + filesystem summary)", a.Opt.Sample)
	fs := a.fs()
	unmount, err := a.mountTmp(st.MD, fs.MountOptions(false))
	if err != nil {
		return err
	}
	fs.CheckFreeSpace(r, a.Opt.Mnt, st.ShrinkB)
	manifest, err := makeManifest(r, fs, a.Opt.Mnt, a.Opt.Sample)
	unmount()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(a.Dir, 0o700); err != nil {
		return err
	}
	if err := saveManifest(a.Dir, "", manifest); err != nil {
		return err
	}
	r.OK("%d files sampled, %d summary lines; state in %s", len(manifest.Samples), len(manifest.Summary), a.Dir)
	return nil
}

// ================================================================ phase 1

// Phase1 shrinks btrfs by --shrink-mib and saves the array's first 4 MiB.
func (a *App) Phase1() error {
	if err := a.startStep(PhasePreflight); err != nil {
		return err
	}
	r, st := a.R, a.St
	if st.IsLVM() {
		r.Step("Phase 1: nothing to do - the array already holds LVM")
		return a.finishStep(Phase1, "Phase 1 done. Next: phase2")
	}
	shrinkMiB := mib(st.ShrinkB)

	r.Step("Phase 1: shrink %s by %d MiB, save the first 4 MiB", st.FSType, shrinkMiB)
	question := fmt.Sprintf("Shrink the %s on %s by %d MiB?", st.FSType, st.MD, shrinkMiB)
	if err := r.Confirm(question); err != nil {
		return err
	}

	if err := a.fs().Shrink(r, st.MD, a.Opt.Mnt, st.ShrinkB); err != nil {
		return err
	}

	if err := a.saveHead(); err != nil {
		return err
	}
	if err := a.checkShrink(); err != nil {
		return err
	}
	if err := a.checkFiles(st.MD, "after shrink"); err != nil {
		return err
	}
	return a.finishStep(Phase1, "Phase 1 done. Next: phase2")
}

// saveHead copies the array's first 4 MiB to md-head.bin in the state folder.
func (a *App) saveHead() error {
	st := a.St

	head, err := readAt(st.MD, 0, peBytes)
	if err != nil {
		return err
	}
	st.HeadFile = filepath.Join(a.Dir, "md-head.bin")
	if err := os.WriteFile(st.HeadFile, head, 0o600); err != nil {
		return err
	}
	return nil
}

// checkShrink records the new btrfs size and checks that it is smaller than the
// array.
func (a *App) checkShrink() error {
	st := a.St

	fsBytes, err := a.fs().SizeBytes(a.R, st.MD)
	if err != nil {
		return err
	}
	st.FSBytes = fsBytes
	mdBytes, err := blockSize(a.R, st.MD)
	if err != nil {
		return err
	}
	if st.FSBytes == 0 || st.FSBytes > mdBytes-st.ShrinkB/2 {
		return fmt.Errorf("shrink did not take effect (btrfs %d, md %d)", st.FSBytes, mdBytes)
	}

	a.R.OK("md %d bytes, btrfs now %d bytes (gap %d MiB)", mdBytes, st.FSBytes, mib(mdBytes-st.FSBytes))
	return nil
}

// ================================================================ phase 2

// Phase2 stops storage_serv and puts LVM under the filesystem without moving
// the data.
func (a *App) Phase2() error {
	if err := a.startStep(Phase1); err != nil {
		return err
	}
	if a.St.IsLVM() {
		return a.phase2LVM()
	}
	r, st := a.R, a.St

	r.Step("Phase 2: insert the LVM layer in place")
	if !st.Simulation {
		dependents, _ := r.Query("systemctl", "list-dependencies", "--reverse", "--plain", st.Unit)
		r.Logf("    units depending on %s:\n%s", st.Unit, indent(dependents, "      "))
	}
	question := fmt.Sprintf("Stop %s and write LVM metadata over the first 4 MiB of %s (backed up in %s)?",
		st.Unit, st.MD, st.HeadFile)
	if err := r.Confirm(question); err != nil {
		return err
	}

	// storage_serv must not see the new ug_* volume group before its rows exist.
	if err := a.unit("stop"); err != nil {
		return err
	}

	head, err := os.ReadFile(st.HeadFile)
	if err != nil {
		return err
	}
	if same, err := sameBytes(st.MD, 0, head); err != nil || !same {
		return fmt.Errorf("start of %s changed since phase1 - aborting (err=%v)", st.MD, err)
	}

	if err := a.createVolumeGroup(); err != nil {
		return err
	}
	if err := a.createVolume(head); err != nil {
		return err
	}
	if err := a.checkVolume(head); err != nil {
		return err
	}
	if err := a.checkFiles(st.LVPath(), "on LV"); err != nil {
		return err
	}
	return a.finishStep(Phase2,
		fmt.Sprintf("Phase 2 done (%s stays STOPPED until phase4). Next: phase3", st.Unit))
}

// createVolumeGroup creates the LVM physical volume and volume group on the
// array, and records the number of extents (N).
func (a *App) createVolumeGroup() error {
	r, st := a.R, a.St
	onlyThisArray := "--devices=" + st.MD

	if _, err := r.Do("pvcreate", "--yes", onlyThisArray, "--dataalignment", "4m", st.MD); err != nil {
		return err
	}
	if _, err := r.Do("vgcreate", onlyThisArray, "-s", "4m", "--addtag", st.VG, st.VG, st.MD); err != nil {
		return err
	}

	pvs, err := lvmReport(r, "pvs", onlyThisArray, "-o", "pv_name,pe_start,pv_pe_count", st.MD)
	if err != nil || len(pvs) != 1 {
		return fmt.Errorf("pvs: %v (%d rows)", err, len(pvs))
	}
	// The data must start exactly 4 MiB in, where the saved head will be mapped.
	if dataStart := atou(pvs[0]["pe_start"]); dataStart != peBytes {
		return fmt.Errorf("pe_start is %d, expected %d - run rollback", dataStart, peBytes)
	}
	st.N = atou(pvs[0]["pv_pe_count"])
	if st.FSBytes > st.N*peBytes {
		return fmt.Errorf("btrfs (%d) larger than LV capacity (%d) - run rollback", st.FSBytes, st.N*peBytes)
	}
	if err := a.save(); err != nil {
		return err
	}

	r.OK("pe_start 4 MiB, N=%d extents", st.N)
	return nil
}

// createVolume writes head into the array's last extent and creates a volume
// made of the last extent followed by extents 0 to N-2.
func (a *App) createVolume(head []byte) error {
	r, st := a.R, a.St
	onlyThisArray := "--devices=" + st.MD
	lastExtent := st.N - 1

	if err := r.writeAt(st.MD, int64(st.N*peBytes), head); err != nil {
		return err
	}
	_, err := r.Do("lvcreate", onlyThisArray, "--yes", "-Zn", "-Wn",
		"-n", st.Volume, "-l", "1", "--addtag", st.MountPt,
		st.VG, fmt.Sprintf("%s:%d", st.MD, lastExtent))
	if err != nil {
		return err
	}
	_, err = r.Do("lvextend", onlyThisArray,
		"-l", fmt.Sprintf("+%d", lastExtent), st.VG+"/"+st.Volume,
		fmt.Sprintf("%s:0-%d", st.MD, lastExtent-1))
	return err
}

// checkVolume checks that the volume starts with the saved head and, with
// --full-check, runs btrfs check on it.
func (a *App) checkVolume(head []byte) error {
	r, st := a.R, a.St

	if same, err := sameBytes(st.LVPath(), 0, head); err != nil || !same {
		return fmt.Errorf("LV head does not match the saved head (err=%v) - run rollback", err)
	}
	r.OK("LV head matches the saved head")

	if a.Opt.FullCheck {
		if err := a.fs().Check(r, st.LVPath()); err != nil {
			return fmt.Errorf("filesystem check failed - run rollback: %w", err)
		}
	}
	return nil
}

// ================================================================ phase 3

// Phase3 gives the array and its partitions the names UGOS uses, grows btrfs
// to fill the volume, labels it with the pool name, and turns on ugacl.
func (a *App) Phase3() error {
	if err := a.startStep(Phase2); err != nil {
		return err
	}
	r, st := a.R, a.St

	if st.IsLVM() {
		r.Step("Phase 3: rename md to %s, name partitions, label each volume %s, enable ugacl", st.MDName, st.Pool)
	} else {
		r.Step("Phase 3: rename md to %s, name partitions, grow btrfs, label %s, enable ugacl", st.MDName, st.Pool)
	}
	question := fmt.Sprintf("Reassemble %s as %s, set partition names to 'primary', grow btrfs to fill the LV, "+
		"label it %s and turn on the ugacl feature (UGOS permissions; afterwards only a UGOS kernel mounts it "+
		"- rollback turns it off)?", st.MD, st.MDName, st.Pool)
	if st.IsLVM() {
		question = fmt.Sprintf("Reassemble %s as %s, set partition names to 'primary', label each volume %s "+
			"and turn on UGOS's filesystem features (ugacl; for ext4 also dir_index, quota and project; "+
			"rollback turns them off)?", st.MD, st.MDName, st.Pool)
	}
	if err := r.Confirm(question); err != nil {
		return err
	}

	parts, err := a.renameArray()
	if err != nil {
		return err
	}
	if err := namePartitions(r, parts); err != nil {
		return err
	}
	r.Do("udevadm", "settle")

	if st.IsLVM() {
		if err := a.labelAndEnableUgaclLVM(); err != nil {
			return err
		}
		if err := a.checkAllVolumes(st.VG, true, "after rename/label"); err != nil {
			return err
		}
		return a.finishStep(Phase3, "Phase 3 done. Next: phase4")
	}

	if err := a.growAndLabel(); err != nil {
		return err
	}
	if err := a.enableUgacl(); err != nil {
		return err
	}
	if err := a.checkFiles(st.LVPath(), "after rename/resize/label"); err != nil {
		return err
	}
	return a.finishStep(Phase3, "Phase 3 done. Next: phase4")
}

// renameArray stops the array, assembles it again under UGOS's md name, and
// returns the member partitions.
func (a *App) renameArray() ([]string, error) {
	r, st := a.R, a.St

	if _, err := r.Do("vgchange", "--devices="+st.MD, "-an", st.VG); err != nil {
		return nil, err
	}
	if _, err := r.Do("mdadm", "--stop", st.MD); err != nil {
		return nil, err
	}

	// Find the members again by UUID: sdX letters can change.
	parts, err := membersByUUID(r, st.ArrayUUID)
	if err != nil {
		return nil, err
	}
	if len(parts) != st.Devices {
		return nil, fmt.Errorf("found %d members by UUID, need %d", len(parts), st.Devices)
	}
	assemble := append([]string{"--assemble", st.MD, "--update=name", "--name=" + st.MDName}, parts...)
	if _, err := r.Do("mdadm", assemble...); err != nil {
		return nil, err
	}

	for _, part := range parts {
		info, err := mdExamine(r, part)
		if err != nil || info["MD_NAME"] != st.MDName {
			return nil, fmt.Errorf("%s name is %q after rename (err=%v)", part, info["MD_NAME"], err)
		}
	}
	r.OK("all %d members named %s", len(parts), st.MDName)
	return parts, nil
}

// namePartitions sets each member's GPT partition name to "primary". It
// skips members on MBR disks, which have no partition names.
func namePartitions(r *Runner, parts []string) error {
	blockDevs, err := lsblkAll(r)
	if err != nil {
		return err
	}
	for _, part := range parts {
		dev := findDev(blockDevs, part)
		if dev == nil {
			return fmt.Errorf("lsblk: %s not found", part)
		}
		if dev.PartLabel == "primary" {
			continue
		}
		if dev.PartTable != "gpt" {
			r.Logf("    %s: %q partition table, which has no partition names - skipped", part, dev.PartTable)
			continue
		}
		suffix, err := devExt(dev.Name, dev.PKName)
		if err != nil {
			return err
		}
		number, err := partNumber(suffix)
		if err != nil {
			return err
		}
		if _, err := r.Do("sfdisk", "--part-label", "/dev/"+dev.PKName, strconv.Itoa(number), "primary"); err != nil {
			return err
		}
	}
	return nil
}

// growAndLabel grows the filesystem to fill the volume and labels it with the
// pool name.
func (a *App) growAndLabel() error {
	r, st := a.R, a.St

	if _, err := r.Do("vgchange", "--devices="+st.MD, "-ay", st.VG); err != nil {
		return err
	}
	if err := a.fs().Grow(r, st.LVPath(), a.Opt.Mnt); err != nil {
		return err
	}
	return a.fs().SetLabel(r, st.LVPath(), st.Pool)
}

// enableUgacl turns on the features UGOS's file manager needs and records the
// filesystem UUID.
func (a *App) enableUgacl() error {
	r, st := a.R, a.St

	added, err := a.fs().EnableUGOSFeatures(r, st.LVPath())
	st.FSAdded = mergeFeatures(st.FSAdded, added)
	if saveErr := a.save(); saveErr != nil { // rollback needs FSAdded even if phase3 stops here
		return errors.Join(err, saveErr)
	}
	if err != nil {
		return err
	}
	r.OK("UGOS features on (%s)", featuresTurnedOn(added))

	probe := blkidProbe(r, st.LVPath())
	if probe["LABEL"] != st.Pool {
		return fmt.Errorf("label is %q, expected %s", probe["LABEL"], st.Pool)
	}
	st.FSUUID = probe["UUID"]
	return nil
}

// ================================================================ phase 4

// Phase4 adds the pool and volume rows to UGOS's database, starts storage_serv,
// waits for it to mount the pool, and turns on btrfs quota.
func (a *App) Phase4() error {
	if err := a.startStep(Phase3); err != nil {
		return err
	}
	r, st := a.R, a.St

	r.Step("Phase 4: register %s in UGOS and let it assemble + mount", st.Pool)
	if !st.Simulation && unitActive(r, st.Unit) {
		return fmt.Errorf("%s is running - it should still be stopped from phase2", st.Unit)
	}

	ugos, err := loadUGOS(a.Opt.DB, a.Opt.UGLog, a.Dir)
	if err != nil {
		return err
	}
	rows, err := a.buildRows(ugos)
	if err != nil {
		return err
	}
	a.showRows(rows, ugos)

	question := fmt.Sprintf("Back up %s, insert these rows, then start %s?", a.Opt.DB, st.Unit)
	if err := r.Confirm(question); err != nil {
		return err
	}
	if err := a.insertRows(rows); err != nil {
		return err
	}

	if st.Simulation {
		return a.simulationPhase4()
	}
	if err := a.handOverToUGOS(); err != nil {
		return err
	}
	a.afterUGOSMount()
	message := "Done. Check UGOS > Storage, then reboot once to confirm."
	var btrfsMounts []string
	for _, v := range a.volumes() {
		if v.FSType == "btrfs" {
			btrfsMounts = append(btrfsMounts, v.MountPt)
		}
	}
	if len(btrfsMounts) > 0 {
		message += " Recommended: btrfs scrub start -r " + strings.Join(btrfsMounts, ", ")
	}
	return a.finishStep(Phase4, message)
}

// volumes returns the pool's volumes: the LVM pool's volumes, or the one
// volume phase2 created under a btrfs that was directly on the array.
func (a *App) volumes() []Volume {
	st := a.St
	if st.IsLVM() {
		return st.Volumes
	}
	return []Volume{{Name: st.Volume, MountPt: st.MountPt, FSType: st.FSType, DevID: st.DevID, FSUUID: st.FSUUID}}
}

func mountPoints(volumes []Volume) []string {
	var points []string
	for _, v := range volumes {
		points = append(points, v.MountPt)
	}
	return points
}

// buildRows returns the values for UGOS's new pool row and volume rows.
func (a *App) buildRows(ugos *UGOS) (PoolInsert, error) {
	r, st := a.R, a.St
	onlyThisArray := "--devices=" + st.MD

	detail, err := mdDetail(r, st.MD)
	if err != nil {
		return PoolInsert{}, err
	}
	members, err := a.membersInRoleOrder(ugos, detail)
	if err != nil {
		return PoolInsert{}, err
	}
	arrayBytes, err := blockSize(r, st.MD)
	if err != nil {
		return PoolInsert{}, err
	}
	vgs, err := lvmReport(r, "vgs", onlyThisArray, "-o", "vg_name,vg_uuid,vg_size", st.VG)
	if err != nil || len(vgs) != 1 {
		return PoolInsert{}, fmt.Errorf("vgs: %v", err)
	}
	host, _ := os.Hostname()

	rows := PoolInsert{
		MDUUID:       detail["MD_UUID"],
		MDName:       st.MDName,
		Level:        detail["MD_LEVEL"],
		ArrayVersion: detail["MD_METADATA"],
		ArraySize:    arrayBytes,
		RaidDevices:  st.Devices,
		Members:      members,
		VG:           st.VG,
		VGUUID:       vgs[0]["vg_uuid"],
		VGSize:       atou(vgs[0]["vg_size"]),
		Pool:         st.Pool,
		Host:         host,
	}
	for _, v := range a.volumes() {
		lvs, err := lvmReport(r, "lvs", onlyThisArray, "-o", "lv_name,lv_uuid,lv_size", st.VG+"/"+v.Name)
		if err != nil || len(lvs) != 1 {
			return PoolInsert{}, fmt.Errorf("lvs %s: %v", v.Name, err)
		}
		fsUUID := v.FSUUID
		if fsUUID == "" {
			fsUUID = blkidProbe(r, lvPath(st.VG, v.Name))["UUID"]
		}
		rows.Volumes = append(rows.Volumes, VolumeInsert{
			LV:       v.Name,
			LVUUID:   lvs[0]["lv_uuid"],
			LVSize:   atou(lvs[0]["lv_size"]),
			MntPoint: v.MountPt,
			FSType:   v.FSType,
			FSUUID:   fsUUID,
		})
	}
	return rows, nil
}

// showRows prints the new rows and an existing pool's rows.
func (a *App) showRows(p PoolInsert, ugos *UGOS) {
	r := a.R
	membersText, _ := membersJSON(p.Members)

	r.Logf("    pool:   name=%s md_uuid=%s md_name=%s level=%s array_size=%d raid_devices=%d array_version=%s",
		p.Pool, p.MDUUID, p.MDName, p.Level, p.ArraySize, p.RaidDevices, p.ArrayVersion)
	r.Logf("            members=%s", membersText)
	r.Logf("            vg_name=%s vg_tags=%s vg_uuid=%s vg_size=%d", p.VG, p.VG, p.VGUUID, p.VGSize)
	for _, v := range p.Volumes {
		extraText, _ := volumeExtraJSON(v.FSType, v.FSUUID)
		r.Logf("    volume: name=%s lv_name=%s lv_uuid=%s lv_host=%s", v.LV, v.LV, v.LVUUID, p.Host)
		r.Logf("            lv_tags=%s mnt_point=%s lv_size=%d", v.MntPoint, v.MntPoint, v.LVSize)
		r.Logf("            extra=%s", extraText)
	}

	if len(ugos.Pools) > 0 {
		r.Logf("    existing %s for comparison:", ugos.Pools[0].Name)
		DumpRows(filepath.Join(a.Dir, "db.snapshot"), ugos.Pools[0].Name, r.Out)
	}
}

// insertRows backs up UGOS's database, then inserts the rows.
func (a *App) insertRows(rows PoolInsert) error {
	r, st := a.R, a.St

	st.DBBackup = filepath.Join(a.Dir, "storage_db.db."+time.Now().Format("20060102-150405"))
	if err := copyDB(a.Opt.DB, st.DBBackup); err != nil {
		return err
	}
	if err := a.save(); err != nil {
		return err
	}
	r.OK("database backed up to %s", st.DBBackup)

	if err := InsertPool(a.Opt.DB, rows); err != nil {
		return err
	}
	r.OK("rows inserted")
	for _, v := range rows.Volumes {
		os.MkdirAll(v.MntPoint, 0o755)
	}
	return nil
}

// handOverToUGOS stops the array, starts storage_serv and waits for it to
// assemble and mount the pool.
func (a *App) handOverToUGOS() error {
	r, st := a.R, a.St

	if _, err := r.Do("vgchange", "--devices="+st.MD, "-an", st.VG); err != nil {
		return err
	}
	if _, err := r.Do("mdadm", "--stop", st.MD); err != nil {
		return err
	}
	logStart := fileSize(a.Opt.UGLog)
	if _, err := r.Do("systemctl", "start", st.Unit); err != nil {
		return err
	}

	r.Step("Waiting for ugvolume to assemble and mount %s", st.Pool)
	var names []string
	for _, v := range a.volumes() {
		names = append(names, v.Name)
	}
	err := waitPoolMounted(a.Opt.UGLog, logStart, st.Pool, names, 120*time.Second, r.Out)
	if err != nil {
		return fmt.Errorf("%w - check %s; undo with: rollback", err, a.Opt.UGLog)
	}
	for _, v := range a.volumes() {
		r.OK("UGOS assembled %s and mounted %s at %s", st.Pool, v.Name, v.MountPt)

	}
	return nil
}

// afterUGOSMount finishes each volume's setup now that UGOS has mounted it.
func (a *App) afterUGOSMount() {
	for _, v := range a.volumes() {
		volumeFS(v).AfterUGOSMount(a.R, v.MountPt)
	}
}
