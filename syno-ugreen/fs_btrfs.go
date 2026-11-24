package main

// The Filesystem implementation for btrfs.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type btrfsFS struct {
	devID string // the device's id within the filesystem, used to resize it
}

func (btrfsFS) Type() string { return "btrfs" }

func (btrfsFS) MountOptions(readWrite bool) string {
	if readWrite {
		return "rw,subvolid=5"
	}
	return "ro,subvolid=5"
}

func (btrfsFS) Validate(r *Runner, dev string) (string, error) {
	super, err := btrfsSuper(r, dev)
	if err != nil {
		return "", err
	}
	if super["num_devices"] != "1" {
		return "", fmt.Errorf("btrfs on %s spans %s devices - only single-device btrfs is supported",
			dev, super["num_devices"])
	}
	return super["dev_item.devid"], nil
}

func (btrfsFS) CheckFreeSpace(r *Runner, mountPoint string, shrinkBytes uint64) {
	usage, _ := r.Query("btrfs", "filesystem", "usage", "-b", mountPoint)
	for _, line := range strings.Split(usage, "\n") {
		if !strings.Contains(line, "Device unallocated") {
			continue
		}
		fields := strings.Fields(line)
		if unallocated := atou(fields[len(fields)-1]); unallocated < 4*shrinkBytes {
			r.Warn("only %d bytes unallocated - shrinking may need to relocate chunks", unallocated)
		}
	}
}

func (fs btrfsFS) Shrink(r *Runner, dev, tmpMount string, shrinkBytes uint64) error {
	err := withMount(r, dev, tmpMount, fs.MountOptions(true), func() error {
		newSize := fmt.Sprintf("%s:-%d", fs.devID, shrinkBytes)
		_, err := r.Do("btrfs", "filesystem", "resize", newSize, tmpMount)
		return err
	})
	if err != nil {
		return fmt.Errorf("shrinking btrfs failed (check dmesg): %w", err)
	}
	return nil
}

func (fs btrfsFS) Grow(r *Runner, dev, tmpMount string) error {
	return withMount(r, dev, tmpMount, fs.MountOptions(true), func() error {
		_, err := r.Do("btrfs", "filesystem", "resize", fs.devID+":max", tmpMount)
		return err
	})
}

func (btrfsFS) SizeBytes(r *Runner, dev string) (uint64, error) {
	super, err := btrfsSuper(r, dev)
	if err != nil {
		return 0, err
	}
	return atou(super["dev_item.total_bytes"]), nil
}

func (btrfsFS) Check(r *Runner, dev string) error {
	_, err := r.Do("btrfs", "check", "--readonly", dev)
	return err
}

func (btrfsFS) SetLabel(r *Runner, dev, label string) error {
	_, err := r.Do("btrfs", "filesystem", "label", dev, label)
	return err
}

// MissingUGOSFeatures returns ["ugacl"] if ugacl is off.
func (btrfsFS) MissingUGOSFeatures(r *Runner, dev string) ([]string, error) {
	super, err := btrfsSuper(r, dev)
	if err != nil {
		return nil, err
	}
	if hasUgacl(super) {
		return nil, nil
	}
	return []string{"ugacl"}, nil
}

// EnableUGOSFeatures turns on ugacl. (Quota is turned on after UGOS mounts
// the volume; see AfterUGOSMount.)
func (fs btrfsFS) EnableUGOSFeatures(r *Runner, dev string) ([]string, error) {
	added, err := fs.MissingUGOSFeatures(r, dev)
	if err != nil || len(added) == 0 {
		return nil, err
	}
	if _, err := r.Do("btrfstune", "--ugacl", "1", dev); err != nil {
		return nil, err
	}
	if missing, err := fs.MissingUGOSFeatures(r, dev); err != nil || len(missing) > 0 {
		return added, fmt.Errorf("%s: ugacl not set after btrfstune (err=%v)", dev, err)
	}
	return added, nil
}

// DisableUGOSFeatures turns ugacl off, if EnableUGOSFeatures turned it on.
func (btrfsFS) DisableUGOSFeatures(r *Runner, dev string, added []string) {
	if !slices.Contains(added, "ugacl") {
		return
	}
	if _, err := r.Do("btrfstune", "--ugacl", "0", dev); err != nil {
		r.Warn("could not clear ugacl: %v - run: btrfstune --ugacl 0 %s", err, dev)
		return
	}
	r.OK("ugacl feature off again")
}

func (btrfsFS) Summary(r *Runner, mountPoint string) ([]string, error) {
	return btrfsSummary(r, mountPoint)
}

func (btrfsFS) UGOSMountOptions() string { return "ugacl" }

// SimulateSharedFolder creates a subvolume with a qgroup limit, writes a file
// in it, and deletes it.
func (btrfsFS) SimulateSharedFolder(r *Runner, mountPoint string) error {
	share := filepath.Join(mountPoint, "simulation-share")
	commands := [][]string{
		{"btrfs", "subvolume", "create", share},
		{"btrfs", "qgroup", "limit", "100M", share},
	}
	for _, command := range commands {
		if _, err := r.Do(command[0], command[1:]...); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(share, "hello.txt"), []byte("written by syno-ugreen simulate\n"), 0o644); err != nil {
		return err
	}
	_, err := r.Do("btrfs", "subvolume", "delete", share)
	return err
}

// AfterUGOSMount checks the ugacl mount option and turns on quota.
func (btrfsFS) AfterUGOSMount(r *Runner, mountPoint string) {
	if options := mountOptions(mountPoint); !strings.Contains(","+options+",", ",ugacl,") {
		r.Warn("%s is mounted without ugacl (%s) - creating folders from the UI will fail", mountPoint, options)
	}

	r.Step("Enabling btrfs quota on %s (UGOS's file manager needs it for shared folders)", mountPoint)
	if _, err := r.Do("btrfs", "quota", "enable", mountPoint); err != nil {
		r.Warn("quota enable failed: %v - run it by hand before creating shared folders", err)
	} else if _, err := r.Do("btrfs", "qgroup", "clear-stale", mountPoint); err != nil {
		r.Warn("qgroup clear-stale failed: %v", err)
	}
}
