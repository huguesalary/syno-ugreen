package main

// The Filesystem implementation for ext4.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type ext4FS struct{}

// ext4UGOSFeatures are the ext4 features UGOS gives its own volumes: indexed
// directories, UGREEN permissions, and user, group and project quotas.
var ext4UGOSFeatures = []string{"dir_index", "ugacl", "quota", "project"}

func (ext4FS) Type() string { return "ext4" }

func (ext4FS) MountOptions(readWrite bool) string {
	if readWrite {
		return "rw"
	}
	return "ro"
}

// Validate returns an error unless the ext4 is clean, has inodes large enough
// for project quotas, and has no features unknown to UGOS's tools.
func (ext4FS) Validate(r *Runner, dev string) (string, error) {
	info, err := ext4Info(r, dev)
	if err != nil {
		return "", err
	}
	return "", checkExt4Info(info, dev)
}

func (ext4FS) CheckFreeSpace(r *Runner, mountPoint string, shrinkBytes uint64) {}

func (ext4FS) Shrink(r *Runner, dev, tmpMount string, shrinkBytes uint64) error {
	if _, err := r.Do("e2fsck", "-f", "-p", dev); err != nil {
		return fmt.Errorf("e2fsck found problems (nothing resized) - run e2fsck -f %s by hand first: %w", dev, err)
	}
	info, err := ext4Info(r, dev)
	if err != nil {
		return err
	}
	blockSize := atou(info["Block size"])
	newBlocks := atou(info["Block count"]) - shrinkBytes/blockSize
	_, err = r.Do("resize2fs", dev, strconv.FormatUint(newBlocks, 10))
	return err
}

func (ext4FS) Grow(r *Runner, dev, tmpMount string) error {
	if _, err := r.Do("e2fsck", "-f", "-p", dev); err != nil {
		return err
	}
	_, err := r.Do("resize2fs", dev)
	return err
}

func (ext4FS) SizeBytes(r *Runner, dev string) (uint64, error) {
	info, err := ext4Info(r, dev)
	if err != nil {
		return 0, err
	}
	return ext4SizeBytes(info), nil
}

func (ext4FS) Check(r *Runner, dev string) error {
	_, err := r.Do("e2fsck", "-fn", dev)
	return err
}

func (ext4FS) SetLabel(r *Runner, dev, label string) error {
	_, err := r.Do("e2label", dev, label)
	return err
}

// MissingUGOSFeatures returns which of dir_index, ugacl, quota and project
// are off.
func (ext4FS) MissingUGOSFeatures(r *Runner, dev string) ([]string, error) {
	info, err := ext4Info(r, dev)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, feature := range ext4UGOSFeatures {
		if !slices.Contains(ext4Features(info), feature) {
			missing = append(missing, feature)
		}
	}
	return missing, nil
}

// EnableUGOSFeatures turns on dir_index, ugacl, quota and project. It leaves
// dir_index off if e2fsck finds that the directories already indexed don't
// match the indexes a UGOS kernel would build.
//
// DSM indexes large directories but leaves dir_index off, and its indexes use
// different hash values. With dir_index off, the UGOS kernel ignores them and
// reads those directories in full, so every file stays reachable.
func (fs ext4FS) EnableUGOSFeatures(r *Runner, dev string) ([]string, error) {
	added, err := fs.MissingUGOSFeatures(r, dev)
	if err != nil {
		return nil, err
	}

	skipDirIndex := false
	if slices.Contains(added, "dir_index") {
		if _, err := r.Do("tune2fs", "-O", "dir_index", dev); err != nil {
			return nil, err
		}
		if problems := dirIndexProblems(r, dev); len(problems) > 0 {
			if err := turnOffDirIndex(r, dev); err != nil {
				return nil, err
			}
			r.Warn("%s: its directory indexes don't match a UGOS kernel's (%s) - dir_index left off; "+
				"the kernel then ignores them and reads those directories in full", dev, problems[0])
			skipDirIndex = true
			added = slices.DeleteFunc(added, func(f string) bool { return f == "dir_index" })
		} else {
			r.OK("%s: directory indexes valid with dir_index on", dev)
		}
	}

	if slices.Contains(added, "ugacl") {
		if _, err := r.Do("tune2fs", "-O", "ugacl", dev); err != nil {
			return added, err
		}
	}
	if slices.Contains(added, "quota") || slices.Contains(added, "project") {
		if _, err := r.Do("tune2fs", "-O", "quota,project", "-Q", "usrquota,grpquota,prjquota", dev); err != nil {
			return added, err
		}
	}

	missing, err := fs.MissingUGOSFeatures(r, dev)
	if skipDirIndex {
		missing = slices.DeleteFunc(missing, func(f string) bool { return f == "dir_index" })
	}
	if err != nil || len(missing) > 0 {
		return added, fmt.Errorf("%s: ext4 features %v not set after tune2fs (err=%v)", dev, missing, err)
	}
	return added, nil
}

func (ext4FS) DisableUGOSFeatures(r *Runner, dev string, added []string) {
	commands := map[string][][]string{
		"ugacl":   {{"tune2fs", "-O", "^ugacl", dev}},
		"project": {{"tune2fs", "-Q", "^prjquota", dev}, {"tune2fs", "-O", "^project", dev}},
		"quota":   {{"tune2fs", "-O", "^quota", dev}},
	}
	for _, feature := range []string{"ugacl", "project", "quota", "dir_index"} {
		if !slices.Contains(added, feature) {
			continue
		}
		if feature == "dir_index" {
			if err := turnOffDirIndex(r, dev); err != nil {
				r.Warn("could not turn off ext4 feature dir_index on %s: %v", dev, err)
			}
			continue
		}
		for _, command := range commands[feature] {
			if _, err := r.Do(command[0], command[1:]...); err != nil {
				r.Warn("could not turn off ext4 feature %s on %s: %v", feature, dev, err)
				break
			}
		}
	}
}

// turnOffDirIndex turns dir_index off. On a filesystem with metadata
// checksums, tune2fs refuses this unless the filesystem was fully checked
// after its last mount; then it runs e2fsck -fp (which only fixes harmless
// things) and tries again.
func turnOffDirIndex(r *Runner, dev string) error {
	out, err := r.Do("tune2fs", "-O", "^dir_index", dev)
	if err == nil || !strings.Contains(out, "freshly checked") {
		return err
	}
	r.Do("e2fsck", "-fp", dev) // exit status 1 means it fixed something harmless
	_, err = r.Do("tune2fs", "-O", "^dir_index", dev)
	return err
}

// dirIndexProblems returns the lines of a read-only e2fsck that report a
// problem with a directory index. It ignores e2fsck's other findings, such as
// a missing lost+found, which DSM does not keep.
func dirIndexProblems(r *Runner, dev string) []string {
	out, err := r.Query("e2fsck", "-fn", dev)
	if err != nil && out == "" {
		return []string{err.Error()}
	}
	var problems []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(strings.ToLower(line), "htree") {
			problems = append(problems, strings.TrimSpace(line))
		}
	}
	return problems
}

// Summary returns nothing: ext4 has no subvolumes, and resizing and the
// quota features change its block and inode counts.
func (ext4FS) Summary(r *Runner, mountPoint string) ([]string, error) { return nil, nil }

// UGOSMountOptions are the quota options UGOS mounts its ext4 volumes with.
func (ext4FS) UGOSMountOptions() string { return "quota,usrquota,grpquota,prjquota" }

// SimulateSharedFolder creates a folder with its own project id (which is how
// ext4 quotas apply to one folder), writes a file in it, and deletes it.
func (ext4FS) SimulateSharedFolder(r *Runner, mountPoint string) error {
	share := filepath.Join(mountPoint, "simulation-share")
	if err := os.Mkdir(share, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(share)

	if _, err := r.Do("chattr", "-p", "4242", "+P", share); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(share, "hello.txt"), []byte("written by syno-ugreen simulate\n"), 0o644); err != nil {
		return err
	}
	out, err := r.Query("lsattr", "-p", "-d", share)
	if fields := strings.Fields(out); err != nil || len(fields) == 0 || fields[0] != "4242" {
		return fmt.Errorf("%s: project id not set (lsattr: %q, err=%v)", share, strings.TrimSpace(out), err)
	}
	return nil
}

// AfterUGOSMount checks the quota mount options. (The quota features were
// turned on in phase3.)
func (ext4FS) AfterUGOSMount(r *Runner, mountPoint string) {
	if options := mountOptions(mountPoint); !strings.Contains(","+options+",", ",prjquota,") {
		r.Warn("%s is mounted without quota options (%s) - shared folder quotas may not work", mountPoint, options)
	}
}

// ext4Info returns `dumpe2fs -h` as a map: "Block count" -> "123", ...
func ext4Info(r *Runner, dev string) (map[string]string, error) {
	out, err := r.Query("dumpe2fs", "-h", dev)
	if err != nil && out == "" {
		return nil, err
	}
	info := parseDumpe2fs(out)
	if info["Block count"] == "" {
		return nil, fmt.Errorf("%s: no ext4 superblock", dev)
	}
	return info, nil
}

// parseDumpe2fs reads `dumpe2fs -h` "Key:   value" lines into a map.
func parseDumpe2fs(out string) map[string]string {
	info := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok {
			info[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return info
}

func ext4Features(info map[string]string) []string {
	return strings.Fields(info["Filesystem features"])
}

func ext4SizeBytes(info map[string]string) uint64 {
	return atou(info["Block count"]) * atou(info["Block size"])
}

// checkExt4Info returns an error unless the ext4 that dumpe2fs described is
// clean, has 256-byte inodes, and has no features unknown to UGOS's tools.
func checkExt4Info(info map[string]string, dev string) error {
	features := ext4Features(info)
	if slices.Contains(features, "needs_recovery") || info["Filesystem state"] != "clean" {
		return fmt.Errorf("ext4 on %s was not unmounted cleanly (state %q) - mount and unmount it once, then rerun",
			dev, info["Filesystem state"])
	}
	for _, feature := range features {
		if strings.HasPrefix(feature, "FEATURE_") {
			return fmt.Errorf("ext4 on %s has a feature UGOS does not know (%s) - not supported", dev, feature)
		}
	}
	if inodeSize, _ := strconv.Atoi(info["Inode size"]); inodeSize < 256 {
		return fmt.Errorf("ext4 on %s has %s-byte inodes - project quotas need 256", dev, info["Inode size"])
	}
	return nil
}
