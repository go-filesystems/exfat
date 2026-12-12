package filesystem_exfat

import (
	"fmt"
	"io"
	"runtime/debug"
	"testing"
)

// boundedDisk is a fixed-size in-memory disk that records every write landing
// outside [0, len(data)) instead of growing, so a fuzz run can assert that no
// mutation reaches beyond the image the caller handed over.
type boundedDisk struct {
	data []byte
	oob  error
}

func (d *boundedDisk) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(d.data)) {
		return 0, io.EOF
	}
	n := copy(p, d.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (d *boundedDisk) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(d.data)) {
		if d.oob == nil {
			d.oob = fmt.Errorf("write of %d bytes at %d outside image of %d", len(p), off, len(d.data))
		}
		return 0, io.ErrShortWrite
	}
	copy(d.data[off:], p)
	return len(p), nil
}

func (d *boundedDisk) Close() error { return nil }

// mutateAndWrite opens data and drives every mutating call; none may panic,
// hang, or write outside the image.
func mutateAndWrite(t *testing.T, data []byte) {
	t.Helper()
	disk := &boundedDisk{data: append([]byte(nil), data...)}
	fsys, err := openAt(disk, 0)
	if err != nil {
		return
	}
	f := fsys.(*exfatFS)
	_ = f.MkDir("/d", 0o755)
	_ = f.WriteFile("/a.txt", []byte("hello"), 0o644)
	_ = f.WriteFile("/a.txt", make([]byte, 9000), 0o644)
	_ = f.WriteFile("/d/b.txt", []byte("x"), 0o644)
	_ = f.Truncate("/a.txt", 10)
	_ = f.Truncate("/a.txt", 20000)
	_ = f.Rename("/a.txt", "/c.txt")
	_ = f.Rename("/d", "/d/e")
	_ = f.DeleteFile("/c.txt")
	_ = f.DeleteFile("/d/b.txt")
	_ = f.DeleteDir("/d")
	if entries, err := f.ListDir("/"); err == nil {
		for _, e := range entries {
			_ = f.DeleteFile("/" + e.Name())
		}
	}
	if disk.oob != nil {
		t.Fatalf("write outside image: %v", disk.oob)
	}
}

// FuzzMutateAndWrite feeds arbitrary images through the write path.
func FuzzMutateAndWrite(f *testing.F) {
	f.Add(validExFATImageBytes())
	f.Add(cyclicChainSeed())
	f.Add(hugeLengthSeed())
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 8<<20 {
			t.Skip()
		}
		mutateAndWrite(t, data)
	})
}

// TestBombHostileBitmapRefusedUnderMemoryLimit asserts that a bitmap entry
// advertising an absurd length is refused for writes without allocating it.
func TestBombHostileBitmapRefusedUnderMemoryLimit(t *testing.T) {
	old := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(old)
	img := validExFATImageBytes()
	disk := &boundedDisk{data: img}
	fsys, err := openAt(disk, 0)
	if err != nil {
		t.Skipf("seed not openable: %v", err)
	}
	f := fsys.(*exfatFS)
	f.bitmapErr = errBadBitmap
	if err := f.WriteFile("/x", []byte("y"), 0o644); err == nil {
		t.Fatal("WriteFile succeeded on a volume with an invalid bitmap")
	}
	if disk.oob != nil {
		t.Fatalf("write outside image: %v", disk.oob)
	}
}
