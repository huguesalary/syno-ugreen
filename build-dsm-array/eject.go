package main

// eject makes a case's disks safe to pull from a running DSM, so the NAS
// never has to shut down between cases.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// sysBlock is /sys/class/block; tests point it elsewhere.
var sysBlock = "/sys/class/block"

// Eject unmounts the case's volumes, takes down everything stacked on its
// arrays, stops them, takes its disks out of DSM's system arrays, and detaches
// the disks from the kernel.
func (s *Suite) Eject() error {
	var rec Record
	if err := s.readJSON("current.json", &rec); err != nil {
		return err
	}
	if rec.Case == "" {
		return errors.New("no case built yet (no current.json) - nothing to eject")
	}
	st, err := loadInfo(s.api)
	if err != nil {
		return err
	}
	if poolByDesc(st, rec.PoolDesc) == nil {
		return fmt.Errorf("%s's pool (%s) isn't on DSM any more - nothing to eject", rec.Case, rec.PoolDesc)
	}
	if err := s.eject(&rec, true); err != nil {
		return err
	}
	printPullDisks(&rec)
	fmt.Printf("    When they come back, put them in the same bays and run: build-dsm-array check\n")
	return nil
}

// eject does the work; build calls it without asking again.
func (s *Suite) eject(rec *Record, ask bool) error {
	os.Chdir("/") // a working directory on a volume would keep it busy
	st, err := loadInfo(s.api)
	if err != nil {
		return err
	}
	mdstat, err := readMdstat()
	if err != nil {
		return err
	}
	ejected := map[string]bool{}
	for _, d := range rec.Disks {
		ejected[d.ID] = true
	}
	var staying []string
	systemStays := false
	system := systemDisks()
	for _, d := range st.internalDisks() {
		if !ejected[d.ID] {
			staying = append(staying, d.ID)
			systemStays = systemStays || system[d.ID]
		}
	}
	// DSM's system arrays (md0: its root filesystem, md1: swap). A disk that
	// stays must have an in-sync copy: pulling every copy hot lost the whole
	// system once (DSM showed its installer after the reboot).
	if !systemStays {
		return errors.New("no disk staying in the NAS has an in-sync copy of DSM's system (md0), so these disks can't be " +
			"pulled while DSM runs: shut DSM down to pull them, and turn it on again when they're back")
	}
	systemArrays := systemArraysOn(mdstat, *rec)

	fmt.Printf("==> Ejecting %s\n", rec.Case)
	for _, v := range rec.Volumes {
		fmt.Printf("    unmounts %s\n", v.Path)
	}
	for _, a := range rec.Arrays {
		fmt.Printf("    stops %s (%s)\n", a.Path, a.UUID)
	}
	for _, md := range sortedKeys(systemArrays) {
		fmt.Printf("    takes %s out of DSM's system array %s\n", strings.Join(systemArrays[md], " "), md)
	}
	fmt.Printf("    DSM's system arrays keep running on %s\n", strings.Join(staying, ", "))
	if ask {
		if err := s.confirm("The pool will be offline until the disks come back."); err != nil {
			return err
		}
	}

	// 1. Volumes, through DSM so it stops what uses them.
	for _, v := range rec.Volumes {
		if _, mounted := readMounts()[v.Path]; !mounted {
			continue
		}
		fmt.Printf("==> Unmounting %s\n", v.Path)
		if out, err := run("synostgvolume", "--unmount", "-p", v.Path); err != nil {
			fmt.Printf("    synostgvolume: %v %s\n", err, out)
		}
		if _, mounted := readMounts()[v.Path]; mounted {
			if out, err := run("umount", v.Path); err != nil {
				return fmt.Errorf("%s is still in use: %v %s", v.Path, err, out)
			}
		}
	}

	// 2. The arrays: what's stacked on them (LVs, DSM's cachedev), then the arrays.
	removed := map[string]bool{}
	for _, md := range currentPaths(*rec, mdstat) {
		name := filepath.Base(md)
		if err := removeHolders(name, removed); err != nil {
			return err
		}
		fmt.Printf("==> Stopping %s\n", md)
		if out, err := run("mdadm", "--stop", md); err != nil {
			return fmt.Errorf("mdadm --stop %s: %v %s", md, err, out)
		}
	}

	// 3. DSM's system arrays: the disks that stay keep them running. DSM
	// repairs them when the disks come back.
	for _, md := range sortedKeys(systemArrays) {
		for _, part := range systemArrays[md] {
			fmt.Printf("==> Taking %s out of %s\n", part, md)
			run("mdadm", md, "--fail", part)
			if out, err := run("mdadm", md, "--remove", part); err != nil {
				return fmt.Errorf("mdadm %s --remove %s: %v %s", md, part, err, out)
			}
		}
	}

	// 4. Flush and detach the disks.
	syscall.Sync()
	for _, d := range rec.Disks {
		if out, err := run("blockdev", "--flushbufs", "/dev/"+d.ID); err != nil {
			fmt.Printf("    blockdev --flushbufs /dev/%s: %v %s\n", d.ID, err, out)
		}
		if err := os.WriteFile(filepath.Join(sysBlock, d.ID, "device", "delete"), []byte("1"), 0o200); err != nil {
			return fmt.Errorf("detaching %s: %v", d.ID, err)
		}
		fmt.Printf("==> %s detached\n", d.ID)
	}

	return nil
}

func printPullDisks(rec *Record) {
	fmt.Printf("\n==> Pull these disks now; DSM keeps running:\n")
	for _, d := range rec.Disks {
		fmt.Printf("      %s (%s, serial %s)\n", d.Name, d.ID, d.Serial)
	}
}

// run runs a command and returns its combined output; tests replace it.
var run = func(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// readMdstat returns each assembled array (/dev/mdN) and its member
// partitions (sda1...), from /proc/mdstat.
func readMdstat() (map[string][]string, error) {
	b, err := os.ReadFile("/proc/mdstat")
	if err != nil {
		return nil, err
	}
	return parseMdstat(string(b)), nil
}

// parseMdstat reads lines such as "md0 : active raid1 sda1[0] sdd1[3](F)":
// the working members only.
func parseMdstat(text string) map[string][]string {
	out := map[string][]string{}
	for _, line := range strings.Split(text, "\n") {
		name, rest, ok := strings.Cut(line, " : ")
		name = strings.TrimSpace(name)
		if !ok || !strings.HasPrefix(name, "md") {
			continue
		}
		var members []string
		for _, f := range strings.Fields(rest) {
			// A failed member (sdc1[2](F)) is no longer part of the array.
			if i := strings.IndexByte(f, '['); i > 0 && !strings.HasSuffix(f, "(F)") {
				members = append(members, f[:i])
			}
		}
		sort.Strings(members)
		out["/dev/"+name] = members
	}
	return out
}

// diskOf returns the disk a partition is on: sda5 -> sda.
func diskOf(part string) string { return strings.TrimRight(part, "0123456789") }

// systemArraysOn returns DSM's system arrays (md0, md1: every array that
// isn't the case's) and the case disks' partitions in them.
func systemArraysOn(mdstat map[string][]string, rec Record) map[string][]string {
	caseDisks := map[string]bool{}
	for _, d := range rec.Disks {
		caseDisks[d.ID] = true
	}
	caseArrays := map[string]bool{}
	for _, md := range currentPaths(rec, mdstat) {
		caseArrays[md] = true
	}
	out := map[string][]string{}
	for md, members := range mdstat {
		if caseArrays[md] {
			continue
		}
		for _, p := range members {
			if caseDisks[diskOf(p)] {
				out[md] = append(out[md], "/dev/"+p)
			}
		}
	}
	return out
}

// currentPaths returns the case's arrays as assembled now. md numbers can
// change, so an array counts as the case's when its members are the
// recorded ones.
func currentPaths(rec Record, mdstat map[string][]string) []string {
	var out []string
	for _, a := range rec.Arrays {
		want := make([]string, len(a.Members))
		for i, m := range a.Members {
			want[i] = strings.TrimPrefix(m, "/dev/")
		}
		sort.Strings(want)
		for md, members := range mdstat {
			if strings.Join(members, " ") == strings.Join(want, " ") {
				out = append(out, md)
			}
		}
	}
	sort.Strings(out)
	return out
}

// dmRemove removes a device-mapper device. Right after an unmount, udev and
// DSM's services still probe the devices for a moment, so busy is retried.
func dmRemove(name string) error {
	var out string
	var err error
	for try := 0; try < dmRemoveTries; try++ {
		if try > 0 {
			time.Sleep(dmRemoveWait)
		}
		if out, err = run("dmsetup", "remove", name); err == nil {
			return nil
		}
	}
	info, _ := run("dmsetup", "info", name)
	return fmt.Errorf("dmsetup remove %s: %v %s\n%s", name, err, out, info)
}

var (
	dmRemoveTries = 15
	dmRemoveWait  = 2 * time.Second
)

// removeHolders removes the device-mapper devices stacked on a block device,
// the topmost first (DSM's cachedev, then the LV).
func removeHolders(dev string, removed map[string]bool) error {
	holders, _ := os.ReadDir(filepath.Join(sysBlock, dev, "holders"))
	for _, h := range holders {
		name := h.Name()
		if removed[name] {
			continue
		}
		if err := removeHolders(name, removed); err != nil {
			return err
		}
		dmName, err := os.ReadFile(filepath.Join(sysBlock, name, "dm", "name"))
		if err != nil {
			return fmt.Errorf("%s holds %s but is not a device-mapper device", name, dev)
		}
		n := strings.TrimSpace(string(dmName))
		fmt.Printf("==> Removing %s\n", n)
		if err := dmRemove(n); err != nil {
			return err
		}
		removed[name] = true
	}
	return nil
}
