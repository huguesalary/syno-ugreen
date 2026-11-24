package main

// Making a test disk look smaller, for SHR over disks of two sizes, with a
// permanent HPA (hdparm -N p...). It survives the move to the UGREEN, so the
// disk looks the same size on both NASes. The next build that uses the disk
// for another case gives it its full size back.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// shrinkPercent is how big a shrunk disk looks, in percent of the bigger
// disks. SHR needs the small disk at least minSizeGap smaller.
const shrinkPercent = 85

// maxSectors returns a disk's current and native sizes in 512-byte sectors,
// from hdparm -N.
func maxSectors(disk string) (cur, native uint64, err error) {
	out, err := run("hdparm", "-N", "/dev/"+disk)
	if err != nil {
		return 0, 0, fmt.Errorf("hdparm -N /dev/%s: %v %s", disk, err, out)
	}
	return parseMaxSectors(out)
}

var maxSectorsRe = regexp.MustCompile(`max sectors\s*=\s*(\d+)/(\d+)`)

// parseMaxSectors reads " max sectors   = 200000000/250069680, HPA is enabled".
func parseMaxSectors(out string) (cur, native uint64, err error) {
	m := maxSectorsRe.FindStringSubmatch(out)
	if m == nil {
		return 0, 0, fmt.Errorf("no max sectors in %q", out)
	}
	cur, _ = strconv.ParseUint(m[1], 10, 64)
	native, _ = strconv.ParseUint(m[2], 10, 64)
	return cur, native, nil
}

// sizeChange returns the size in sectors the case needs for a disk, and
// whether its HPA must change to get it: d.ShrinkTo if it is the small disk,
// its full size otherwise. A disk without HPA support stays as it is.
func sizeChange(d Disk) (want uint64, change bool, err error) {
	cur, native, err := maxSectors(d.ID)
	if err != nil {
		if d.ShrinkTo > 0 {
			return 0, false, fmt.Errorf("can't make %s smaller: %v", d.ID, err)
		}
		return 0, false, nil
	}
	want = native
	if d.ShrinkTo > 0 {
		want = d.ShrinkTo / 512
	}
	return want, cur != want, nil
}

// setSize sets a disk's HPA to want sectors, permanently. The kernel only
// sees the new size once the disk has lost power: when it sees a disk it
// knew shrink, it takes that for a late HPA lock and undoes it ("old
// n_sectors matches native, probably late HPA lock, will try to unlock HPA").
func setSize(d Disk, want uint64) error {
	fmt.Printf("==> Setting %s to %d GB\n", d.ID, want*512/1e9)
	if out, err := run("hdparm", "--yes-i-know-what-i-am-doing", "-N", fmt.Sprintf("p%d", want), "/dev/"+d.ID); err != nil {
		return fmt.Errorf("hdparm -N p%d /dev/%s: %v %s", want, d.ID, err, out)
	}
	return nil
}

// kernelSize is the disk's size in bytes as the kernel sees it now.
func kernelSize(disk string) uint64 {
	b, err := os.ReadFile(filepath.Join(sysBlock, disk, "size"))
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n * 512
}
