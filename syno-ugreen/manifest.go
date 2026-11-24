package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Manifest is a cheap fingerprint of the filesystem: a random sample of files
// (size, mtime, sha256) plus a whole-filesystem summary. Recorded once at
// preflight and re-checked after each phase.
type Manifest struct {
	Samples []Sample `json:"samples"`
	Summary []string `json:"summary"`
}

type Sample struct {
	Path   string `json:"path"` // relative to the mount root
	Size   int64  `json:"size"`
	Mtime  int64  `json:"mtime"`
	SHA256 string `json:"sha256"`
}

// randomDescent returns up to n different non-empty files under root, each
// picked by randomFile. It stops after n files, after n*20 walks, or after n
// walks in a row that find no new file.
func randomDescent(root string, n int, rng *rand.Rand) []string {
	found := map[string]bool{}
	walks, walksWithNothingNew := 0, 0

	for len(found) < n && walks < n*20 && walksWithNothingNew < n {
		walks++
		file, ok := randomFile(root, rng)
		if ok && !found[file] {
			found[file] = true
			walksWithNothingNew = 0
		} else {
			walksWithNothingNew++
		}
	}

	files := make([]string, 0, len(found))
	for file := range found {
		files = append(files, file)
	}
	slices.Sort(files)
	return files
}

// randomFile walks from root into random entries until it reaches a non-empty
// file, and returns that file's path relative to root. It returns false at an
// empty folder or after 40 levels.
func randomFile(root string, rng *rand.Rand) (string, bool) {
	dir := root
	for depth := 0; depth < 40; depth++ {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return "", false
		}

		var choices []os.DirEntry
		for _, entry := range entries {
			if entry.Type().IsDir() || isNonEmptyFile(entry) {
				choices = append(choices, entry)
			}
		}
		if len(choices) == 0 {
			return "", false
		}

		choice := choices[rng.IntN(len(choices))]
		path := filepath.Join(dir, choice.Name())
		if choice.Type().IsRegular() {
			relative, _ := filepath.Rel(root, path)
			return relative, true
		}
		dir = path
	}
	return "", false
}

func isNonEmptyFile(entry os.DirEntry) bool {
	if !entry.Type().IsRegular() {
		return false
	}
	info, err := entry.Info()
	return err == nil && info.Size() > 0
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// sampleOf records one file's size, modification time and SHA-256.
func sampleOf(root, relative string) (Sample, error) {
	path := filepath.Join(root, relative)
	info, err := os.Stat(path)
	if err != nil {
		return Sample{}, err
	}
	sum, err := hashFile(path)
	if err != nil {
		return Sample{}, err
	}
	return Sample{Path: relative, Size: info.Size(), Mtime: info.ModTime().Unix(), SHA256: sum}, nil
}

// btrfsSummary returns the subvolumes (id and path) and the data bytes used.
func btrfsSummary(r *Runner, mountPoint string) ([]string, error) {
	subvolumes, err := r.Query("btrfs", "subvolume", "list", mountPoint)
	if err != nil {
		return nil, err
	}
	var summary []string
	for _, line := range strings.Split(subvolumes, "\n") {
		// "ID 256 gen 12 top level 5 path share1"
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "ID" {
			summary = append(summary, "subvol "+fields[1]+" "+fields[len(fields)-1])
		}
	}

	usage, err := r.Query("btrfs", "filesystem", "df", "-b", mountPoint)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(usage, "\n") {
		// "Data, single: total=..., used=3104768"
		if !strings.HasPrefix(line, "Data") {
			continue
		}
		if _, used, ok := strings.Cut(line, "used="); ok {
			summary = append(summary, "data_used "+strings.TrimSpace(used))
		}
	}
	return summary, nil
}

// makeManifest picks and hashes up to n random files under mountPoint.
func makeManifest(r *Runner, fs Filesystem, mountPoint string, n int) (*Manifest, error) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	files := randomDescent(mountPoint, n, rng)
	if len(files) == 0 {
		return nil, fmt.Errorf("could not pick any sample files under %s", mountPoint)
	}

	manifest := &Manifest{}
	tick := newTicker()
	for i, file := range files {
		sample, err := sampleOf(mountPoint, file)
		if err != nil {
			return nil, fmt.Errorf("sample %s: %w%s", file, err, readErrorHint(err, fs, "this step only reads it, so it was damaged before"))
		}
		manifest.Samples = append(manifest.Samples, sample)
		if tick.due() {
			r.Logf("    hashed %d/%d files", i+1, len(files))
		}
	}

	summary, err := fs.Summary(r, mountPoint)
	if err != nil {
		return nil, err
	}
	manifest.Summary = summary
	return manifest, nil
}

// readErrorHint explains an input/output error while reading a sample file.
// before says what is known about when the file went bad.
func readErrorHint(err error, fs Filesystem, before string) string {
	if !errors.Is(err, syscall.EIO) {
		return ""
	}
	if fs.Type() == "btrfs" {
		return "\n  The disks returned this file, but part of it does not match the checksum btrfs stored when it " +
			"was written (dmesg shows \"csum failed\"), or a disk could not read it (dmesg shows the disk error). " +
			"The file is damaged; " + before + ".\n  To list every damaged file: mount the volume read-only and run " +
			"btrfs scrub start -Bdr <mount point>, then look in dmesg for \"checksum error ... (path: ...)\". " +
			"Restore or delete those files, then run this step again."
	}
	return "\n  A disk could not read this file (ext4 has no data checksums, so this is a disk read error: " +
		"see dmesg and the disk's SMART status); " + before + "."
}

// checkManifest checks that every sampled file and the summary are unchanged.
// when names the step in error messages.
func checkManifest(r *Runner, fs Filesystem, mountPoint string, manifest *Manifest, when string) error {
	tick := newTicker()
	for i, want := range manifest.Samples {
		if tick.due() {
			r.Logf("    checked %d/%d sampled files", i, len(manifest.Samples))
		}
		got, err := sampleOf(mountPoint, want.Path)
		if err != nil {
			return fmt.Errorf("%s: %s: %w%s", when, want.Path, err, readErrorHint(err, fs, "preflight read it without error"))
		}
		if got != want {
			return fmt.Errorf("%s: %s changed: was size=%d mtime=%d sha=%s, now size=%d mtime=%d sha=%s",
				when, want.Path,
				want.Size, want.Mtime, want.SHA256[:12],
				got.Size, got.Mtime, got.SHA256[:12])
		}
	}

	summary, err := fs.Summary(r, mountPoint)
	if err != nil {
		return err
	}
	if !slices.Equal(summary, manifest.Summary) {
		return fmt.Errorf("%s: subvolume list or data bytes used changed", when)
	}
	if len(summary) == 0 {
		r.OK("%d sampled files identical (%s)", len(manifest.Samples), when)
		return nil
	}

	subvolumes := len(summary) - 1 // the last line is data_used
	r.OK("%d sampled files identical; %d subvolumes and data bytes used unchanged (%s)",
		len(manifest.Samples), subvolumes, when)
	return nil
}

// manifestFile returns the manifest's file name: manifest.json, or
// manifest-<volume>.json for one volume of an LVM pool.
func manifestFile(volume string) string {
	if volume == "" {
		return "manifest.json"
	}
	return "manifest-" + volume + ".json"
}

// saveManifest writes m to dir. volume is "" for btrfs directly on the array.
func saveManifest(dir, volume string, m *Manifest) error {
	b, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, manifestFile(volume)), b, 0o600)
}

// loadManifest reads the manifest saveManifest wrote.
func loadManifest(dir, volume string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, manifestFile(volume)))
	if err != nil {
		return nil, err
	}
	var m Manifest
	return &m, json.Unmarshal(b, &m)
}
