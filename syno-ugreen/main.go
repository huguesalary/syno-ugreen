// syno-ugreen converts an existing Synology DSM Btrfs RAID storage pool,
// into a UGREEN UGOS Btrfs RAID storage pool.
//
// It works on two DSM layouts:
//
//   - btrfs or ext4 created directly on the md array, with no LVM in between
//     (a DSM "RAID" pool with one volume).
//   - LVM on the md array, with btrfs or ext4 volumes in it (a DSM pool with
//     several volumes, or SHR). If the LVM spans several arrays (SHR on disks
//     of different sizes), "consolidate" first moves everything onto one.
//
// UGOS expects three things that a Synology array doesn't have, and the tool
// adds them without copying any data:
//
//   - LVM with UGOS's names. If the array has no LVM yet, the tool adds it:
//     LVM needs the first 4 MiB of the array for its header, so the tool
//     moves the filesystem's first 4 MiB to the end of the array. If the
//     array already has LVM, the tool renames the volume group and volumes.
//   - The right array name. UGOS names every array it creates
//     UGREEN-DATA-<platform>-<serial>, and only uses arrays with that name.
//   - A pool row and volume rows in UGOS's database, storage_db.db.
//
// Once the tool has added all three, UGOS treats the pool as one of its own:
// it assembles and mounts it at every boot.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syno-ugreen/internal/testfiles"
	"syno-ugreen/internal/version"
	"time"
)

type Options struct {
	ArrayUUID  string
	MD         string
	MDName     string
	VGID       string
	Pool       string
	Unit       string
	DB         string
	UGLog      string
	StateBase  string
	Mnt        string
	Sample     int
	Shrink     uint64
	FullCheck  bool
	Yes        bool
	Simulation bool
}

// Simulation defaults: deliberately NOT UGREEN-DATA-* / ug_* so a running
// storage_serv can never take the test array or VG for one of its own.
const (
	simulationMDName = "SIMULATION-x86_64-TEST00"
	simulationDB     = "storage_db.simulation.db"
)

const usage = `syno-ugreen: convert a Synology (DSM) storage pool into a UGREEN (UGOS) pool, in place

usage: syno-ugreen [--array-uuid UUID] <command> [flags]

Find the Synology DSM pools:
  inspect              list the Synology pools on disk and their UUID

Convert, one step at a time:
  inspect              report on that array; changes nothing
  consolidate          only for SHR over disks of different sizes: move it onto one array
  preflight            check the array and record a sample of files
  phase1 ... phase4    convert it; phase4 hands the pool to UGOS
  status               show which steps are done
  rollback             undo every step done, back to the Synology pool

(experts only) Testing syno-ugreen:
  simulate             run every step on a fake array made of loop devices
  simulate-cleanup     remove what a failed simulation left
  verify VOLUME...     check build-dsm-array's test files on a volume

  version              print the version

`

func lookPath(name string) (string, error) { return exec.LookPath(name) }

func main() { os.Exit(run(os.Args[1:])) }

// cliFlags holds the flags that do not go straight into Options.
type cliFlags struct {
	shrinkMiB uint64

	// Only "simulate" and "simulate-cleanup" use these.
	simulateDir     string
	simulateLayout  string
	simulateDiskMiB int
	simulateKeep    bool
}

// verifyTestFiles checks build-dsm-array's test files on each volume folder.
func verifyTestFiles(vols []string) int {
	if len(vols) == 0 {
		fmt.Fprintln(os.Stderr, "usage: syno-ugreen verify <volume folder>...")
		return 2
	}
	failed := 0
	for _, vol := range vols {
		if err := testfiles.Verify(vol); err != nil {
			fmt.Fprintf(os.Stderr, "    FAILED: %v\n", err)
			failed++
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// run parses the command line, runs one command and returns the exit code.
func run(args []string) int {
	var opt Options
	var cli cliFlags
	flags := flag.NewFlagSet("syno-ugreen", flag.ContinueOnError)
	sections := defineFlags(flags, &opt, &cli)
	flags.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		printFlags(os.Stderr, sections)
		fmt.Fprintf(os.Stderr, "\nVersion: %s\n", version.String())
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	command := flags.Arg(0)
	if command == "version" {
		fmt.Println("syno-ugreen", version.String())
		return 0
	}
	if command != "" {
		// Parse the words after the command too, so flags work on either side of it.
		if err := flags.Parse(flags.Args()[1:]); err != nil {
			return 2
		}
		if command == "verify" {
			return verifyTestFiles(flags.Args())
		}
		if flags.NArg() > 0 {
			fmt.Fprintf(os.Stderr, "unexpected argument %q after %s\n", flags.Arg(0), command)
			return 2
		}
	}
	opt.Shrink = cli.shrinkMiB << 20

	if command == "simulate" || command == "simulate-cleanup" {
		return runSimulation(command, cli)
	}
	if command == "inspect" && opt.ArrayUUID == "" {
		if err := ListPools(&Runner{Out: os.Stdout}, opt); err != nil {
			fmt.Fprintf(os.Stderr, "\n\033[1;31mSTOPPED: %v\033[0m\n", err)
			return 1
		}
		return 0
	}
	if command == "" || opt.ArrayUUID == "" {
		flags.Usage()
		return 2
	}
	if cli.shrinkMiB < 8 {
		fmt.Fprintln(os.Stderr, "--shrink-mib must be at least 8")
		return 2
	}

	dir := stateDirFor(opt.StateBase, opt.ArrayUUID)
	out, closeLog := openRunLog(dir, command, args)
	defer closeLog()

	st, err := loadState(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if st != nil && st.Simulation != opt.Simulation {
		fmt.Fprintf(os.Stderr, "state in %s was created with --simulation=%v; pass the same flag\n", dir, st.Simulation)
		return 2
	}
	if opt.Simulation {
		if exitCode := prepareSimulation(&opt, dir, command); exitCode != 0 {
			return exitCode
		}
	}

	app := &App{R: &Runner{Yes: opt.Yes, Out: out}, Opt: opt, Dir: dir, St: st}
	if st != nil && opt.MD == "" {
		app.Opt.MD = st.MD
	}

	var commandErr error
	switch command {
	case "inspect":
		commandErr = app.Inspect()
	case "consolidate":
		commandErr = app.Consolidate()
	case "preflight":
		commandErr = app.Preflight()
	case "phase1":
		commandErr = app.Phase1()
	case "phase2":
		commandErr = app.Phase2()
	case "phase3":
		commandErr = app.Phase3()
	case "phase4":
		commandErr = app.Phase4()
	case "rollback":
		commandErr = app.Rollback()
	case "status":
		commandErr = printStatus(dir, st)
	default:
		flags.Usage()
		return 2
	}

	if commandErr != nil {
		fmt.Fprintf(out, "\n\033[1;31mSTOPPED: %v\033[0m\n", commandErr)
		if st != nil || app.St != nil {
			fmt.Fprintf(out, "State: %s/state.json. Undo with: syno-ugreen --array-uuid %s rollback\n", dir, opt.ArrayUUID)
		}
		return 1
	}
	return 0
}

// flagSection is a group of flags in the help.
type flagSection struct {
	title string
	flags []*flag.Flag
}

// defineFlags defines the flags and returns them in the sections the help
// shows them in.
func defineFlags(flags *flag.FlagSet, opt *Options, cli *cliFlags) []flagSection {
	var sections []flagSection
	section := func(title string, define func()) {
		known := map[string]bool{}
		flags.VisitAll(func(f *flag.Flag) { known[f.Name] = true })
		define()
		sec := flagSection{title: title}
		flags.VisitAll(func(f *flag.Flag) {
			if !known[f.Name] {
				sec.flags = append(sec.flags, f)
			}
		})
		sections = append(sections, sec)
	}

	section("Flags (Generic)", func() {
		flags.StringVar(&opt.ArrayUUID, "array-uuid", "", "the array to convert (its `UUID`, from inspect); needed by every step")
		flags.StringVar(&opt.StateBase, "state-dir", "/root/syno-ugreen",
			"`folder` for each run's state and backups; pass the same one to every step")
		flags.BoolVar(&opt.FullCheck, "full-check", false, "phase2: also run btrfs check (slow on large volumes)")
	})
	section("Flags (Experts only)", func() {
		flags.StringVar(&opt.MD, "md", "", "md `device` to assemble the array as (default: the current one, or the first free /dev/mdN)")
		flags.StringVar(&opt.MDName, "md-name", "", "array `name` UGOS expects (default: from the NAS serial)")
		flags.StringVar(&opt.VGID, "vg-id", "", "`id` in UGOS's LVM names (default: from the first network card's MAC)")
		flags.StringVar(&opt.Pool, "pool", "", "UGOS pool `name`, e.g. pool2 (default: the next free one)")
		flags.StringVar(&opt.Unit, "unit", "", "UGOS storage service `unit` (default: storage_serv)")
		flags.StringVar(&opt.DB, "db", "/etc/nas_storage/storage_db.db", "UGOS storage database `file`")
		flags.StringVar(&opt.UGLog, "ugvolume-log", "/var/ugreen/log/storage_serv_ugvolume.slog", "log `file` phase4 watches")
		flags.StringVar(&opt.Mnt, "mnt", "/mnt/syno-ugreen", "temporary mount `folder`")
		flags.IntVar(&opt.Sample, "sample", 300, "`number` of files to checksum in preflight")
		flags.Uint64Var(&cli.shrinkMiB, "shrink-mib", 1024, "`MiB` phase1 shrinks a btrfs without LVM by (at least 8)")
		flags.BoolVar(&opt.Yes, "yes", false, "don't ask before changing anything (dangerous)")
	})
	section("Flags (Testing)", func() {
		flags.StringVar(&cli.simulateDir, "simulate-dir", "/volume1/syno-ugreen-simulation", "simulate: work `folder`")
		flags.StringVar(&cli.simulateLayout, "simulate-layout", "all", "simulate: `layout`: btrfs, ext4, lvm, shr, shr3, or all")
		flags.IntVar(&cli.simulateDiskMiB, "simulate-disk-mib", 1200, "simulate: size of each loop disk in `MiB`")
		flags.BoolVar(&cli.simulateKeep, "keep", false, "simulate: leave everything in place when it passes")
		flags.BoolVar(&opt.Simulation, "simulation", false,
			"run a step in test mode: loop devices only, a copy of UGOS's database, storage_serv never stopped")
	})
	return sections
}

// printFlags prints each section's flags with their help and default.
func printFlags(w io.Writer, sections []flagSection) {
	for _, sec := range sections {
		fmt.Fprintf(w, "%s:\n", sec.title)
		for _, f := range sec.flags {
			typ, help := flag.UnquoteUsage(f)
			name := "--" + f.Name
			if typ != "" {
				name += " " + typ
			}
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
				help += fmt.Sprintf(" (default %s)", f.DefValue)
			}
			fmt.Fprintf(w, "  %-28s %s\n", name, help)
		}
		fmt.Fprintln(w)
	}
}

// runSimulation runs "simulate" or "simulate-cleanup". Each layout gets its
// own folder inside --simulate-dir.
func runSimulation(command string, cli cliFlags) int {
	layouts := []string{cli.simulateLayout}
	if cli.simulateLayout == "all" {
		layouts = simulationLayouts
	}
	if !slices.Contains(simulationLayouts, layouts[0]) {
		fmt.Fprintf(os.Stderr, "--simulate-layout must be btrfs, ext4, lvm, shr, shr3 or all, not %q\n", cli.simulateLayout)
		return 2
	}

	for _, layout := range layouts {
		h := &simulation{
			R:       &Runner{Yes: true, Out: os.Stdout},
			Dir:     filepath.Join(cli.simulateDir, layout),
			Layout:  layout,
			DiskMiB: cli.simulateDiskMiB,
			Keep:    cli.simulateKeep,
			Tool:    run,
		}

		if command == "simulate-cleanup" {
			if _, err := os.Stat(h.Dir); err != nil {
				continue // nothing left from this layout
			}
			if err := h.Cleanup(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			continue
		}

		if err := h.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "\n\033[1;31mSIMULATION FAILED (%s layout): %v\033[0m\n", layout, err)
			fmt.Fprintf(os.Stderr, "Left in place for inspection; tear down with: syno-ugreen --simulate-dir %s simulate-cleanup\n",
				cli.simulateDir)
			return 1
		}
	}

	os.Remove(cli.simulateDir) // only removes it if empty
	return 0
}

// openRunLog returns a writer that prints to stdout and appends to run.log in
// dir, and a function that closes the log. For status and inspect it returns
// stdout only.
func openRunLog(dir, command string, args []string) (io.Writer, func()) {
	noop := func() {}
	if command == "status" || command == "inspect" {
		return os.Stdout, noop
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return os.Stdout, noop
	}
	logFile, err := os.OpenFile(filepath.Join(dir, "run.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return os.Stdout, noop
	}
	fmt.Fprintf(logFile, "\n#### %s syno-ugreen %s %v\n", time.Now().Format(time.RFC3339), version.String(), args)
	return io.MultiWriter(os.Stdout, logFile), func() { logFile.Close() }
}

// prepareSimulation sets the test array name, copies UGOS's database into dir
// and points opt.DB at the copy. It returns 0 on success, otherwise an exit
// code.
func prepareSimulation(opt *Options, dir, command string) int {
	if opt.MDName == "" {
		opt.MDName = simulationMDName
	}
	if localNameRe.MatchString(opt.MDName) {
		fmt.Fprintln(os.Stderr, "--simulation must not use a UGREEN-DATA-* array name (UGOS would treat it as its own)")
		return 2
	}
	if command == "inspect" || command == "status" {
		return 0
	}

	// Work on a copy of the database; the real one is only ever read.
	dbCopy := filepath.Join(dir, simulationDB)
	if _, err := os.Stat(dbCopy); err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := copyDB(opt.DB, dbCopy); err != nil {
			fmt.Fprintln(os.Stderr, "copy database:", err)
			return 1
		}
	}
	opt.DB = dbCopy
	return 0
}

func printStatus(dir string, st *State) error {
	if st == nil {
		return errors.New("no state for this array")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	fmt.Println(string(b))
	return nil
}
