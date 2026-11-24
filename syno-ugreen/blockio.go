package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
)

func readAt(dev string, off int64, n int) ([]byte, error) {
	f, err := os.Open(dev)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return nil, fmt.Errorf("read %s@%d: %w", dev, off, err)
	}
	return buf, nil
}

// writeAt writes data to dev at offset off and syncs it.
func (r *Runner) writeAt(dev string, off int64, data []byte) error {
	r.Logf("    write %d bytes to %s at offset %d", len(data), dev, off)
	f, err := os.OpenFile(dev, os.O_WRONLY|os.O_SYNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(data, off); err != nil {
		f.Close()
		return fmt.Errorf("write %s@%d: %w", dev, off, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func sameBytes(dev string, off int64, want []byte) (bool, error) {
	got, err := readAt(dev, off, len(want))
	if err != nil {
		return false, err
	}
	return bytes.Equal(got, want), nil
}
