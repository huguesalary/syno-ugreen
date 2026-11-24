package main

import (
	"bytes"
	"database/sql"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syno-ugreen/internal/mdadm"
	"syscall"
	"testing"
	"time"
)

// Real values from the DXP4800 Pro adoption (2026-11-23).
const (
	realUUID       = "0df8275f:c49a1255:c4cfb513:1378a77c"
	realMembers    = `[{"disk_id":5,"dev_ext":"3"},{"disk_id":4,"dev_ext":"3"},{"disk_id":6,"dev_ext":"3"},{"disk_id":3,"dev_ext":"3"}]`
	realExtra      = `{"filesystem":"btrfs","fsuuid":"c3d7896e-23d8-4b4a-b0df-2bf792a227bf","setting":{"capacity_notify":{"percent":10}}}`
	realPool1Extra = `{"filesystem":"ext4","fsuuid":"8677d272-c5d8-4095-bcf3-ceade9d39072","setting":{"capacity_notify":{"percent":10}},"is_home":true}`
)

// UGOS storage_db.db schema (pool, volume, disk), as dumped with sqlite3 .schema.
const realSchema = `
CREATE TABLE disk (id integer PRIMARY KEY AUTOINCREMENT,created_at datetime,updated_at datetime,model varchar(60) NOT NULL,serial varchar(60) NOT NULL,wwn_number varchar(60),type varchar(60) NOT NULL,size integer NOT NULL,last_register_at datetime,extra json);
CREATE TABLE pool (id integer PRIMARY KEY AUTOINCREMENT,created_at datetime,updated_at datetime,md_uuid varchar(60) NOT NULL,md_name text NOT NULL,level varchar(20) NOT NULL,array_size integer NOT NULL,raid_devices integer NOT NULL,array_version varchar(20) NOT NULL,members json,vg_name varchar(60) NOT NULL,vg_size integer,vg_tags varchar(100),vg_uuid varchar(40),name varchar(60) NOT NULL,extra json,CONSTRAINT uni_pool_vg_name UNIQUE (vg_name),CONSTRAINT uni_pool_name UNIQUE (name),CONSTRAINT uni_pool_md_uuid UNIQUE (md_uuid));
CREATE TABLE volume (id integer PRIMARY KEY AUTOINCREMENT,created_at datetime,updated_at datetime,vg_name varchar(60) NOT NULL,lv_name varchar(60) NOT NULL,lv_uuid text,lv_host text,lv_tags text,lv_size integer,name varchar(60) NOT NULL,pool_id integer NOT NULL,mnt_point varchar(200) NOT NULL,extra json,CONSTRAINT uni_volume_name UNIQUE (name));
`

func TestDashedUUID(t *testing.T) {
	got, err := dashedUUID(realUUID)
	if err != nil || got != "0df8275f-c49a-1255-c4cf-b5131378a77c" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := dashedUUID("nope"); err == nil {
		t.Fatal("expected error")
	}
}

func TestDevExt(t *testing.T) {
	for _, c := range []struct {
		part, disk, ext string
		n               int
	}{
		{"sda3", "sda", "3", 3}, {"nvme1n1p2", "nvme1n1", "p2", 2}, {"sdab12", "sdab", "12", 12},
	} {
		ext, err := devExt(c.part, c.disk)
		if err != nil || ext != c.ext {
			t.Fatalf("%v: got %q %v", c, ext, err)
		}
		if n, _ := partNumber(ext); n != c.n {
			t.Fatalf("%v: partNumber %d", c, n)
		}
	}
	if _, err := devExt("sdb3", "sda"); err == nil {
		t.Fatal("expected error for wrong disk")
	}
}

func TestRolesFromDetail(t *testing.T) {
	kv := mdadm.ParseExport(`MD_LEVEL=raid10
MD_DEVICES=4
MD_METADATA=1.2
MD_UUID=0df8275f:c49a1255:c4cfb513:1378a77c
MD_NAME=UGREEN-DATA-x86_64-106361
MD_DEVICE_dev_sdb3_ROLE=2
MD_DEVICE_dev_sdb3_DEV=/dev/sdb3
MD_DEVICE_dev_sda3_ROLE=0
MD_DEVICE_dev_sda3_DEV=/dev/sda3
MD_DEVICE_dev_sdc3_ROLE=3
MD_DEVICE_dev_sdc3_DEV=/dev/sdc3
MD_DEVICE_dev_sdd3_ROLE=1
MD_DEVICE_dev_sdd3_DEV=/dev/sdd3
`)
	roles, err := rolesFromDetail(kv)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/dev/sda3", "/dev/sdd3", "/dev/sdb3", "/dev/sdc3"}
	for i, r := range roles {
		if r.Role != i || r.Dev != want[i] {
			t.Fatalf("role %d: %+v", i, r)
		}
	}
	kv["MD_DEVICE_dev_sde3_ROLE"] = "spare"
	if _, err := rolesFromDetail(kv); err == nil {
		t.Fatal("expected error for spare member")
	}
}

func TestParseLsblk(t *testing.T) {
	data := []byte(`{"blockdevices":[
 {"name":"sda","path":"/dev/sda","pkname":null,"serial":"K7J40K4L","type":"disk","fstype":null,"partlabel":null,"size":4000787030016,"mountpoints":[null],
  "children":[
   {"name":"sda3","path":"/dev/sda3","pkname":"sda","serial":null,"type":"part","fstype":"linux_raid_member","partlabel":"primary","size":"3995850326016","mountpoints":[null],
    "children":[{"name":"md2","path":"/dev/md2","pkname":"sda3","serial":null,"type":"raid10","fstype":"LVM2_member","partlabel":null,"size":7991698522112,"mountpoints":[null],
      "children":[{"name":"ug_AD83ED_1795489559_pool2-volume2","path":"/dev/mapper/ug_AD83ED_1795489559_pool2-volume2","pkname":"md2","type":"lvm","fstype":"btrfs","size":7991692623872,"mountpoints":["/volume2"]}]}]}]},
 {"name":"sdb","path":"/dev/sdb","serial":"K7J8A1UL","type":"disk","size":4000787030016,"mountpoints":[null],
  "children":[{"name":"sdb3","path":"/dev/sdb3","pkname":"sdb","type":"part","size":3995850326016,"mountpoints":[null],
    "children":[{"name":"md2","path":"/dev/md2","pkname":"sdb3","type":"raid10","size":7991698522112,"mountpoints":[null]}]}]}
]}`)
	devs, err := parseLsblk(data)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range devs {
		if d.Path == "/dev/md2" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("md2 listed %d times, want 1 (dedupe)", n)
	}
	p := findDev(devs, "/dev/sda3")
	if p == nil || p.PKName != "sda" || p.Size != 3995850326016 || p.PartLabel != "primary" {
		t.Fatalf("sda3: %+v", p)
	}
	if d := findDev(devs, "/dev/sda"); d.Serial != "K7J40K4L" {
		t.Fatalf("serial %q", d.Serial)
	}
	if m := mountsUnder(devs, "/dev/md2"); len(m) != 1 || m[0] != "/volume2" {
		t.Fatalf("mountsUnder md2 = %v", m)
	}
}

func TestParseLVMJSON(t *testing.T) {
	rows, err := parseLVMJSON([]byte(`{"report":[{"pv":[{"pv_name":"/dev/md2","pe_start":"4194304","pv_pe_count":"1905368"}]}],"log":[]}`))
	if err != nil || len(rows) != 1 || atou(rows[0]["pv_pe_count"]) != 1905368 || atou(rows[0]["pe_start"]) != peBytes {
		t.Fatalf("%v %v", rows, err)
	}
}

func TestParseDumpSuper(t *testing.T) {
	kv := parseDumpSuper("superblock: bytenr=65536, device=/root/x\n---\nmagic\t\t\t_BHRfS_M [match]\nlabel\t\t\tpool2\nnum_devices\t\t1\ndev_item.total_bytes\t7990624780288\ndev_item.devid\t\t1\n")
	if kv["dev_item.total_bytes"] != "7990624780288" || kv["dev_item.devid"] != "1" || kv["label"] != "pool2" || kv["num_devices"] != "1" {
		t.Fatalf("%v", kv)
	}
}

func TestNamingRules(t *testing.T) {
	for _, ok := range []string{"UGREEN-DATA-x86_64-106361", "UGREEN-DATA-aarch64-A1b2C3"} {
		if !localNameRe.MatchString(ok) {
			t.Errorf("%s should match", ok)
		}
	}
	for _, bad := range []string{"squiddy:2", "UGREEN-DATA-x86_64-10636", "UGREEN-PRO-x86_64-106361"} {
		if localNameRe.MatchString(bad) {
			t.Errorf("%s should not match", bad)
		}
	}
	u := &UGOS{
		Pools:   []PoolRow{{Name: "pool1", MDName: "UGREEN-DATA-x86_64-106361", VGName: "ug_AD83ED_1795412493_pool1"}},
		Volumes: []VolumeRow{{Name: "volume1", MntPoint: "/volume1"}},
	}
	if p, v, m := u.NextNames(); p != "pool2" || v != "volume2" || m != "/volume2" {
		t.Fatalf("NextNames %s %s %s", p, v, m)
	}
	if m := poolMismatches(u.Pools, "UGREEN-DATA-x86_64-106361", "AD83ED"); len(m) != 0 {
		t.Fatalf("matching pool reported: %v", m)
	}
	if m := poolMismatches(u.Pools, "UGREEN-DATA-x86_64-999999", "123456"); len(m) != 2 {
		t.Fatalf("expected md name and VG id mismatches, got %v", m)
	}
}

func testMembers() []Member {
	return []Member{{Role: 0, DevExt: "3", DiskID: 5}, {Role: 1, DevExt: "3", DiskID: 4}, {Role: 2, DevExt: "3", DiskID: 6}, {Role: 3, DevExt: "3", DiskID: 3}}
}

func TestJSONMatchesUGOS(t *testing.T) {
	if got, _ := membersJSON(testMembers()); got != realMembers {
		t.Fatalf("members\n got %s\nwant %s", got, realMembers)
	}
	if got, _ := volumeExtraJSON("btrfs", "c3d7896e-23d8-4b4a-b0df-2bf792a227bf"); got != realExtra {
		t.Fatalf("extra\n got %s\nwant %s", got, realExtra)
	}
	if !regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{9}[-+]\d\d:\d\d$`).MatchString(dbTime(time.Now())) {
		t.Fatalf("dbTime format %q", dbTime(time.Now()))
	}
}

func TestInsertPool(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "storage_db.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(realSchema); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO pool (md_uuid,md_name,level,array_size,raid_devices,array_version,members,vg_name,vg_size,vg_tags,vg_uuid,name,extra)
		VALUES ('a9d6b0a7:baacc1e8:702e6eb9:5d61152a','UGREEN-DATA-x86_64-106361','raid0',1967369748480,2,'1.2','[]','ug_AD83ED_1795412493_pool1',1967367651328,'ug_AD83ED_1795412493_pool1','x','pool1','{}');
		INSERT INTO volume (vg_name,lv_name,lv_size,name,pool_id,mnt_point,extra) VALUES ('ug_AD83ED_1795412493_pool1','volume1',1,'volume1',1,'/volume1','` + realPool1Extra + `');
		INSERT INTO disk (model,serial,type,size) VALUES ('m','S818NT0L821897L','nvme',1),('m','S818NT0L821900X','nvme',1),('m','K7J40K4L','hdd',1),('m','K7J8A1UL','hdd',1),('m','K3GNT27L','hdd',1),('m','K7J7ZHNL','hdd',1);`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	u, err := loadUGOS(dbPath, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if u.DiskIDs["K3GNT27L"] != 5 || len(u.Pools) != 1 || len(u.Volumes) != 1 {
		t.Fatalf("loadUGOS: %+v", u)
	}
	p := PoolInsert{
		MDUUID: realUUID, MDName: "UGREEN-DATA-x86_64-106361", Level: "raid10", ArrayVersion: "1.2",
		ArraySize: 7991698522112, RaidDevices: 4, Members: testMembers(),
		VG: "ug_AD83ED_1795489559_pool2", VGUUID: "0jxf0V", VGSize: 7991692623872, Pool: "pool2",
		Host: "DXP4800PRO-RING",
		Volumes: []VolumeInsert{{
			LV: "volume2", LVUUID: "uVYLw7", LVSize: 7991692623872, MntPoint: "/volume2",
			FSType: "btrfs", FSUUID: "c3d7896e-23d8-4b4a-b0df-2bf792a227bf",
		}},
	}
	if err := InsertPool(dbPath, p); err != nil {
		t.Fatal(err)
	}
	db, _ = sql.Open("sqlite", dbPath)
	defer db.Close()
	var members, vgTags, mnt, extra string
	var poolID int64
	if err := db.QueryRow(`SELECT p.members, p.vg_tags, v.mnt_point, v.extra, v.pool_id FROM pool p JOIN volume v ON v.pool_id=p.id WHERE p.name='pool2'`).Scan(&members, &vgTags, &mnt, &extra, &poolID); err != nil {
		t.Fatal(err)
	}
	if members != realMembers || vgTags != p.VG || mnt != "/volume2" || extra != realExtra || poolID != 2 {
		t.Fatalf("row mismatch: %s %s %s %s %d", members, vgTags, mnt, extra, poolID)
	}
	if err := InsertPool(dbPath, p); err == nil {
		t.Fatal("second insert should violate UNIQUE constraints")
	}
	var n int
	db.QueryRow(`SELECT count(*) FROM volume`).Scan(&n)
	if n != 2 {
		t.Fatalf("failed insert must roll back fully; volumes=%d", n)
	}
}

// TestRelocationMath simulates the LVM layout built in phase2 on a byte slice:
// PV data starts at pe_start=PE; extent k lives at physical PE+k*PE.
// LV = [extent N-1] + [extents 0..N-2]; the head is written at physical N*PE.
// The LV must read back exactly as the original filesystem.
func TestRelocationMath(t *testing.T) {
	const pe = 4096 // scaled-down extent; the math is identical for 4 MiB
	mdSize := pe*37 + 1234
	rng := rand.New(rand.NewPCG(1, 2))
	md := make([]byte, mdSize)
	for i := range md {
		md[i] = byte(rng.Uint32())
	}
	fsSize := mdSize - pe*3 // after shrink
	orig := bytes.Clone(md[:fsSize])

	// pvcreate overwrites the first pe bytes; N = floor((mdSize - pe_start)/pe)
	head := bytes.Clone(md[:pe])
	for i := 0; i < pe; i++ {
		md[i] = 0xAA
	}
	N := (mdSize - pe) / pe
	if fsSize > N*pe {
		t.Fatalf("fs %d > LV %d", fsSize, N*pe)
	}
	copy(md[N*pe:], head)
	phys := func(k int) []byte { return md[pe+k*pe : pe+(k+1)*pe] }
	lv := append([]byte{}, phys(N-1)...)
	for k := 0; k <= N-2; k++ {
		lv = append(lv, phys(k)...)
	}
	if !bytes.Equal(lv[:fsSize], orig) {
		t.Fatal("LV view does not equal the original filesystem")
	}
	// rollback: copy physical N*pe back to offset 0 -> raw md == original again
	copy(md[:pe], md[N*pe:N*pe+pe])
	if !bytes.Equal(md[:fsSize], orig) {
		t.Fatal("rollback did not restore the original layout")
	}
}

func TestRandomDescentAndSample(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 30; i++ {
		d := filepath.Join(root, "a", strings.Repeat("b", i%4), "c")
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "f"+string(rune('a'+i))), []byte(strings.Repeat("x", i+1)), 0o644)
	}
	os.WriteFile(filepath.Join(root, "empty"), nil, 0o644)
	os.MkdirAll(filepath.Join(root, "emptydir"), 0o755)
	paths := randomDescent(root, 10, rand.New(rand.NewPCG(3, 4)))
	if len(paths) == 0 {
		t.Fatal("no samples")
	}
	for _, p := range paths {
		if p == "empty" {
			t.Fatal("picked an empty file")
		}
		s, err := sampleOf(root, p)
		if err != nil || s.Size == 0 || len(s.SHA256) != 64 {
			t.Fatalf("%s: %+v %v", p, s, err)
		}
	}
	// a changed file must produce a different sample
	s1, _ := sampleOf(root, paths[0])
	os.WriteFile(filepath.Join(root, paths[0]), []byte("changed!"), 0o644)
	s2, _ := sampleOf(root, paths[0])
	if s1 == s2 {
		t.Fatal("change not detected")
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellJoin("sfdisk", []string{"--part-label", "/dev/sda", "1", ""}); got != "sfdisk --part-label /dev/sda 1 ''" {
		t.Fatal(got)
	}
	if got := shellQuote("it's"); got != `'it'\''s'` {
		t.Fatal(got)
	}
}

func TestPhaseOrder(t *testing.T) {
	s := &State{Phase: Phase1}
	if err := s.require(PhasePreflight); err == nil {
		t.Fatal("phase2 after phase1 only: require(preflight) must fail")
	}
	if err := s.require(Phase1); err != nil {
		t.Fatal(err)
	}
	if err := (*State)(nil).require(PhasePreflight); err == nil {
		t.Fatal("nil state must fail")
	}
	dir := t.TempDir()
	if err := saveState(dir, &State{ArrayUUID: realUUID, Phase: Phase2, N: 1905368}); err != nil {
		t.Fatal(err)
	}
	got, err := loadState(dir)
	if err != nil || got.N != 1905368 || got.Phase != Phase2 {
		t.Fatalf("%+v %v", got, err)
	}
}

// Plain `mdadm --detail` as printed on the NAS for the Synology array.
const plainDetail = `/dev/md100:
           Version : 1.2
     Creation Time : Thu Sep 20 16:09:54 2018
        Raid Level : raid10
        Array Size : 7804393088 (7.27 TiB 7.99 TB)
      Raid Devices : 4
     Total Devices : 4
             State : clean
              Name : squiddy:2
              UUID : 0df8275f:c49a1255:c4cfb513:1378a77c
            Events : 1779

    Number   Major   Minor   RaidDevice State
       0       8       51        0      active sync set-A   /dev/sdd3
       1       8       19        1      active sync set-B   /dev/sdb3
       2       8       67        2      active sync set-A   /dev/sde3
       3       8        3        3      active sync set-B   /dev/sda3
`

const plainExamine = `/dev/sda3:
          Magic : a92b4efc
        Version : 1.2
    Feature Map : 0x1
     Array UUID : 0df8275f:c49a1255:c4cfb513:1378a77c
           Name : UGREEN-DATA-x86_64-106361  (local to host DXP4800PRO-RING)
     Raid Level : raid10
   Raid Devices : 4
         Events : 1780
   Device Role : Active device 3
`

func TestPlainDetailFallback(t *testing.T) {
	kv := mdadm.ParsePlainDetail(plainDetail)
	if kv["MD_LEVEL"] != "raid10" || kv["MD_DEVICES"] != "4" || kv["MD_METADATA"] != "1.2" || kv["MD_UUID"] != realUUID || kv["MD_NAME"] != "squiddy:2" || kv["MD_EVENTS"] != "1779" {
		t.Fatalf("%v", kv)
	}
	roles, err := rolesFromDetail(kv)
	if err != nil || len(roles) != 4 {
		t.Fatalf("%v %v", roles, err)
	}
	want := []string{"/dev/sdd3", "/dev/sdb3", "/dev/sde3", "/dev/sda3"}
	for i, r := range roles {
		if r.Role != i || r.Dev != want[i] {
			t.Fatalf("role %d: %+v", i, r)
		}
	}
	ex := mdadm.ParsePlainDetail(plainExamine)
	if ex["MD_NAME"] != "UGREEN-DATA-x86_64-106361" || ex["MD_UUID"] != realUUID || ex["MD_DEVICES"] != "4" || ex["MD_EVENTS"] != "1780" {
		t.Fatalf("examine %v", ex)
	}
}

func TestHasUgacl(t *testing.T) {
	// dump-super of the adopted volume before and after btrfstune --ugacl 1
	for in, want := range map[string]bool{
		"incompat_flags\t\t0x16b\n":              false,
		"incompat_flags\t\t0x400000000000016b\n": true,
		"incompat_flags\t\t0x4000000000000341\n": true,
		"magic _BHRfS_M\n":                       false,
	} {
		if got := hasUgacl(parseDumpSuper(in)); got != want {
			t.Errorf("hasUgacl(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestSimulationDiskID(t *testing.T) {
	u := &UGOS{DiskIDs: map[string]int64{"WD-REAL": 3}}
	sim := &App{Opt: Options{Simulation: true}}
	if id, err := sim.diskID(u, &BlockDev{Name: "loop7"}, 2); err != nil || id != 9002 {
		t.Errorf("simulation loop7: id=%d err=%v", id, err)
	}
	if _, err := sim.diskID(u, &BlockDev{Name: "sdb", Serial: "WD-REAL"}, 0); err == nil {
		t.Error("simulation accepted a real disk")
	}
	real := &App{}
	if id, err := real.diskID(u, &BlockDev{Name: "sdb", Serial: "WD-REAL"}, 0); err != nil || id != 3 {
		t.Errorf("real sdb: id=%d err=%v", id, err)
	}
	if _, err := real.diskID(u, &BlockDev{Name: "loop7"}, 0); err == nil {
		t.Error("real run accepted a disk missing from the disk table")
	}
}

func TestOrigPartLabels(t *testing.T) {
	members := []Member{{OrigPartLabel: ""}, {OrigPartLabel: "x"}}
	if got := origPartLabels(members); !slices.Equal(got, []string{"", "x"}) {
		t.Fatalf("origPartLabels = %q", got)
	}
}

func TestInsertPoolTwoVolumes(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "storage_db.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(realSchema); err != nil {
		t.Fatal(err)
	}
	db.Close()

	p := PoolInsert{
		MDUUID: realUUID, MDName: "UGREEN-DATA-x86_64-ABCDEF", Level: "raid5", ArrayVersion: "1.2",
		ArraySize: 1000, RaidDevices: 3, Members: testMembers(),
		VG: "ug_AAAAAA_1_pool3", VGUUID: "vg", VGSize: 1000, Pool: "pool3", Host: "nas",
		Volumes: []VolumeInsert{
			{LV: "volume3", LVUUID: "a", LVSize: 600, MntPoint: "/volume3", FSType: "btrfs", FSUUID: "u3"},
			{LV: "volume4", LVUUID: "b", LVSize: 400, MntPoint: "/volume4", FSType: "btrfs", FSUUID: "u4"},
		},
	}
	if err := InsertPool(dbPath, p); err != nil {
		t.Fatal(err)
	}

	db, _ = sql.Open("sqlite", dbPath)
	defer db.Close()
	rows, err := db.Query(`SELECT v.name, v.lv_tags, v.mnt_point FROM volume v JOIN pool p ON p.id = v.pool_id
		WHERE p.name = 'pool3' ORDER BY v.name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name, tags, mountPoint string
		rows.Scan(&name, &tags, &mountPoint)
		got = append(got, name+" "+tags+" "+mountPoint)
	}
	want := []string{"volume3 /volume3 /volume3", "volume4 /volume4 /volume4"}
	if !slices.Equal(got, want) {
		t.Fatalf("volumes %v, want %v", got, want)
	}
}

func TestLVMHelpers(t *testing.T) {
	if got := splitTags(""); got != nil {
		t.Fatalf("splitTags(\"\") = %v", got)
	}
	if got := splitTags("a,b"); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("splitTags = %v", got)
	}
	if manifestFile("") != "manifest.json" || manifestFile("volume_1") != "manifest-volume_1.json" {
		t.Fatal("manifestFile")
	}

	direct := &App{St: &State{Volume: "volume3", MountPt: "/volume3"}}
	if v := direct.volumes(); len(v) != 1 || v[0].Name != "volume3" {
		t.Fatalf("direct volumes %+v", v)
	}
	lvm := &App{St: &State{Layout: layoutLVM, Volumes: []Volume{
		{OrigName: "volume_1", Name: "volume3", MountPt: "/volume3"},
		{OrigName: "volume_2", Name: "volume4", MountPt: "/volume4"},
	}}}
	if got := mountPoints(lvm.volumes()); !slices.Equal(got, []string{"/volume3", "/volume4"}) {
		t.Fatalf("lvm mount points %v", got)
	}

	ugos := &UGOS{Volumes: []VolumeRow{{Name: "volume2", MntPoint: "/volume2"}}}
	if !ugos.HasVolume("volume2", "/x") || !ugos.HasVolume("x", "/volume2") || ugos.HasVolume("volume3", "/volume3") {
		t.Fatal("HasVolume")
	}
}

func TestMountedVolume(t *testing.T) {
	line := "storage_serv_ugvolume[1]: INFO ... private.go:410 pool[pool3] volume[volume4] mntPath /volume4 has mounted at /volume4"
	if v, ok := mountedVolume(line, "pool3"); !ok || v != "volume4" {
		t.Fatalf("got %q %v", v, ok)
	}
	if _, ok := mountedVolume(line, "pool2"); ok {
		t.Fatal("matched another pool")
	}
	if _, ok := mountedVolume("pool[pool3] volume[volume4] assemble", "pool3"); ok {
		t.Fatal("matched a line without 'has mounted'")
	}
	if !allMounted([]string{"volume3", "volume4"}, map[string]bool{"volume3": true, "volume4": true}) ||
		allMounted([]string{"volume3", "volume4"}, map[string]bool{"volume3": true}) {
		t.Fatal("allMounted")
	}
}

func TestExt4Info(t *testing.T) {
	out := `dumpe2fs 1.47.0 (5-Feb-2023)
Filesystem volume name:   pool1
Filesystem state:         clean
Filesystem features:      has_journal ext_attr resize_inode dir_index filetype extent 64bit flex_bg ugacl sparse_super large_file huge_file dir_nlink extra_isize quota metadata_csum project
Block count:              480314368
Block size:               4096
Inode size:	          256
`
	info := parseDumpe2fs(out)
	if info["Filesystem volume name"] != "pool1" || ext4SizeBytes(info) != 480314368*4096 {
		t.Fatalf("parse: %v", info)
	}
	if !slices.Contains(ext4Features(info), "ugacl") || !slices.Contains(ext4Features(info), "project") {
		t.Fatal("features")
	}
	if err := checkExt4Info(info, "dev"); err != nil {
		t.Fatalf("clean fs refused: %v", err)
	}

	dirty := maps.Clone(info)
	dirty["Filesystem features"] += " needs_recovery"
	if checkExt4Info(dirty, "dev") == nil {
		t.Fatal("needs_recovery accepted")
	}
	small := maps.Clone(info)
	small["Inode size"] = "128"
	if checkExt4Info(small, "dev") == nil {
		t.Fatal("128-byte inodes accepted")
	}
	unknown := maps.Clone(info)
	unknown["Filesystem features"] += " FEATURE_I31"
	if checkExt4Info(unknown, "dev") == nil {
		t.Fatal("unknown feature accepted")
	}

	if (btrfsFS{}).MountOptions(false) != "ro,subvolid=5" || (ext4FS{}).MountOptions(true) != "rw" {
		t.Fatal("MountOptions")
	}
	for _, fsType := range []string{"btrfs", "ext4"} {
		if fs, err := filesystemFor(fsType, ""); err != nil || fs.Type() != fsType {
			t.Fatalf("filesystemFor(%s) = %v, %v", fsType, fs, err)
		}
	}
	if _, err := filesystemFor("xfs", ""); err == nil {
		t.Fatal("xfs accepted")
	}
}

func TestRunRejectsWordsAfterCommand(t *testing.T) {
	for _, args := range [][]string{
		{"--array-uuid", "x", "inspect", "extra"},
		{"--array-uuid", "x", "inspect", "--full-check", "extra"},
		{"--array-uuid", "x", "inspect", "--bogus"},
	} {
		if code := run(args); code != 2 {
			t.Errorf("run(%q) = %d, want 2", args, code)
		}
	}
}

func TestParseLsblkPartTable(t *testing.T) {
	devs, err := parseLsblk([]byte(`{"blockdevices":[{"name":"sda","type":"disk","pttype":"dos","children":[
		{"name":"sda5","type":"part","pttype":"dos","partlabel":null}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 2 || devs[1].PartTable != "dos" || devs[1].PartLabel != "" {
		t.Fatalf("got %+v", devs)
	}
}

func TestMergeFeatures(t *testing.T) {
	got := mergeFeatures([]string{"ugacl"}, nil)
	got = mergeFeatures(got, []string{"quota", "ugacl", "project"})
	if strings.Join(got, ",") != "ugacl,quota,project" {
		t.Fatalf("got %v", got)
	}
}

func TestMDNameFor(t *testing.T) {
	if n, err := mdNameFor("x86_64\n", "X48002J69B106361\n"); err != nil || n != "UGREEN-DATA-x86_64-106361" {
		t.Fatalf("mdNameFor %q %v", n, err)
	}
	if _, err := mdNameFor("x86_64", "12345"); err == nil {
		t.Fatal("short serial accepted")
	}
	if _, err := mdNameFor("", "X48002J69B106361"); err == nil {
		t.Fatal("empty platform accepted")
	}
	if _, err := mdNameFor("x86_64", "Default string"); err == nil {
		t.Fatal("serial with a space accepted")
	}
}

func TestVGIDFrom(t *testing.T) {
	ifaces := []netInterface{
		{Name: "lo", MAC: "", Loopback: true},
		{Name: "docker0", MAC: "02:42:ac:11:00:01"},
		{Name: "br-1a2b", MAC: "02:42:ac:11:00:02"},
		{Name: "eth1", MAC: "6c:1f:f7:ad:83:ed"},
		{Name: "eth0", MAC: "6c:1f:f7:ad:83:ec"},
	}
	if id, name, err := vgIDFrom(ifaces); err != nil || id != "AD83ED" || name != "eth1" {
		t.Fatalf("vgIDFrom = %q %q %v", id, name, err)
	}
	if _, _, err := vgIDFrom(ifaces[:3]); err == nil {
		t.Fatal("no usable interface accepted")
	}
}

func TestParseBtrfsUsed(t *testing.T) {
	out := `Overall:
    Device size:		  2000683008
    Device allocated:		  1191182336
    Device unallocated:		   809500672
    Device missing:		           0
    Device slack:		           0
    Used:			   862887936
    Free (estimated):		  1104330752	(min: 699580416)

Data,single: Size:1073741824, Used:858980352 (80.00%)
`
	if got := parseBtrfsUsed(out); got != 862887936 {
		t.Fatalf("parseBtrfsUsed = %d, want 862887936", got)
	}
	if got := parseBtrfsUsed("nothing here"); got != 0 {
		t.Fatalf("parseBtrfsUsed(no Used line) = %d, want 0", got)
	}
}

func TestPhaseOrderConsolidate(t *testing.T) {
	if !(phaseIndex(PhaseNone) < phaseIndex(PhaseConsolidate) && phaseIndex(PhaseConsolidate) < phaseIndex(PhasePreflight)) {
		t.Fatalf("consolidate must come between none and preflight: %v", phaseOrder)
	}
}

func TestReadErrorHint(t *testing.T) {
	eio := &os.PathError{Op: "read", Path: "/x", Err: syscall.EIO}
	if h := readErrorHint(eio, btrfsFS{}, "it was damaged before"); !strings.Contains(h, "btrfs scrub start -Bdr") {
		t.Fatalf("btrfs hint missing scrub advice: %q", h)
	}
	if h := readErrorHint(eio, ext4FS{}, "it was damaged before"); !strings.Contains(h, "SMART") {
		t.Fatalf("ext4 hint missing disk advice: %q", h)
	}
	if h := readErrorHint(os.ErrNotExist, btrfsFS{}, "x"); h != "" {
		t.Fatalf("hint for a non-EIO error: %q", h)
	}
}

func TestSimPartitionTable(t *testing.T) {
	for _, tc := range []struct {
		layout string
		parts  int // partitions in the table
	}{{"lvm", 3}, {"shr", 4}, {"shr3", 5}} {
		extras := extrasFor(tc.layout)
		table := simPartitionTable(1200, len(extras))
		if n := strings.Count(table, "type="); n != tc.parts {
			t.Errorf("%s: %d partitions, want %d:\n%s", tc.layout, n, tc.parts, table)
		}
		for _, x := range extras {
			if x.Part > tc.parts || x.Disks < 2 || x.Disks > 4 {
				t.Errorf("%s: extra array %+v doesn't fit the table", tc.layout, x)
			}
		}
	}
	if !strings.Contains(simPartitionTable(1200, 2), "size=749MiB") {
		t.Errorf("shr3: first data partition is not 70%%:\n%s", simPartitionTable(1200, 2))
	}
}

// groupPools: DSM's system arrays are left out, SHR layers sharing disks are
// one pool with the array over every disk first, separate disks are separate
// pools.
func TestGroupPools(t *testing.T) {
	m := func(part, disk string, n int, uuid, name, level string, devices int) arrayMember {
		return arrayMember{Part: part, Disk: disk, PartNum: n, UUID: uuid, Name: name, Level: level, Devices: devices}
	}
	members := []arrayMember{
		m("/dev/sda1", "sda", 1, "sys0", "", "raid1", 4),
		m("/dev/sda2", "sda", 2, "sys1", "", "raid1", 4),
		// SHR: raid1 on sda6+sdb6, raid5 on sda5+sdb5+sdc5
		m("/dev/sda6", "sda", 6, "layer2", "squiddy:3", "raid1", 2),
		m("/dev/sdb6", "sdb", 6, "layer2", "squiddy:3", "raid1", 2),
		m("/dev/sda5", "sda", 5, "layer1", "squiddy:2", "raid5", 3),
		m("/dev/sdb5", "sdb", 5, "layer1", "squiddy:2", "raid5", 3),
		m("/dev/sdc5", "sdc", 5, "layer1", "squiddy:2", "raid5", 3),
		// another pool on sdd, one member missing
		m("/dev/sdd3", "sdd", 3, "other", "squiddy:4", "raid1", 2),
	}
	pools := groupPools(members)
	if len(pools) != 2 {
		t.Fatalf("%d pools", len(pools))
	}
	shr := pools[0]
	if len(shr.Arrays) != 2 || shr.Arrays[0].UUID != "layer1" || strings.Join(shr.Disks, ",") != "sda,sdb,sdc" {
		t.Fatalf("shr pool: %+v %+v", shr.Arrays[0], shr.Disks)
	}
	other := pools[1]
	if len(other.Arrays) != 1 || len(other.Arrays[0].Parts) != 1 || other.Arrays[0].Devices != 2 {
		t.Fatalf("other pool: %+v", other.Arrays[0])
	}
}

// A quiet command gets "still running" lines; its output is shown as it comes
// and returned.
func TestRunHeartbeat(t *testing.T) {
	saved := heartbeat
	defer func() { heartbeat = saved }()
	heartbeat = 50 * time.Millisecond
	var out bytes.Buffer
	r := &Runner{Out: &out}
	got, err := r.Do("sh", "-c", "echo first; sleep 0.3; echo last")
	if err != nil {
		t.Fatal(err)
	}
	if got != "first\nlast\n" {
		t.Fatalf("returned %q", got)
	}
	text := out.String()
	if !strings.Contains(text, "      first\n") || !strings.Contains(text, "still running after") || !strings.Contains(text, "      last\n") {
		t.Fatalf("printed %q", text)
	}
	if q, err := r.Query("sh", "-c", "echo out; echo err >&2"); err != nil || q != "out\n" {
		t.Fatalf("query %q %v", q, err)
	}
}
