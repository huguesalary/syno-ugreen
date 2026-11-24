package main

// The test disks: the only disks the suite ever erases. Nothing else on the
// NAS is touched, so it can run on a NAS that also holds real data.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// testDisks returns the serials of the disks named with `disks`.
func (s *Suite) testDisks() (map[string]bool, error) {
	var serials []string
	if err := s.readJSON("test-disks.json", &serials); err != nil {
		return nil, err
	}
	m := map[string]bool{}
	for _, sn := range serials {
		m[sn] = true
	}
	return m, nil
}

// loadInfo is load_info with the test disks marked.
func (s *Suite) loadInfo() (*Storage, error) {
	st, err := loadInfo(s.api)
	if err != nil {
		return nil, err
	}
	test, err := s.testDisks()
	if err != nil {
		return nil, err
	}
	system := systemDisks()
	for i := range st.Disks {
		d := &st.Disks[i]
		d.Test = test[d.Serial]
		d.System = system[d.ID]
		if d.Test {
			if cur, native, err := maxSectors(d.ID); err == nil && cur != native {
				d.Native = native * 512
			}
		}
	}
	return st, nil
}

// systemDisks returns the disks with an in-sync member of md0, DSM's own
// system. A member still being rebuilt doesn't count: md won't let the last
// in-sync one go. DSM stays up without one, but can't do any storage work,
// and only a reboot gets md0 back.
func systemDisks() map[string]bool {
	out := map[string]bool{}
	for _, part := range inSyncMembers("md0") {
		out[diskOf(part)] = true
	}
	return out
}

// inSyncMembers returns an md array's members that are in sync (sda1...),
// from /sys/class/block/mdN/md/dev-*/state.
func inSyncMembers(md string) []string {
	dir := filepath.Join(sysBlock, md, "md")
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		part, ok := strings.CutPrefix(e.Name(), "dev-")
		if !ok {
			continue
		}
		state, err := os.ReadFile(filepath.Join(dir, e.Name(), "state"))
		if err == nil && strings.Contains(string(state), "in_sync") {
			out = append(out, part)
		}
	}
	return out
}

// Disks lists the NAS's disks. With bay numbers, it makes those disks the
// test disks instead of the previous ones.
func (s *Suite) Disks(bays []string) error {
	st, err := s.loadInfo()
	if err != nil {
		return err
	}
	if len(bays) == 0 {
		fmt.Printf("%-5s %-6s %-22s %-20s %8s  %s\n", "BAY", "DEVICE", "MODEL", "SERIAL", "SIZE", "USE")
		for _, d := range st.internalDisks() {
			fmt.Printf("%-5d %-6s %-22s %-20s %5d GB  %s\n", d.SlotID, d.ID, d.Model, d.Serial, d.Size()/1e9, diskUse(st, d))
		}
		if !anyTest(st) {
			fmt.Printf("\nNo test disks yet. Name the bays of disks the suite may erase: build-dsm-array disks <bay>...\n")
		}
		return nil
	}
	var chosen []Disk
	for _, b := range bays {
		n, err := strconv.Atoi(b)
		if err != nil {
			return fmt.Errorf("%q is not a bay number", b)
		}
		var found *Disk
		for _, d := range st.internalDisks() {
			if d.SlotID == n {
				found = &d
			}
		}
		if found == nil {
			return fmt.Errorf("no disk in bay %d", n)
		}
		if p := st.pool(found.UsedBy); p != nil && !p.ours() {
			return fmt.Errorf("bay %d is in %s (%q), which build-dsm-array didn't make: delete that pool first if the disk really is a test disk", n, p.ID, p.Desc)
		}
		chosen = append(chosen, *found)
	}
	fmt.Printf("==> Test disks: everything on them will be erased, again and again\n")
	for _, d := range chosen {
		fmt.Printf("      %s\n", d)
	}
	if err := s.confirm("Make these the test disks?"); err != nil {
		return err
	}
	var serials []string
	for _, d := range chosen {
		serials = append(serials, d.Serial)
	}
	return s.writeJSON("test-disks.json", serials)
}

func diskUse(st *Storage, d Disk) string {
	use := "free"
	if p := st.pool(d.UsedBy); p != nil {
		use = p.ID
		if p.Desc != "" {
			use += fmt.Sprintf(" (%s)", p.Desc)
		}
	} else if d.UsedBy != "" {
		use = d.UsedBy
	}
	if d.Native > 0 {
		use = fmt.Sprintf("made smaller (%d GB real), ", d.Native/1e9) + use
	}
	if d.System {
		use = "DSM system, " + use
	}
	if d.Test {
		use = "TEST DISK, " + use
	}
	return use
}

func anyTest(st *Storage) bool {
	for _, d := range st.internalDisks() {
		if d.Test {
			return true
		}
	}
	return false
}

// dsmRelease says which DSM and NAS model this is, for the results.
func dsmRelease() string {
	v := keyValues("/etc.defaults/VERSION")
	info := keyValues("/etc.defaults/synoinfo.conf")
	rel := "DSM " + v["productversion"] + "-" + v["buildnumber"]
	if fix := v["smallfixnumber"]; fix != "" && fix != "0" {
		rel += " Update " + fix
	}
	if m := info["upnpmodelname"]; m != "" {
		rel = m + ", " + rel
	}
	return rel
}

// keyValues reads a DSM key="value" file.
func keyValues(path string) map[string]string {
	m := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if ok {
			m[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return m
}
