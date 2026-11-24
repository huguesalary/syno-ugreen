package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// disk returns a load_info disk in a bay.
func disk(slot int, size uint64, usedBy string) Disk {
	d := Disk{ID: fmt.Sprintf("sd%c", 'a'+slot-1), Name: fmt.Sprintf("Drive %d", slot),
		Model: "SSD 128GB", Serial: fmt.Sprintf("S%d", slot), SizeTotal: fmt.Sprint(size), UsedBy: usedBy, SlotID: slot, Test: true}
	d.Container.Type = "internal"
	return d
}

const ssd = 128035676160

func fourSSDs() *Storage {
	return &Storage{Disks: []Disk{disk(1, ssd, ""), disk(2, ssd, ""), disk(3, ssd, ""), disk(4, ssd, "")}}
}

func TestTierSizes(t *testing.T) {
	quick, err := allCases("quick")
	if err != nil {
		t.Fatal(err)
	}
	full, _ := allCases("full")
	if len(quick) != len(quickCases) || len(full) != 20+len(twoSizeCases())+30 {
		t.Fatalf("quick %d, full %d", len(quick), len(full))
	}
	if _, err := allCases("huge"); err == nil {
		t.Fatal("unknown tier accepted")
	}
	names := map[string]bool{}
	for _, c := range full {
		if names[c.Name] {
			t.Fatalf("duplicate case %s", c.Name)
		}
		names[c.Name] = true
	}
	for _, c := range quick {
		if c.Why == "" {
			t.Errorf("quick case %s says nothing about why", c.Name)
		}
	}
	if c, _ := findCase("raid5-3"); c.Name == "" || c.Disks != 3 {
		t.Errorf("findCase raid5-3 = %+v", c)
	}
}

func TestChooseDisksEqualSizes(t *testing.T) {
	st := fourSSDs()
	c, _ := findCase("raid5-3")
	got, why := chooseDisks(c, st)
	if why != "" || !reflect.DeepEqual(diskIDs(got), []string{"sda", "sdb", "sdc"}) {
		t.Fatalf("got %v %q", diskIDs(got), why)
	}
	// Two sizes on equal disks: the last one is made smaller.
	c, _ = findCase("shr-sizes-4")
	got, why = chooseDisks(c, st)
	if why != "" || len(got) != 4 || got[3].ShrinkTo != ssd/100*shrinkPercent || got[0].ShrinkTo != 0 {
		t.Fatalf("got %+v %q", got, why)
	}
	// A disk made smaller earlier counts at its real size.
	st.Disks[3].Native, st.Disks[3].SizeTotal = ssd, "100000000000"
	c, _ = findCase("raid5-4")
	if _, why := chooseDisks(c, st); why != "" {
		t.Fatal(why)
	}
}

// 3 SSDs and a bigger HDD: the HDD is made to look smaller than the SSDs.
func TestChooseDisksShrinkBigger(t *testing.T) {
	st := &Storage{Disks: []Disk{disk(1, ssd, ""), disk(2, ssd, ""), disk(3, ssd, ""), disk(4, 2000398934016, "")}}
	c, _ := findCase("shr-sizes-3")
	got, why := chooseDisks(c, st)
	if why != "" || len(got) != 3 || got[2].ID != "sdd" || got[2].ShrinkTo != ssd/100*shrinkPercent {
		t.Fatalf("got %+v %q", got, why)
	}
}

func TestParseMaxSectors(t *testing.T) {
	cur, native, err := parseMaxSectors("\n/dev/sdd:\n max sectors   = 200000000/250069680, HPA is enabled\n")
	if err != nil || cur != 200000000 || native != 250069680 {
		t.Fatalf("%d %d %v", cur, native, err)
	}
}

func TestChooseDisksSkipsOtherPools(t *testing.T) {
	st := fourSSDs()
	st.Disks[0].UsedBy, st.Disks[1].UsedBy = "reuse_1", "reuse_2"
	st.Pools = []Pool{{ID: "reuse_1", Desc: "user pool"}, {ID: "reuse_2", Desc: suitePrefix + "raid1-2"}}
	c, _ := findCase("raid5-3")
	got, why := chooseDisks(c, st)
	if why != "" || !reflect.DeepEqual(diskIDs(got), []string{"sdb", "sdc", "sdd"}) {
		t.Fatalf("got %v %q", diskIDs(got), why)
	}
	c, _ = findCase("raid6-4")
	if _, why := chooseDisks(c, st); why == "" {
		t.Fatal("used a disk of a pool the suite didn't make")
	}
}

func TestChooseDisksTwoSizes(t *testing.T) {
	// 3 SSDs and an HDD limited with HPA to ~102 GB in bay 4.
	st := &Storage{Disks: []Disk{disk(1, ssd, ""), disk(2, ssd, ""), disk(3, ssd, ""), disk(4, 102400000000, "")}}
	c, _ := findCase("shr-sizes-3")
	got, why := chooseDisks(c, st)
	if why != "" || len(got) != 3 || got[len(got)-1].ID != "sdd" {
		t.Fatalf("got %v %q", diskIDs(got), why)
	}
	c, _ = findCase("shr-4")
	if _, why := chooseDisks(c, st); why == "" {
		t.Fatal("single-array SHR on 4 disks of two sizes allowed")
	}
	c, _ = findCase("raid5-4") // not SHR: sizes don't matter
	if _, why := chooseDisks(c, st); why != "" {
		t.Fatal(why)
	}
}

func TestVolumePlan(t *testing.T) {
	pool := uint64(234095312896)
	c, _ := findCase("raid5-3")
	p := volumePlan(c, pool)
	if len(p) != 2 || p[0].FS != "btrfs" || p[1].FS != "ext4" {
		t.Fatalf("%+v", p)
	}
	if total := (p[0].SizeMiB + p[1].SizeMiB) * mib; total > pool {
		t.Fatalf("volumes %d > pool %d", total, pool)
	}
	c, _ = findCase("shr-sizes-3")
	p = volumePlan(c, pool)
	if p[0].SizeMiB*mib+10*gib > pool || p[1].SizeMiB != 8192 {
		t.Fatalf("%+v", p)
	}
	c, _ = findCase("basic-1")
	if p = volumePlan(c, pool); len(p) != 2 || p[0].FS != "btrfs" {
		t.Fatalf("%+v", p)
	}
	c, _ = findCase("raid5-3-nolvm-ext4")
	if p = volumePlan(c, pool); len(p) != 1 || p[0].FS != "ext4" || p[0].SizeMiB != pool/mib {
		t.Fatalf("%+v", p)
	}
	if _, err := findCase("shr-1-nolvm-btrfs"); err == nil {
		t.Fatal("SHR without LVM")
	}
}

func TestParseWebAPI(t *testing.T) {
	out := "[Line 295] Exec WebAPI:  api=SYNO.Storage.CGI.Storage, version=1, method=load_info, param={}, runner=SYSTEM_ADMIN\n" +
		"{\n   \"data\" : {\n      \"size\" : \"42\"\n   },\n   \"success\" : true\n}\n"
	data, err := parseWebAPI([]byte(out))
	if err != nil || !strings.Contains(string(data), `"42"`) {
		t.Fatalf("%s %v", data, err)
	}
	_, err = parseWebAPI([]byte("[Line 1] x param={}\n{\"error\":{\"code\":2101},\"success\":false}\n"))
	if err == nil || !strings.Contains(err.Error(), "2101") {
		t.Fatalf("error = %v", err)
	}
	if _, err := parseWebAPI([]byte("[Line 1] param={}\n")); err == nil {
		t.Fatal("no JSON accepted")
	}
}

func TestParseMdDetail(t *testing.T) {
	out := `/dev/md3:
        Version : 1.2
     Raid Level : raid5
   Raid Devices : 3
           Name : squiddy:3  (local to host squiddy)
           UUID : 6636f82d:770b89ee:4ac18204:5eef4707
         Events : 12

    Number   Major   Minor   RaidDevice State
       0       8        5        0      active sync   /dev/sda5
       1       8       21        1      active sync   /dev/sdb5
       3       8       53        2      active sync   /dev/sdd5
`
	a := parseMdDetail(out)
	want := Array{UUID: "6636f82d:770b89ee:4ac18204:5eef4707", Level: "raid5", Members: []string{"/dev/sda5", "/dev/sdb5", "/dev/sdd5"}}
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("%+v", a)
	}
}

func TestParseLVDevices(t *testing.T) {
	out := "  syno_vg_reserved_area|/dev/md3(0)\n  volume_1|/dev/md3(3),/dev/md4(0)\n  volume_1|/dev/md3(900)\n  volume_2|/dev/md4(40)\n"
	got := parseLVDevices(out)
	want := map[string][]string{"syno_vg_reserved_area": {"/dev/md3"}, "volume_1": {"/dev/md3", "/dev/md4"}, "volume_2": {"/dev/md4"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
}

func TestCompareStorage(t *testing.T) {
	rec := &Record{PoolDesc: suitePrefix + "raid5-3",
		Arrays:  []Array{{Path: "/dev/md2", UUID: "u1", Level: "raid5", Members: []string{"a", "b", "c"}}},
		Volumes: []RecordVolume{{ID: "volume_1", Path: "/volume1", FS: "btrfs"}, {ID: "volume_2", Path: "/volume2", FS: "ext4"}}}
	st := &Storage{
		Pools:   []Pool{{ID: "reuse_1", Desc: rec.PoolDesc, Status: "normal"}},
		Volumes: []Volume{{ID: "volume_1", VolPath: "/volume1", Status: "normal"}, {ID: "volume_2", VolPath: "/volume2", Status: "normal"}},
	}
	arrays := map[string]Array{"u1": {Path: "/dev/md3", UUID: "u1", Level: "raid5", Members: []string{"a", "b", "c"}}}
	mounts := map[string]string{"/volume1": "btrfs", "/volume2": "ext4"}
	if p := compareStorage(rec, st, arrays, mounts); len(p) != 0 {
		t.Fatalf("unexpected problems: %v", p)
	}
	st.Pools[0].Status = "degraded"
	delete(mounts, "/volume2")
	arrays["u1"] = Array{UUID: "u1", Level: "raid5", Members: []string{"a", "b"}}
	if p := compareStorage(rec, st, arrays, mounts); len(p) != 3 {
		t.Fatalf("want 3 problems, got %v", p)
	}
}

// fakeAPI answers estimate_size for some device types and load_info from a
// Storage.
type fakeAPI struct {
	st       *Storage
	accepted map[string]bool
}

func (f fakeAPI) call(api, method string, params map[string]any) (json.RawMessage, error) {
	switch method {
	case "load_info":
		return json.Marshal(f.st)
	case "estimate_size":
		if dt := params["device_type"].(string); f.accepted[dt] {
			return json.RawMessage(`{"size":"100000000000"}`), nil
		}
		return nil, fmt.Errorf("DSM error code 2101")
	}
	return nil, fmt.Errorf("unexpected %s %s", api, method)
}

func TestProbe(t *testing.T) {
	api := fakeAPI{st: fourSSDs(), accepted: map[string]bool{
		"basic": true, "raid_linear": true, "raid_0": true, "raid_1": true, "raid_5": true, "raid_6": true,
		"raid_10": true, "shr_without_disk_protect": true, "shr_with_1_disk_protect": true, "shr_with_2_disk_protect": true,
	}}
	s := &Suite{api: api, stateDir: t.TempDir(), in: bufio.NewReader(strings.NewReader(""))}
	stdout := os.Stdout
	os.Stdout, _ = os.Open(os.DevNull)
	err := s.Probe()
	os.Stdout = stdout
	if err != nil {
		t.Fatal(err)
	}
	types, _ := s.deviceTypes()
	if types["jbod"] != "raid_linear" || types["shr@1"] != "shr_without_disk_protect" || len(types) != len(probeKeys) {
		t.Fatalf("%v", types)
	}
	// With the types known, every quick case is possible on 4 equal disks.
	quick, _ := allCases("quick")
	for _, c := range quick {
		if why := feasibility(c, api.st, types); why != "" {
			t.Errorf("%s: %q", c.Name, why)
		}
	}
}

func TestParseMdstat(t *testing.T) {
	text := `Personalities : [raid1] [raid5]
md3 : active raid5 sdc5[2] sdb5[1] sda5[0]
      234095312896 blocks super 1.2 level 5, 64k chunk, algorithm 2 [3/3] [UUU]

md1 : active raid1 sda2[0] sdd2[3] sdc2[2] sdb2[1](F)
      2097088 blocks [4/4] [UUUU]

md0 : active raid1 sda1[0] sdd1[3] sdc1[2] sdb1[1]
unused devices: <none>
`
	m := parseMdstat(text)
	if !reflect.DeepEqual(m["/dev/md3"], []string{"sda5", "sdb5", "sdc5"}) || !reflect.DeepEqual(m["/dev/md1"], []string{"sda2", "sdc2", "sdd2"}) || len(m) != 3 {
		t.Fatalf("%v", m)
	}
	rec := Record{Disks: []RecordDisk{{ID: "sda"}, {ID: "sdb"}, {ID: "sdc"}},
		Arrays: []Array{{Path: "/dev/md2", Members: []string{"/dev/sda5", "/dev/sdb5", "/dev/sdc5"}}}}
	if got := currentPaths(rec, m); !reflect.DeepEqual(got, []string{"/dev/md3"}) {
		t.Fatalf("currentPaths = %v", got)
	}
	sys := systemArraysOn(m, rec)
	want := map[string][]string{
		"/dev/md0": {"/dev/sda1", "/dev/sdb1", "/dev/sdc1"},
		"/dev/md1": {"/dev/sda2", "/dev/sdc2"}, // sdb2 has failed
	}
	if !reflect.DeepEqual(sys, want) {
		t.Fatalf("systemArraysOn = %v", sys)
	}
}

func TestRemoveHoldersOrder(t *testing.T) {
	// md3 <- dm-0 (vg1-volume_1) <- dm-1 (cachedev_0)
	root := t.TempDir()
	sysBlock = root
	t.Cleanup(func() { sysBlock = "/sys/class/block" })
	mk := func(dev, dmName string, holders ...string) {
		os.MkdirAll(root+"/"+dev+"/holders", 0o755)
		for _, h := range holders {
			os.MkdirAll(root+"/"+dev+"/holders/"+h, 0o755)
		}
		if dmName != "" {
			os.MkdirAll(root+"/"+dev+"/dm", 0o755)
			os.WriteFile(root+"/"+dev+"/dm/name", []byte(dmName+"\n"), 0o644)
		}
	}
	mk("md3", "", "dm-0")
	mk("dm-0", "vg1-volume_1", "dm-1")
	mk("dm-1", "cachedev_0")
	var calls []string
	saved := run
	run = func(name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return "", nil
	}
	t.Cleanup(func() { run = saved })
	stdout := os.Stdout
	os.Stdout, _ = os.Open(os.DevNull)
	err := removeHolders("md3", map[string]bool{})
	os.Stdout = stdout
	want := []string{"dmsetup remove cachedev_0", "dmsetup remove vg1-volume_1"}
	if err != nil || !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %v, err %v", calls, err)
	}
}

func TestMissingPoolFor(t *testing.T) {
	st := &Storage{MissingPools: []MissingPool{{ID: "reuse_2", UUID: "other"}, {ID: "reuse_1", UUID: "ZFO5Eh", CanAssemble: true}}}
	if mp := missingPoolFor(&Record{PoolUUID: "ZFO5Eh"}, st); mp == nil || mp.ID != "reuse_1" {
		t.Fatalf("by uuid: %+v", mp)
	}
	if mp := missingPoolFor(&Record{Pool: "reuse_1"}, st); mp == nil || mp.UUID != "ZFO5Eh" {
		t.Fatalf("by id: %+v", mp)
	}
	if mp := missingPoolFor(&Record{PoolUUID: "nope", Pool: "reuse_1"}, st); mp != nil {
		t.Fatalf("matched by id although the record has a UUID: %+v", mp)
	}
}

func TestCleanAnswer(t *testing.T) {
	for in, want := range map[string]string{
		"yes\n": "yes", "yes\r\n": "yes", " Yes \n": "yes", "\x1b[200~yes\x1b[201~\n": "yes", "no\n": "no", "": "",
	} {
		if got := cleanAnswer(in); got != want {
			t.Errorf("cleanAnswer(%q) = %q, want %q", in, got, want)
		}
	}
}

// Only test disks are ever used, even when other disks are free.
func TestOnlyTestDisks(t *testing.T) {
	st := fourSSDs()
	st.Disks[0].Test, st.Disks[2].Test = false, false
	got := usableDisks(st)
	if len(got) != 2 || got[0].SlotID != 2 || got[1].SlotID != 4 {
		t.Fatalf("usable %v", got)
	}
	c, _ := findCase("raid6-4")
	if _, why := chooseDisks(c, st); why == "" {
		t.Fatal("raid6 on 4 disks chosen with 2 test disks")
	}
}

func TestKeyValues(t *testing.T) {
	path := t.TempDir() + "/VERSION"
	os.WriteFile(path, []byte("productversion=\"7.2.2\"\nbuildnumber=\"72806\"\n"), 0o644)
	if m := keyValues(path); m["productversion"] != "7.2.2" || m["buildnumber"] != "72806" {
		t.Fatalf("%v", m)
	}
}

func TestSkip(t *testing.T) {
	s := &Suite{stateDir: t.TempDir()}
	if err := s.Skip("raid0-2", true); err != nil {
		t.Fatal(err)
	}
	r, _ := s.results()
	if r["raid0-2"].Result != "SKIP" {
		t.Fatalf("%v", r)
	}
	if err := s.Skip("raid0-2", false); err != nil {
		t.Fatal(err)
	}
	if r, _ = s.results(); len(r) != 0 {
		t.Fatalf("%v", r)
	}
	if err := s.Skip("nope-9", true); err == nil {
		t.Fatal("unknown case skipped")
	}
}

// A disk with DSM's system stays out of the case when it can; when every
// disk is in the case, one with the system is kept from the erase.
func TestSystemKeeper(t *testing.T) {
	st := fourSSDs()
	st.Disks[0].System = true
	c, _ := findCase("raid5-3")
	disks, _ := chooseDisks(c, st)
	if !reflect.DeepEqual(diskIDs(disks), []string{"sdb", "sdc", "sdd"}) {
		t.Fatalf("chose %v", diskIDs(disks))
	}
	if k, err := systemKeeper(st, disks); k != -1 || err != nil {
		t.Fatalf("keeper %d %v", k, err)
	}
	c, _ = findCase("raid6-4")
	disks, _ = chooseDisks(c, st)
	if k, err := systemKeeper(st, disks); k != 0 || err != nil {
		t.Fatalf("keeper %d %v", k, err)
	}
	st.Disks[0].System, disks[0].System = false, false
	if _, err := systemKeeper(st, disks); err == nil {
		t.Fatal("built with no system disk at all")
	}
}

// A device busy for a moment is removed on a later try.
func TestDMRemoveRetries(t *testing.T) {
	saved, savedWait := run, dmRemoveWait
	defer func() { run, dmRemoveWait = saved, savedWait }()
	dmRemoveWait = 0
	tries := 0
	run = func(name string, args ...string) (string, error) {
		if args[0] == "remove" {
			tries++
			if tries < 3 {
				return "Device or resource busy", fmt.Errorf("exit status 1")
			}
		}
		return "", nil
	}
	if err := dmRemove("vg1-syno_vg_reserved_area"); err != nil || tries != 3 {
		t.Fatalf("%v after %d tries", err, tries)
	}
}

// Only in-sync members count as holding DSM's system; one being rebuilt
// doesn't.
func TestSystemDisksInSync(t *testing.T) {
	saved := sysBlock
	defer func() { sysBlock = saved }()
	sysBlock = t.TempDir()
	for part, state := range map[string]string{"sda1": "spare", "sdd1": "in_sync", "sdb1": "faulty"} {
		dir := sysBlock + "/md0/md/dev-" + part
		os.MkdirAll(dir, 0o755)
		os.WriteFile(dir+"/state", []byte(state+"\n"), 0o644)
	}
	if got := systemDisks(); !reflect.DeepEqual(got, map[string]bool{"sdd": true}) {
		t.Fatalf("%v", got)
	}
}

func TestWaitSystemInSync(t *testing.T) {
	saved := sysBlock
	defer func() { sysBlock = saved }()
	sysBlock = t.TempDir()
	for _, md := range []string{"md0", "md1"} {
		os.MkdirAll(sysBlock+"/"+md+"/md/dev-sda1", 0o755)
		os.WriteFile(sysBlock+"/"+md+"/md/sync_action", []byte("idle\n"), 0o644)
		os.WriteFile(sysBlock+"/"+md+"/md/dev-sda1/state", []byte("in_sync\n"), 0o644)
	}
	if err := waitSystemInSync(); err != nil {
		t.Fatal(err)
	}
}

func TestSyncProgress(t *testing.T) {
	if got := syncProgress("recover", "2097152 / 16777088\n"); got != "copying 12% of 8 GiB" {
		t.Fatal(got)
	}
	if got := syncProgress("idle", "none\n"); got != "waiting to copy" {
		t.Fatal(got)
	}
}

// A second build-dsm-array can't take the lock while the first holds it.
func TestLockState(t *testing.T) {
	dir := t.TempDir()
	if err := lockState(dir); err != nil {
		t.Fatal(err)
	}
	first := lockFile
	defer first.Close()
	if err := lockState(dir); err == nil {
		t.Fatal("second lock taken")
	}
}
