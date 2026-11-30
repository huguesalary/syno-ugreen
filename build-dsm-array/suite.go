package main

// The suite's commands: probe, build, next, check, status.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syno-ugreen/internal/mdadm"
	"syno-ugreen/internal/testfiles"
	"syno-ugreen/internal/version"
	"time"
)

// Suite runs the commands. stateDir holds device-types.json, results.json and
// current.json; on DSM it is on the system partition, which travels with the
// disks and comes back with them.
type Suite struct {
	api      webAPI
	stateDir string
	in       *bufio.Reader
	noEject  bool // build leaves the pool online instead of ejecting its disks
}

func (s *Suite) path(name string) string { return filepath.Join(s.stateDir, name) }

func (s *Suite) readJSON(name string, v any) error {
	b, err := os.ReadFile(s.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (s *Suite) writeJSON(name string, v any) error {
	if err := os.MkdirAll(s.stateDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path(name), append(b, '\n'), 0o644)
}

// deviceTypes maps a deviceTypeKey to the device_type DSM accepted in probe.
func (s *Suite) deviceTypes() (map[string]string, error) {
	m := map[string]string{}
	return m, s.readJSON("device-types.json", &m)
}

// Result is the outcome of one case's check.
type Result struct {
	Result   string    `json:"result"` // PASS, FAIL or SKIP
	Date     time.Time `json:"date"`
	DSM      string    `json:"dsm,omitempty"`     // NAS model and DSM release
	Version  string    `json:"version,omitempty"` // build-dsm-array version that checked it
	Problems []string  `json:"problems,omitempty"`
}

func (s *Suite) results() (map[string]Result, error) {
	m := map[string]Result{}
	return m, s.readJSON("results.json", &m)
}

func (s *Suite) confirm(question string) error {
	fmt.Printf("%s Type yes to continue: ", question)
	line, _ := s.in.ReadString('\n')
	if answer := cleanAnswer(line); answer != "yes" {
		return fmt.Errorf("stopped: the answer was %q, not yes", answer)
	}
	return nil
}

// cleanAnswer drops what terminals add around typed or pasted text: bracketed
// paste markers (ESC[200~ ... ESC[201~), other control characters, spaces and
// case.
func cleanAnswer(line string) string {
	line = strings.NewReplacer("\x1b[200~", "", "\x1b[201~", "").Replace(line)
	line = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, line)
	return strings.ToLower(strings.TrimSpace(line))
}

// probeKeys are the device-type keys in the order probe tries them.
var probeKeys = []string{"basic", "jbod", "raid0", "raid1", "raid5", "raid6", "raid10", "shr@1", "shr", "shr2"}

// Probe finds the device_type name DSM accepts for each level by asking for
// size estimates, which change nothing. It uses free disks only.
func (s *Suite) Probe() error {
	st, err := loadInfo(s.api)
	if err != nil {
		return err
	}
	var free []Disk
	for _, d := range st.internalDisks() {
		if d.UsedBy == "" {
			free = append(free, d)
		}
	}
	fmt.Printf("==> Probing device types with %d free disks\n", len(free))
	found, err := s.deviceTypes()
	if err != nil {
		return err
	}
	var missing []string
	for _, key := range probeKeys {
		n := probeDisks(key)
		if len(free) < n {
			fmt.Printf("    %-7s not probed: needs %d free disks\n", key, n)
			missing = append(missing, key)
			continue
		}
		var tried []string
		ok := false
		for _, name := range deviceTypeCandidates[key] {
			size, err := estimateSize(s.api, name, diskIDs(free[:n]))
			if err != nil {
				tried = append(tried, fmt.Sprintf("%s (%v)", name, err))
				continue
			}
			fmt.Printf("    %-7s %s (%d GB on %d disks)\n", key, name, size/1e9, n)
			found[key] = name
			ok = true
			break
		}
		if !ok {
			fmt.Printf("    %-7s DSM refused: %s\n", key, strings.Join(tried, ", "))
			missing = append(missing, key)
		}
	}
	if err := s.writeJSON("device-types.json", found); err != nil {
		return err
	}
	if len(missing) > 0 {
		fmt.Printf("    not found: %s\n", strings.Join(missing, ", "))
	}
	return nil
}

// feasibility says why a case can't be built now, or "" if it can.
func feasibility(c Case, st *Storage, types map[string]string) string {
	key := deviceTypeKey(c.Level.Key, c.Disks)
	if _, ok := types[key]; !ok {
		return "no device type: run probe with " + fmt.Sprint(probeDisks(key)) + " free disks, or DSM doesn't offer it"
	}
	_, why := chooseDisks(c, st)
	return why
}

// Status lists a tier's cases with their result and whether they can be built.
func (s *Suite) Status(tier string) error {
	cases, err := allCases(tier)
	if err != nil {
		return err
	}
	st, err := s.loadInfo()
	if err != nil {
		return err
	}
	types, err := s.deviceTypes()
	if err != nil {
		return err
	}
	results, err := s.results()
	if err != nil {
		return err
	}
	fmt.Printf("%s\n", dsmRelease())
	if !anyTest(st) {
		fmt.Printf("No test disks yet: run build-dsm-array disks\n")
	}
	fmt.Println()
	counts := map[string]int{}
	width := len("LAYOUT")
	for _, c := range cases {
		width = max(width, len(c.String()))
	}
	fmt.Printf("%-16s %-*s %-8s %s\n", "CASE", width, "LAYOUT", "RESULT", "NOTE")
	for _, c := range cases {
		res, note := "pending", ""
		if r, ok := results[c.Name]; ok {
			res = r.Result
			note = r.Date.Format("2006-01-02")
			if len(r.Problems) > 0 {
				note += ": " + r.Problems[0]
			}
		} else if why := feasibility(c, st, types); why != "" {
			res, note = "-", why
		} else {
			note = c.Why
		}
		counts[res]++
		fmt.Printf("%-16s %-*s %-8s %s\n", c.Name, width, c, res, note)
	}
	fmt.Printf("\n%d cases: %d PASS, %d FAIL, %d SKIP, %d pending, %d not possible now\n",
		len(cases), counts["PASS"], counts["FAIL"], counts["SKIP"], counts["pending"], counts["-"])
	return nil
}

// Skip marks a case so next passes over it; unskip makes it pending again.
// build still builds it.
func (s *Suite) Skip(name string, skip bool) error {
	if _, err := findCase(name); err != nil {
		return err
	}
	results, err := s.results()
	if err != nil {
		return err
	}
	if skip {
		results[name] = Result{Result: "SKIP", Date: time.Now().UTC()}
		fmt.Printf("%s skipped: next passes over it (unskip %s to undo)\n", name, name)
	} else {
		if r, ok := results[name]; !ok || r.Result != "SKIP" {
			return fmt.Errorf("%s isn't skipped", name)
		}
		delete(results, name)
		fmt.Printf("%s is pending again\n", name)
	}
	return s.writeJSON("results.json", results)
}

// Next builds the first case of the tier that hasn't passed and can be built.
func (s *Suite) Next(tier string) error {
	cases, err := allCases(tier)
	if err != nil {
		return err
	}
	st, err := s.loadInfo()
	if err != nil {
		return err
	}
	types, err := s.deviceTypes()
	if err != nil {
		return err
	}
	results, err := s.results()
	if err != nil {
		return err
	}
	for _, c := range cases {
		if r, ok := results[c.Name]; ok && (r.Result == "PASS" || r.Result == "SKIP") {
			continue
		}
		if feasibility(c, st, types) != "" {
			continue
		}
		return s.Build(c.Name)
	}
	fmt.Println("Nothing left to build in this tier with these disks. See `build-dsm-array status`.")
	return nil
}

// Record describes a built case. It is saved in the state dir and on every
// volume, so check can find it after the disks come back.
type Record struct {
	Case       string              `json:"case"`
	Built      time.Time           `json:"built"`
	Pool       string              `json:"pool"`
	PoolUUID   string              `json:"pool_uuid"`
	PoolDesc   string              `json:"pool_desc"`
	DeviceType string              `json:"device_type"`
	Disks      []RecordDisk        `json:"disks"`
	Arrays     []Array             `json:"arrays"`
	VG         string              `json:"vg"`
	LVs        map[string][]string `json:"lvs"` // LV -> PVs
	Volumes    []RecordVolume      `json:"volumes"`
	Shutdown   bool                `json:"shutdown,omitempty"` // its disks hold every copy of DSM's system: shut down to pull them
}

type RecordDisk struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Serial string `json:"serial"`
	Model  string `json:"model"`
}

type RecordVolume struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	FS   string `json:"fs"`
}

// Array is one md array, from mdadm --detail.
type Array struct {
	Path    string   `json:"path"`
	UUID    string   `json:"uuid"`
	Level   string   `json:"level"`
	Members []string `json:"members"`
}

const recordFile = "testdata.case.json"

// Build deletes the suite's old pools on the case's disks, creates the case's
// pool and volumes through DSM, writes test data and records what it built.
func (s *Suite) Build(name string) error {
	c, err := findCase(name)
	if err != nil {
		return err
	}
	st, err := s.loadInfo()
	if err != nil {
		return err
	}
	types, err := s.deviceTypes()
	if err != nil {
		return err
	}
	if why := feasibility(c, st, types); why != "" {
		return fmt.Errorf("%s can't be built now: %s", c.Name, why)
	}
	deviceType := types[deviceTypeKey(c.Level.Key, c.Disks)]
	disks, _ := chooseDisks(c, st)
	keep, err := systemKeeper(st, disks)
	if err != nil {
		return err
	}

	// Our old pools on these disks go; chooseDisks only picked free disks and
	// disks in our own pools.
	old := map[string]bool{}
	for _, d := range disks {
		if d.UsedBy != "" {
			old[d.UsedBy] = true
		}
	}
	fmt.Printf("==> %s: %s\n", c.Name, c)
	fmt.Printf("    device type %s, disks:\n", deviceType)
	for _, d := range disks {
		if d.ShrinkTo > 0 {
			fmt.Printf("      %s, made to look %d GB\n", d, d.ShrinkTo/1e9)
		} else {
			fmt.Printf("      %s\n", d)
		}
	}
	var oldIDs []string
	for id := range old {
		oldIDs = append(oldIDs, id)
	}
	sort.Strings(oldIDs)
	for _, id := range oldIDs {
		p := st.pool(id)
		fmt.Printf("    deletes %s (%q, on %s) and its volumes\n", id, p.Desc, strings.Join(p.Disks, ", "))
	}
	// Disks whose HPA must change: they have to be pulled and put back once.
	resize := make([]uint64, len(disks))
	for i, d := range disks {
		if i == keep {
			continue
		}
		want, change, err := sizeChange(d)
		if err != nil {
			return err
		}
		if change {
			resize[i] = want
			fmt.Printf("    %s gets a new size (%d GB): you'll be asked to pull it and put it back once\n", d.Name, want*512/1e9)
		}
	}
	question := "These disks will be erased, and ejected when the build is done."
	if keep >= 0 {
		fmt.Printf("    %s holds DSM's system and no disk outside the case does: it isn't erased (DSM clears it\n", disks[keep].Name)
		fmt.Printf("    for the pool). These disks will hold every copy of DSM's system, so they can't be pulled\n")
		fmt.Printf("    while DSM runs: when the build is done, shut DSM down to pull them.\n")
		question = "These disks will be erased."
	}
	if s.noEject {
		question = "These disks will be erased."
	}
	if err := s.confirm(question); err != nil {
		return err
	}
	// The previous case is gone from here on: eject must not act on it.
	if err := os.Remove(s.path("current.json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, id := range oldIDs {
		fmt.Printf("==> Deleting %s\n", id)
		if err := deletePool(s.api, st, id); err != nil {
			return err
		}
		if st, err = s.loadInfo(); err != nil {
			return err
		}
	}

	// Each disk gets the size the case needs: its full size, or smaller for
	// SHR over two sizes. The erase that follows makes the kernel and DSM
	// see the new size.
	for i, d := range disks {
		if i == keep || resize[i] == 0 {
			continue
		}
		if err := setSize(d, resize[i]); err != nil {
			// Many disks take only one change per power-on.
			if disks[i].ID, err = s.replug(d); err != nil {
				return err
			}
			if err := setSize(disks[i], resize[i]); err != nil {
				return err
			}
		}
		if disks[i].ID, err = s.replug(disks[i]); err != nil {
			return err
		}
	}
	// Erase the disks, so DSM sets each one up as a new disk, whatever was
	// left on it.
	for i, d := range disks {
		if i == keep {
			fmt.Printf("==> Keeping %s: it holds DSM's system\n", d.ID)
			continue
		}
		fmt.Printf("==> Erasing %s\n", d.ID)
		id, err := s.eraseDisk(d)
		if err != nil {
			return err
		}
		disks[i].ID = id
	}
	// A disk made smaller must look smaller now, or SHR builds one array.
	for _, d := range disks {
		if d.ShrinkTo == 0 {
			continue
		}
		if got := kernelSize(d.ID); got > d.ShrinkTo/100*101 {
			hd, _ := run("hdparm", "-N", "/dev/"+d.ID)
			return fmt.Errorf("%s still shows %d GB after its HPA was set to %d GB, so DSM would build one array, not two. "+
				"hdparm -N says: %s. The disk may only take the new size after a power cycle: pull it, put it back "+
				"and build again", d.ID, got/1e9, d.ShrinkTo/1e9, strings.TrimSpace(hd))
		}
	}

	size, err := estimateSize(s.api, deviceType, diskIDs(disks))
	if err != nil {
		return err
	}
	plan := volumePlan(c, size)
	desc := suitePrefix + c.Name
	fmt.Printf("==> Creating the pool (%d GB) and volume 1 (%s, %d GiB)\n", size/1e9, plan[0].FS, plan[0].SizeMiB>>10)
	if err := createPoolWithVolume(s.api, deviceType, diskIDs(disks), desc, plan[0].FS, plan[0].SizeMiB, c.NoLVM == ""); err != nil {
		if c.NoLVM != "" {
			err = fmt.Errorf("%v (DSM may only make pools without LVM with allow_create_single_pool=\"yes\" in /etc/synoinfo.conf)", err)
		}
		return err
	}
	var pool Pool
	// DSM creates the pool in the background and lists it within a minute or
	// so; if it never appears, its job failed.
	created := time.Now()
	waitVolumes := func(n int) error {
		return waitFor(s.api, fmt.Sprintf("%d volume(s) ready", n), time.Hour, func(st *Storage) (bool, string) {
			p := poolByDesc(st, desc)
			if p == nil {
				if time.Since(created) > poolAppearTimeout {
					return false, "" // reported by the caller
				}
				return false, "pool not created yet; DSM says: " + disksState(st, disks)
			}
			pool = *p
			vols := st.poolVolumes(p.ID)
			if len(vols) < n {
				return false, fmt.Sprintf("%s %s, %d volume(s)", p.ID, p.Status, len(vols))
			}
			mounts := readMounts()
			for _, v := range vols {
				if ok, why := volumeReady(v, mounts); !ok {
					return false, p.ID + " " + p.Status + ", " + why
				}
			}
			return true, ""
		})
	}
	if err := waitVolumes(1); err != nil {
		return err
	}
	if pool.ID == "" {
		st, _ := loadInfo(s.api)
		msg := ""
		if st != nil {
			msg = disksState(st, disks)
		}
		return fmt.Errorf("DSM accepted the request but no pool %q appeared after %s, so its job failed. "+
			"DSM says: %s. See /var/log/messages and Storage Manager", desc, poolAppearTimeout, msg)
	}
	for i, v := range plan[1:] {
		fmt.Printf("==> Creating volume %d (%s, %d GiB)\n", i+2, v.FS, v.SizeMiB>>10)
		if err := createVolume(s.api, pool.ID, v.FS, v.SizeMiB); err != nil {
			return err
		}
		if err := waitVolumes(i + 2); err != nil {
			return err
		}
	}

	if st, err = s.loadInfo(); err != nil {
		return err
	}
	rec, err := makeRecord(c, st, pool.ID, deviceType, disks)
	if err != nil {
		return err
	}
	if c.NoLVM != "" && rec.VG != "" {
		return fmt.Errorf("DSM made %s with LVM (volume group %s), not a single-volume pool", pool.ID, rec.VG)
	}
	if c.TwoSizes {
		if len(rec.Arrays) < 2 {
			return fmt.Errorf("DSM built %d array(s), expected 2: the disks' sizes are too close", len(rec.Arrays))
		}
		if pvs := rec.LVs["volume_1"]; len(pvs) < 2 {
			return fmt.Errorf("volume_1 is only on %s, expected both arrays", strings.Join(pvs, ", "))
		}
	}
	printRecord(rec)

	for _, v := range rec.Volumes {
		if err := testfiles.Create(v.Path, "syno-ugreen:"+filepath.Base(v.Path)); err != nil {
			return err
		}
		if err := writeRecord(filepath.Join(v.Path, recordFile), rec); err != nil {
			return err
		}
	}
	rec.Shutdown = keep >= 0
	if err := s.writeJSON("current.json", rec); err != nil {
		return err
	}
	if rec.Shutdown {
		// Every copy of DSM's system goes with these disks. Pulling them hot
		// lost the whole system once: DSM showed its installer after the
		// reboot. A clean shutdown leaves the copies consistent; let DSM
		// finish copying its system onto all of them first.
		if err := waitSystemInSync(); err != nil {
			return err
		}
		printNextSteps(rec, false)
		return nil
	}
	if s.noEject {
		printNextSteps(rec, false)
		return nil
	}
	if err := s.eject(rec, false); err != nil {
		return err
	}
	printNextSteps(rec, true)
	return nil
}

// waitSystemInSync waits until DSM has finished copying its system arrays
// (md0, md1) onto every member, so each disk has a full copy.
func waitSystemInSync() error {
	fmt.Printf("==> Waiting for DSM to copy its system onto every disk\n")
	deadline, last := time.Now().Add(2*time.Hour), ""
	for {
		var busy []string
		for _, md := range []string{"md0", "md1"} {
			dir := filepath.Join(sysBlock, md, "md")
			action, _ := os.ReadFile(filepath.Join(dir, "sync_action"))
			done, _ := os.ReadFile(filepath.Join(dir, "sync_completed"))
			entries, _ := os.ReadDir(dir)
			members, inSync := 0, len(inSyncMembers(md))
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "dev-") {
					members++
				}
			}
			if a := strings.TrimSpace(string(action)); (a != "idle" && a != "") || inSync < members {
				busy = append(busy, fmt.Sprintf("%s %s, %d of %d disks have a full copy", md, syncProgress(a, string(done)), inSync, members))
			}
		}
		if len(busy) == 0 {
			fmt.Printf("    done\n")
			return nil
		}
		if msg := strings.Join(busy, "; "); msg != last {
			fmt.Printf("      %s\n", msg)
			last = msg
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("DSM's system arrays still not in sync after 2 hours: %s", last)
		}
		time.Sleep(pollInterval)
	}
}

// syncProgress turns md's sync_action and sync_completed ("1048576 / 16777088",
// in sectors) into "copying 6% of 8 GiB".
func syncProgress(action, completed string) string {
	var done, total uint64
	if _, err := fmt.Sscanf(strings.TrimSpace(completed), "%d / %d", &done, &total); err != nil || total == 0 {
		if action == "" || action == "idle" {
			return "waiting to copy"
		}
		return action
	}
	return fmt.Sprintf("copying %d%% of %.0f GiB", done*100/total, float64(total)*512/(1<<30))
}

// systemKeeper returns which of the case's disks must keep DSM's system (md0)
// because no disk outside the case has it, or -1 if one outside does. That
// disk isn't erased: DSM's root filesystem is on it.
func systemKeeper(st *Storage, disks []Disk) (int, error) {
	in := map[string]bool{}
	for _, d := range disks {
		in[d.Serial] = true
	}
	for _, d := range st.internalDisks() {
		if d.System && !in[d.Serial] {
			return -1, nil
		}
	}
	shrunk := -1
	for i, d := range disks {
		if d.System {
			if d.ShrinkTo == 0 {
				return i, nil
			}
			shrunk = i
		}
	}
	if shrunk >= 0 {
		return 0, fmt.Errorf("%s would have to be made smaller, but it is the only disk with DSM's system", disks[shrunk].Name)
	}
	return 0, errors.New("no disk has a working copy of DSM's system (md0 has no members in /proc/mdstat): DSM can't create pools like this. Reboot DSM with a disk that has its system in")
}

// poolAppearTimeout is how long build waits for DSM to list a new pool.
var poolAppearTimeout = 5 * time.Minute

// disksState sums up what DSM says about disks: status, and pool if any.
func disksState(st *Storage, disks []Disk) string {
	var parts []string
	for _, want := range disks {
		for _, d := range st.internalDisks() {
			if d.Serial != want.Serial {
				continue
			}
			p := d.ID + " " + d.Status
			if d.UsedBy != "" {
				p += " in " + d.UsedBy
			}
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, ", ")
}

func poolByDesc(st *Storage, desc string) *Pool {
	for i := range st.Pools {
		if st.Pools[i].Desc == desc {
			return &st.Pools[i]
		}
	}
	return nil
}

func writeRecord(path string, rec *Record) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// makeRecord reads the pool's arrays, LVM and volumes as built.
func makeRecord(c Case, st *Storage, poolID, deviceType string, disks []Disk) (*Record, error) {
	p := st.pool(poolID)
	if p == nil {
		return nil, fmt.Errorf("%s is gone", poolID)
	}
	rec := &Record{Case: c.Name, Built: time.Now().UTC(), Pool: p.ID, PoolUUID: p.UUID, PoolDesc: p.Desc, DeviceType: deviceType,
		LVs: map[string][]string{}}
	if p.RaidType != "single" {
		rec.VG = strings.TrimPrefix(p.SpacePath, "/dev/")
	}
	for _, d := range disks {
		rec.Disks = append(rec.Disks, RecordDisk{ID: d.ID, Name: d.Name, Serial: d.Serial, Model: d.Model})
	}
	for _, r := range p.Raids {
		a, err := mdDetail(r.RaidPath)
		if err != nil {
			return nil, err
		}
		rec.Arrays = append(rec.Arrays, a)
	}
	// The array on all the disks first: that's the one syno-ugreen keeps.
	sort.SliceStable(rec.Arrays, func(i, j int) bool { return len(rec.Arrays[i].Members) > len(rec.Arrays[j].Members) })
	if rec.VG != "" {
		lvs, err := lvDevices(rec.VG)
		if err != nil {
			return nil, err
		}
		rec.LVs = lvs
	}
	for _, v := range st.poolVolumes(p.ID) {
		rec.Volumes = append(rec.Volumes, RecordVolume{ID: v.ID, Path: v.VolPath, FS: v.FSType})
	}
	return rec, nil
}

// mdDetail runs mdadm --detail on an array.
func mdDetail(path string) (Array, error) {
	out, err := exec.Command("mdadm", "--detail", path).CombinedOutput()
	if err != nil {
		return Array{}, fmt.Errorf("mdadm --detail %s: %v: %s", path, err, strings.TrimSpace(string(out)))
	}
	a := parseMdDetail(string(out))
	a.Path = path
	return a, nil
}

// parseMdDetail reads level, UUID and member partitions from mdadm --detail.
func parseMdDetail(out string) Array {
	m := mdadm.ParsePlainDetail(out)
	return Array{UUID: m["MD_UUID"], Level: m["MD_LEVEL"], Members: mdadm.Members(m)}
}

// lvDevices returns each LV of vg and the PVs it is on.
func lvDevices(vg string) (map[string][]string, error) {
	out, err := exec.Command("lvs", "--noheadings", "--separator", "|", "-o", "lv_name,devices", vg).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("lvs %s: %v: %s", vg, err, strings.TrimSpace(string(out)))
	}
	return parseLVDevices(string(out)), nil
}

// parseLVDevices reads `lvs -o lv_name,devices` lines such as
// "volume_1|/dev/md3(0),/dev/md4(0)".
func parseLVDevices(out string) map[string][]string {
	m := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		name, devs, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok || name == "" {
			continue
		}
		for _, d := range strings.Split(devs, ",") {
			if i := strings.IndexByte(d, '('); i >= 0 {
				d = d[:i]
			}
			if d = strings.TrimSpace(d); d != "" && !contains(m[name], d) {
				m[name] = append(m[name], d)
			}
		}
		if _, ok := m[name]; !ok {
			m[name] = nil
		}
	}
	return m
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func printRecord(rec *Record) {
	fmt.Printf("==> Built %s (%s)\n", rec.Pool, rec.DeviceType)
	for _, a := range rec.Arrays {
		fmt.Printf("    %s %s on %s (UUID %s)\n", a.Path, a.Level, strings.Join(a.Members, " "), a.UUID)
	}
	for _, v := range rec.Volumes {
		fmt.Printf("    %s %s %s\n", v.ID, v.FS, v.Path)
	}
}

func printNextSteps(rec *Record, ejected bool) {
	fmt.Printf("\n==> Next\n")
	switch {
	case rec.Shutdown:
		fmt.Printf(" 1. These disks hold every copy of DSM's system: shut DSM down (Control Panel, the power\n")
		fmt.Printf("    button, or poweroff), then pull them and put them in the UGREEN:\n")
	case ejected:
		fmt.Printf(" 1. The disks are ejected; DSM keeps running. Pull them and put them in the UGREEN:\n")
	default:
		fmt.Printf(" 1. Make the disks safe to pull (DSM keeps running), then move them to the UGREEN:\n")
		fmt.Printf("      build-dsm-array eject\n")
	}
	for _, d := range rec.Disks {
		fmt.Printf("      %s (%s, serial %s)\n", d.Name, d.ID, d.Serial)
	}
	fmt.Printf(" 2. On the UGREEN, as root:\n")
	fmt.Printf("      S=\"./syno-ugreen-linux-amd64 --array-uuid %s\"\n", rec.Arrays[0].UUID)
	fmt.Printf("      $S inspect\n")
	if len(rec.Arrays) > 1 {
		fmt.Printf("      $S consolidate\n")
	}
	fmt.Printf("      $S preflight; $S phase1; $S phase2; $S phase3; $S phase4\n")
	fmt.Printf("    Check the pool in UGOS Storage, then:\n")
	fmt.Printf("      $S rollback\n")
	if rec.Shutdown {
		fmt.Printf(" 3. Put the disks back in the same bays, turn DSM on (it starts from them), then run:\n")
	} else {
		fmt.Printf(" 3. Put the disks back in the same bays (DSM still running) and run:\n")
	}
	fmt.Printf("      build-dsm-array check\n")
}

// findRecords reads the case records on the mounted volumes.
func findRecords() (map[string]*Record, error) {
	paths, _ := filepath.Glob("/volume*/" + recordFile)
	out := map[string]*Record{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var rec Record
		if err := json.Unmarshal(b, &rec); err != nil {
			return nil, fmt.Errorf("%s: %v", p, err)
		}
		out[rec.Case] = &rec
	}
	return out, nil
}

// Check compares the pool after the round trip with its record, verifies the
// test data, and saves the result.
func (s *Suite) Check(caseName string) error {
	records, err := findRecords()
	if err != nil {
		return err
	}
	var rec *Record
	switch {
	case caseName != "":
		rec = records[caseName]
		if rec == nil {
			return fmt.Errorf("no /volume*/%s for case %s - is the pool mounted?", recordFile, caseName)
		}
	case len(records) == 1:
		for _, r := range records {
			rec = r
		}
	case len(records) == 0:
		// Nothing mounted: use the last built case, so check can say why.
		var cur Record
		if err := s.readJSON("current.json", &cur); err != nil {
			return err
		}
		if cur.Case == "" {
			return fmt.Errorf("no /volume*/%s found and no case built yet", recordFile)
		}
		fmt.Printf("    no test volume is mounted; checking the last built case\n")
		rec = &cur
	default:
		var names []string
		for n := range records {
			names = append(names, n)
		}
		sort.Strings(names)
		return fmt.Errorf("several cases are mounted (%s) - pass -case", strings.Join(names, ", "))
	}

	fmt.Printf("==> Checking %s (built %s)\n", rec.Case, rec.Built.Format("2006-01-02 15:04"))
	st, err := loadInfo(s.api)
	if err != nil {
		return err
	}
	problems := missingDisks(rec, st)
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Printf("    %s\n", p)
		}
		return fmt.Errorf("put the disks back first (DSM can take a minute to see them)")
	}
	// DSM doesn't reassemble a pool whose disks were pulled and put back by
	// itself: do what Storage Manager's Online Assemble does.
	if poolByDesc(st, rec.PoolDesc) == nil {
		if mp := missingPoolFor(rec, st); mp != nil && mp.CanAssemble {
			fmt.Printf("==> Reassembling %s (DSM lists it as %s)\n", mp.ID, mp.Status)
			if err := reassemble(s.api, mp.UUID); err != nil {
				return err
			}
			if err := s.waitCaseVolumes(rec); err != nil {
				return err
			}
			if st, err = loadInfo(s.api); err != nil {
				return err
			}
		}
	}
	if poolByDesc(st, rec.PoolDesc) == nil {
		return fmt.Errorf("DSM has no pool %s after the disks came back; no result recorded", rec.PoolDesc)
	}
	// After a reassembly or a reboot DSM shows the pool and its volumes as
	// assembling (a volume even as crashed) for a while. Compare once that's
	// over; if it never is, the comparison reports the status.
	if err := s.waitSettled(rec); err != nil {
		fmt.Printf("    %v\n", err)
	}
	if st, err = loadInfo(s.api); err != nil {
		return err
	}
	arrays := currentArrays()
	problems = compareStorage(rec, st, arrays, readMounts())
	if rec.VG != "" {
		// The VG as DSM sees it now; a different name is a problem of its own.
		vg := rec.VG
		if p := poolByDesc(st, rec.PoolDesc); p != nil && p.SpacePath != "" {
			vg = strings.TrimPrefix(p.SpacePath, "/dev/")
		}
		if vg != rec.VG {
			// DSM gives a reassembled pool's VG a new vgN name; the UUID says
			// whether it is the same VG.
			uuid, err := run("vgs", "--noheadings", "-o", "vg_uuid", vg)
			uuid = strings.TrimSpace(uuid)
			switch {
			case err != nil:
				problems = append(problems, fmt.Sprintf("vgs %s: %v %s", vg, err, uuid))
			case rec.PoolUUID != "" && uuid != rec.PoolUUID:
				problems = append(problems, fmt.Sprintf("volume group is %s (UUID %s), was %s (UUID %s)", vg, uuid, rec.VG, rec.PoolUUID))
			default:
				fmt.Printf("    note: DSM renamed the volume group %s to %s when it reassembled the pool (UUID %s)\n", rec.VG, vg, uuid)
			}
		}
		lvs, err := lvDevices(vg)
		if err != nil {
			problems = append(problems, err.Error())
		} else {
			problems = append(problems, compareLVs(rec, lvs)...)
		}
	}
	for _, p := range problems {
		fmt.Printf("    %s\n", p)
	}
	if len(problems) == 0 {
		fmt.Printf("    pool, arrays, LVM and volumes match the record\n")
	}
	mounts := readMounts()
	for _, v := range rec.Volumes {
		if _, ok := mounts[v.Path]; !ok {
			continue // already reported as not mounted
		}
		if err := testfiles.Verify(v.Path); err != nil {
			problems = append(problems, err.Error())
		}
	}

	results, err := s.results()
	if err != nil {
		return err
	}
	r := Result{Result: "PASS", Date: time.Now().UTC(), DSM: dsmRelease(), Version: version.String(), Problems: problems}
	if len(problems) > 0 {
		r.Result = "FAIL"
	}
	results[rec.Case] = r
	if err := s.writeJSON("results.json", results); err != nil {
		return err
	}
	if r.Result == "FAIL" {
		return fmt.Errorf("%s FAILED: %d problems", rec.Case, len(problems))
	}
	fmt.Printf("==> %s PASSED\n", rec.Case)
	return nil
}

// currentArrays runs mdadm --detail on every assembled array, by UUID.
func currentArrays() map[string]Array {
	out := map[string]Array{}
	b, err := os.ReadFile("/proc/mdstat")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		name, _, ok := strings.Cut(line, " : ")
		if !ok || !strings.HasPrefix(name, "md") {
			continue
		}
		if a, err := mdDetail("/dev/" + strings.TrimSpace(name)); err == nil && a.UUID != "" {
			out[a.UUID] = a
		}
	}
	return out
}

// missingDisks lists the case's disks DSM doesn't see, by serial.
func missingDisks(rec *Record, st *Storage) []string {
	present := map[string]bool{}
	for _, d := range st.internalDisks() {
		present[d.Serial] = true
	}
	var out []string
	for _, d := range rec.Disks {
		if !present[d.Serial] {
			out = append(out, fmt.Sprintf("%s (serial %s) is not in the NAS", d.Name, d.Serial))
		}
	}
	return out
}

// missingPoolFor finds the case's pool among DSM's missing pools: by LVM
// UUID, or by pool id for records made before the UUID was kept.
func missingPoolFor(rec *Record, st *Storage) *MissingPool {
	for i, mp := range st.MissingPools {
		if (rec.PoolUUID != "" && mp.UUID == rec.PoolUUID) || (rec.PoolUUID == "" && mp.ID == rec.Pool) {
			return &st.MissingPools[i]
		}
	}
	return nil
}

// waitCaseVolumes waits until the case's pool is back and its volumes are
// mounted.
func (s *Suite) waitCaseVolumes(rec *Record) error {
	return waitFor(s.api, "the pool and its volumes", 15*time.Minute, func(st *Storage) (bool, string) {
		p := poolByDesc(st, rec.PoolDesc)
		if p == nil {
			return false, "pool not back yet"
		}
		vols := st.poolVolumes(p.ID)
		if len(vols) < len(rec.Volumes) {
			return false, fmt.Sprintf("%s %s, %d of %d volumes", p.ID, p.Status, len(vols), len(rec.Volumes))
		}
		mounts := readMounts()
		for _, v := range vols {
			if ok, why := volumeReady(v, mounts); !ok {
				return false, p.ID + " " + p.Status + ", " + why
			}
		}
		return true, ""
	})
}

// waitSettled waits until the case's pool and volumes have a status check
// accepts.
func (s *Suite) waitSettled(rec *Record) error {
	return waitFor(s.api, "DSM to finish assembling", settleTimeout, func(st *Storage) (bool, string) {
		p := poolByDesc(st, rec.PoolDesc)
		if p == nil {
			return false, "pool not listed"
		}
		if !healthyPoolStatus[p.Status] {
			return false, p.ID + " " + p.Status
		}
		for _, v := range st.poolVolumes(p.ID) {
			if !healthyVolumeStatus[v.Status] {
				return false, p.ID + " " + p.Status + ", " + v.ID + " " + v.Status
			}
		}
		return true, ""
	})
}

var settleTimeout = 10 * time.Minute

// healthyVolumeStatus are the volume statuses check accepts.
var healthyVolumeStatus = map[string]bool{"normal": true, "background_optimizing": true}

// healthyPoolStatus are the pool statuses check accepts.
var healthyPoolStatus = map[string]bool{"normal": true, "background_optimizing": true}

// compareStorage checks the pool, its arrays and its volumes against the
// record. Arrays are matched by UUID, since md numbers can change.
func compareStorage(rec *Record, st *Storage, arrays map[string]Array, mounts map[string]string) []string {
	var problems []string
	p := poolByDesc(st, rec.PoolDesc)
	if p == nil {
		problems = append(problems, "DSM has no pool "+rec.PoolDesc)
	} else if !healthyPoolStatus[p.Status] {
		problems = append(problems, fmt.Sprintf("%s status is %s", p.ID, p.Status))
	}
	for _, want := range rec.Arrays {
		got, ok := arrays[want.UUID]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("array %s (was %s) is not assembled", want.UUID, want.Path))
		case got.Level != want.Level:
			problems = append(problems, fmt.Sprintf("array %s is %s, was %s", want.UUID, got.Level, want.Level))
		case len(got.Members) != len(want.Members):
			problems = append(problems, fmt.Sprintf("array %s has %d members (%s), had %d",
				want.UUID, len(got.Members), strings.Join(got.Members, " "), len(want.Members)))
		}
	}
	vols := map[string]Volume{}
	for _, v := range st.Volumes {
		vols[v.VolPath] = v
	}
	for _, want := range rec.Volumes {
		if v, ok := vols[want.Path]; !ok {
			problems = append(problems, "DSM has no volume "+want.Path)
		} else if !healthyVolumeStatus[v.Status] {
			problems = append(problems, fmt.Sprintf("%s status is %s", want.Path, v.Status))
		}
		if fs, ok := mounts[want.Path]; !ok {
			problems = append(problems, want.Path+" is not mounted")
		} else if fs != want.FS {
			problems = append(problems, fmt.Sprintf("%s is mounted as %s, was %s", want.Path, fs, want.FS))
		}
	}
	return problems
}

// compareLVs checks that the VG has the same LVs as when built.
func compareLVs(rec *Record, lvs map[string][]string) []string {
	var problems []string
	for name := range rec.LVs {
		if _, ok := lvs[name]; !ok {
			problems = append(problems, fmt.Sprintf("LV %s/%s is missing", rec.VG, name))
		}
	}
	for name := range lvs {
		if _, ok := rec.LVs[name]; !ok {
			problems = append(problems, fmt.Sprintf("LV %s/%s is new", rec.VG, name))
		}
	}
	sort.Strings(problems)
	return problems
}
