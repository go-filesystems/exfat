package filesystem_exfat

// Unit tests that drive each bounds guard of the write path with a hostile
// value and assert BOTH the refusal and that the volume is byte-identical
// afterwards. Each one fails when its guard is removed.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
)

var errGateWrite = errors.New("injected write failure")

// gateDisk fails the writes whose offset fail selects.
type gateDisk struct {
	diskRW
	fail func(off int64) bool
}

func (g gateDisk) WriteAt(p []byte, off int64) (int, error) {
	if g.fail != nil && g.fail(off) {
		return 0, errGateWrite
	}
	return g.diskRW.WriteAt(p, off)
}

// auditOpenFS opens the image as an *exfatFS.
func auditOpenFS(t *testing.T, path string) *exfatFS {
	t.Helper()
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fsys.Close() })
	return fsys.(*exfatFS)
}

// auditPad appends zero bytes after the cluster heap so that a cluster number
// just past it addresses readable, writable bytes (a guard-less driver would
// follow it silently).
func auditPad(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(make([]byte, 4<<20)); err != nil {
		t.Fatal(err)
	}
}

func auditUnchanged(t *testing.T, path string, before []byte, what string) {
	t.Helper()
	if !bytes.Equal(before, auditFile(t, path)) {
		t.Fatalf("%s changed the image", what)
	}
}

func auditClusterOff(info Info, c uint32) int64 {
	return info.ClusterHeapOffsetBytes(0) + int64(c-2)*int64(info.ClusterSize())
}

func TestGuardCheckBitmapExtent(t *testing.T) {
	path, _ := auditFormat(t, nil)
	fs := auditOpenFS(t, path)
	cc := uint64(fs.info.ClusterCount)
	cs := fs.info.ClusterSize()
	need := (cc + 7) / 8
	cases := []struct {
		name    string
		cluster uint32
		length  uint64
		bad     bool
	}{
		{"cluster 0", 0, need, true},
		{"cluster 1", 1, need, true},
		{"cluster past heap", uint32(cc + 2), need, true},
		{"too short", 2, need - 1, true},
		{"length wraps the run arithmetic", 2, math.MaxUint64, true},
		{"length above heap", 2, fs.maxChainBytes() + 1, true},
		{"run past heap", uint32(cc + 1), cs + 1, true},
		{"last cluster", uint32(cc + 1), need, false},
		{"first cluster", 2, need, false},
	}
	for _, c := range cases {
		err := fs.checkBitmapExtent(c.cluster, c.length)
		if (err != nil) != c.bad {
			t.Errorf("%s: checkBitmapExtent(%d, %d) = %v, want refusal=%v", c.name, c.cluster, c.length, err, c.bad)
		}
	}
}

func TestGuardSetBitmapBit(t *testing.T) {
	path, _ := auditFormat(t, nil)
	fs := auditOpenFS(t, path)
	before := auditFile(t, path)
	fs.bitmapErr = errBadBitmap
	if err := fs.setBitmapBit(5, true); !errors.Is(err, errBadBitmap) {
		t.Fatalf("setBitmapBit with a bad bitmap = %v, want errBadBitmap", err)
	}
	auditUnchanged(t, path, before, "a refused setBitmapBit")
	fs.bitmapErr = nil
	for _, c := range []uint32{fs.info.ClusterCount + 2, 0xFFFFFFFF} {
		if err := fs.setBitmapBit(c, true); err == nil {
			t.Errorf("setBitmapBit(%d) = nil, want a refusal", c)
		}
	}
	auditUnchanged(t, path, before, "a refused setBitmapBit")
}

func TestGuardSetFATEntry(t *testing.T) {
	path, _ := auditFormat(t, nil)
	fs := auditOpenFS(t, path)
	before := auditFile(t, path)
	for _, c := range []uint32{0, 1, fs.info.ClusterCount + 2} {
		if err := fs.setFATEntry(c, 0x12345678); err == nil {
			t.Errorf("setFATEntry(%d) = nil, want a refusal", c)
		}
	}
	auditUnchanged(t, path, before, "a refused setFATEntry")
}

func TestGuardPlanFree(t *testing.T) {
	path, _ := auditFormat(t, nil)
	fs := auditOpenFS(t, path)
	cc := fs.info.ClusterCount
	cs := fs.info.ClusterSize()

	fs.bitmapErr = errBadBitmap
	for _, start := range []uint32{0, 1} {
		if _, err := fs.planFree(start, 0, 0); err != nil {
			t.Errorf("planFree(%d) with a bad bitmap = %v, want an empty plan", start, err)
		}
	}
	if _, err := fs.planFree(5, 0, 0); !errors.Is(err, errBadBitmap) {
		t.Errorf("planFree(5) with a bad bitmap = %v, want errBadBitmap", err)
	}
	fs.bitmapErr = nil

	if _, err := fs.planFree(cc+1, exfatFlagNoFatChain, 2*cs); err == nil {
		t.Error("planFree of a run past the heap = nil, want a refusal")
	}
	if _, err := fs.planFree(cc+5, exfatFlagNoFatChain, 1); err == nil {
		t.Error("planFree of a run outside the heap = nil, want a refusal")
	}
	p, err := fs.planFree(3, exfatFlagNoFatChain, cs+1)
	if err != nil || len(p.clusters) != 2 || p.clusters[0] != 3 || p.clusters[1] != 4 || p.clearFAT {
		t.Errorf("planFree(3, NoFatChain, cs+1) = %+v, %v", p, err)
	}
	if p, err = fs.planFree(cc+1, exfatFlagNoFatChain, cs); err != nil || len(p.clusters) != 1 {
		t.Errorf("planFree of the last cluster = %+v, %v", p, err)
	}

	// An empty plan releases nothing and must not even invalidate the cache.
	gen := fs.entries.gen
	if err := (freePlan{}).apply(fs); err != nil {
		t.Fatal(err)
	}
	if fs.entries.gen != gen {
		t.Error("applying an empty plan invalidated the directory cache")
	}
}

func TestGuardClusterOutsideHeapRefused(t *testing.T) {
	path, _ := auditFormat(t, nil)
	auditPad(t, path)
	fs := auditOpenFS(t, path)
	out := fs.info.ClusterCount + 2
	cs := fs.info.ClusterSize()
	before := auditFile(t, path)
	if err := fs.writeDirBuf(out, make([]byte, cs)); err == nil {
		t.Error("writeDirBuf outside the heap = nil, want a refusal")
	}
	auditUnchanged(t, path, before, "a refused writeDirBuf")
	if _, err := fs.readClusterChain(out, cs); err == nil {
		t.Error("readClusterChain outside the heap = nil, want a refusal")
	}
	if _, _, err := fs.chainClusters(out, cs); err == nil {
		t.Error("chainClusters outside the heap = nil, want a refusal")
	}
	if err := fs.checkNotInside(out, 3); err == nil {
		t.Error("checkNotInside of a directory outside the heap = nil, want a refusal")
	}
}

func TestGuardBitmapChainLeavingHeap(t *testing.T) {
	path, _ := auditFormat(t, nil)
	auditPad(t, path)
	fs := auditOpenFS(t, path)
	cs := fs.info.ClusterSize()
	var next [4]byte
	binary.LittleEndian.PutUint32(next[:], fs.info.ClusterCount+2)
	if _, err := fs.f.WriteAt(next[:], fs.info.FATOffsetBytes(0)+int64(fs.bitmapCluster)*4); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.bitmapChainCapacity(); err == nil {
		t.Error("bitmapChainCapacity over a chain leaving the heap = nil, want a refusal")
	}
	if _, err := fs.readBitmapBytes(cs, 1); err == nil {
		t.Error("readBitmapBytes skipping into a chain leaving the heap = nil, want a refusal")
	}
	if _, err := fs.readBitmapBytes(0, cs+1); err == nil {
		t.Error("readBitmapBytes reading on into a chain leaving the heap = nil, want a refusal")
	}
}

func TestGuardBadBitmapRefusesResizeAndAlloc(t *testing.T) {
	path, _ := auditFormat(t, nil)
	fs := auditOpenFS(t, path)
	before := auditFile(t, path)
	fs.bitmapErr = errBadBitmap
	if err := fs.Shrink(32 << 20); !errors.Is(err, errBadBitmap) {
		t.Errorf("Shrink with a bad bitmap = %v, want errBadBitmap", err)
	}
	if _, err := fs.allocClusterRun(1); !errors.Is(err, errBadBitmap) {
		t.Errorf("allocClusterRun with a bad bitmap = %v, want errBadBitmap", err)
	}
	auditUnchanged(t, path, before, "a refused resize")
}

func TestGuardWriteFileOverDirectoryRefused(t *testing.T) {
	path, _ := auditFormat(t, nil)
	fs := auditOpenFS(t, path)
	if err := fs.MkDir("/D", 0o755); err != nil {
		t.Fatal(err)
	}
	before := auditFile(t, path)
	if err := fs.WriteFile("/D", []byte("x"), 0o644); err == nil {
		t.Fatal("WriteFile over a directory = nil, want a refusal")
	}
	auditUnchanged(t, path, before, "a refused WriteFile")
}

func TestGuardWriteFileDirectoryWriteFailure(t *testing.T) {
	path, info := auditFormat(t, nil)
	fs := auditOpenFS(t, path)
	root := info.RootDirOffset(0)
	cs := int64(info.ClusterSize())
	fs.f = gateDisk{fs.f, func(off int64) bool { return off >= root && off < root+cs }}
	if err := fs.WriteFile("/n.txt", nil, 0o644); err == nil {
		t.Fatal("WriteFile whose directory write fails = nil, want the error")
	}
}

func TestGuardRenameDirectoryWriteFailure(t *testing.T) {
	path, info := auditFormat(t, map[string][]byte{"/f.txt": []byte("x")})
	fs := auditOpenFS(t, path)
	if err := fs.MkDir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := fs.Stat("/d")
	if err != nil {
		t.Fatal(err)
	}
	dOff := auditClusterOff(info, uint32(st.Inode()))
	cs := int64(info.ClusterSize())
	fs.f = gateDisk{fs.f, func(off int64) bool { return off >= dOff && off < dOff+cs }}
	if err := fs.Rename("/f.txt", "/d/f.txt"); err == nil {
		t.Fatal("Rename whose destination directory write fails = nil, want the error")
	}
}

// A same-directory rename over an existing file replaces it: the entry that
// moves must still be found after the target's entry has been deleted.
func TestGuardRenameOverSiblingReplacesIt(t *testing.T) {
	path, _ := auditFormat(t, map[string][]byte{"/a.txt": []byte("AAA"), "/b.txt": []byte("BBB")})
	fs := auditOpenFS(t, path)
	if err := fs.Rename("/a.txt", "/b.txt"); err != nil {
		t.Fatal(err)
	}
	if got, err := fs.ReadFile("/b.txt"); err != nil || string(got) != "AAA" {
		t.Fatalf("/b.txt = %q, %v; want AAA", got, err)
	}
	if _, err := fs.ReadFile("/a.txt"); err == nil {
		t.Fatal("/a.txt still exists")
	}
}

func TestGuardCheckNotInside(t *testing.T) {
	path, _ := auditFormat(t, nil)
	fs := auditOpenFS(t, path)
	root := fs.info.RootDirectoryCluster
	if err := fs.checkNotInside(root, root); err == nil {
		t.Error("checkNotInside(dir, dir) = nil, want a refusal")
	}

	// A tree with more distinct directories than the heap has clusters.
	buf, err := fs.readDirBuf(root)
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"d1", "d2", "d3", "d4", "d5"} {
		off := exfatFindFreeSlot(buf, 3)
		if off < 0 {
			t.Fatal("no free slot")
		}
		copy(buf[off:], fs.entrySet(name, uint16(exfatAttrDir), uint32(10+i), 0))
	}
	if err := fs.writeDirBuf(root, buf); err != nil {
		t.Fatal(err)
	}
	fs.info.ClusterCount = root - 1 // the root stays valid, the subdirectories do not
	err = fs.checkNotInside(root, 100)
	if err == nil || !strings.Contains(err.Error(), "larger than the cluster heap") {
		t.Errorf("checkNotInside over an oversized tree = %v, want the size refusal", err)
	}
}

func TestGuardReadInfo(t *testing.T) {
	path, _ := auditFormat(t, nil)
	b := auditFile(t, path)
	b[510] = 0
	_, err := readInfo(bytes.NewReader(b), 0)
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Errorf("readInfo of a bad signature = %v, want the signature refusal", err)
	}
	err = Info{ClusterCount: 0xFFFFFFFF}.checkGeometry()
	if err == nil || !strings.Contains(err.Error(), "format limit") {
		t.Errorf("checkGeometry of a 2^32 cluster count = %v, want the limit refusal", err)
	}
}

// auditSmallFile returns an image holding /F with one cluster, whose FAT entry
// points outside the heap: reading the file never follows it (the size fits one
// cluster), freeing the chain does.
func auditSmallFile(t *testing.T) (string, *exfatFS, Info) {
	t.Helper()
	path, info := auditFormat(t, map[string][]byte{"/F": []byte("x")})
	fs := auditOpenFS(t, path)
	st, err := fs.Stat("/F")
	if err != nil {
		t.Fatal(err)
	}
	var next [4]byte
	binary.LittleEndian.PutUint32(next[:], info.ClusterCount+2)
	if _, err := fs.f.WriteAt(next[:], info.FATOffsetBytes(0)+int64(st.Inode())*4); err != nil {
		t.Fatal(err)
	}
	return path, fs, info
}

func TestGuardTruncateRefusesHostileChainUntouched(t *testing.T) {
	path, fs, _ := auditSmallFile(t)
	before := auditFile(t, path)
	if err := fs.Truncate("/F", 5); err == nil {
		t.Fatal("Truncate over a chain leaving the heap = nil, want a refusal")
	}
	auditUnchanged(t, path, before, "a refused Truncate")
}

func TestGuardTruncateFreeFailure(t *testing.T) {
	path, info := auditFormat(t, map[string][]byte{"/F": []byte("x")})
	fs := auditOpenFS(t, path)
	fat := info.FATOffsetBytes(0)
	fatEnd := fat + int64(info.FATLength)*int64(info.BytesPerSector())
	fs.f = gateDisk{fs.f, func(off int64) bool { return off >= fat && off < fatEnd }}
	if err := fs.Truncate("/F", 0); err == nil {
		t.Fatal("Truncate whose FAT release fails = nil, want the error")
	}
}
