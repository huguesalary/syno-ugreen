package main

// Everything the steps do that depends on the filesystem, behind one
// interface with an implementation for btrfs and one for ext4.

import (
	"fmt"
	"os"
)

// Filesystem is one filesystem type's version of each filesystem operation.
// Every method that takes a device expects the filesystem to be unmounted,
// unless it says otherwise.
type Filesystem interface {
	// Type returns the name blkid and UGOS's database use: "btrfs" or "ext4".
	Type() string

	// MountOptions returns the options for a temporary mount of the top of
	// the filesystem.
	MountOptions(readWrite bool) string

	// Validate returns an error unless the filesystem on dev can be
	// converted. For btrfs it also returns the device id.
	Validate(r *Runner, dev string) (devID string, err error)

	// CheckFreeSpace warns when shrinking by shrinkBytes may be slow. The
	// filesystem is mounted at mountPoint.
	CheckFreeSpace(r *Runner, mountPoint string, shrinkBytes uint64)

	// Shrink makes the filesystem on dev smaller by shrinkBytes. tmpMount is
	// a folder it may mount the filesystem on.
	Shrink(r *Runner, dev, tmpMount string, shrinkBytes uint64) error

	// Grow makes the filesystem on dev fill dev.
	Grow(r *Runner, dev, tmpMount string) error

	// SizeBytes returns the filesystem's size, as its superblock records it.
	SizeBytes(r *Runner, dev string) (uint64, error)

	// Check runs the filesystem's read-only consistency check.
	Check(r *Runner, dev string) error

	// SetLabel sets the filesystem label.
	SetLabel(r *Runner, dev, label string) error

	// MissingUGOSFeatures returns the features UGOS's file manager needs that
	// are off.
	MissingUGOSFeatures(r *Runner, dev string) ([]string, error)

	// EnableUGOSFeatures turns on the features UGOS's file manager needs and
	// returns the ones that were off before.
	EnableUGOSFeatures(r *Runner, dev string) (added []string, err error)

	// DisableUGOSFeatures turns off the features EnableUGOSFeatures added.
	DisableUGOSFeatures(r *Runner, dev string, added []string)

	// Summary returns lines that no step of the conversion should change.
	// The filesystem is mounted at mountPoint.
	Summary(r *Runner, mountPoint string) ([]string, error)

	// AfterUGOSMount finishes the setup once UGOS has mounted the volume at
	// mountPoint, and warns if UGOS mounted it without the options its file
	// manager needs.
	AfterUGOSMount(r *Runner, mountPoint string)

	// UGOSMountOptions returns the mount options UGOS's file manager relies
	// on. (--simulation mounts with them in place of UGOS.)
	UGOSMountOptions() string

	// SimulateSharedFolder does on the mounted volume what UGOS's file manager
	// does when it creates a shared folder, then removes the folder.
	// (--simulation does this in place of UGOS.)
	SimulateSharedFolder(r *Runner, mountPoint string) error
}

// filesystemFor returns the Filesystem for a type blkid reports. devID is
// the btrfs device id preflight recorded.
func filesystemFor(fsType, devID string) (Filesystem, error) {
	switch fsType {
	case "btrfs":
		return btrfsFS{devID: devID}, nil
	case "ext4":
		return ext4FS{}, nil
	}
	return nil, fmt.Errorf("filesystem %q is not supported (only btrfs and ext4)", fsType)
}

// mustFilesystem is filesystemFor for a type preflight already accepted.
func mustFilesystem(fsType, devID string) Filesystem {
	fs, err := filesystemFor(fsType, devID)
	if err != nil {
		panic(err)
	}
	return fs
}

// withMount mounts dev on mountPoint with options, runs do, and unmounts.
func withMount(r *Runner, dev, mountPoint, options string, do func() error) error {
	if err := os.MkdirAll(mountPoint, 0o755); err != nil {
		return err
	}
	if _, err := r.Do("mount", "-o", options, dev, mountPoint); err != nil {
		return err
	}
	err := do()
	r.Do("umount", mountPoint)
	return err
}
