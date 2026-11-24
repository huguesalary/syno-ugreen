package main

// inspect without --array-uuid: list the DSM pools on this NAS's disks, so a
// user can find the array UUID to pass, without knowing mdadm.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// arrayMember is one partition holding an md superblock.
type arrayMember struct {
	Part, Disk string // /dev/sda5, sda
	PartNum    int
	UUID       string
	Name       string // md name, e.g. squiddy:2
	Level      string
	Devices    int // members the array should have
}

// foundArray is one md array, from its members' superblocks.
type foundArray struct {
	UUID, Name, Level string
	Devices           int
	Parts             []string
	Disks             []string
}

// foundPool is the arrays that share disks. In DSM a disk belongs to one
// storage pool, so these are one pool: several arrays when it is SHR on disks
// of different sizes.
type foundPool struct {
	Arrays []*foundArray // the one over the most disks first
	Disks  []string
}

// groupPools turns member partitions into arrays and pools. DSM's system and
// swap arrays (partitions 1 and 2, no array name) are left out.
func groupPools(members []arrayMember) []*foundPool {
	arrays := map[string]*foundArray{}
	var order []string
	for _, m := range members {
		if m.PartNum < 3 && m.Name == "" {
			continue
		}
		a := arrays[m.UUID]
		if a == nil {
			a = &foundArray{UUID: m.UUID, Name: m.Name, Level: m.Level, Devices: m.Devices}
			arrays[m.UUID] = a
			order = append(order, m.UUID)
		}
		a.Parts = append(a.Parts, m.Part)
		if !contains(a.Disks, m.Disk) {
			a.Disks = append(a.Disks, m.Disk)
		}
	}

	// Join arrays that share a disk.
	var pools []*foundPool
	poolOf := map[string]*foundPool{} // disk -> pool
	for _, uuid := range order {
		a := arrays[uuid]
		var p *foundPool
		for _, d := range a.Disks {
			q := poolOf[d]
			switch {
			case q == nil || q == p:
			case p == nil:
				p = q
			default:
				// a bridges two pools: merge q into p
				p.Arrays = append(p.Arrays, q.Arrays...)
				for _, qd := range q.Disks {
					poolOf[qd] = p
					if !contains(p.Disks, qd) {
						p.Disks = append(p.Disks, qd)
					}
				}
				pools = removePool(pools, q)
			}
		}
		if p == nil {
			p = &foundPool{}
			pools = append(pools, p)
		}
		p.Arrays = append(p.Arrays, a)
		for _, d := range a.Disks {
			poolOf[d] = p
			if !contains(p.Disks, d) {
				p.Disks = append(p.Disks, d)
			}
		}
	}
	for _, p := range pools {
		sort.Strings(p.Disks)
		for _, a := range p.Arrays {
			sort.Strings(a.Parts)
			sort.Strings(a.Disks)
		}
		sort.SliceStable(p.Arrays, func(i, j int) bool { return len(p.Arrays[i].Disks) > len(p.Arrays[j].Disks) })
	}
	return pools
}

func removePool(pools []*foundPool, q *foundPool) []*foundPool {
	out := pools[:0]
	for _, p := range pools {
		if p != q {
			out = append(out, p)
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// readMembers examines every partition for an md superblock.
func readMembers(r *Runner, devs []BlockDev) []arrayMember {
	var members []arrayMember
	for _, dev := range devs {
		if dev.Type != "part" || dev.PKName == "" {
			continue
		}
		suffix, err := devExt(dev.Name, dev.PKName)
		if err != nil {
			continue
		}
		n, err := partNumber(suffix)
		if err != nil {
			continue
		}
		info, err := mdExamine(r, dev.Path)
		if err != nil || info["MD_UUID"] == "" {
			continue // not an md member
		}
		devices, _ := strconv.Atoi(info["MD_DEVICES"])
		members = append(members, arrayMember{
			Part: dev.Path, Disk: dev.PKName, PartNum: n,
			UUID: strings.ToLower(info["MD_UUID"]), Name: info["MD_NAME"], Level: info["MD_LEVEL"], Devices: devices,
		})
	}
	return members
}

// ListPools is inspect without --array-uuid: it lists the storage pools whose
// disks are in this NAS and says which array UUID to pass for each.
func ListPools(r *Runner, opt Options) error {
	devs, err := lsblkAll(r)
	if err != nil {
		return err
	}
	pools := groupPools(readMembers(r, devs))

	// Pools UGOS already has.
	ugosPool := map[string]string{}
	snapDir := filepath.Join(opt.StateBase, "inspect")
	if err := os.MkdirAll(snapDir, 0o700); err == nil {
		if ugos, err := loadUGOS(opt.DB, opt.UGLog, snapDir); err == nil {
			for _, p := range ugos.Pools {
				ugosPool[strings.ToLower(p.MDUUID)] = p.Name
			}
		} else {
			r.Warn("can't read UGOS's pools: %v", err)
		}
	}

	diskInfo := map[string]BlockDev{}
	for _, d := range devs {
		if d.Type == "disk" {
			diskInfo[d.Name] = d
		}
	}

	shown := 0
	for _, p := range pools {
		first := p.Arrays[0]
		if name := ugosPool[first.UUID]; name != "" {
			r.Step("UGOS pool %s on %s", name, strings.Join(p.Disks, ", "))
			r.Logf("    already a UGOS pool: nothing to do")
			continue
		}
		if strings.HasPrefix(first.Name, "UGREEN") {
			r.Step("UGOS array %s on %s", first.Name, strings.Join(p.Disks, ", "))
			r.Logf("    made by UGOS, not a Synology pool: nothing to do")
			continue
		}
		shown++
		what := strings.TrimPrefix(first.Level, "raid")
		if what != first.Level {
			what = "RAID " + what
		}
		if len(p.Arrays) > 1 {
			what = fmt.Sprintf("SHR (%d arrays)", len(p.Arrays))
		}
		from := ""
		if host, _, ok := strings.Cut(first.Name, ":"); ok && host != "" {
			from = fmt.Sprintf(" from %q", host)
		}
		r.Step("Pool%s: %s on %d disks", from, what, len(p.Disks))
		for _, d := range p.Disks {
			info := diskInfo[d]
			r.Logf("    disk   /dev/%-8s %6d GB  serial %s", d, info.Size/1e9, info.Serial)
		}
		complete := true
		for i, a := range p.Arrays {
			note := ""
			if len(a.Parts) < a.Devices {
				note = fmt.Sprintf("  MISSING %d of %d members", a.Devices-len(a.Parts), a.Devices)
				complete = false
			}
			if len(p.Arrays) > 1 && i == 0 {
				note += "  <- pass this one"
			}
			r.Logf("    array  %s  %-6s %d/%d members (%s)%s", a.UUID, a.Level, len(a.Parts), a.Devices,
				strings.Join(trimDev(a.Parts), " "), note)
		}
		if !complete {
			r.Warn("some of this pool's disks aren't in this NAS: put them all in before converting it")
			continue
		}
		if saved, _ := loadState(stateDirFor(opt.StateBase, first.UUID)); saved != nil && saved.Phase != PhaseNone {
			r.Logf("    syno-ugreen has already run on it: last step %q", saved.Phase)
		}
		r.Logf("    to convert it:")
		r.Logf("      S=\"%s --array-uuid %s\"", selfName(), first.UUID)
		if len(p.Arrays) > 1 {
			r.Logf("      $S consolidate   # first: SHR over several arrays")
		}
		r.Logf("      $S inspect")
	}
	if shown == 0 {
		r.Step("No Synology pool found")
		r.Logf("    Put all the pool's disks in this NAS first. DSM's own system partitions (1 and 2) are ignored.")
	} else if shown > 1 {
		r.Logf("\nConvert the pools one at a time; each becomes the next free UGOS pool.")
	}
	return nil
}

func trimDev(parts []string) []string {
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimPrefix(p, "/dev/")
	}
	return out
}

// selfName is how the user ran this binary, for commands to paste.
func selfName() string {
	if len(os.Args) > 0 && os.Args[0] != "" {
		return os.Args[0]
	}
	return "syno-ugreen"
}
