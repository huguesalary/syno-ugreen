// build-dsm-array builds test pools on a Synology NAS for syno-ugreen, writes
// reproducible test data to them, and checks both after the disks come back
// from the UGREEN.
//
// On DSM, as root:
//
//	build-dsm-array disks [<bay>...]   list the disks, or name the test disks (the only ones ever erased)
//	build-dsm-array probe              find DSM's name for each pool type (changes nothing)
//	build-dsm-array status [-tier T]   the cases, their results, and which the disks allow now
//	build-dsm-array next [-tier T]     build the first case that hasn't passed
//	build-dsm-array build <case>       build one case: pool, volumes, test data, then eject its disks
//	build-dsm-array skip <case>        next passes over it; unskip <case> undoes it
//	build-dsm-array eject              make the case's disks safe to pull, without shutting DSM down
//	build-dsm-array check [-case C]    after the round trip: compare the pool and verify the data
//
// Tiers: quick (default, each distinct layout once) and full (every
// layout at every disk count). Pools are created through DSM's own web API
// (synowebapi), so they are the same as Storage Manager's. Only pools whose
// description starts with "build-dsm-array:" are ever deleted.
//
// Anywhere (DSM or UGOS):
//
//	build-dsm-array create <volume folder>...   write the test data
//	build-dsm-array verify <volume folder>...   check it
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syno-ugreen/internal/testfiles"
	"syno-ugreen/internal/version"
	"syscall"
)

func usage() {
	fmt.Fprint(os.Stderr, `usage: build-dsm-array [flags] <command> [args]

On DSM, as root:
  disks [<bay>...]   list the disks; with bays, make those the test disks, the
                     only ones the suite will ever erase
  probe              find DSM's device type for each pool type (changes nothing)
  status             list the tier's cases, results and what the disks allow now
  cases              same as status
  next               build the first case of the tier that hasn't passed
  build <case>       build one case: delete old build-dsm-array pools on its
                     disks, create the pool and volumes, write test data, then
                     eject the disks (unless -no-eject)
  skip <case>        next passes over the case (status shows SKIP)
  unskip <case>      make a skipped case pending again
  eject              make the built case's disks safe to pull while DSM runs
                     (only needed after -no-eject)
  check              after the round trip: compare with the record, verify data

Anywhere:
  create <volume folder>...   write the test data
  verify <volume folder>...   check the test data
  version                     print the version

Flags:
`)
	flag.PrintDefaults()
	fmt.Fprintf(os.Stderr, "\nVersion: %s\n", version.String())
}

func main() {
	seed := flag.String("seed", "", `seed for the file contents, for create (default "syno-ugreen:<volume folder name>")`)
	tier := flag.String("tier", "quick", "quick (each distinct layout once) or full (every layout at every disk count)")
	caseName := flag.String("case", "", "the case to check, when several are mounted")
	stateDir := flag.String("state-dir", "/root/build-dsm-array", "where device types, results and the current case are kept")
	noEject := flag.Bool("no-eject", false, "build, next: leave the pool online instead of ejecting its disks")
	flag.IntVar(&testfiles.Workers, "workers", testfiles.Workers, "number of files to write or check at the same time")
	flag.Usage = usage
	flag.Parse()
	if flag.NArg() < 1 {
		usage()
		os.Exit(2)
	}
	// Flags may also follow the command: build-dsm-array status -tier full.
	command := flag.Arg(0)
	if command == "version" {
		fmt.Println("build-dsm-array", version.String())
		return
	}
	if err := flag.CommandLine.Parse(flag.Args()[1:]); err != nil {
		os.Exit(2)
	}
	args := flag.Args()
	s := &Suite{api: synowebapi{}, stateDir: *stateDir, in: bufio.NewReader(os.Stdin), noEject: *noEject}
	switch command {
	case "build", "next", "eject", "check", "disks", "probe", "skip", "unskip":
		// Two of these at once can erase or eject each other's disks.
		if err := lockState(*stateDir); err != nil {
			fmt.Fprintln(os.Stderr, "FAILED:", err)
			os.Exit(1)
		}
	}
	var err error
	switch command {
	case "probe":
		err = s.Probe()
	case "disks":
		err = s.Disks(args)
	case "status", "cases":
		err = s.Status(*tier)
	case "next":
		err = s.Next(*tier)
	case "build":
		if len(args) != 1 {
			usage()
			os.Exit(2)
		}
		err = s.Build(args[0])
	case "skip", "unskip":
		if len(args) != 1 {
			usage()
			os.Exit(2)
		}
		err = s.Skip(args[0], command == "skip")
	case "eject":
		err = s.Eject()
	case "check":
		err = s.Check(*caseName)
	case "create", "verify":
		if len(args) == 0 {
			usage()
			os.Exit(2)
		}
		err = dataCommand(command, *seed, args)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAILED:", err)
		os.Exit(1)
	}
}

// dataCommand runs create or verify on each volume folder.
func dataCommand(command, seed string, vols []string) error {
	failed := 0
	for _, vol := range vols {
		vol, err := filepath.Abs(vol)
		if err == nil {
			if command == "create" {
				s := seed
				if s == "" {
					s = "syno-ugreen:" + filepath.Base(vol)
				}
				err = testfiles.Create(vol, s)
			} else {
				err = testfiles.Verify(vol)
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "    FAILED:", err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d volumes failed", failed, len(vols))
	}
	return nil
}

// lockState holds a lock on the state folder until the program exits, so
// only one build-dsm-array changes anything at a time.
func lockState(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		pid, _ := os.ReadFile(f.Name())
		return fmt.Errorf("another build-dsm-array is running (pid %s): wait for it or stop it first", strings.TrimSpace(string(pid)))
	}
	f.Truncate(0)
	fmt.Fprintf(f, "%d\n", os.Getpid())
	lockFile = f // kept open: closing it would release the lock
	return nil
}

var lockFile *os.File
