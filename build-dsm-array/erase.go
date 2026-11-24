package main

// Erasing a disk so DSM treats it as new.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// eraseDisk takes the disk out of DSM's system arrays (refusing if it holds
// their last in-sync member), zeroes its start and end, and has the kernel detect it again as a blank disk. DSM sets up its
// system partitions again when it creates the pool. It returns the disk's id,
// which can change when it is detected again.
func (s *Suite) eraseDisk(d Disk) (string, error) {
	if err := leaveSystemArrays(d); err != nil {
		return "", err
	}

	host, err := scsiHost(d.ID)
	if err != nil {
		return "", err
	}
	if err := zeroEnds(d.ID); err != nil {
		return "", err
	}
	fmt.Printf("    detecting %s again\n", d.ID)
	if err := os.WriteFile(filepath.Join(sysBlock, d.ID, "device", "delete"), []byte("1"), 0o200); err != nil {
		return "", fmt.Errorf("detaching %s: %v", d.ID, err)
	}
	if err := os.WriteFile(filepath.Join("/sys/class/scsi_host", host, "scan"), []byte("- - -"), 0o200); err != nil {
		return "", fmt.Errorf("rescanning %s: %v", host, err)
	}

	var id string
	err = waitFor(s.api, d.Name+" back", 2*time.Minute, func(st *Storage) (bool, string) {
		for _, cur := range st.internalDisks() {
			if cur.Serial == d.Serial {
				id = cur.ID
				return true, ""
			}
		}
		return false, "not detected yet"
	})
	if err != nil {
		return "", err
	}
	if parts := kernelPartitions(id); len(parts) > 0 {
		return "", fmt.Errorf("/dev/%s still shows partitions %v after the erase", id, parts)
	}
	fmt.Printf("    %s is blank\n", id)
	return id, nil
}

// leaveSystemArrays takes the disk's partitions out of DSM's system arrays,
// refusing if one is an array's last in-sync member.
func leaveSystemArrays(d Disk) error {
	mdstat, err := readMdstat()
	if err != nil {
		return err
	}
	for _, md := range sortedKeys(mdstat) {
		for _, m := range mdstat[md] {
			if diskOf(m) != d.ID {
				continue
			}
			if inSync := inSyncMembers(filepath.Base(md)); len(inSync) == 1 && inSync[0] == m {
				// Its last in-sync member: md0 is DSM's root filesystem,
				// md1 its swap. Build keeps such a disk; this is a guard.
				return fmt.Errorf("%s: /dev/%s is the last in-sync member of %s, DSM's system", d.ID, m, md)
			}
			fmt.Printf("    taking /dev/%s out of %s\n", m, md)
			run("mdadm", md, "--fail", "/dev/"+m)
			if out, err := run("mdadm", md, "--remove", "/dev/"+m); err != nil {
				return fmt.Errorf("mdadm %s --remove /dev/%s: %v %s", md, m, err, out)
			}
		}
	}
	return nil
}

// replug detaches a disk and waits for the user to pull it and put it back,
// so it loses power (for an HPA change to show). It returns its new id.
func (s *Suite) replug(d Disk) (string, error) {
	if err := leaveSystemArrays(d); err != nil {
		return "", err
	}
	syscall.Sync()
	if err := os.WriteFile(filepath.Join(sysBlock, d.ID, "device", "delete"), []byte("1"), 0o200); err != nil {
		return "", fmt.Errorf("detaching %s: %v", d.ID, err)
	}
	fmt.Printf("\n==> Pull %s (%s, serial %s) and put it back in the same bay; DSM keeps running.\n", d.Name, d.ID, d.Serial)
	fmt.Printf("    It only shows its new size after losing power.\n")
	gone := false
	var id string
	err := waitFor(s.api, d.Name+" pulled and put back", 30*time.Minute, func(st *Storage) (bool, string) {
		for _, cur := range st.internalDisks() {
			if cur.Serial == d.Serial {
				if gone {
					id = cur.ID
					return true, ""
				}
				return false, "still in its bay"
			}
		}
		gone = true
		return false, "out; put it back"
	})
	return id, err
}

// zeroEnds zeroes the first 4 MiB of a disk (partition table, before DSM's
// first partition) and the last 1 MiB (where a GPT keeps its backup).
func zeroEnds(disk string) error {
	f, err := os.OpenFile("/dev/"+disk, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	size, err := f.Seek(0, 2)
	if err != nil {
		return err
	}
	zero := make([]byte, 4<<20)
	if _, err := f.WriteAt(zero, 0); err != nil {
		return fmt.Errorf("zeroing the start of %s: %v", disk, err)
	}
	if size > 8<<20 {
		if _, err := f.WriteAt(zero[:1<<20], size-1<<20); err != nil {
			return fmt.Errorf("zeroing the end of %s: %v", disk, err)
		}
	}
	return f.Sync()
}

// scsiHost returns the SCSI host a disk is on (host2), for rescanning it.
func scsiHost(disk string) (string, error) {
	path, err := filepath.EvalSymlinks(filepath.Join(sysBlock, disk, "device"))
	if err != nil {
		return "", err
	}
	for _, part := range strings.Split(path, "/") {
		if strings.HasPrefix(part, "host") {
			return part, nil
		}
	}
	return "", fmt.Errorf("no SCSI host in %s", path)
}

// kernelPartitions lists the partitions the kernel has for a disk.
func kernelPartitions(disk string) []string {
	entries, _ := os.ReadDir(filepath.Join(sysBlock, disk))
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), disk) && len(e.Name()) > len(disk) {
			out = append(out, e.Name())
		}
	}
	return out
}
