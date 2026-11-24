package main

// The steps for an array that already holds LVM (a DSM pool with several
// volumes, or SHR on one array). Nothing moves: the tool renames the volume
// group and its volumes to UGOS's names and adds UGOS's tags.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// synoReservedLV is a small volume DSM adds to its volume groups. The tool
// leaves it as it is.
const synoReservedLV = "syno_vg_reserved_area"

func lvPath(vg, lv string) string { return "/dev/" + vg + "/" + lv }

// findVolumes records the array's volume group and its volumes, chooses UGOS
// names for the volumes, and returns an error for any layout it cannot convert.
func (a *App) findVolumes(ugos *UGOS) error {
	r, st := a.R, a.St
	onlyThisArray := "--devices=" + st.MD

	r.Step("LVM on %s", st.MD)
	vg, err := volumeGroupOn(r, st.MD)
	if err != nil {
		return err
	}
	vgs, err := lvmReport(r, "vgs", onlyThisArray, "-o", "vg_name,pv_count,vg_tags", vg)
	if err != nil || len(vgs) != 1 {
		return fmt.Errorf("vgs %s: %v", vg, err)
	}
	if vgs[0]["pv_count"] != "1" {
		return fmt.Errorf("volume group %s spans %s arrays (e.g. SHR with disks of different sizes) - "+
			"a UGOS pool is one array: run consolidate first, with --array-uuid of the array on all disks",
			vg, vgs[0]["pv_count"])
	}
	st.OrigVG = vg
	st.OrigVGTags = splitTags(vgs[0]["vg_tags"])

	lvs, err := lvmReport(r, "lvs", onlyThisArray, "-a", "-o", "lv_name,lv_attr,segtype", vg)
	if err != nil {
		return fmt.Errorf("lvs %s: %v", vg, err)
	}
	if _, err := r.Do("vgchange", onlyThisArray, "-ay", vg); err != nil {
		return err
	}

	number, err := strconv.Atoi(strings.TrimPrefix(st.Pool, "pool"))
	if err != nil {
		return fmt.Errorf("pool name %q does not end in a number", st.Pool)
	}
	for _, lv := range lvs {
		volume, keep, err := a.checkLV(vg, lv)
		if err != nil {
			return err
		}
		if !keep {
			st.OtherLVs = append(st.OtherLVs, lv["lv_name"])
			r.Logf("    %s/%s: no filesystem - left as it is", vg, lv["lv_name"])
			continue
		}
		volume.Name = fmt.Sprintf("volume%d", number+len(st.Volumes))
		volume.MountPt = "/" + volume.Name
		if st.Simulation {
			volume.MountPt = filepath.Join(a.Dir, volume.Name)
		}
		if ugos.HasVolume(volume.Name, volume.MountPt) {
			return fmt.Errorf("UGOS already has a volume named %s or mounted at %s - pass --pool", volume.Name, volume.MountPt)
		}
		st.Volumes = append(st.Volumes, volume)
		r.Logf("    %s/%s: %s, label %q -> %s at %s", vg, volume.OrigName, volume.FSType, volume.OrigLabel, volume.Name, volume.MountPt)
	}
	if len(st.Volumes) == 0 {
		return fmt.Errorf("volume group %s has no btrfs or ext4 volume", vg)
	}

	st.Volume, st.MountPt = st.Volumes[0].Name, st.Volumes[0].MountPt
	r.OK("volume group %s -> %s, %d volume(s)", vg, st.VG, len(st.Volumes))
	return nil
}

// checkLV returns the volume to convert for a btrfs LV, keep=false for DSM's
// reserved volume, and an error for anything else.
func (a *App) checkLV(vg string, lv map[string]string) (volume Volume, keep bool, err error) {
	name, attr, segtype := lv["lv_name"], lv["lv_attr"], lv["segtype"]
	if attr == "" || attr[0] != '-' || (segtype != "linear" && segtype != "striped") {
		return Volume{}, false, fmt.Errorf("volume %s/%s is a %s volume (attributes %s) - "+
			"only plain volumes are supported, not thin, snapshot, cache or LVM RAID", vg, name, segtype, attr)
	}

	path := lvPath(vg, name)
	probe := blkidProbe(a.R, path)
	if probe["TYPE"] == "" {
		if name == synoReservedLV {
			return Volume{}, false, nil
		}
		return Volume{}, false, fmt.Errorf("volume %s/%s has no filesystem", vg, name)
	}

	fs, err := filesystemFor(probe["TYPE"], "")
	if err != nil {
		return Volume{}, false, fmt.Errorf("volume %s/%s: %w", vg, name, err)
	}
	devID, err := fs.Validate(a.R, path)
	if err != nil {
		return Volume{}, false, err
	}
	return Volume{
		OrigName:  name,
		FSType:    fs.Type(),
		OrigLabel: probe["LABEL"],
		DevID:     devID,
		FSUUID:    probe["UUID"],
	}, true, nil
}

// volumeGroupOn returns the name of the volume group whose only LVM physical
// volume is md.
func volumeGroupOn(r *Runner, md string) (string, error) {
	pvs, err := lvmReport(r, "pvs", "--devices="+md, "-o", "pv_name,vg_name", md)
	if err != nil || len(pvs) != 1 {
		return "", fmt.Errorf("pvs %s: %v", md, err)
	}
	if pvs[0]["vg_name"] == "" {
		return "", fmt.Errorf("%s has an LVM header but belongs to no volume group", md)
	}
	return pvs[0]["vg_name"], nil
}

func lvExists(r *Runner, md, vg, lv string) bool {
	rows, err := lvmReport(r, "lvs", "--devices="+md, "-o", "lv_name", vg+"/"+lv)
	return err == nil && len(rows) == 1
}

func splitTags(tags string) []string {
	if tags == "" {
		return nil
	}
	return strings.Split(tags, ",")
}

// recordVolumeSamples hashes a random sample of files on each volume and saves
// one manifest per volume.
func (a *App) recordVolumeSamples() error {
	r, st := a.R, a.St

	if err := os.MkdirAll(a.Dir, 0o700); err != nil {
		return err
	}
	for _, v := range st.Volumes {
		r.Step("Recording manifest of %s (%d random files + subvolume/data summary)", v.OrigName, a.Opt.Sample)
		fs := volumeFS(v)
		unmount, err := a.mountTmp(lvPath(st.OrigVG, v.OrigName), fs.MountOptions(false))
		if err != nil {
			return err
		}
		manifest, err := makeManifest(r, fs, a.Opt.Mnt, a.Opt.Sample)
		unmount()
		if err != nil {
			return err
		}
		if err := saveManifest(a.Dir, v.OrigName, manifest); err != nil {
			return err
		}
		r.OK("%s: %d files sampled, %d summary lines", v.OrigName, len(manifest.Samples), len(manifest.Summary))
	}
	return nil
}

// checkAllVolumes checks every volume's sample files, in volume group vg.
func (a *App) checkAllVolumes(vg string, useNewNames bool, when string) error {
	for _, v := range a.St.Volumes {
		name := v.OrigName
		if useNewNames {
			name = v.Name
		}
		if err := a.checkVolumeFiles(lvPath(vg, name), v.OrigName, volumeFS(v), when); err != nil {
			return err
		}
	}
	return nil
}

// phase2LVM stops storage_serv and renames the volume group and its volumes
// to UGOS's names, with UGOS's tags.
func (a *App) phase2LVM() error {
	r, st := a.R, a.St
	onlyThisArray := "--devices=" + st.MD

	r.Step("Phase 2: rename the volume group and its volumes to UGOS's names")
	r.Logf("    volume group %s -> %s (tag %s)", st.OrigVG, st.VG, st.VG)
	for _, v := range st.Volumes {
		r.Logf("    volume %s -> %s (tag %s)", v.OrigName, v.Name, v.MountPt)
	}
	question := fmt.Sprintf("Stop %s and rename the volume group and volumes as above? (rollback renames them back)", st.Unit)
	if err := r.Confirm(question); err != nil {
		return err
	}
	if err := a.unit("stop"); err != nil {
		return err
	}

	commands := [][]string{
		{"vgchange", onlyThisArray, "-an", st.OrigVG},
		{"vgrename", onlyThisArray, st.OrigVG, st.VG},
		{"vgchange", onlyThisArray, "--addtag", st.VG, st.VG},
	}
	for _, v := range st.Volumes {
		commands = append(commands,
			[]string{"lvrename", onlyThisArray, st.VG, v.OrigName, v.Name},
			[]string{"lvchange", onlyThisArray, "--addtag", v.MountPt, st.VG + "/" + v.Name})
	}
	commands = append(commands, []string{"vgchange", onlyThisArray, "-ay", st.VG})
	for _, command := range commands {
		if _, err := r.Do(command[0], command[1:]...); err != nil {
			return err
		}
	}

	if a.Opt.FullCheck {
		for _, v := range st.Volumes {
			if err := volumeFS(v).Check(r, lvPath(st.VG, v.Name)); err != nil {
				return fmt.Errorf("filesystem check failed - run rollback: %w", err)
			}
		}
	}
	if err := a.checkAllVolumes(st.VG, true, "after rename"); err != nil {
		return err
	}
	return a.finishStep(Phase2,
		fmt.Sprintf("Phase 2 done (%s stays STOPPED until phase4). Next: phase3", st.Unit))
}

// labelAndEnableUgaclLVM labels each volume's btrfs with the pool name, turns
// on ugacl, and records each filesystem's UUID.
func (a *App) labelAndEnableUgaclLVM() error {
	r, st := a.R, a.St

	if _, err := r.Do("vgchange", "--devices="+st.MD, "-ay", st.VG); err != nil {
		return err
	}
	for i := range st.Volumes {
		v := &st.Volumes[i]
		path := lvPath(st.VG, v.Name)
		fs := volumeFS(*v)
		if err := fs.SetLabel(r, path, st.Pool); err != nil {
			return err
		}
		added, err := fs.EnableUGOSFeatures(r, path)
		v.FSAdded = mergeFeatures(v.FSAdded, added)
		if saveErr := a.save(); saveErr != nil { // rollback needs FSAdded even if phase3 stops here
			return errors.Join(err, saveErr)
		}
		if err != nil {
			return err
		}
		v.FSUUID = blkidProbe(r, path)["UUID"]
		r.OK("%s: label %s, UGOS features on (%s)", v.Name, st.Pool, featuresTurnedOn(added))
	}
	return nil
}

// undoLVMRenames turns ugacl off, restores each volume's btrfs label, renames
// the volumes and the volume group back and removes UGOS's tags, then restores
// the original md name and partition names. Steps that were never done are
// skipped.
func (a *App) undoLVMRenames() error {
	r, st := a.R, a.St

	for _, v := range st.Volumes {
		r.Do("umount", v.MountPt)
	}
	r.Do("umount", a.Opt.Mnt)

	md, err := a.assembledArray()
	if err != nil {
		return err
	}
	onlyThisArray := "--devices=" + md
	vg, err := volumeGroupOn(r, md)
	if err != nil {
		return err
	}
	if _, err := r.Do("vgchange", onlyThisArray, "-ay", vg); err != nil {
		return err
	}

	// Find each volume under its current name.
	current := make([]string, len(st.Volumes))
	for i, v := range st.Volumes {
		current[i] = v.OrigName
		if lvExists(r, md, vg, v.Name) {
			current[i] = v.Name
		}
	}

	for i, v := range st.Volumes {
		path := lvPath(vg, current[i])
		fs := volumeFS(v)
		fs.DisableUGOSFeatures(r, path, v.FSAdded)
		if label := blkidProbe(r, path)["LABEL"]; label != v.OrigLabel {
			if err := fs.SetLabel(r, path, v.OrigLabel); err != nil {
				r.Warn("could not restore the %s label of %s: %v", v.FSType, path, err)
			} else {
				r.OK("%s: %s label %q -> %q", path, v.FSType, label, v.OrigLabel)
			}
		}
	}

	r.Do("vgchange", onlyThisArray, "-an", vg)
	for i := range st.Volumes {
		if _, err := os.Stat(lvPath(vg, current[i])); err == nil {
			return fmt.Errorf("%s is still active (mounted or in use?) - unmount it and rerun rollback",
				lvPath(vg, current[i]))
		}
	}

	for i, v := range st.Volumes {
		if current[i] != v.Name {
			continue
		}
		if _, err := r.Do("lvrename", onlyThisArray, vg, v.Name, v.OrigName); err != nil {
			return err
		}
		r.Do("lvchange", onlyThisArray, "--deltag", v.MountPt, vg+"/"+v.OrigName)
	}
	if vg == st.VG {
		r.Do("vgchange", onlyThisArray, "--deltag", st.VG, st.VG)
		if _, err := r.Do("vgrename", onlyThisArray, st.VG, st.OrigVG); err != nil {
			return err
		}
	}
	r.OK("volume group %s and its volumes have their original names", st.OrigVG)

	if err := a.restoreOrigNames(md); err != nil {
		r.Warn("restoring original names: %v", err)
	}
	return nil
}
