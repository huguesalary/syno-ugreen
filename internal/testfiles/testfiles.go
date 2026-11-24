// Package testfiles writes about 5 GiB of reproducible test files to a volume
// and checks that they are unchanged.
package testfiles

// Test data: about 5 GiB of reproducible files per volume, and the check that
// they are unchanged.
//
// Each file's content is AES-128-CTR with a zero IV, keyed by the first 16
// bytes of sha256("<seed>:<path>"), so the same seed always gives the same
// bytes. Callers use "syno-ugreen:<volume folder name>" (syno-ugreen:volume1
// for /volume1), so each volume gets different data. Verify needs no seed: it
// checks against the checksum list written next to the files.
//
// Per volume:
//
//	large   22 files, 4 GiB       (2 x 1 GiB, 4 x 256 MiB, 16 x 64 MiB)
//	medium  768 files, ~768 MiB   (512 KiB to 1.5 MiB each)
//	small   16384 files, ~256 MiB (1 byte to 32 KiB each, in 64 folders)
//	edge    an empty file, names with a space, unicode and a leading dot,
//	        a deep path, an executable, a symlink and a hard link

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	dataDir      = "testdata"
	checksumFile = "testdata.sha256"
	symlinkPath  = "testdata/edge/symlink"
	symlinkDest  = "name with spaces.txt"
	hardlinkPath = "testdata/edge/hardlink"
	hardlinkDest = "testdata/edge/.hidden"
)

// file is one generated file: its path inside the volume and its size.
type file struct {
	path string
	size int64
	mode os.FileMode
}

// layout returns every generated file, in the order create writes them.
func layout() []file {
	var files []file
	add := func(path string, size int64) { files = append(files, file{path, size, 0o644}) }

	for i := 0; i < 2; i++ {
		add(fmt.Sprintf("testdata/large/1g-%d.bin", i), 1<<30)
	}
	for i := 0; i < 4; i++ {
		add(fmt.Sprintf("testdata/large/256m-%d.bin", i), 256<<20)
	}
	for i := 0; i < 16; i++ {
		add(fmt.Sprintf("testdata/large/64m-%d.bin", i), 64<<20)
	}
	for i := int64(0); i < 768; i++ {
		add(fmt.Sprintf("testdata/medium/m-%d.bin", i), (512+(i*7919)%1024)<<10)
	}
	for i := int64(0); i < 16384; i++ {
		add(fmt.Sprintf("testdata/small/d%d/s-%d.dat", i%64, i), (i*7919)%32768+1)
	}
	add("testdata/edge/name with spaces.txt", 1000)
	add("testdata/edge/café-naïve-日本.txt", 2000)
	add("testdata/edge/.hidden", 3000)
	add("testdata/edge/a/b/c/d/e/f/g/h/i/j/deep.bin", 4000)
	files = append(files, file{"testdata/edge/run.sh", 5000, 0o755})
	return files
}

// stream returns the content of the file at path for seed.
func stream(seed, path string) cipher.Stream {
	key := sha256.Sum256([]byte(seed + ":" + path))
	block, err := aes.NewCipher(key[:16])
	if err != nil {
		panic(err)
	}
	return cipher.NewCTR(block, make([]byte, aes.BlockSize))
}

// progress counts what create has written so far, for the progress line.
type progress struct {
	bytes   atomic.Int64
	files   atomic.Int64
	current atomic.Value // string: the file being written
}

// report prints a progress line every 2 seconds until stop is closed.
func (p *progress) report(totalFiles int, totalBytes int64, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	start := time.Now()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			written := p.bytes.Load()
			mbps := float64(written) / time.Since(start).Seconds() / 1e6
			fmt.Printf("    %5d/%d MiB  %5d/%d files  %5.1f MB/s  %s\n",
				written>>20, totalBytes>>20, p.files.Load(), totalFiles, mbps, p.current.Load())
		}
	}
}

// writeFile writes f's content for seed and returns its sha256.
func writeFile(seed string, f file, buf, zero []byte, p *progress) (string, error) {
	p.current.Store(f.path)
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return "", err
	}
	out, err := os.OpenFile(f.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, f.mode)
	if err != nil {
		return "", err
	}
	s := stream(seed, f.path)
	h := sha256.New()
	for left := f.size; left > 0; {
		n := int64(len(buf))
		if left < n {
			n = left
		}
		s.XORKeyStream(buf[:n], zero[:n])
		h.Write(buf[:n])
		if _, err := out.Write(buf[:n]); err != nil {
			out.Close()
			return "", err
		}
		p.bytes.Add(n)
		left -= n
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	p.files.Add(1)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// writeAll writes files on Workers goroutines and records each one's
// sha256 in sums. It returns the first error.
func writeAll(seed string, files []file, sums map[string]string, p *progress) error {
	jobs := make(chan file)
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for w := 0; w < Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 1<<20)
			zero := make([]byte, 1<<20)
			for f := range jobs {
				sum, err := writeFile(seed, f, buf, zero, p)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				sums[f.path] = sum
				mu.Unlock()
			}
		}()
	}
	for _, f := range files {
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed {
			break
		}
		jobs <- f
	}
	close(jobs)
	wg.Wait()
	return firstErr
}

// sha256File returns the sha256 of the file at path.
func sha256File(path string, buf []byte, p *progress) (string, error) {
	p.current.Store(path)
	in, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	h := sha256.New()
	for {
		n, err := in.Read(buf)
		h.Write(buf[:n])
		p.bytes.Add(int64(n))
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	p.files.Add(1)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkAll hashes paths on Workers goroutines and returns a line for each
// file whose sha256 is not the one in want.
func checkAll(paths []string, want map[string]string, p *progress) []string {
	jobs := make(chan string)
	var mu sync.Mutex
	var bad []string
	var wg sync.WaitGroup
	for w := 0; w < Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 1<<20)
			for path := range jobs {
				got, err := sha256File(path, buf, p)
				mu.Lock()
				if err != nil {
					bad = append(bad, err.Error())
				} else if got != want[path] {
					bad = append(bad, path+": content changed")
				}
				mu.Unlock()
			}
		}()
	}
	for _, path := range paths {
		jobs <- path
	}
	close(jobs)
	wg.Wait()
	sort.Strings(bad)
	return bad
}

// Create writes the test files and their checksum list to the volume folder
// vol.
func Create(vol, seed string) error {
	if err := os.Chdir(vol); err != nil {
		return err
	}
	defer os.Chdir("/") // don't keep the volume busy
	if _, err := os.Lstat(dataDir); err == nil {
		return fmt.Errorf("%s/%s already exists - remove it first", vol, dataDir)
	}
	fmt.Printf("==> %s (seed %s)\n", vol, seed)
	start := time.Now()
	if err := os.MkdirAll("testdata/edge", 0o755); err != nil {
		return err
	}

	sums := map[string]string{}
	writeSmall := func(path, content string) error {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
		h := sha256.Sum256([]byte(content))
		sums[path] = hex.EncodeToString(h[:])
		return nil
	}
	if err := writeSmall("testdata/SEED", seed+"\n"); err != nil {
		return err
	}
	if err := writeSmall("testdata/edge/empty", ""); err != nil {
		return err
	}

	files := layout()
	var total int64
	for _, f := range files {
		total += f.size
	}
	var p progress
	p.current.Store("")
	stop, done := make(chan struct{}), make(chan struct{})
	go p.report(len(files), total, stop, done)
	err := writeAll(seed, files, sums, &p)
	close(stop)
	<-done
	if err != nil {
		return err
	}
	fmt.Printf("    syncing to disk\n")

	if err := os.Symlink(symlinkDest, symlinkPath); err != nil {
		return err
	}
	if err := os.Link(hardlinkDest, hardlinkPath); err != nil {
		return err
	}
	sums[hardlinkPath] = sums[hardlinkDest]

	paths := make([]string, 0, len(sums))
	for p := range sums {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var list strings.Builder
	for _, p := range paths {
		fmt.Fprintf(&list, "%s  %s\n", sums[p], p)
	}
	if err := os.WriteFile(checksumFile, []byte(list.String()), 0o644); err != nil {
		return err
	}
	syscall.Sync()
	listSum := sha256.Sum256([]byte(list.String()))
	fmt.Printf("    %d files, %d MiB in %s, checksum list sha256 %x\n",
		len(paths), total>>20, time.Since(start).Round(time.Second), listSum[:8])
	return nil
}

// Verify checks the test files in vol against their checksum list.
func Verify(vol string) error {
	if err := os.Chdir(vol); err != nil {
		return err
	}
	defer os.Chdir("/") // don't keep the volume busy
	fmt.Printf("==> %s\n", vol)
	list, err := os.Open(checksumFile)
	if err != nil {
		return err
	}
	defer list.Close()

	want := map[string]string{}
	var paths []string
	lines := bufio.NewScanner(list)
	for lines.Scan() {
		sum, path, ok := strings.Cut(lines.Text(), "  ")
		if !ok {
			return fmt.Errorf("%s: bad line %q", checksumFile, lines.Text())
		}
		want[path] = sum
		paths = append(paths, path)
	}
	if err := lines.Err(); err != nil {
		return err
	}
	count := len(paths)

	var total int64
	for _, f := range layout() {
		total += f.size
	}
	var p progress
	p.current.Store("")
	stop, done := make(chan struct{}), make(chan struct{})
	go p.report(count, total, stop, done)
	bad := checkAll(paths, want, &p)
	close(stop)
	<-done

	if dest, err := os.Readlink(symlinkPath); err != nil || dest != symlinkDest {
		bad = append(bad, symlinkPath+": symlink changed")
	}
	a, errA := os.Stat(hardlinkPath)
	b, errB := os.Stat(hardlinkDest)
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		bad = append(bad, hardlinkPath+": no longer a hard link to "+hardlinkDest)
	}

	if len(bad) > 0 {
		for _, line := range bad {
			fmt.Fprintln(os.Stderr, "    "+line)
		}
		return fmt.Errorf("%s: %d problems", vol, len(bad))
	}
	fmt.Printf("    OK: %d files match\n", count)
	return nil
}

// Workers is how many files are written or checked at the same time.
var Workers = runtime.NumCPU()
