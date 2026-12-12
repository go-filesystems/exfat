package filesystem_exfat

// Regression tests for the 2026-12-11 audit of the write path. Every hostile
// image here must be REFUSED, and a refusal must leave the volume's bytes as
// they were (#52).

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// auditFormat formats a 64 MiB image and returns its path and Info.
func auditFormat(t *testing.T, files map[string][]byte) (string, Info) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.img")
	fsys, err := Format(path, 64<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := fsys.WriteFile(name, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	info := fsys.(*exfatFS).info
	if err := fsys.Close(); err != nil {
		t.Fatal(err)
	}
	return path, info
}

// auditPatchRoot reads the root cluster, lets edit change it, writes it back.
func auditPatchRoot(t *testing.T, path string, info Info, edit func(root []byte)) {
	t.Helper()
	img, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	root := make([]byte, info.ClusterSize())
	off := info.RootDirOffset(0)
	if _, err := img.ReadAt(root, off); err != nil {
		t.Fatal(err)
	}
	edit(root)
	if _, err := img.WriteAt(root, off); err != nil {
		t.Fatal(err)
	}
}

func auditFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// auditHostileChain returns an image whose /EVIL.TXT starts at a cluster number
// that addresses bytes inside the cluster heap through the FAT arithmetic.
func auditHostileChain(t *testing.T) (path string, info Info, victim []byte) {
	t.Helper()
	cs := 32768
	victim = bytes.Repeat([]byte{0xFF}, 3*cs)
	path, info = auditFormat(t, map[string][]byte{"/VICTIM.BIN": victim, "/EVIL.TXT": []byte("x")})
	cs = int(info.ClusterSize())
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	st, err := fsys.Stat("/VICTIM.BIN")
	if err != nil {
		t.Fatal(err)
	}
	victimCluster := uint32(st.Inode())
	fsys.Close()
	victimOff := info.ClusterHeapOffsetBytes(0) + int64(victimCluster-2)*int64(cs)
	evil := uint32((victimOff - info.FATOffsetBytes(0)) / 4)
	if uint64(evil) < uint64(info.FATLength)*uint64(info.BytesPerSector())/4 || evil < info.ClusterCount+2 {
		t.Fatalf("test bug: cluster %d is inside the FAT / heap", evil)
	}
	auditPatchRoot(t, path, info, func(root []byte) {
		eo, _ := exfatFindEntry(root, "EVIL.TXT")
		if eo < 0 {
			t.Fatal("EVIL.TXT entry not found")
		}
		binary.LittleEndian.PutUint32(root[eo+dirEntrySize+20:], evil)
	})
	return path, info, victim
}

func TestAuditDeleteFileRefusesChainOutsideFAT(t *testing.T) {
	path, _, victim := auditHostileChain(t)
	before := auditFile(t, path)
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.DeleteFile("/EVIL.TXT"); err == nil {
		t.Fatal("DeleteFile of a chain outside the FAT = nil, want a refusal")
	}
	got, err := fsys.ReadFile("/VICTIM.BIN")
	fsys.Close()
	if err != nil || !bytes.Equal(got, victim) {
		t.Fatalf("victim file changed or unreadable (err %v)", err)
	}
	if !bytes.Equal(before, auditFile(t, path)) {
		t.Fatal("a refused DeleteFile changed the image")
	}
}

// #52: a refused overwrite must not destroy anything.
func TestAuditWriteFileRefusalLeavesImageUntouched(t *testing.T) {
	path, _, _ := auditHostileChain(t)
	before := auditFile(t, path)
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/EVIL.TXT", []byte("replacement"), 0o644); err == nil {
		t.Fatal("WriteFile over a hostile chain = nil, want a refusal")
	}
	fsys.Close()
	if !bytes.Equal(before, auditFile(t, path)) {
		t.Fatal("a refused WriteFile changed the image")
	}
}

func TestAuditRenameOverHostileTargetRefusedUntouched(t *testing.T) {
	path, _, _ := auditHostileChain(t)
	before := auditFile(t, path)
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.Rename("/VICTIM.BIN", "/EVIL.TXT"); err == nil {
		t.Fatal("Rename over a hostile target = nil, want a refusal")
	}
	fsys.Close()
	if !bytes.Equal(before, auditFile(t, path)) {
		t.Fatal("a refused Rename changed the image")
	}
}

func TestAuditBitmapOutsideVolumeRefused(t *testing.T) {
	path, info := auditFormat(t, nil)
	cs := int64(info.ClusterSize())
	const size = 64 << 20
	tail := make([]byte, 1<<20)
	img, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := img.WriteAt(tail, size); err != nil {
		t.Fatal(err)
	}
	img.Close()
	auditPatchRoot(t, path, info, func(root []byte) {
		for o := 0; o+dirEntrySize <= len(root); o += dirEntrySize {
			if root[o] == 0x81 {
				c := uint32((int64(size)-info.ClusterHeapOffsetBytes(0))/cs) + 3
				binary.LittleEndian.PutUint32(root[o+20:], c)
				return
			}
		}
		t.Fatal("no Allocation Bitmap entry")
	})
	before := auditFile(t, path)
	fsys, err := Open(path, -1)
	if err != nil {
		return // refusing at Open is also a refusal
	}
	if err := fsys.WriteFile("/NEW.TXT", []byte("x"), 0o644); err == nil {
		t.Fatal("WriteFile with the bitmap outside the volume = nil, want a refusal")
	}
	fsys.Close()
	if !bytes.Equal(before, auditFile(t, path)) {
		t.Fatal("a refused WriteFile changed the image")
	}
}

func TestAuditBitmapTooShortRefused(t *testing.T) {
	path, info := auditFormat(t, nil)
	auditPatchRoot(t, path, info, func(root []byte) {
		for o := 0; o+dirEntrySize <= len(root); o += dirEntrySize {
			if root[o] == 0x81 {
				binary.LittleEndian.PutUint64(root[o+24:], 1) // cannot cover the heap
				return
			}
		}
		t.Fatal("no Allocation Bitmap entry")
	})
	before := auditFile(t, path)
	fsys, err := Open(path, -1)
	if err != nil {
		return
	}
	if err := fsys.WriteFile("/NEW.TXT", []byte("x"), 0o644); err == nil {
		t.Fatal("WriteFile with a too-short bitmap = nil, want a refusal")
	}
	fsys.Close()
	if !bytes.Equal(before, auditFile(t, path)) {
		t.Fatal("a refused WriteFile changed the image")
	}
}

// setNoFatChain marks name's stream NoFatChain and refreshes the set checksum.
func auditSetNoFatChain(t *testing.T, path string, info Info, name string) {
	t.Helper()
	auditPatchRoot(t, path, info, func(root []byte) {
		eo, sec := exfatFindEntry(root, name)
		if eo < 0 {
			t.Fatalf("%s not found", name)
		}
		root[eo+dirEntrySize+1] |= exfatFlagNoFatChain
		set := root[eo : eo+(sec+1)*dirEntrySize]
		binary.LittleEndian.PutUint16(set[2:4], exfatEntrySetChecksum(set))
	})
}

func auditBit(t *testing.T, fs *exfatFS, c uint32) bool {
	t.Helper()
	b, err := fs.readBitmapBytes(uint64(c-2)/8, 1)
	if err != nil {
		t.Fatal(err)
	}
	return b[0]&(1<<((c-2)%8)) != 0
}

// A NoFatChain file owns a consecutive run: deleting it must free all of it.
func TestAuditDeleteNoFatChainFreesWholeRun(t *testing.T) {
	cs := 32768
	data := bytes.Repeat([]byte{7}, 3*cs-5)
	path, info := auditFormat(t, map[string][]byte{"/RUN.BIN": data})
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := fsys.Stat("/RUN.BIN")
	first := uint32(st.Inode())
	fsys.Close()
	cs = int(info.ClusterSize())
	n := (len(data) + cs - 1) / cs
	auditSetNoFatChain(t, path, info, "RUN.BIN")

	fsys, err = Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer fsys.Close()
	fs := fsys.(*exfatFS)
	for i := 0; i < n; i++ {
		if !auditBit(t, fs, first+uint32(i)) {
			t.Fatalf("cluster %d not allocated before delete (test bug: not contiguous?)", first+uint32(i))
		}
	}
	if err := fsys.DeleteFile("/RUN.BIN"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if auditBit(t, fs, first+uint32(i)) {
			t.Fatalf("cluster %d of the NoFatChain run still allocated after delete", first+uint32(i))
		}
	}
}

// Rename must carry the stream flags: a NoFatChain file rewritten as a
// FAT-chained one would be read through FAT entries that do not exist.
func TestAuditRenameKeepsNoFatChain(t *testing.T) {
	data := bytes.Repeat([]byte{9}, 100000)
	path, info := auditFormat(t, map[string][]byte{"/OLD.BIN": data})
	auditSetNoFatChain(t, path, info, "OLD.BIN")
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer fsys.Close()
	if err := fsys.Rename("/OLD.BIN", "/NEW.BIN"); err != nil {
		t.Fatal(err)
	}
	got, err := fsys.ReadFile("/NEW.BIN")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("renamed NoFatChain file unreadable or changed (err %v)", err)
	}
}

func TestAuditRenameDirIntoItselfRefused(t *testing.T) {
	path, _ := auditFormat(t, nil)
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer fsys.Close()
	if err := fsys.MkDir("/A", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkDir("/A/B", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Rename("/A", "/A/B/A"); err == nil {
		t.Fatal("Rename of a directory into its own subtree = nil, want a refusal")
	}
	if _, err := fsys.ListDir("/A/B"); err != nil {
		t.Fatalf("directory tree damaged: %v", err)
	}
}

func TestAuditRenameFileOverDirRefused(t *testing.T) {
	path, _ := auditFormat(t, map[string][]byte{"/F.TXT": []byte("f")})
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer fsys.Close()
	if err := fsys.MkDir("/D", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Rename("/F.TXT", "/D"); err == nil {
		t.Fatal("Rename of a file over a directory = nil, want a refusal")
	}
	if got, err := fsys.ReadFile("/F.TXT"); err != nil || string(got) != "f" {
		t.Fatalf("source damaged: %q %v", got, err)
	}
}

func TestAuditReadInfoRejectsInconsistentGeometry(t *testing.T) {
	path, _ := auditFormat(t, nil)
	good := auditFile(t, path)
	cases := map[string]func(b []byte){
		"FAT too short for the clusters": func(b []byte) { binary.LittleEndian.PutUint32(b[84:], 1) },
		"FAT overlaps the heap":          func(b []byte) { binary.LittleEndian.PutUint32(b[80:], binary.LittleEndian.Uint32(b[88:])) },
		"heap past the volume":           func(b []byte) { binary.LittleEndian.PutUint64(b[72:], 100) },
		"cluster count beyond format":    func(b []byte) { binary.LittleEndian.PutUint32(b[92:], 0xFFFFFFFF) },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "g.img")
			b := append([]byte(nil), good...)
			mut(b)
			if err := os.WriteFile(p, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if fsys, err := Open(p, -1); err == nil {
				fsys.Close()
				t.Fatal("Open of an inconsistent boot sector = nil, want a refusal")
			}
		})
	}
}

// TestAuditRenameIntoFullDirectoryRefusedUntouched fills the root directory so
// that no slot is left for the moved entry; the rename must be refused and the
// volume must be byte-identical afterwards.
func TestAuditRenameIntoFullDirectoryRefusedUntouched(t *testing.T) {
	path, info := auditFormat(t, nil)
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkDir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/d/f", []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	fsys.Close()
	auditPatchRoot(t, path, info, func(root []byte) {
		for off := 0; off+dirEntrySize <= len(root); off += dirEntrySize {
			if root[off] == exfatEntryEnd {
				root[off] = 0x85 // in use: nothing is left free
				for i := off + 1; i < off+dirEntrySize; i++ {
					root[i] = 0
				}
			}
		}
	})
	before := auditFile(t, path)
	fsys, err = Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.Rename("/d/f", "/g"); err == nil {
		t.Fatal("Rename into a full directory succeeded")
	}
	fsys.Close()
	if !bytes.Equal(before, auditFile(t, path)) {
		t.Fatal("a refused Rename modified the image")
	}
}
