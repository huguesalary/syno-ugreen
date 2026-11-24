package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Rollback undoes every completed step: it restores UGOS's database, removes
// LVM, turns ugacl off, and restores the original md name, btrfs label and
// partition names.
func (a *App) Rollback() error {
	if err := needRoot(); err != nil {
		return err
	}
	r, st := a.R, a.St
	if st == nil {
		return errors.New("no state - nothing to roll back")
	}

	r.Step("Rollback from step %q", st.Phase)
	plan, headOnly := a.rollbackPlan()
	if len(plan) == 0 {
		if st.IsLVM() {
			r.Logf("    nothing to undo: preflight changes nothing on an array that holds LVM")
		} else {
			r.Logf("    nothing to undo: before phase2 the only change is a 1 GiB smaller filesystem " +
				"(grow it back with: btrfs filesystem resize max <mountpoint>, or for ext4: resize2fs <device>)")
		}
		return nil
	}
	if err := r.Confirm("Rollback will:\n  - " + strings.Join(plan, "\n  - ")); err != nil {
		return err
	}

	a.unit("stop")
	if err := a.restoreDB(); err != nil {
		return err
	}
	if headOnly {
		if err := a.restoreSavedHead(); err != nil {
			return err
		}
	}
	if st.IsLVM() {
		if err := a.undoLVMRenames(); err != nil {
			return err
		}
	} else if st.N > 0 {
		if err := a.removeLVM(); err != nil {
			return err
		}
	}
	if st.Consolidation != nil {
		if err := a.undoConsolidation(); err != nil {
			return err
		}
	}
	if !a.Opt.Simulation {
		// The simulation checks the array after rollback, and never starts storage_serv.
		a.stopArray()
	}
	a.unit("start")

	stamp := time.Now().Format("20060102-150405")
	os.Rename(filepath.Join(a.Dir, "state.json"), filepath.Join(a.Dir, "state.rolledback."+stamp+".json"))
	r.Step("Rollback done")
	return nil
}

// rollbackPlan returns the actions rollback will take, and whether only the
// saved first 4 MiB need to be written back.
func (a *App) rollbackPlan() (plan []string, headOnly bool) {
	st := a.St

	if st.DBBackup != "" {
		plan = append(plan, "restore "+a.Opt.DB+" from "+st.DBBackup)
	}

	switch {
	case st.IsLVM() && phaseIndex(st.Phase) >= phaseIndex(Phase1):
		plan = append(plan, fmt.Sprintf("turn ugacl off and restore each volume's btrfs label; "+
			"rename the volumes and volume group %s back to their original names (%s)", st.VG, st.OrigVG))
		plan = append(plan, fmt.Sprintf("restore md name %q, partition names %q, then stop the array",
			st.OrigMDName, origPartLabels(st.Members)))

	case st.N > 0:
		plan = append(plan, fmt.Sprintf("copy the LV's first extent (offset %d) back to offset 0 of the array, "+
			"removing the LVM layer; turn off the filesystem features phase3 added", st.N*peBytes))
		plan = append(plan, fmt.Sprintf("restore md name %q, filesystem label %q, partition names %q, then stop the array",
			st.OrigMDName, st.OrigFSLabel, origPartLabels(st.Members)))

	case st.HeadFile != "" && blkidProbe(a.R, st.MD)["TYPE"] == "LVM2_member":
		headOnly = true
		plan = append(plan, fmt.Sprintf("write the saved head %s back to offset 0 of %s (btrfs untouched since phase1)",
			st.HeadFile, st.MD))
	}

	if c := st.Consolidation; c != nil {
		var uuids, shrunk []string
		for _, x := range c.Extras {
			uuids = append(uuids, x.UUID)
		}
		for _, s := range c.Shrunk {
			shrunk = append(shrunk, s.LV)
		}
		line := fmt.Sprintf("put arrays %v back into volume group %s as empty space (the data stays on the first array)",
			uuids, c.VG)
		if len(shrunk) > 0 {
			line += fmt.Sprintf(", and grow %v back to their original sizes", shrunk)
		}
		plan = append(plan, line)
	}
	return plan, headOnly
}

func (a *App) restoreDB() error {
	st := a.St
	if st.DBBackup == "" {
		return nil
	}
	return copyDB(st.DBBackup, a.Opt.DB)
}

// restoreSavedHead writes the first 4 MiB saved in phase1 back to the array.
func (a *App) restoreSavedHead() error {
	r, st := a.R, a.St

	r.Do("vgchange", "--devices="+st.MD, "-an", st.VG)
	head, err := os.ReadFile(st.HeadFile)
	if err != nil {
		return err
	}
	return r.writeAt(st.MD, 0, head)
}

// removeLVM copies the volume's first extent back to the start of the array,
// turns ugacl off, and restores the original names.
func (a *App) removeLVM() error {
	r, st := a.R, a.St

	if st.Simulation {
		a.simulationUnmountAll()
	}
	r.Do("umount", st.MountPt)
	r.Do("umount", a.Opt.Mnt)

	md, err := a.assembledArray()
	if err != nil {
		return err
	}
	r.Do("vgchange", "--devices="+md, "-an", st.VG)

	// Never move the head under a live filesystem.
	if _, err := os.Stat(st.LVPath()); err == nil {
		return fmt.Errorf("%s is still active (mounted or in use?) - nothing written; "+
			"unmount it and rerun rollback", st.LVPath())
	}

	firstExtent, err := readAt(md, int64(st.N*peBytes), peBytes)
	if err != nil {
		return err
	}
	if err := r.writeAt(md, 0, firstExtent); err != nil {
		return err
	}
	if fsType := blkidProbe(r, md)["TYPE"]; fsType != st.FSType {
		return fmt.Errorf("%s probes as %q after rollback, expected %s", md, fsType, st.FSType)
	}
	r.OK("%s is directly on %s again", st.FSType, md)

	a.fs().DisableUGOSFeatures(r, md, st.FSAdded)

	// Do this before storage_serv starts again: it must not find a
	// UGREEN-DATA-* array that is no longer in its database.
	if err := a.restoreOrigNames(md); err != nil {
		r.Warn("restoring original names: %v", err)
	}
	return nil
}

// stopArray deactivates the array's LVM and stops the array, so that
// storage_serv doesn't list it as an external pool or mount its volumes when it
// starts again. Rollback is complete without it, so failures are warnings.
func (a *App) stopArray() {
	r, st := a.R, a.St

	md := findAssembled(r, st.ArrayUUID)
	if md == "" {
		return
	}
	mds := append([]string{md}, a.extraArraysAssembled()...)
	vg := ""
	switch {
	case st.Consolidation != nil:
		vg = st.Consolidation.VG
	case st.IsLVM():
		vg = st.OrigVG
	case st.N > 0:
		vg = st.VG
	}
	if vg != "" {
		r.Do("vgchange", joinDevices(mds), "-an", vg)
	}
	stopped := true
	for _, m := range mds {
		if _, err := r.Do("mdadm", "--stop", m); err != nil {
			r.Warn("could not stop %s (%v); stop it before moving the disks: mdadm --stop %s", m, err, m)
			stopped = false
		}
	}
	if stopped {
		r.OK("array stopped: the disks can be moved")
	}
}

// assembledArray returns the md device the array is assembled as, assembling it
// first if needed.
func (a *App) assembledArray() (string, error) {
	r, st := a.R, a.St

	md := findAssembled(r, st.ArrayUUID)
	if md == "" {
		parts, err := membersByUUID(r, st.ArrayUUID)
		if err != nil {
			return "", err
		}
		if _, err := r.Do("mdadm", append([]string{"--assemble", st.MD}, parts...)...); err != nil {
			return "", err
		}
		return st.MD, nil
	}

	if md != st.MD {
		r.Logf("    array is assembled as %s (recorded %s) - using %s", md, st.MD, md)
	}
	return md, nil
}

// ---------------------------------------------------------------- original names

func origPartLabels(members []Member) []string {
	labels := make([]string, len(members))
	for i, m := range members {
		labels[i] = m.OrigPartLabel
	}
	return labels
}

// restoreOrigNames restores the original filesystem label, partition names
// and md name.
func (a *App) restoreOrigNames(md string) error {
	r, st := a.R, a.St

	var errs []error
	if err := a.restoreFSLabel(md); err != nil {
		errs = append(errs, err)
	}

	parts, err := membersByUUID(r, st.ArrayUUID)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	errs = append(errs, a.restorePartNames(parts)...)
	r.Do("udevadm", "settle")

	if err := a.restoreMDName(md, parts, st.OrigMDName); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// restoreFSLabel restores the label of the filesystem directly on the array.
// (An LVM pool's volume labels are restored one by one.)
func (a *App) restoreFSLabel(md string) error {
	r, st := a.R, a.St
	if st.IsLVM() {
		return nil
	}
	current := blkidProbe(r, md)["LABEL"]
	if current == st.OrigFSLabel {
		return nil
	}
	if err := a.fs().SetLabel(r, md, st.OrigFSLabel); err != nil {
		return err
	}
	r.OK("filesystem label %q -> %q", current, st.OrigFSLabel)
	return nil
}

// restorePartNames sets each member's GPT partition name back to its original
// one.
func (a *App) restorePartNames(parts []string) []error {
	r := a.R

	blockDevs, err := lsblkAll(r)
	if err != nil {
		return []error{err}
	}
	wanted := map[string]string{} // "serial/suffix" -> partition name
	for _, m := range a.St.Members {
		wanted[m.Serial+"/"+m.DevExt] = m.OrigPartLabel
	}

	var errs []error
	for _, part := range parts {
		dev := findDev(blockDevs, part)
		if dev == nil {
			errs = append(errs, fmt.Errorf("lsblk: %s not found", part))
			continue
		}
		disk := findDev(blockDevs, "/dev/"+dev.PKName)
		suffix, err := devExt(dev.Name, dev.PKName)
		if err != nil || disk == nil {
			errs = append(errs, fmt.Errorf("%s: cannot find its disk", part))
			continue
		}

		name, ok := wanted[disk.Serial+"/"+suffix]
		if !ok || dev.PartLabel == name {
			continue
		}
		number, _ := partNumber(suffix)
		if _, err := r.Do("sfdisk", "--part-label", "/dev/"+dev.PKName, strconv.Itoa(number), name); err != nil {
			errs = append(errs, err)
			continue
		}
		r.OK("%s partition name %q -> %q", part, dev.PartLabel, name)
	}
	return errs
}

// restoreMDName assembles the array again under its original name.
func (a *App) restoreMDName(md string, parts []string, name string) error {
	r := a.R

	detail, err := mdDetail(r, md)
	if err != nil || name == "" || detail["MD_NAME"] == name {
		return nil
	}
	if _, err := r.Do("mdadm", "--stop", md); err != nil {
		return err
	}
	assemble := append([]string{"--assemble", md, "--update=name", "--name=" + name}, parts...)
	if _, err := r.Do("mdadm", assemble...); err != nil {
		return err
	}

	detail, err = mdDetail(r, md)
	if err == nil && detail["MD_NAME"] == name {
		r.OK("md name back to %s", name)
		return nil
	}
	return fmt.Errorf("md name is %q after rename, wanted %q", detail["MD_NAME"], name)
}
