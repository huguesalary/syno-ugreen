package main

// "consolidate" runs before preflight, on a DSM pool whose volume group spans
// several arrays (SHR on disks of different sizes, or grown with bigger disks).
// A UGOS pool is one array, so it moves every volume onto the array given by
// --array-uuid, and takes the other arrays out of the volume group.
//
// It shrinks btrfs volumes first if everything would not fit, then runs
// pvmove, which copies the data and survives interruptions. The other arrays
// keep their md superblocks, so rollback can put them back into the volume
// group as empty space and grow the volumes back to their original sizes. The
// data itself stays on the first array.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Consolidation is what "consolidate" did.
type Consolidation struct {
	VG     string         `json:"vg"`                       // the volume group, under its DSM name
	Extras []ExtraArray   `json:"extra_arrays"`             // the arrays taken out of the volume group
	Shrunk []ShrunkVolume `json:"shrunk_volumes,omitempty"` // volumes made smaller to fit
	Done   bool           `json:"done"`
}

// ExtraArray is one array that consolidate emptied.
type ExtraArray struct {
	UUID  string   `json:"uuid"`
	MD    string   `json:"md"`
	Parts []string `json:"parts"`
}

// ShrunkVolume is a volume consolidate made smaller.
type ShrunkVolume struct {
	LV          string `json:"lv"`
	FSType      string `json:"fs_type"`
	DevID       string `json:"btrfs_devid"`
	OrigExtents uint64 `json:"orig_extents"`
}

// minShrinkMargin is the least free space a shrunk btrfs volume keeps.
const minShrinkMargin = 256 << 20

func joinDevices(mds []string) string { return "--devices=" + strings.Join(mds, ",") }

// Consolidate moves every volume onto the array given by --array-uuid and
// takes the pool's other arrays out of the volume group.
func (a *App) Consolidate() error {
	if err := needRoot(); err != nil {
		return err
	}
	r := a.R
	if a.St != nil && a.St.Phase != PhaseNone {
		return fmt.Errorf("state in %s says %q is done - consolidate runs before preflight", a.Dir, a.St.Phase)
	}
	if a.St == nil {
		a.St = &State{ArrayUUID: strings.ToLower(a.Opt.ArrayUUID), Simulation: a.Opt.Simulation}
	}
	st := a.St

	parts, err := a.findAllMembers()
	if err != nil {
		return err
	}
	if err := a.assembleReadWrite(parts); err != nil {
		return err
	}
	if blkidProbe(r, st.MD)["TYPE"] != "LVM2_member" {
		return fmt.Errorf("%s holds no LVM - nothing to consolidate; run preflight", st.MD)
	}
	vg, err := volumeGroupOn(r, st.MD)
	if err != nil {
		return err
	}

	extras, err := a.findExtraArrays(vg, parts)
	if err != nil {
		return err
	}
	c := st.Consolidation
	if c == nil {
		if len(extras) == 0 {
			return fmt.Errorf("volume group %s uses only %s - nothing to consolidate; run preflight", vg, st.MD)
		}
		c = &Consolidation{VG: vg}
		st.Consolidation = c
	}
	for _, x := range extras {
		if !slices.ContainsFunc(c.Extras, func(e ExtraArray) bool { return e.UUID == x.UUID }) {
			c.Extras = append(c.Extras, x)
		}
	}
	if err := a.save(); err != nil {
		return err
	}

	mds := []string{st.MD}
	for _, x := range extras {
		mds = append(mds, x.MD)
	}
	devices := joinDevices(mds)

	if len(extras) > 0 {
		if err := a.moveOntoFirstArray(c, vg, extras, devices); err != nil {
			return err
		}
	}

	c.Done = true
	return a.finishStep(PhaseConsolidate, fmt.Sprintf(
		"Consolidate done: volume group %s is on %s only. Next: preflight", vg, st.MD))
}

// moveOntoFirstArray checks the volumes, shrinks btrfs volumes if needed, and
// moves everything from the extra arrays onto the first one.
func (a *App) moveOntoFirstArray(c *Consolidation, vg string, extras []ExtraArray, devices string) error {
	r, st := a.R, a.St

	vgs, err := lvmReport(r, "vgs", devices, "-o", "vg_name,pv_count,vg_extent_size", vg)
	if err != nil || len(vgs) != 1 {
		return fmt.Errorf("vgs %s: %v", vg, err)
	}
	if want := fmt.Sprint(1 + len(extras)); vgs[0]["pv_count"] != want {
		return fmt.Errorf("volume group %s has %s physical volumes, but only %d arrays of it were found - "+
			"are all of the pool's disks in this NAS?", vg, vgs[0]["pv_count"], 1+len(extras))
	}
	extentBytes := atou(vgs[0]["vg_extent_size"])
	if extentBytes == 0 {
		return fmt.Errorf("vgs %s: no extent size", vg)
	}
	if _, err := r.Do("vgchange", devices, "-ay", vg); err != nil {
		return err
	}

	// A pvmove that was interrupted resumes first.
	lvs, err := lvmReport(r, "lvs", devices, "-a", "-o", "lv_name,lv_attr,segtype,lv_size", vg)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(lvs, func(lv map[string]string) bool { return strings.HasPrefix(lv["lv_name"], "pvmove") }) {
		r.Step("Resuming the interrupted pvmove")
		if _, err := r.Stream("pvmove", devices, "-i", "15"); err != nil {
			return err
		}
		if lvs, err = lvmReport(r, "lvs", devices, "-a", "-o", "lv_name,lv_attr,segtype,lv_size", vg); err != nil {
			return err
		}
	}
	for _, lv := range lvs {
		attr, segtype := lv["lv_attr"], lv["segtype"]
		if attr == "" || attr[0] != '-' || (segtype != "linear" && segtype != "striped") {
			return fmt.Errorf("volume %s/%s is a %s volume (attributes %s) - only plain volumes are supported",
				vg, lv["lv_name"], segtype, attr)
		}
	}

	r.Step("Space on %s", st.MD)
	pvs, err := lvmReport(r, "pvs", devices, "-o", "pv_name,pv_pe_count,pv_pe_alloc_count")
	if err != nil {
		return err
	}
	var free, need uint64
	for _, pv := range pvs {
		count, used := atou(pv["pv_pe_count"]), atou(pv["pv_pe_alloc_count"])
		if pv["pv_name"] == st.MD {
			free = count - used
		} else {
			need += used
		}
		r.Logf("    %-10s %6d extents, %6d used", pv["pv_name"], count, used)
	}
	r.Logf("    to move: %d extents (%d MiB), free on %s: %d extents (%d MiB)",
		need, mib(need*extentBytes), st.MD, free, mib(free*extentBytes))

	var shrinks []plannedShrink
	if need > free {
		if shrinks, err = a.planShrinks(vg, lvs, need-free, extentBytes, devices); err != nil {
			return err
		}
	}

	plan := []string{}
	for _, s := range shrinks {
		plan = append(plan, fmt.Sprintf("shrink btrfs volume %s from %d to %d MiB (it uses %d MiB)",
			s.LV, mib(s.Extents*extentBytes), mib(s.NewExtents*extentBytes), mib(s.Used)))
	}
	for _, x := range extras {
		plan = append(plan, fmt.Sprintf("move everything on %s (array %s) onto %s with pvmove, "+
			"then take %s out of volume group %s and stop it", x.MD, x.UUID, st.MD, x.MD, vg))
	}
	plan = append(plan, "the space on the other arrays is not used by UGOS afterwards; "+
		"rollback puts them back into the volume group, but the data stays on "+st.MD)
	if err := r.Confirm("Consolidate will:\n  - " + strings.Join(plan, "\n  - ")); err != nil {
		return err
	}

	for _, s := range shrinks {
		if err := a.shrinkVolume(c, vg, s, extentBytes, devices); err != nil {
			return err
		}
	}

	for _, x := range extras {
		r.Step("Moving %s onto %s (this copies the data and can take hours; "+
			"if it is interrupted, run consolidate again to resume)", x.MD, st.MD)
		if _, err := r.Stream("pvmove", devices, "-i", "15", x.MD, st.MD); err != nil {
			return err
		}
		if _, err := r.Do("vgreduce", devices, vg, x.MD); err != nil {
			return err
		}
		if _, err := r.Do("pvremove", "--devices="+x.MD, x.MD); err != nil {
			return err
		}
		if _, err := r.Do("mdadm", "--stop", x.MD); err != nil {
			r.Warn("could not stop %s: %v", x.MD, err)
		}
		r.OK("%s is empty and out of volume group %s", x.MD, vg)
	}
	return nil
}

// findExtraArrays finds the other arrays of the volume group: arrays on other
// partitions of the first array's disks. It assembles them read-only, keeps the
// ones in volume group vg (switched to read-write), and stops the others again.
func (a *App) findExtraArrays(vg string, parts []string) ([]ExtraArray, error) {
	r, st := a.R, a.St

	r.Step("Other arrays of volume group %s", vg)
	blockDevs, err := lsblkAll(r)
	if err != nil {
		return nil, err
	}
	others, disks, err := otherArraysOnDisks(r, st.ArrayUUID, parts, blockDevs)
	if err != nil {
		return nil, err
	}

	var extras []ExtraArray
	for _, other := range others {
		uuid := other.UUID
		members, _, err := completeMembers(r, uuid)
		if err != nil {
			r.Warn("array %s: %v - skipped", uuid, err)
			continue
		}
		for _, m := range members {
			dev := findDev(blockDevs, m)
			if dev == nil || !disks[dev.PKName] {
				return nil, fmt.Errorf("array %s has member %s on a disk that is not in array %s - "+
					"pass --array-uuid of the array that spans all of the pool's disks", uuid, m, st.ArrayUUID)
			}
		}

		md := findAssembled(r, uuid)
		assembledHere := false
		if md == "" {
			md = freeMD()
			if _, err := r.Do("mdadm", append([]string{"--assemble", "--readonly", md}, members...)...); err != nil {
				return nil, err
			}
			assembledHere = true
		}
		pvs, _ := lvmReport(r, "pvs", "--devices="+md, "-o", "pv_name,vg_name", md)
		if len(pvs) != 1 || pvs[0]["vg_name"] != vg {
			r.Logf("    %s (array %s) is not part of volume group %s - left alone", md, uuid, vg)
			if assembledHere {
				r.Do("mdadm", "--stop", md)
			}
			continue
		}
		if state := arrayState(md); state == "readonly" || state == "read-auto" {
			if _, err := r.Do("mdadm", "--readwrite", md); err != nil {
				return nil, err
			}
		}
		extras = append(extras, ExtraArray{UUID: uuid, MD: md, Parts: members})
		r.OK("%s (array %s, %v) is part of volume group %s", md, uuid, members, vg)
	}
	return extras, nil
}

// otherArray is an md array found on other partitions of the array's disks.
type otherArray struct {
	UUID, Name, Level string
}

// otherArraysOnDisks returns the md arrays on partition 3 and up of the disks
// that parts are on, other than arrayUUID, read from their superblocks. It
// also returns those disks.
func otherArraysOnDisks(r *Runner, arrayUUID string, parts []string, blockDevs []BlockDev) ([]otherArray, map[string]bool, error) {
	disks := map[string]bool{}
	for _, part := range parts {
		dev := findDev(blockDevs, part)
		if dev == nil || dev.PKName == "" {
			return nil, nil, fmt.Errorf("cannot find the disk that %s is on", part)
		}
		disks[dev.PKName] = true
	}

	var others []otherArray
	for _, dev := range blockDevs {
		if dev.Type != "part" || !disks[dev.PKName] || slices.Contains(parts, dev.Path) {
			continue
		}
		// Partitions 1 and 2 are DSM's system and swap arrays.
		if suffix, err := devExt(dev.Name, dev.PKName); err != nil {
			continue
		} else if n, err := partNumber(suffix); err != nil || n < 3 {
			continue
		}
		info, err := mdExamine(r, dev.Path)
		uuid := strings.ToLower(info["MD_UUID"])
		if err != nil || uuid == "" || uuid == strings.ToLower(arrayUUID) ||
			slices.ContainsFunc(others, func(o otherArray) bool { return o.UUID == uuid }) {
			continue
		}
		others = append(others, otherArray{UUID: uuid, Name: info["MD_NAME"], Level: info["MD_LEVEL"]})
	}
	return others, disks, nil
}

// warnOtherArrays asks before preflight assembles an array whose disks also
// hold other md arrays: in a DSM pool they are usually more arrays of the
// same SHR pool, which consolidate must handle first. Arrays consolidate
// already emptied are left out.
func (a *App) warnOtherArrays(parts []string) error {
	r, st := a.R, a.St

	blockDevs, err := lsblkAll(r)
	if err != nil {
		return err
	}
	others, _, err := otherArraysOnDisks(r, st.ArrayUUID, parts, blockDevs)
	if err != nil {
		return err
	}
	var lines []string
	for _, o := range others {
		if c := st.Consolidation; c != nil && slices.ContainsFunc(c.Extras, func(x ExtraArray) bool { return x.UUID == o.UUID }) {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s (name %s, %s)", o.UUID, o.Name, o.Level))
	}
	if len(lines) == 0 {
		return nil
	}
	return r.Confirm(fmt.Sprintf("These disks also hold other array(s):\n  - %s\n"+
		"If they are part of the same DSM pool (SHR on disks of different sizes), answer no and run "+
		"consolidate first.\nContinue with preflight anyway?", strings.Join(lines, "\n  - ")))
}

// plannedShrink is a btrfs volume consolidate will make smaller.
type plannedShrink struct {
	LV         string
	DevID      string
	Extents    uint64
	NewExtents uint64
	Used       uint64 // bytes the filesystem uses
}

// planShrinks chooses how much to shrink each btrfs volume so that deficit
// more extents are free. Each keeps a tenth of its used space, and at least
// 256 MiB, free.
func (a *App) planShrinks(vg string, lvs []map[string]string, deficit, extentBytes uint64, devices string) ([]plannedShrink, error) {
	r := a.R

	r.Step("Planning: %d more extents (%d MiB) must be freed by shrinking btrfs volumes", deficit, mib(deficit*extentBytes))
	var shrinks []plannedShrink
	remaining := deficit
	for _, lv := range lvs {
		if remaining == 0 {
			break
		}
		path := lvPath(vg, lv["lv_name"])
		if blkidProbe(r, path)["TYPE"] != "btrfs" {
			continue
		}
		devID, err := btrfsFS{}.Validate(r, path)
		if err != nil {
			return nil, err
		}
		used, err := a.btrfsUsed(path)
		if err != nil {
			return nil, err
		}
		extents := atou(lv["lv_size"]) / extentBytes
		minBytes := used + max(used/10, minShrinkMargin)
		minExtents := (minBytes + extentBytes - 1) / extentBytes
		if minExtents >= extents {
			r.Logf("    %s: %d MiB, uses %d MiB - cannot shrink", lv["lv_name"], mib(extents*extentBytes), mib(used))
			continue
		}
		by := min(extents-minExtents, remaining)
		remaining -= by
		shrinks = append(shrinks, plannedShrink{LV: lv["lv_name"], DevID: devID, Extents: extents, NewExtents: extents - by, Used: used})
		r.Logf("    %s: %d MiB, uses %d MiB - shrink by %d MiB", lv["lv_name"], mib(extents*extentBytes), mib(used), mib(by*extentBytes))
	}
	if remaining > 0 {
		return nil, fmt.Errorf("the volumes don't fit on the first array: %d MiB more would have to be freed, "+
			"and only btrfs volumes can be shrunk (keeping %d MiB or a tenth of their data free) - "+
			"delete data or move it elsewhere first", mib(remaining*extentBytes), mib(minShrinkMargin))
	}
	return shrinks, nil
}

// btrfsUsed mounts the btrfs on dev read-only and returns the bytes it uses.
func (a *App) btrfsUsed(dev string) (uint64, error) {
	var used uint64
	err := withMount(a.R, dev, a.Opt.Mnt, btrfsFS{}.MountOptions(false), func() error {
		out, err := a.R.Query("btrfs", "filesystem", "usage", "-b", a.Opt.Mnt)
		if err != nil {
			return err
		}
		used = parseBtrfsUsed(out)
		if used == 0 {
			return fmt.Errorf("no Used: line in btrfs filesystem usage of %s", dev)
		}
		return nil
	})
	return used, err
}

// parseBtrfsUsed returns the first "Used:" value of btrfs filesystem usage -b,
// the filesystem's overall use.
func parseBtrfsUsed(out string) uint64 {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "Used:" {
			return atou(fields[1])
		}
	}
	return 0
}

// shrinkVolume shrinks the btrfs, then the LVM volume, to s.NewExtents.
func (a *App) shrinkVolume(c *Consolidation, vg string, s plannedShrink, extentBytes uint64, devices string) error {
	r := a.R

	if !slices.ContainsFunc(c.Shrunk, func(v ShrunkVolume) bool { return v.LV == s.LV }) {
		c.Shrunk = append(c.Shrunk, ShrunkVolume{LV: s.LV, FSType: "btrfs", DevID: s.DevID, OrigExtents: s.Extents})
		if err := a.save(); err != nil { // rollback grows it back even if the shrink stops halfway
			return err
		}
	}

	r.Step("Shrinking %s to %d MiB", s.LV, mib(s.NewExtents*extentBytes))
	path := lvPath(vg, s.LV)
	fs := btrfsFS{devID: s.DevID}
	err := withMount(r, path, a.Opt.Mnt, fs.MountOptions(true), func() error {
		size := fmt.Sprintf("%s:%d", s.DevID, s.NewExtents*extentBytes)
		_, err := r.Do("btrfs", "filesystem", "resize", size, a.Opt.Mnt)
		return err
	})
	if err != nil {
		return fmt.Errorf("shrinking btrfs on %s failed (check dmesg); nothing else changed: %w", path, err)
	}
	size, err := fs.SizeBytes(r, path)
	if err != nil {
		return err
	}
	if size > s.NewExtents*extentBytes {
		return fmt.Errorf("btrfs on %s is %d bytes after shrinking, more than %d", path, size, s.NewExtents*extentBytes)
	}
	reduce := []string{devices, "-y", "-l", fmt.Sprint(s.NewExtents), vg + "/" + s.LV}
	if help, _ := r.Query("lvreduce", "--help"); strings.Contains(help, "--fs") {
		// Newer LVM checks the filesystem itself and refuses btrfs; its size was checked above.
		reduce = append([]string{"--fs", "ignore"}, reduce...)
	}
	if _, err := r.Do("lvreduce", reduce...); err != nil {
		return err
	}
	r.OK("%s is %d MiB", s.LV, mib(s.NewExtents*extentBytes))
	return nil
}

// undoConsolidation puts the extra arrays back into the volume group as empty
// space and grows the shrunk volumes back to their original sizes.
func (a *App) undoConsolidation() error {
	r, st := a.R, a.St
	c := st.Consolidation

	r.Step("Putting arrays back into volume group %s", c.VG)
	md, err := a.assembledArray()
	if err != nil {
		return err
	}
	mds := []string{md}
	for _, x := range c.Extras {
		xmd := findAssembled(r, x.UUID)
		if xmd == "" {
			parts, err := membersByUUID(r, x.UUID)
			if err != nil || len(parts) == 0 {
				return fmt.Errorf("array %s: members not found (%v)", x.UUID, err)
			}
			xmd = x.MD
			if xmd == "" || mdInUse(xmd) {
				xmd = freeMD()
			}
			if _, err := r.Do("mdadm", append([]string{"--assemble", xmd}, parts...)...); err != nil {
				return err
			}
		}
		mds = append(mds, xmd)

		pvs, _ := lvmReport(r, "pvs", "--devices="+xmd, "-o", "pv_name,vg_name", xmd)
		switch {
		case len(pvs) == 1 && pvs[0]["vg_name"] == c.VG:
			continue // still in the volume group
		case len(pvs) == 0:
			if _, err := r.Do("pvcreate", "--devices="+xmd, xmd); err != nil {
				return err
			}
		}
		if _, err := r.Do("vgextend", joinDevices(mds), c.VG, xmd); err != nil {
			return err
		}
		r.OK("%s is back in volume group %s", xmd, c.VG)
	}

	devices := joinDevices(mds)
	if len(c.Shrunk) == 0 {
		return nil
	}
	if _, err := r.Do("vgchange", devices, "-ay", c.VG); err != nil {
		return err
	}
	vgs, err := lvmReport(r, "vgs", devices, "-o", "vg_extent_size", c.VG)
	if err != nil || len(vgs) != 1 {
		return fmt.Errorf("vgs %s: %v", c.VG, err)
	}
	extentBytes := atou(vgs[0]["vg_extent_size"])
	var errs []error
	for _, s := range c.Shrunk {
		lvs, err := lvmReport(r, "lvs", devices, "-o", "lv_size", c.VG+"/"+s.LV)
		if err != nil || len(lvs) != 1 || extentBytes == 0 {
			errs = append(errs, fmt.Errorf("lvs %s/%s: %v", c.VG, s.LV, err))
			continue
		}
		if atou(lvs[0]["lv_size"])/extentBytes < s.OrigExtents {
			if _, err := r.Do("lvextend", devices, "-l", fmt.Sprint(s.OrigExtents), c.VG+"/"+s.LV); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := mustFilesystem(s.FSType, s.DevID).Grow(r, lvPath(c.VG, s.LV), a.Opt.Mnt); err != nil {
			errs = append(errs, err)
			continue
		}
		r.OK("%s is back to %d MiB", s.LV, mib(s.OrigExtents*extentBytes))
	}
	return errors.Join(errs...)
}

// extraArraysAssembled returns the md devices of the consolidated arrays that
// are assembled.
func (a *App) extraArraysAssembled() []string {
	var mds []string
	if c := a.St.Consolidation; c != nil {
		for _, x := range c.Extras {
			if md := findAssembled(a.R, x.UUID); md != "" {
				mds = append(mds, md)
			}
		}
	}
	return mds
}
