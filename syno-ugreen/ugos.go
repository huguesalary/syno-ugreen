package main

// Reading and writing UGOS's storage database, and watching storage_serv.

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// What UGOS (storage_serv and its ugvolume job) needs before it takes over an
// array, learned by disassembling storage_serv:
//
//   - The md array's name must be UGREEN-DATA-<platform>-<last 6 characters
//     of the NAS serial>. Every UGOS array on a NAS has that same name.
//     Otherwise ugvolume ignores every member and logs
//     "RaidAssemble(...disks:[]) error: empty disk list".
//   - The pool row lists the members as [{"disk_id":N,"dev_ext":"3"}, ...],
//     in md role order.
//   - The volume group is named ug_<id>_<unix time>_poolN and tagged with its
//     own name; the volume is named volumeN and tagged /volumeN.
//   - ugvolume assembles and mounts pools when storage_serv starts. It skips,
//     and does not mount, a pool whose array is already assembled.

var (
	localNameRe = regexp.MustCompile(`^UGREEN-DATA-[^-]+-[0-9A-Za-z]{6}$`)
	vgNameRe    = regexp.MustCompile(`^ug_([0-9A-Za-z]+)_[0-9]+_pool[0-9]+$`)
	poolNumRe   = regexp.MustCompile(`^pool([0-9]+)$`)
	volNumRe    = regexp.MustCompile(`^volume([0-9]+)$`)
	unitRe      = regexp.MustCompile(`^storage[_-]serv(ice)?\.service$`)
)

type PoolRow struct {
	ID     int64
	Name   string
	MDName string
	MDUUID string
	VGName string
}

type VolumeRow struct {
	Name     string
	MntPoint string
}

// UGOS is what the tool reads from UGOS's database.
type UGOS struct {
	DBPath  string
	UGLog   string
	DiskIDs map[string]int64 // disk serial -> disk.id
	Pools   []PoolRow
	Volumes []VolumeRow
}

// copyDB copies a SQLite database together with its -wal and -shm files.
func copyDB(src, dst string) error {
	if err := copyFile(src, dst); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(src + suffix); err != nil {
			os.Remove(dst + suffix)
			continue
		}
		if err := copyFile(src+suffix, dst+suffix); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// loadUGOS reads the disk, pool and volume tables from a copy of the database.
func loadUGOS(dbPath, ugLog, stateDir string) (*UGOS, error) {
	snapshot := filepath.Join(stateDir, "db.snapshot")
	if err := copyDB(dbPath, snapshot); err != nil {
		return nil, fmt.Errorf("copy %s: %w", dbPath, err)
	}
	db, err := sql.Open("sqlite", "file:"+snapshot+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()

	ugos := &UGOS{DBPath: dbPath, UGLog: ugLog, DiskIDs: map[string]int64{}}

	err = queryRows(db, `SELECT id, serial FROM disk`, func(rows *sql.Rows) error {
		var id int64
		var serial string
		if err := rows.Scan(&id, &serial); err != nil {
			return err
		}
		ugos.DiskIDs[serial] = id
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read disk table: %w", err)
	}

	err = queryRows(db, `SELECT id, name, md_name, md_uuid, vg_name FROM pool`, func(rows *sql.Rows) error {
		var pool PoolRow
		if err := rows.Scan(&pool.ID, &pool.Name, &pool.MDName, &pool.MDUUID, &pool.VGName); err != nil {
			return err
		}
		ugos.Pools = append(ugos.Pools, pool)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read pool table: %w", err)
	}

	err = queryRows(db, `SELECT name, mnt_point FROM volume`, func(rows *sql.Rows) error {
		var volume VolumeRow
		if err := rows.Scan(&volume.Name, &volume.MntPoint); err != nil {
			return err
		}
		ugos.Volumes = append(ugos.Volumes, volume)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read volume table: %w", err)
	}

	return ugos, nil
}

// queryRows runs a query and calls readRow for each row.
func queryRows(db *sql.DB, query string, readRow func(*sql.Rows) error, args ...any) error {
	rows, err := db.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := readRow(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// NextNames returns the next free pool, volume and mount point names.
func (u *UGOS) NextNames() (pool, volume, mountPoint string) {
	var poolNames, volumeNames []string
	for _, p := range u.Pools {
		poolNames = append(poolNames, p.Name)
	}
	for _, v := range u.Volumes {
		volumeNames = append(volumeNames, v.Name)
	}

	n := max(nextNumber(poolNames, poolNumRe), nextNumber(volumeNames, volNumRe))
	return fmt.Sprintf("pool%d", n), fmt.Sprintf("volume%d", n), fmt.Sprintf("/volume%d", n)
}

// nextNumber returns one more than the highest number found in names.
func nextNumber(names []string, numberRe *regexp.Regexp) int {
	highest := 0
	for _, name := range names {
		if match := numberRe.FindStringSubmatch(name); match != nil {
			n, _ := strconv.Atoi(match[1])
			highest = max(highest, n)
		}
	}
	return highest + 1
}

// HasVolume reports whether UGOS already has a volume with this name or
// mount point.
func (u *UGOS) HasVolume(name, mountPoint string) bool {
	for _, v := range u.Volumes {
		if v.Name == name || v.MntPoint == mountPoint {
			return true
		}
	}
	return false
}

func (u *UGOS) HasPoolUUID(arrayUUID string) bool {
	for _, pool := range u.Pools {
		if strings.EqualFold(pool.MDUUID, arrayUUID) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- new rows

// PoolInsert is everything the new pool row and its volume rows contain.
type PoolInsert struct {
	MDUUID       string
	MDName       string
	Level        string
	ArrayVersion string
	ArraySize    uint64
	RaidDevices  int
	Members      []Member
	VG           string // also used as the VG tag
	VGUUID       string
	VGSize       uint64
	Pool         string
	Host         string
	Volumes      []VolumeInsert
}

// VolumeInsert is one volume row.
type VolumeInsert struct {
	LV       string // also used as the volume's name
	LVUUID   string
	LVSize   uint64
	MntPoint string // also used as the LV tag
	FSType   string
	FSUUID   string
}

type memberJSON struct {
	DiskID int64  `json:"disk_id"`
	DevExt string `json:"dev_ext"`
}

// volumeExtra is the volume row's "extra" column.
type volumeExtra struct {
	Filesystem string `json:"filesystem"`
	FSUUID     string `json:"fsuuid"`
	Setting    struct {
		CapacityNotify struct {
			Percent int `json:"percent"`
		} `json:"capacity_notify"`
	} `json:"setting"`
}

// membersJSON returns the pool row's "members" column as JSON.
func membersJSON(members []Member) (string, error) {
	var list []memberJSON
	for _, m := range members {
		list = append(list, memberJSON{DiskID: m.DiskID, DevExt: m.DevExt})
	}
	b, err := json.Marshal(list)
	return string(b), err
}

func volumeExtraJSON(fsType, fsUUID string) (string, error) {
	var extra volumeExtra
	extra.Filesystem = fsType
	extra.FSUUID = fsUUID
	extra.Setting.CapacityNotify.Percent = 10 // UGOS's default
	b, err := json.Marshal(extra)
	return string(b), err
}

// dbTime formats a time the way UGOS stores it.
func dbTime(t time.Time) string { return t.Format("2006-01-02 15:04:05.000000000-07:00") }

const insertPoolSQL = `
INSERT INTO pool (
	created_at, updated_at, md_uuid, md_name, level, array_size, raid_devices, array_version,
	members, vg_name, vg_size, vg_tags, vg_uuid, name, extra
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}')`

const insertVolumeSQL = `
INSERT INTO volume (
	created_at, updated_at, vg_name, lv_name, lv_uuid, lv_host, lv_tags, lv_size,
	name, pool_id, mnt_point, extra
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// InsertPool adds the pool row and its volume rows in one transaction.
func InsertPool(dbPath string, p PoolInsert) error {
	members, err := membersJSON(p.Members)
	if err != nil {
		return err
	}

	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := dbTime(time.Now())
	result, err := tx.Exec(insertPoolSQL,
		now, now, p.MDUUID, p.MDName, p.Level, p.ArraySize, p.RaidDevices, p.ArrayVersion,
		members, p.VG, p.VGSize, p.VG, p.VGUUID, p.Pool)
	if err != nil {
		return fmt.Errorf("insert pool: %w", err)
	}
	poolID, err := result.LastInsertId()
	if err != nil {
		return err
	}

	for _, v := range p.Volumes {
		extra, err := volumeExtraJSON(v.FSType, v.FSUUID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(insertVolumeSQL,
			now, now, p.VG, v.LV, v.LVUUID, p.Host, v.MntPoint, v.LVSize,
			v.LV, poolID, v.MntPoint, extra)
		if err != nil {
			return fmt.Errorf("insert volume %s: %w", v.LV, err)
		}
	}
	return tx.Commit()
}

const dumpPoolSQL = `
SELECT id, name, md_uuid, md_name, level, array_size, raid_devices, array_version,
       members, vg_name, vg_size, vg_tags, vg_uuid, extra
FROM pool WHERE name = ?`

const dumpVolumeSQL = `
SELECT v.id, v.name, v.vg_name, v.lv_name, v.lv_uuid, v.lv_host, v.lv_tags, v.lv_size,
       v.pool_id, v.mnt_point, v.extra
FROM volume v JOIN pool p ON p.id = v.pool_id WHERE p.name = ?`

// DumpRows prints a pool's row and its volume's row, one column per line.
func DumpRows(dbPath, pool string, w io.Writer) error {
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()

	for _, query := range []string{dumpPoolSQL, dumpVolumeSQL} {
		err := queryRows(db, query, func(rows *sql.Rows) error {
			columns, _ := rows.Columns()
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				return err
			}
			for i, column := range columns {
				fmt.Fprintf(w, "      %14s = %v\n", column, values[i])
			}
			fmt.Fprintln(w)
			return nil
		}, pool)
		if err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- service and log

// detectUnit finds the storage_serv systemd unit.
func detectUnit(r *Runner) (string, error) {
	out, err := r.Query("systemctl", "list-unit-files", "--no-legend")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && unitRe.MatchString(fields[0]) {
			return fields[0], nil
		}
	}
	return "", errors.New("storage_serv unit not found - pass --unit")
}

func unitActive(r *Runner, unit string) bool {
	_, err := r.Query("systemctl", "is-active", "--quiet", unit)
	return err == nil
}

func countMounted(volumes []string, mounted map[string]bool) int {
	n := 0
	for _, v := range volumes {
		if mounted[v] {
			n++
		}
	}
	return n
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// waitPoolMounted waits until the ugvolume log reports every one of the
// pool's volumes as mounted, or until timeout, and prints the log lines about
// the pool.
func waitPoolMounted(logPath string, offset int64, pool string, volumes []string, timeout time.Duration, w io.Writer) error {
	deadline := time.Now().Add(timeout)
	var relevant []string

	start, tick := time.Now(), newTicker()
	for time.Now().Before(deadline) {
		var mounted map[string]bool
		relevant, mounted = scanUgvolumeLog(logPath, offset, pool)
		if tick.due() {
			fmt.Fprintf(w, "      ... %d of %d volume(s) mounted after %s\n", countMounted(volumes, mounted), len(volumes), time.Since(start).Round(time.Second))
		}
		if allMounted(volumes, mounted) {
			for _, line := range relevant {
				fmt.Fprintf(w, "      %s\n", truncate(line, 220))
			}
			return nil
		}
		time.Sleep(2 * time.Second)
	}

	for _, line := range relevant {
		fmt.Fprintf(w, "      %s\n", truncate(line, 260))
	}
	var missing []string
	for _, v := range volumes {
		if _, ok := scanMounted(relevant, pool, v); !ok {
			missing = append(missing, v)
		}
	}
	return fmt.Errorf("ugvolume did not report %s mounted within %s", strings.Join(missing, ", "), timeout)
}

func allMounted(volumes []string, mounted map[string]bool) bool {
	for _, v := range volumes {
		if !mounted[v] {
			return false
		}
	}
	return true
}

// scanUgvolumeLog returns the log lines after offset that mention the pool or
// an error, and which volumes ugvolume logged as mounted.
func scanUgvolumeLog(logPath string, offset int64, pool string) (relevant []string, mounted map[string]bool) {
	mounted = map[string]bool{}
	file, err := os.Open(logPath)
	if err != nil {
		return nil, mounted
	}
	defer file.Close()
	file.Seek(offset, io.SeekStart)

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 1<<20) // some lines are long
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, pool) || strings.Contains(line, " ERROR ") {
			relevant = append(relevant, line)
		}
		if volume, ok := mountedVolume(line, pool); ok {
			mounted[volume] = true
		}
	}
	return relevant, mounted
}

// mountedVolume returns the volume named in a "pool[P] volume[V] ... has
// mounted" log line for pool.
func mountedVolume(line, pool string) (string, bool) {
	prefix := "pool[" + pool + "] volume["
	start := strings.Index(line, prefix)
	if start < 0 || !strings.Contains(line, "has mounted") {
		return "", false
	}
	rest := line[start+len(prefix):]
	end := strings.Index(rest, "]")
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

// scanMounted reports whether lines contain the mount line for volume.
func scanMounted(lines []string, pool, volume string) (string, bool) {
	for _, line := range lines {
		if v, ok := mountedVolume(line, pool); ok && v == volume {
			return line, true
		}
	}
	return "", false
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
