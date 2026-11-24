package main

// Read-only helpers that ask the system about disks, md arrays, LVM and btrfs.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syno-ugreen/internal/mdadm"
)

// ---------------------------------------------------------------- lsblk

// BlockDev is one disk, partition, md array or LVM volume, as lsblk shows it.
type BlockDev struct {
	Name        string // sda3
	Path        string // /dev/sda3
	PKName      string // the device it is listed under in lsblk: sda for sda3, sda3 for md2
	Serial      string
	Type        string // disk, part, raid10, lvm, ...
	FSType      string
	PartLabel   string // GPT partition name
	PartTable   string // partition table type: gpt, dos (MBR), or empty
	Size        uint64
	Mountpoints []string
}

// lsblkNode is one entry of lsblk's JSON output. Fields lsblk may leave out
// are pointers.
type lsblkNode struct {
	Name        string          `json:"name"`
	Path        *string         `json:"path"`
	PKName      *string         `json:"pkname"`
	Serial      *string         `json:"serial"`
	Type        string          `json:"type"`
	FSType      *string         `json:"fstype"`
	PartLabel   *string         `json:"partlabel"`
	PTType      *string         `json:"pttype"`
	Size        json.RawMessage `json:"size"`
	Mountpoints []*string       `json:"mountpoints"`
	Mountpoint  *string         `json:"mountpoint"` // older lsblk versions
	Children    []lsblkNode     `json:"children"`
}

const lsblkColumns = "NAME,PATH,PKNAME,SERIAL,TYPE,FSTYPE,PARTLABEL,PTTYPE,SIZE,MOUNTPOINTS"

func lsblkAll(r *Runner) ([]BlockDev, error) {
	out, err := r.Query("lsblk", "-J", "-b", "-o", lsblkColumns)
	if err != nil {
		return nil, err
	}
	return parseLsblk([]byte(out))
}

// parseLsblk turns lsblk's JSON tree into a flat list, with each device once.
func parseLsblk(data []byte) ([]BlockDev, error) {
	var doc struct {
		Blockdevices []lsblkNode `json:"blockdevices"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse lsblk json: %w", err)
	}

	seen := map[string]bool{}
	var devs []BlockDev

	var visit func(node lsblkNode, parent string)
	visit = func(node lsblkNode, parent string) {
		dev := toBlockDev(node, parent)
		if !seen[dev.Path] {
			seen[dev.Path] = true
			devs = append(devs, dev)
		}
		for _, child := range node.Children {
			visit(child, node.Name)
		}
	}
	for _, node := range doc.Blockdevices {
		visit(node, "")
	}
	return devs, nil
}

func toBlockDev(node lsblkNode, parent string) BlockDev {
	path := deref(node.Path)
	if path == "" {
		path = "/dev/" + node.Name
	}
	parentName := deref(node.PKName)
	if parentName == "" {
		parentName = parent
	}
	size, _ := strconv.ParseUint(strings.Trim(string(node.Size), `"`), 10, 64)

	var mountpoints []string
	for _, m := range node.Mountpoints {
		if m != nil && *m != "" {
			mountpoints = append(mountpoints, *m)
		}
	}
	if m := deref(node.Mountpoint); m != "" && len(mountpoints) == 0 {
		mountpoints = []string{m}
	}

	return BlockDev{
		Name:        node.Name,
		Path:        path,
		PKName:      parentName,
		Serial:      deref(node.Serial),
		Type:        node.Type,
		FSType:      deref(node.FSType),
		PartLabel:   deref(node.PartLabel),
		PartTable:   deref(node.PTType),
		Size:        size,
		Mountpoints: mountpoints,
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func findDev(devs []BlockDev, path string) *BlockDev {
	for i := range devs {
		if devs[i].Path == path {
			return &devs[i]
		}
	}
	return nil
}

// mountsUnder returns the mount points of the device at path and of every
// device listed below it in lsblk.
func mountsUnder(devs []BlockDev, path string) []string {
	childrenOf := map[string][]BlockDev{}
	for _, dev := range devs {
		childrenOf[dev.PKName] = append(childrenOf[dev.PKName], dev)
	}

	var mounts []string
	var visit func(name string)
	visit = func(name string) {
		for _, child := range childrenOf[name] {
			mounts = append(mounts, child.Mountpoints...)
			visit(child.Name)
		}
	}
	if dev := findDev(devs, path); dev != nil {
		mounts = append(mounts, dev.Mountpoints...)
		visit(dev.Name)
	}
	return mounts
}

// devExt returns what a partition's name adds to its disk's name: ("sda3",
// "sda") -> "3", ("nvme1n1p2", "nvme1n1") -> "p2".
func devExt(part, disk string) (string, error) {
	if !strings.HasPrefix(part, disk) || len(part) == len(disk) {
		return "", fmt.Errorf("partition %q is not on disk %q", part, disk)
	}
	return part[len(disk):], nil
}

// partNumber turns a devExt suffix ("3" or "p2") into the partition number.
func partNumber(suffix string) (int, error) {
	return strconv.Atoi(strings.TrimPrefix(suffix, "p"))
}

// ---------------------------------------------------------------- mdadm

type mdRole struct {
	Role int    // position in the array
	Dev  string // member partition, e.g. /dev/sda3
}

// rolesFromDetail returns the member partitions in role order, from mdDetail's
// output.
func rolesFromDetail(detail map[string]string) ([]mdRole, error) {
	var roles []mdRole
	for key, value := range detail {
		if !strings.HasPrefix(key, "MD_DEVICE_") || !strings.HasSuffix(key, "_ROLE") {
			continue
		}
		dev := detail[strings.TrimSuffix(key, "_ROLE")+"_DEV"]
		role, err := strconv.Atoi(value)
		if err != nil {
			return nil, fmt.Errorf("member %s has role %q (spare/faulty?) - array must be clean", dev, value)
		}
		roles = append(roles, mdRole{Role: role, Dev: dev})
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i].Role < roles[j].Role })
	return roles, nil
}

// mdDetail returns `mdadm --detail --export` for md as a map, filling in
// missing keys from plain `mdadm --detail`.
func mdDetail(r *Runner, md string) (map[string]string, error) {
	out, err := r.Query("mdadm", "--detail", "--export", md)
	if err != nil {
		return nil, err
	}
	detail := mdadm.ParseExport(out)

	if detail["MD_DEVICES"] == "" || detail["MD_NAME"] == "" || !hasRoleKeys(detail) {
		plain, err := r.Query("mdadm", "--detail", md)
		if err != nil {
			return nil, err
		}
		fillMissing(detail, mdadm.ParsePlainDetail(plain))
	}
	return detail, nil
}

// mdExamine returns MD_UUID, MD_NAME, MD_LEVEL, MD_DEVICES and MD_EVENTS from
// one member partition's superblock.
func mdExamine(r *Runner, part string) (map[string]string, error) {
	out, err := r.Query("mdadm", "--examine", "--export", part)
	if err != nil {
		return nil, err
	}
	info := mdadm.ParseExport(out)

	for _, key := range []string{"MD_DEVICES", "MD_EVENTS", "MD_NAME", "MD_UUID"} {
		if info[key] != "" {
			continue
		}
		plain, err := r.Query("mdadm", "--examine", part)
		if err != nil {
			return nil, err
		}
		fillMissing(info, mdadm.ParsePlainDetail(plain))
		break
	}
	return info, nil
}

func hasRoleKeys(detail map[string]string) bool {
	for key := range detail {
		if strings.HasPrefix(key, "MD_DEVICE_") && strings.HasSuffix(key, "_ROLE") {
			return true
		}
	}
	return false
}

func fillMissing(dst, src map[string]string) {
	for key, value := range src {
		if dst[key] == "" {
			dst[key] = value
		}
	}
}

// dashedUUID converts mdadm's 0df8275f:c49a1255:c4cfb513:1378a77c to the
// form blkid uses for array members: 0df8275f-c49a-1255-c4cf-b5131378a77c.
func dashedUUID(colon string) (string, error) {
	hex := strings.ReplaceAll(strings.ToLower(colon), ":", "")
	if len(hex) != 32 {
		return "", fmt.Errorf("bad md uuid %q", colon)
	}
	return hex[0:8] + "-" + hex[8:12] + "-" + hex[12:16] + "-" + hex[16:20] + "-" + hex[20:32], nil
}

// membersByUUID returns the array's member partitions, found by array UUID.
func membersByUUID(r *Runner, arrayUUID string) ([]string, error) {
	uuid, err := dashedUUID(arrayUUID)
	if err != nil {
		return nil, err
	}
	out, err := r.Query("blkid", "-t", "UUID="+uuid, "-o", "device")
	if err != nil && strings.TrimSpace(out) == "" {
		return nil, nil // blkid exits with 2 when nothing matches
	}
	parts := strings.Fields(out)
	sort.Strings(parts)
	return parts, nil
}

// findAssembled returns the /dev/mdN that runs this array, or "".
func findAssembled(r *Runner, arrayUUID string) string {
	mds, _ := filepath.Glob("/dev/md[0-9]*")
	for _, md := range mds {
		detail, err := mdDetail(r, md)
		if err == nil && strings.EqualFold(detail["MD_UUID"], arrayUUID) {
			return md
		}
	}
	return ""
}

// arrayState returns the kernel's state for an md device ("clean", "readonly",
// "inactive", ...), or "" if it does not exist.
func arrayState(md string) string {
	b, err := os.ReadFile("/sys/block/" + filepath.Base(md) + "/md/array_state")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func mdInUse(md string) bool {
	state := arrayState(md)
	return state != "" && state != "clear" && state != "inactive"
}

// freeMD returns the first /dev/mdN (N >= 2) with no active array.
func freeMD() string {
	for n := 2; n < 127; n++ {
		md := fmt.Sprintf("/dev/md%d", n)
		if !mdInUse(md) {
			return md
		}
	}
	return ""
}

// ---------------------------------------------------------------- LVM

// lvmReport runs pvs, vgs or lvs and returns its rows, with sizes in bytes.
func lvmReport(r *Runner, command string, args ...string) ([]map[string]string, error) {
	args = append([]string{"--reportformat", "json", "--units", "b", "--nosuffix"}, args...)
	out, err := r.Query(command, args...)
	if err != nil {
		return nil, err
	}
	return parseLVMJSON([]byte(out))
}

// parseLVMJSON returns the rows of an LVM JSON report.
func parseLVMJSON(data []byte) ([]map[string]string, error) {
	var doc struct {
		Report []map[string][]map[string]string `json:"report"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse lvm json: %w", err)
	}

	var rows []map[string]string
	for _, report := range doc.Report {
		for _, reportRows := range report {
			for _, row := range reportRows {
				trimmed := map[string]string{}
				for key, value := range row {
					trimmed[key] = strings.TrimSpace(value)
				}
				rows = append(rows, trimmed)
			}
		}
	}
	return rows, nil
}

// atou parses an unsigned number, returning 0 if it is not one.
func atou(s string) uint64 {
	n, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return n
}

// ---------------------------------------------------------------- blkid / btrfs

// blkidProbe returns a device's TYPE, LABEL and UUID, read directly from the
// device.
func blkidProbe(r *Runner, dev string) map[string]string {
	out, _ := r.Query("blkid", "-p", "-o", "export", dev)
	return mdadm.ParseExport(out)
}

// parseDumpSuper reads `btrfs inspect-internal dump-super` "key  value" lines.
func parseDumpSuper(s string) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) >= 2:
			values[fields[0]] = strings.Join(fields[1:], " ")
		case len(fields) == 1:
			values[fields[0]] = ""
		}
	}
	return values
}

// btrfsSuper reads the btrfs superblock of a device or file.
func btrfsSuper(r *Runner, path string) (map[string]string, error) {
	out, err := r.Query("btrfs", "inspect-internal", "dump-super", path)
	if err != nil {
		return nil, err
	}
	super := parseDumpSuper(out)
	if !strings.Contains(super["magic"], "_BHRfS_M") {
		return nil, fmt.Errorf("%s: no btrfs superblock", path)
	}
	return super, nil
}

// ugaclBit is UGOS's btrfs feature "ugacl" (UGREEN file permissions), bit 62
// of the superblock's incompat_flags. Without it the file manager cannot set
// permissions on new folders ("set perm error", shown in the UI as
// "insufficient capacity or quota").
const ugaclBit = uint64(1) << 62

// hasUgacl reports whether a superblock (from btrfsSuper) has ugacl on.
func hasUgacl(super map[string]string) bool {
	fields := strings.Fields(super["incompat_flags"]) // "0x4000000000000361 (...)"
	if len(fields) == 0 {
		return false
	}
	flags, err := strconv.ParseUint(strings.TrimPrefix(fields[0], "0x"), 16, 64)
	return err == nil && flags&ugaclBit != 0
}

// btrfstuneHasUgacl reports whether btrfstune has a --ugacl option.
func btrfstuneHasUgacl() bool {
	out, _ := exec.Command("btrfstune", "--help").CombinedOutput()
	return strings.Contains(string(out), "--ugacl")
}

// mountOptions returns the options of whatever is mounted at path, or "".
func mountOptions(path string) string {
	mounts, _ := os.ReadFile("/proc/mounts")
	for _, line := range strings.Split(string(mounts), "\n") {
		// device mountpoint fstype options ...
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[1] == path {
			return fields[3]
		}
	}
	return ""
}

func blockSize(r *Runner, dev string) (uint64, error) {
	out, err := r.Query("blockdev", "--getsize64", dev)
	if err != nil {
		return 0, err
	}
	return atou(out), nil
}
