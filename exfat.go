package filesystem_exfat

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"math"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	filesystem "github.com/go-filesystems/interface"
	"github.com/go-volumes/gpt"
	"github.com/go-volumes/safeio"
)

const (
	sectorSize        = 512
	dirEntrySize      = 32
	exfatEntryEnd     = 0x00
	exfatEntryFile    = 0x85
	exfatEntryStream  = 0xC0
	exfatEntryName    = 0xC1
	exfatAttrReadOnly = 0x01
	exfatAttrDir      = 0x10
	// GeneralSecondaryFlags, in the Stream Extension entry's second byte.
	// AllocationPossible says the entry owns a cluster allocation at all;
	// NoFatChain says that allocation is a CONSECUTIVE run and that the FAT
	// holds nothing for it, so the chain must not be walked.
	exfatFlagAllocPossible = 0x01
	exfatFlagNoFatChain    = 0x02
	nameCharsPerEntry      = 15
	exfatModeDir           = 0o040755
	exfatModeDirRO         = 0o040555
	exfatModeFile          = 0o100644
	exfatModeFileRO        = 0o100444
)

type rootDirEntry struct {
	name    string
	attr    uint16
	cluster uint32
	size    uint64
	// flags is the Stream Extension entry's GeneralSecondaryFlags byte. Its
	// NoFatChain bit decides how the entry's clusters are addressed, so every
	// path that turns an entry into bytes has to carry it.
	flags uint8
	// times is bytes 8..24 of the File directory entry: the three timestamps,
	// the two 10 ms increments and the three UTC offsets (spec 7.4).
	times [17]byte
}

// Info holds the fields decoded from the exFAT main boot sector.
type Info struct {
	PartitionStartSector   uint64
	VolumeLength           uint64
	FATOffset              uint32
	FATLength              uint32
	ClusterHeapOffset      uint32
	ClusterCount           uint32
	RootDirectoryCluster   uint32
	VolumeSerialNumber     uint32
	FileSystemRevision     uint16
	VolumeFlags            uint16
	BytesPerSectorShift    uint8
	SectorsPerClusterShift uint8
	NumberOfFATs           uint8
	DriveSelect            uint8
	PercentInUse           uint8
}

// BytesPerSector returns the logical sector size in bytes.
func (info Info) BytesPerSector() uint32 {
	return 1 << info.BytesPerSectorShift
}

// SectorsPerCluster returns the cluster size expressed in sectors.
func (info Info) SectorsPerCluster() uint32 {
	return 1 << info.SectorsPerClusterShift
}

// ClusterSize returns the allocation cluster size in bytes.
func (info Info) ClusterSize() uint64 {
	return uint64(info.BytesPerSector()) * uint64(info.SectorsPerCluster())
}

// FATOffsetBytes returns the absolute byte offset of the first FAT.
func (info Info) FATOffsetBytes(partOffset int64) int64 {
	return partOffset + int64(info.FATOffset)*int64(info.BytesPerSector())
}

// ClusterHeapOffsetBytes returns the absolute byte offset of the cluster heap.
func (info Info) ClusterHeapOffsetBytes(partOffset int64) int64 {
	return partOffset + int64(info.ClusterHeapOffset)*int64(info.BytesPerSector())
}

// RootDirOffset returns the absolute byte offset of the root directory cluster.
func (info Info) RootDirOffset(partOffset int64) int64 {
	return info.ClusterHeapOffsetBytes(partOffset) + int64(info.RootDirectoryCluster-2)*int64(info.ClusterSize())
}

// diskRW combines the read, write, and close operations needed by FS.
type diskRW interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
}

// FS represents an opened exFAT image.
type exfatFS struct {
	f          diskRW
	partOffset int64
	info       Info
	label      string
	// Allocation-bitmap location, discovered from the root directory at
	// Open time. bitmapCluster == 0 means no bitmap was found (legal for
	// older / minimal images that this driver also tolerates reading).
	bitmapCluster uint32
	bitmapLength  uint64
	// bitmapErr is set when the root directory holds an Allocation Bitmap entry
	// whose location or length cannot be right for this volume (spec 7.1). Reads
	// still work; every operation that would allocate or free refuses with it,
	// because trusting such an entry means writing outside the cluster heap.
	bitmapErr error
	// upcase is the volume's Up-case Table, loaded on the first write.
	upcase []uint16
	// entries caches parsed directories for path resolution; dropped on every
	// directory write (see dircache.go).
	entries entryCache
}

var (
	openFile            = os.OpenFile
	openPartitionOffset = partitionOffset
	openReadInfo        = readInfo
)

// Verify implementation of the common filesystem interface.
var _ filesystem.Filesystem = (*exfatFS)(nil)

// Open opens imagePath, optionally selecting a partition, and parses the exFAT boot sector.
func Open(imagePath string, partIndex int) (filesystem.Filesystem, error) {
	f, err := openFile(imagePath, os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("exfat: open %s: %w", imagePath, err)
	}
	off, err := openPartitionOffset(f, partIndex)
	if err != nil {
		f.Close()
		return nil, err
	}
	fs, err := openAt(f, off)
	if err != nil {
		f.Close()
		return nil, err
	}
	return fs, nil
}

// openAt reads the filesystem that starts at off, whatever the caller opened.
// It is the whole of Open after the file and the partition are settled, and it
// is shared with OpenReader so the two cannot drift: everything below --- the
// label, the allocation bitmap --- would otherwise have to be remembered twice.
func openAt(f diskRW, off int64) (filesystem.Filesystem, error) {
	info, err := openReadInfo(f, off)
	if err != nil {
		return nil, err
	}
	fs := &exfatFS{f: f, partOffset: off, info: info}
	// Best-effort volume-label read. A malformed label entry shouldn't
	// fail Open — it just means Label() returns "".
	if lbl, err := readVolumeLabel(f, info, off); err == nil {
		fs.label = lbl
	}
	// Best-effort discovery of the Allocation Bitmap system file so that
	// later WriteFile / DeleteFile / MkDir calls can keep the bitmap in
	// sync with the FAT. A missing bitmap is non-fatal: the writer will
	// simply skip bitmap updates, which yields a still-readable image
	// that just won't pass the strictest fsck variants.
	bc, bl, err := fs.findBitmap()
	switch {
	case err != nil && errors.Is(err, errBadBitmap):
		fs.bitmapErr = err
	case err == nil && bc >= 2:
		fs.bitmapCluster = bc
		fs.bitmapLength = bl
	}
	return fs, nil
}

// errBadBitmap marks an Allocation Bitmap entry that fails the checks of spec
// 7.1 against the boot sector.
var errBadBitmap = errors.New("exfat: invalid allocation bitmap entry")

// findBitmap scans the root directory (its whole cluster chain, not just the
// first cluster) for the Allocation Bitmap entry (type 0x81). On success it
// returns (firstCluster, dataLengthBytes). The driver tolerates images that
// lack a bitmap entry -- a fresh image produced by an older mkfs might omit it
// -- by returning (0, 0, nil). An entry that is present but cannot describe
// this volume yields errBadBitmap: its FirstCluster must lie in the cluster
// heap, its DataLength must cover ceil(ClusterCount/8) bytes, and the run it
// describes must end inside the heap (spec 7.1.4, 7.1.5).
func (fs *exfatFS) findBitmap() (uint32, uint64, error) {
	buf, err := fs.readDirBuf(fs.info.RootDirectoryCluster)
	if err != nil {
		return 0, 0, fmt.Errorf("exfat: read root directory: %w", err)
	}
	le := binary.LittleEndian
	for offset := 0; offset+dirEntrySize <= len(buf); offset += dirEntrySize {
		switch buf[offset] {
		case exfatEntryEnd:
			return 0, 0, nil
		case 0x81: // Allocation Bitmap
			cluster := le.Uint32(buf[offset+20 : offset+24])
			length := le.Uint64(buf[offset+24 : offset+32])
			if err := fs.checkBitmapExtent(cluster, length); err != nil {
				return 0, 0, err
			}
			return cluster, length, nil
		}
	}
	return 0, 0, nil
}

// checkBitmapExtent validates a bitmap's declared location against the volume.
func (fs *exfatFS) checkBitmapExtent(cluster uint32, length uint64) error {
	if !fs.validCluster(cluster) {
		return fmt.Errorf("%w: first cluster %d outside 2..%d", errBadBitmap, cluster, uint64(fs.info.ClusterCount)+1)
	}
	need := (uint64(fs.info.ClusterCount) + 7) / 8
	if length < need {
		return fmt.Errorf("%w: length %d is shorter than the %d bytes %d clusters need", errBadBitmap, length, need, fs.info.ClusterCount)
	}
	cs := fs.info.ClusterSize()
	if length > fs.maxChainBytes() {
		return fmt.Errorf("%w: length %d exceeds the cluster heap", errBadBitmap, length)
	}
	run := (length + cs - 1) / cs
	if uint64(cluster)+run-1 > uint64(fs.info.ClusterCount)+1 {
		return fmt.Errorf("%w: %d bytes from cluster %d run past the cluster heap", errBadBitmap, length, cluster)
	}
	return nil
}

// validCluster reports whether c can name a cluster of the heap: 2 through
// ClusterCount+1 (spec 3.1.x ClusterCount, 4.1 FAT entries).
func (fs *exfatFS) validCluster(c uint32) bool {
	return c >= 2 && uint64(c) <= uint64(fs.info.ClusterCount)+1
}

// Close releases the underlying file handle.
func (fs *exfatFS) Close() error { return fs.f.Close() }

// Info returns the decoded boot-sector metadata.
func (fs *exfatFS) Info() Info { return fs.info }

// PartitionOffset returns the byte offset of the selected partition.
func (fs *exfatFS) PartitionOffset() int64 { return fs.partOffset }

// Stat returns basic metadata for the root directory or any entry at path.
func (fs *exfatFS) Stat(path string) (filesystem.Stat, error) {
	entry, _, err := fs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return filesystem.NewStat(entry.mode(), entry.size, uint64(entry.cluster)), nil
}

// ListDir lists the entries of the directory at path (any depth).
func (fs *exfatFS) ListDir(path string) ([]filesystem.DirEntry, error) {
	entry, _, err := fs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	if entry.attr&exfatAttrDir == 0 {
		return nil, fmt.Errorf("exfat: %q is not a directory", path)
	}
	buf, err := fs.readDirBuf(entry.cluster)
	if err != nil {
		return nil, err
	}
	return parseRootDirEntries(buf)
}

// ReadFile reads and returns the contents of the regular file at path.
func (fs *exfatFS) ReadFile(path string) ([]byte, error) {
	if path == "/" {
		return nil, fmt.Errorf("exfat: %q is not a regular file", path)
	}
	entry, _, err := fs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	if entry.attr&exfatAttrDir != 0 {
		return nil, fmt.Errorf("exfat: %q is not a regular file", path)
	}
	return fs.readEntryData(entry)
}

// WriteFile creates or overwrites the regular file at path with data and permission bits.
func (fs *exfatFS) WriteFile(path string, data []byte, perm os.FileMode) error {
	name, parentCluster, err := fs.getParentDir(path)
	if err != nil {
		return err
	}
	if name == "" {
		return fmt.Errorf("exfat: %q is not a regular file", path)
	}
	rootBuf, err := fs.readDirBuf(parentCluster)
	if err != nil {
		return err
	}
	// Nothing is written until the old allocation has been validated and a
	// slot for the new entry found (#52): a refusal leaves the old file alone.
	existingOff, existingSec := exfatFindEntry(rootBuf, name)
	var plan freePlan
	if existingOff >= 0 {
		stream := rootBuf[existingOff+dirEntrySize : existingOff+2*dirEntrySize]
		if binary.LittleEndian.Uint16(rootBuf[existingOff+4:existingOff+6])&uint16(exfatAttrDir) != 0 {
			return fmt.Errorf("exfat: %q is a directory", path)
		}
		plan, err = fs.planFree(binary.LittleEndian.Uint32(stream[20:24]), stream[1], binary.LittleEndian.Uint64(stream[24:32]))
		if err != nil {
			return err
		}
		exfatDeleteEntry(rootBuf, existingOff, existingSec)
	}
	nameWords := utf16.Encode([]rune(name))
	numNameEntries := (len(nameWords) + nameCharsPerEntry - 1) / nameCharsPerEntry
	freeOff := exfatFindFreeSlot(rootBuf, 2+numNameEntries)
	if freeOff < 0 {
		return fmt.Errorf("exfat: directory is full")
	}
	var firstCluster uint32
	if len(data) > 0 {
		firstCluster, err = fs.writeData(data)
		if err != nil {
			return err
		}
	}
	var attrs uint16 = 0x20 // archive
	if perm&0o200 == 0 {
		attrs |= uint16(exfatAttrReadOnly)
	}
	copy(rootBuf[freeOff:], fs.entrySet(name, attrs, firstCluster, uint64(len(data))))
	if err := fs.writeDirBuf(parentCluster, rootBuf); err != nil {
		return err
	}
	return plan.apply(fs)
}

// ReadLink always returns an error; exFAT does not support symbolic links.
func (fs *exfatFS) ReadLink(path string) (string, error) {
	return "", fmt.Errorf("exfat: %q is not a symbolic link", path)
}

// MkDir creates a new empty directory at path.
func (fs *exfatFS) MkDir(path string, perm os.FileMode) error {
	name, parentCluster, err := fs.getParentDir(path)
	if err != nil {
		return err
	}
	rootBuf, err := fs.readDirBuf(parentCluster)
	if err != nil {
		return err
	}
	if off, _ := exfatFindEntry(rootBuf, name); off >= 0 {
		return fmt.Errorf("exfat: %q already exists", path)
	}
	nameWords := utf16.Encode([]rune(name))
	numNameEntries := (len(nameWords) + nameCharsPerEntry - 1) / nameCharsPerEntry
	freeOff := exfatFindFreeSlot(rootBuf, 2+numNameEntries)
	if freeOff < 0 {
		return fmt.Errorf("exfat: directory is full")
	}
	cluster, err := fs.allocCluster()
	if err != nil {
		return err
	}
	if err := fs.setFATEntry(cluster, 0xFFFFFFFF); err != nil {
		return err
	}
	clusterBuf := make([]byte, fs.info.ClusterSize())
	clusterOff := fs.info.ClusterHeapOffsetBytes(fs.partOffset) + int64(cluster-2)*int64(fs.info.ClusterSize())
	if _, err := fs.f.WriteAt(clusterBuf, clusterOff); err != nil {
		return fmt.Errorf("exfat: write directory cluster: %w", err)
	}
	var attrs uint16 = uint16(exfatAttrDir)
	if perm&0o200 == 0 {
		attrs |= uint16(exfatAttrReadOnly)
	}
	// A directory's DataLength is its allocation, one cluster here (directories
	// do not grow): the Linux driver reads a size-0 directory as empty and
	// fsck.exfat reports "size 0, but the first cluster ..." (#35).
	copy(rootBuf[freeOff:], fs.entrySet(name, attrs, cluster, uint64(fs.info.ClusterSize())))
	return fs.writeDirBuf(parentCluster, rootBuf)
}

// DeleteFile removes the regular file at path, freeing its cluster chain.
func (fs *exfatFS) DeleteFile(path string) error {
	name, parentCluster, err := fs.getParentDir(path)
	if err != nil {
		return err
	}
	rootBuf, err := fs.readDirBuf(parentCluster)
	if err != nil {
		return err
	}
	entryOff, entrySec := exfatFindEntry(rootBuf, name)
	if entryOff < 0 {
		return fmt.Errorf("exfat: %q not found: %w", path, iofs.ErrNotExist)
	}
	attrs := binary.LittleEndian.Uint16(rootBuf[entryOff+4 : entryOff+6])
	if attrs&uint16(exfatAttrDir) != 0 {
		return fmt.Errorf("exfat: %q is a directory", path)
	}
	stream := rootBuf[entryOff+dirEntrySize : entryOff+2*dirEntrySize]
	firstCluster := binary.LittleEndian.Uint32(stream[20:24])
	if err := fs.freeEntryData(firstCluster, stream[1], binary.LittleEndian.Uint64(stream[24:32])); err != nil {
		return err
	}
	exfatDeleteEntry(rootBuf, entryOff, entrySec)
	return fs.writeDirBuf(parentCluster, rootBuf)
}

// exfatTreeNode is a directory entry seen by checkDirTree, identified by its
// first cluster.
type exfatTreeNode struct {
	cluster uint32
	dir     bool
}

// checkDirTree walks the tree under the directory at dirCluster WITHOUT
// recursion, before deleteAllContents changes anything, and refuses an image
// whose directories form a cycle (an entry naming an ancestor or the directory
// itself), a directory reachable twice, or a nesting deeper than
// safeio.MaxTreeDepth. Without it deleteAllContents recurses until the stack
// overflows, a fatal error no recover() can catch.
func (fs *exfatFS) checkDirTree(dirCluster uint32) error {
	le := binary.LittleEndian
	return safeio.PostOrder(exfatTreeNode{dirCluster, true},
		func(n exfatTreeNode) (uint64, bool) { return uint64(n.cluster), n.dir },
		func(n exfatTreeNode) ([]exfatTreeNode, error) {
			// Only directories are ever nodes, so n.cluster is a directory.
			buf, err := fs.readDirBuf(n.cluster)
			if err != nil {
				return nil, err
			}
			var kids []exfatTreeNode
			for offset := 0; offset+dirEntrySize <= len(buf); offset += dirEntrySize {
				entry := buf[offset : offset+dirEntrySize]
				if entry[0] == exfatEntryEnd {
					break
				}
				if entry[0] != exfatEntryFile {
					continue
				}
				secondaryCount := int(entry[1])
				if secondaryCount < 2 || offset+(secondaryCount+1)*dirEntrySize > len(buf) {
					continue
				}
				stream := buf[offset+dirEntrySize : offset+2*dirEntrySize]
				if stream[0] != exfatEntryStream {
					continue
				}
				attrs := le.Uint16(entry[4:6])
				cluster := le.Uint32(stream[20:24])
				if attrs&uint16(exfatAttrDir) != 0 && cluster >= 2 {
					kids = append(kids, exfatTreeNode{cluster, true})
				}
				offset += secondaryCount * dirEntrySize
			}
			return kids, nil
		},
		func(exfatTreeNode) error { return nil }, 0)
}

// deleteAllContents recursively removes all files and subdirectories inside the
// directory at dirCluster, freeing their cluster chains. The directory cluster
// itself is not freed; that is the caller's responsibility. Its recursion is
// bounded by checkDirTree, which DeleteDir runs first.
func (fs *exfatFS) deleteAllContents(dirCluster uint32) error {
	buf, err := fs.readDirBuf(dirCluster)
	if err != nil {
		return err
	}
	le := binary.LittleEndian
	for offset := 0; offset+dirEntrySize <= len(buf); offset += dirEntrySize {
		entry := buf[offset : offset+dirEntrySize]
		typ := entry[0]
		if typ == exfatEntryEnd {
			break
		}
		if typ != exfatEntryFile {
			continue
		}
		secondaryCount := int(entry[1])
		if secondaryCount < 2 || offset+(secondaryCount+1)*dirEntrySize > len(buf) {
			continue
		}
		stream := buf[offset+dirEntrySize : offset+2*dirEntrySize]
		if stream[0] != exfatEntryStream {
			continue
		}
		attrs := le.Uint16(entry[4:6])
		cluster := le.Uint32(stream[20:24])
		if attrs&uint16(exfatAttrDir) != 0 && cluster >= 2 {
			if err := fs.deleteAllContents(cluster); err != nil {
				return err
			}
		}
		if err := fs.freeEntryData(cluster, stream[1], le.Uint64(stream[24:32])); err != nil {
			return err
		}
		offset += secondaryCount * dirEntrySize
	}
	return nil
}

// DeleteDir removes the directory at path, recursively deleting any contents.
func (fs *exfatFS) DeleteDir(path string) error {
	name, parentCluster, err := fs.getParentDir(path)
	if err != nil {
		return err
	}
	rootBuf, err := fs.readDirBuf(parentCluster)
	if err != nil {
		return err
	}
	entryOff, entrySec := exfatFindEntry(rootBuf, name)
	if entryOff < 0 {
		return fmt.Errorf("exfat: %q not found: %w", path, iofs.ErrNotExist)
	}
	attrs := binary.LittleEndian.Uint16(rootBuf[entryOff+4 : entryOff+6])
	if attrs&uint16(exfatAttrDir) == 0 {
		return fmt.Errorf("exfat: %q is not a directory", path)
	}
	stream := rootBuf[entryOff+dirEntrySize : entryOff+2*dirEntrySize]
	firstCluster := binary.LittleEndian.Uint32(stream[20:24])
	if firstCluster >= 2 {
		if err := fs.checkDirTree(firstCluster); err != nil {
			return fmt.Errorf("exfat: DeleteDir %q: %w", path, err)
		}
		if err := fs.deleteAllContents(firstCluster); err != nil {
			return err
		}
		if err := fs.freeEntryData(firstCluster, stream[1], binary.LittleEndian.Uint64(stream[24:32])); err != nil {
			return err
		}
	}
	exfatDeleteEntry(rootBuf, entryOff, entrySec)
	return fs.writeDirBuf(parentCluster, rootBuf)
}

// Rename moves the entry at oldPath to newPath.
// If newPath already exists it is replaced.
func (fs *exfatFS) Rename(oldPath, newPath string) error {
	oldName, oldParentCluster, err := fs.getParentDir(oldPath)
	if err != nil {
		return err
	}
	newName, newParentCluster, err := fs.getParentDir(newPath)
	if err != nil {
		return err
	}
	if oldParentCluster == newParentCluster && strings.EqualFold(oldName, newName) {
		return nil
	}
	// Read source parent directory
	oldBuf, err := fs.readDirBuf(oldParentCluster)
	if err != nil {
		return err
	}
	oldOff, oldSec := exfatFindEntry(oldBuf, oldName)
	if oldOff < 0 {
		return fmt.Errorf("exfat: %q not found: %w", oldPath, iofs.ErrNotExist)
	}
	oldAttrs := binary.LittleEndian.Uint16(oldBuf[oldOff+4 : oldOff+6])
	oldStream := oldBuf[oldOff+dirEntrySize : oldOff+2*dirEntrySize]
	oldCluster := binary.LittleEndian.Uint32(oldStream[20:24])
	oldSize := binary.LittleEndian.Uint64(oldStream[24:32])
	oldFlags := oldStream[1]
	oldIsDir := oldAttrs&uint16(exfatAttrDir) != 0

	// A directory cannot be moved into itself or into one of its descendants.
	if oldIsDir && oldCluster >= 2 {
		if err := fs.checkNotInside(oldCluster, newParentCluster); err != nil {
			return fmt.Errorf("exfat: rename %q to %q: %w", oldPath, newPath, err)
		}
	}

	// Read destination parent directory (may be same as source)
	sameDir := newParentCluster == oldParentCluster
	var newBuf []byte
	if sameDir {
		newBuf = oldBuf
	} else {
		newBuf, err = fs.readDirBuf(newParentCluster)
		if err != nil {
			return err
		}
	}

	// Everything below up to the first write only inspects and edits the
	// in-memory directory buffers: a refusal (type mismatch, hostile target
	// chain, no free slot) leaves the volume untouched, target included.
	var plan freePlan
	newOff, newSec := exfatFindEntry(newBuf, newName)
	if newOff >= 0 {
		newAttrs := binary.LittleEndian.Uint16(newBuf[newOff+4 : newOff+6])
		newStream := newBuf[newOff+dirEntrySize : newOff+2*dirEntrySize]
		if newAttrs&uint16(exfatAttrDir) != 0 || oldIsDir {
			return fmt.Errorf("exfat: rename %q to %q: destination exists and a directory is involved", oldPath, newPath)
		}
		plan, err = fs.planFree(binary.LittleEndian.Uint32(newStream[20:24]), newStream[1], binary.LittleEndian.Uint64(newStream[24:32]))
		if err != nil {
			return err
		}
		exfatDeleteEntry(newBuf, newOff, newSec)
		if sameDir {
			// The deletion only marks entries unused, so offsets stay valid.
			oldOff, oldSec = exfatFindEntry(oldBuf, oldName)
			if oldOff < 0 {
				return fmt.Errorf("exfat: %q not found: %w", oldPath, iofs.ErrNotExist)
			}
		}
	}
	exfatDeleteEntry(oldBuf, oldOff, oldSec)
	nameWords := utf16.Encode([]rune(newName))
	numNameEntries := (len(nameWords) + nameCharsPerEntry - 1) / nameCharsPerEntry
	freeOff := exfatFindFreeSlot(newBuf, 2+numNameEntries)
	if freeOff < 0 {
		return fmt.Errorf("exfat: destination directory is full")
	}
	// The entry keeps the stream flags it had: a NoFatChain file has no FAT
	// chain, and rewriting it as a FAT-chained one would lose its data.
	copy(newBuf[freeOff:], withStreamFlags(fs.entrySet(newName, oldAttrs, oldCluster, oldSize), oldFlags))
	if !sameDir {
		if err := fs.writeDirBuf(newParentCluster, newBuf); err != nil {
			return err
		}
	}
	if err := fs.writeDirBuf(oldParentCluster, oldBuf); err != nil {
		return err
	}
	return plan.apply(fs)
}

// withStreamFlags sets the GeneralSecondaryFlags of the stream extension of an
// entry set and refreshes its checksum.
func withStreamFlags(set []byte, flags uint8) []byte {
	set[dirEntrySize+1] = flags
	binary.LittleEndian.PutUint16(set[2:4], exfatEntrySetChecksum(set))
	return set
}

// checkNotInside refuses a move of the directory at dir into itself or any
// directory below it. The walk is iterative and bounded by the heap size.
func (fs *exfatFS) checkNotInside(dir, target uint32) error {
	if dir == target {
		return fmt.Errorf("a directory cannot be moved into itself")
	}
	le := binary.LittleEndian
	seen := map[uint32]bool{dir: true}
	stack := []uint32{dir}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		buf, err := fs.readDirBuf(cur)
		if err != nil {
			return err
		}
		for off := 0; off+dirEntrySize <= len(buf); off += dirEntrySize {
			e := buf[off : off+dirEntrySize]
			if e[0] == exfatEntryEnd {
				break
			}
			if e[0] != exfatEntryFile {
				continue
			}
			n := int(e[1])
			if n < 2 || off+(n+1)*dirEntrySize > len(buf) {
				continue
			}
			s := buf[off+dirEntrySize : off+2*dirEntrySize]
			if s[0] == exfatEntryStream && le.Uint16(e[4:6])&uint16(exfatAttrDir) != 0 {
				c := le.Uint32(s[20:24])
				if c >= 2 && !seen[c] {
					if c == target {
						return fmt.Errorf("a directory cannot be moved into its own subtree")
					}
					if uint64(len(seen)) > uint64(fs.info.ClusterCount) {
						return fmt.Errorf("directory tree larger than the cluster heap")
					}
					seen[c] = true
					stack = append(stack, c)
				}
			}
			off += n * dirEntrySize
		}
	}
	return nil
}

// readInfo decodes the boot sector and cross-checks the geometry it claims
// (spec 3.1.x): every region it names must exist, fit its neighbours, and fit
// the volume. The FAT write path and the cluster arithmetic all trust these
// numbers.
func readInfo(r io.ReaderAt, partOffset int64) (Info, error) {
	info, err := readInfoUnchecked(r, partOffset)
	if err != nil {
		return Info{}, err
	}
	return info, info.checkGeometry()
}

func (i Info) checkGeometry() error {
	bps := uint64(1) << i.BytesPerSectorShift
	if i.ClusterCount > 0xFFFFFFFF-10 {
		return fmt.Errorf("exfat: cluster count %d exceeds the format limit", i.ClusterCount)
	}
	if uint64(i.FATLength)*bps < (uint64(i.ClusterCount)+2)*4 {
		return fmt.Errorf("exfat: FAT of %d sectors cannot hold %d clusters", i.FATLength, i.ClusterCount)
	}
	if uint64(i.FATOffset)+uint64(i.FATLength)*uint64(i.NumberOfFATs) > uint64(i.ClusterHeapOffset) {
		return fmt.Errorf("exfat: FAT region overlaps the cluster heap")
	}
	spc := uint64(1) << i.SectorsPerClusterShift
	if uint64(i.ClusterHeapOffset)+uint64(i.ClusterCount)*spc > i.VolumeLength {
		return fmt.Errorf("exfat: cluster heap runs past the end of the volume")
	}
	return nil
}

// readInfoUnchecked decodes the boot sector's fields without the geometry
// cross-check; tests of the secondary bounds use it to build a volume whose
// claims exceed its image.
func readInfoUnchecked(r io.ReaderAt, partOffset int64) (Info, error) {
	buf := make([]byte, sectorSize)
	if _, err := r.ReadAt(buf, partOffset); err != nil {
		return Info{}, fmt.Errorf("exfat: read boot sector: %w", err)
	}
	if buf[510] != 0x55 || buf[511] != 0xAA {
		return Info{}, fmt.Errorf("exfat: invalid boot sector signature")
	}
	if string(buf[3:11]) != "EXFAT   " {
		return Info{}, fmt.Errorf("exfat: invalid filesystem name %q", string(buf[3:11]))
	}

	le := binary.LittleEndian
	volumeLength := le.Uint64(buf[72:])
	if volumeLength == 0 {
		return Info{}, fmt.Errorf("exfat: volume length is zero")
	}
	fatOffset := le.Uint32(buf[80:])
	if fatOffset == 0 {
		return Info{}, fmt.Errorf("exfat: FAT offset is zero")
	}
	fatLength := le.Uint32(buf[84:])
	if fatLength == 0 {
		return Info{}, fmt.Errorf("exfat: FAT length is zero")
	}
	clusterHeapOffset := le.Uint32(buf[88:])
	if clusterHeapOffset == 0 {
		return Info{}, fmt.Errorf("exfat: cluster heap offset is zero")
	}
	clusterCount := le.Uint32(buf[92:])
	if clusterCount == 0 {
		return Info{}, fmt.Errorf("exfat: cluster count is zero")
	}
	rootDirectoryCluster := le.Uint32(buf[96:])
	if rootDirectoryCluster < 2 || rootDirectoryCluster > clusterCount+1 {
		return Info{}, fmt.Errorf("exfat: invalid root directory cluster %d", rootDirectoryCluster)
	}
	bytesPerSectorShift := buf[108]
	if bytesPerSectorShift < 9 || bytesPerSectorShift > 12 {
		return Info{}, fmt.Errorf("exfat: invalid bytes-per-sector shift %d", bytesPerSectorShift)
	}
	sectorsPerClusterShift := buf[109]
	if sectorsPerClusterShift > 25-bytesPerSectorShift {
		return Info{}, fmt.Errorf("exfat: invalid sectors-per-cluster shift %d", sectorsPerClusterShift)
	}
	numberOfFATs := buf[110]
	if numberOfFATs == 0 {
		return Info{}, fmt.Errorf("exfat: FAT count is zero")
	}

	return Info{
		PartitionStartSector:   le.Uint64(buf[64:]),
		VolumeLength:           volumeLength,
		FATOffset:              fatOffset,
		FATLength:              fatLength,
		ClusterHeapOffset:      clusterHeapOffset,
		ClusterCount:           clusterCount,
		RootDirectoryCluster:   rootDirectoryCluster,
		VolumeSerialNumber:     le.Uint32(buf[100:]),
		FileSystemRevision:     le.Uint16(buf[104:]),
		VolumeFlags:            le.Uint16(buf[106:]),
		BytesPerSectorShift:    bytesPerSectorShift,
		SectorsPerClusterShift: sectorsPerClusterShift,
		NumberOfFATs:           numberOfFATs,
		DriveSelect:            buf[111],
		PercentInUse:           buf[112],
	}, nil
}

// readerSize reports the byte length of r when it can be discovered cheaply,
// so the hardened go-volumes/gpt parser can validate partition offsets
// against the real device extent. *os.File exposes it via Stat; bytes.Reader
// and io.SectionReader expose a Size() method. When the size cannot be
// determined we fall back to math.MaxInt64, which still lets gpt apply its
// allocation/overflow caps (MaxEntrySize, MaxPartitionEntries) — only the
// secondary "partition lies within the device" check is relaxed.
func readerSize(r io.ReaderAt) int64 {
	if s, ok := r.(interface{ Size() int64 }); ok {
		if n := s.Size(); n > 0 {
			return n
		}
	}
	if s, ok := r.(interface{ Stat() (os.FileInfo, error) }); ok {
		if fi, err := s.Stat(); err == nil && fi.Size() > 0 {
			return fi.Size()
		}
	}
	return math.MaxInt64
}

// maxDirBytes is the largest a directory can be: 8388608 directory entries of
// 32 bytes, i.e. 256 MiB (Linux fs/exfat/exfat_raw.h MAX_EXFAT_DENTRIES). The
// old bound was 256 clusters, which with 32 MiB clusters is 8 GiB.
const maxDirBytes = 8388608 * dirEntrySize

// probeSize finds the length of r by asking whether single bytes exist: an
// exponential search for the first absent power of two, then a bisection. It
// costs about 2*log2(size) one-byte reads and needs no Size or Stat method, so
// it works for any io.ReaderAt. A byte is present only when ReadAt returns it:
// a reader that reports (0, nil) past its end is absent too.
func probeSize(r io.ReaderAt) int64 {
	// Only a definite end (io.EOF, or nothing and no error) means "absent". Any
	// other error is a fault in the device, which says nothing about where the
	// image ends: count the byte as present and let the real read report it.
	has := func(off int64) bool {
		var b [1]byte
		n, err := r.ReadAt(b[:], off)
		if n == 1 {
			return true
		}
		return err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)
	}
	if !has(0) {
		return 0
	}
	hi := int64(1)
	for hi < 1<<62 && has(hi) {
		hi <<= 1
	}
	lo := hi >> 1
	for lo+1 < hi {
		mid := lo + (hi-lo)/2
		if has(mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo + 1
}

// deviceSize reports how many bytes the image behind the volume really holds:
// what bounds anything the boot sector or a directory entry merely claims.
func (fs *exfatFS) deviceSize() int64 {
	if n := readerSize(fs.f); n != math.MaxInt64 {
		return n
	}
	return probeSize(fs.f)
}

// readBacked reads n bytes at off, allocating the buffer only after proving
// that the last of them exists. n is a cluster size taken from the boot sector
// (up to 32 MiB) and make-then-ReadAt reserved it for an image of any size: a
// 512-byte file declaring 32 MiB clusters cost 64 MiB just to Open.
func readBacked(r io.ReaderAt, off, n int64) ([]byte, error) {
	if n <= 0 {
		return []byte{}, nil
	}
	if off < 0 || off > math.MaxInt64-n {
		return nil, fmt.Errorf("exfat: %d bytes at offset %d overflow", n, off)
	}
	var probe [1]byte
	if m, err := r.ReadAt(probe[:], off+n-1); m != 1 {
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, err
		}
		return nil, fmt.Errorf("exfat: %d bytes at offset %d lie past the end of the image", n, off)
	}
	buf := make([]byte, n)
	if m, err := r.ReadAt(buf, off); err != nil && m != len(buf) {
		return nil, err
	}
	return buf, nil
}

// partitionOffset locates the byte offset of the selected partition, hardened
// against malicious/corrupt partition tables via go-volumes/gpt.
//
// A bare exFAT volume is not partitioned: when the caller asks for
// auto-detection (partIndex < 0) and the image begins with a raw exFAT boot
// sector (OEM name "EXFAT   " at bytes 3..11), we short-circuit to offset 0.
// Real exFAT volumes also carry the 0x55 0xAA signature at offset 510, which
// the partition probe would otherwise misread as an MBR — yielding garbage
// start-LBA values when the MBR-equivalent bytes contain formatter noise
// (e.g. macOS newfs_exfat). This bare-volume pre-check stays the caller's
// responsibility; gpt.List itself returns ErrNoTable for such an image.
func partitionOffset(r io.ReaderAt, partIndex int) (int64, error) {
	if partIndex < 0 {
		var oem [8]byte
		if _, err := r.ReadAt(oem[:], 3); err == nil && string(oem[:]) == "EXFAT   " {
			return 0, nil
		}
	}

	size := readerSize(r)
	var part gpt.Partition
	var err error
	if partIndex >= 0 {
		part, err = gpt.ByIndex(r, size, partIndex)
	} else {
		part, err = gpt.First(r, size)
	}
	if err != nil {
		// A bare filesystem image carries no partition table; treat it as a
		// non-partitioned volume at offset 0, matching the original heuristic.
		if errors.Is(err, gpt.ErrNoTable) {
			return 0, nil
		}
		// In auto-detect mode an empty-but-present table (e.g. an exFAT
		// volume whose 0x55 0xAA signature looked like an MBR with no
		// populated entries) also degrades to the bare-volume reading at
		// offset 0, preserving the original heuristic. An explicit index
		// request still surfaces "not found".
		if partIndex < 0 && errors.Is(err, gpt.ErrNotFound) {
			return 0, nil
		}
		return 0, fmt.Errorf("exfat: partition table: %w", err)
	}
	return part.StartOffset, nil
}

func parseRootDirEntries(buf []byte) ([]filesystem.DirEntry, error) {
	metadata, err := parseRootDirMetadata(buf)
	if err != nil {
		return nil, err
	}
	entries := make([]filesystem.DirEntry, 0, len(metadata))
	for _, entry := range metadata {
		entries = append(entries, filesystem.NewDirEntry(uint64(entry.cluster), entry.name, uint8(entry.attr)))
	}
	return entries, nil
}

func parseRootDirMetadata(buf []byte) ([]rootDirEntry, error) {
	entries := make([]rootDirEntry, 0)
	le := binary.LittleEndian
	for offset := 0; offset+dirEntrySize <= len(buf); offset += dirEntrySize {
		entry := buf[offset : offset+dirEntrySize]
		typ := entry[0]
		if typ == exfatEntryEnd {
			return entries, nil
		}
		if typ != exfatEntryFile {
			continue
		}
		secondaryCount := int(entry[1])
		if secondaryCount < 2 || offset+(secondaryCount+1)*dirEntrySize > len(buf) {
			return nil, fmt.Errorf("exfat: truncated file entry set")
		}
		stream := buf[offset+dirEntrySize : offset+2*dirEntrySize]
		if stream[0] != exfatEntryStream {
			return nil, fmt.Errorf("exfat: file entry missing stream extension")
		}
		nameLen := int(stream[3])
		nameWords := make([]uint16, 0, secondaryCount*nameCharsPerEntry)
		for index := 2; index <= secondaryCount; index++ {
			nameEntry := buf[offset+index*dirEntrySize : offset+(index+1)*dirEntrySize]
			if nameEntry[0] != exfatEntryName {
				return nil, fmt.Errorf("exfat: file entry missing filename entry")
			}
			for charOffset := 2; charOffset < dirEntrySize; charOffset += 2 {
				nameWords = append(nameWords, le.Uint16(nameEntry[charOffset:charOffset+2]))
			}
		}
		if nameLen > len(nameWords) {
			return nil, fmt.Errorf("exfat: filename length exceeds entry set")
		}
		attrs := le.Uint16(entry[4:6])
		firstCluster := le.Uint32(stream[20:24])
		dataLength := le.Uint64(stream[24:32])
		name := string(utf16.Decode(nameWords[:nameLen]))
		re := rootDirEntry{name: name, attr: attrs, cluster: firstCluster, size: dataLength, flags: stream[1]}
		copy(re.times[:], entry[8:25])
		entries = append(entries, re)
		offset += secondaryCount * dirEntrySize
	}
	return entries, nil
}

func (entry rootDirEntry) mode() uint16 {
	if entry.attr&exfatAttrDir != 0 {
		if entry.attr&exfatAttrReadOnly != 0 {
			return exfatModeDirRO
		}
		return exfatModeDir
	}
	if entry.attr&exfatAttrReadOnly != 0 {
		return exfatModeFileRO
	}
	return exfatModeFile
}

func rootPathName(path string, prefix string) (string, error) {
	if !strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("%s: unsupported path %q", prefix, path)
	}
	name := strings.TrimPrefix(path, "/")
	if name == "" {
		return "", nil
	}
	if strings.Contains(name, "/") {
		return "", fmt.Errorf("%s: nested paths are not supported %q", prefix, path)
	}
	return name, nil
}

// pathComponents splits a path like "/a/b/c" into ["a", "b", "c"].
func pathComponents(path string) []string {
	path = strings.TrimPrefix(path, "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

// readDirBuf reads the full cluster chain belonging to the directory at startCluster.
func (fs *exfatFS) readDirBuf(startCluster uint32) ([]byte, error) {
	const maxDirClusters = 256
	maxBytes := uint64(maxDirClusters) * fs.info.ClusterSize()
	if maxBytes > maxDirBytes {
		maxBytes = maxDirBytes
	}
	return fs.readClusterChain(startCluster, maxBytes)
}

// writeDirBuf writes buf back to the cluster chain starting at startCluster.
func (fs *exfatFS) writeDirBuf(startCluster uint32, buf []byte) error {
	fs.entries.drop()
	defer fs.entries.drop()
	clusterSize := int64(fs.info.ClusterSize())
	dataBase := fs.info.ClusterHeapOffsetBytes(fs.partOffset)
	fatBase := fs.info.FATOffsetBytes(fs.partOffset)
	// Bound the walk to ClusterCount+1 iterations and reject a cyclic /
	// self-referential chain, so a corrupt directory FAT cannot make
	// writeDirBuf loop forever (finding C1).
	guard := safeio.NewLoopGuard(int(fs.info.ClusterCount) + 1)
	var seen safeio.VisitSet
	cluster := startCluster
	for pos := 0; pos < len(buf); pos += int(clusterSize) {
		if cluster < 2 || cluster >= 0xFFFFFFF7 {
			return fmt.Errorf("exfat: directory chain from %d: invalid cluster %d", startCluster, cluster)
		}
		if !fs.validCluster(cluster) {
			return fmt.Errorf("exfat: directory chain from %d: cluster %d is outside the cluster heap (2..%d)", startCluster, cluster, uint64(fs.info.ClusterCount)+1)
		}
		if err := guard.Next(); err != nil {
			return fmt.Errorf("exfat: directory chain from %d: %w", startCluster, err)
		}
		if err := seen.Check(uint64(cluster)); err != nil {
			return fmt.Errorf("exfat: directory chain from %d: %w", startCluster, err)
		}
		off := dataBase + int64(cluster-2)*clusterSize
		end := pos + int(clusterSize)
		if end > len(buf) {
			end = len(buf)
		}
		padded := make([]byte, clusterSize)
		copy(padded, buf[pos:end])
		if _, err := fs.f.WriteAt(padded, off); err != nil {
			return fmt.Errorf("exfat: write directory cluster %d: %w", cluster, err)
		}
		if end >= len(buf) {
			break
		}
		var next [4]byte
		if _, err := fs.f.ReadAt(next[:], fatBase+int64(cluster)*4); err != nil {
			return fmt.Errorf("exfat: read FAT entry for cluster %d: %w", cluster, err)
		}
		cluster = binary.LittleEndian.Uint32(next[:])
	}
	return nil
}

// resolvePath resolves an absolute path and returns (entry, parentCluster, error).
// For "/" it returns a synthesised root entry.
func (fs *exfatFS) resolvePath(path string) (rootDirEntry, uint32, error) {
	if !strings.HasPrefix(path, "/") {
		return rootDirEntry{}, 0, fmt.Errorf("exfat: unsupported path %q", path)
	}
	parts := pathComponents(path)
	if len(parts) == 0 {
		return rootDirEntry{cluster: fs.info.RootDirectoryCluster, attr: exfatAttrDir, size: fs.info.ClusterSize()}, 0, nil
	}
	curCluster := fs.info.RootDirectoryCluster
	var result rootDirEntry
	var parentCluster uint32
	for i, name := range parts {
		entries, err := fs.dirEntries(curCluster)
		if err != nil {
			return rootDirEntry{}, 0, err
		}
		found := false
		for _, e := range entries {
			if strings.EqualFold(e.name, name) {
				if i < len(parts)-1 && e.attr&exfatAttrDir == 0 {
					return rootDirEntry{}, 0, fmt.Errorf("exfat: %q is not a directory", name)
				}
				parentCluster = curCluster
				result = e
				curCluster = e.cluster
				found = true
				break
			}
		}
		if !found {
			return rootDirEntry{}, 0, fmt.Errorf("exfat: %q not found: %w", path, iofs.ErrNotExist)
		}
	}
	return result, parentCluster, nil
}

// getParentDir returns the name of the last path component and the cluster of its parent directory.
func (fs *exfatFS) getParentDir(path string) (name string, parentCluster uint32, err error) {
	parts := pathComponents(path)
	if len(parts) == 0 {
		return "", 0, fmt.Errorf("exfat: invalid path %q", path)
	}
	if !strings.HasPrefix(path, "/") {
		return "", 0, fmt.Errorf("exfat: unsupported path %q", path)
	}
	name = parts[len(parts)-1]
	if len(parts) == 1 {
		return name, fs.info.RootDirectoryCluster, nil
	}
	parent, _, err := fs.resolvePath("/" + strings.Join(parts[:len(parts)-1], "/"))
	if err != nil {
		return "", 0, err
	}
	if parent.attr&exfatAttrDir == 0 {
		return "", 0, fmt.Errorf("exfat: parent of %q is not a directory", path)
	}
	return name, parent.cluster, nil
}

// maxChainBytes returns the absolute upper bound on the number of bytes any
// cluster chain in this volume can occupy: every cluster present in the heap,
// each ClusterSize bytes. It is the ceiling used to reject an attacker
// dataLength (e.g. 2^63) before it reaches make([]byte, …) — a corrupt image
// can never legitimately address more data than the heap can hold. The
// product is computed in uint64; ClusterCount is a uint32 and ClusterSize is
// bounded by the boot-sector shift validation (≤ 32 MiB), so it cannot wrap.
func (fs *exfatFS) maxChainBytes() uint64 {
	return uint64(fs.info.ClusterCount) * fs.info.ClusterSize()
}

// readClusterChain follows the FAT chain starting at start and returns up to
// size bytes. It is hardened against malicious/corrupt images:
//
//   - the requested size is clamped to the heap capacity (maxChainBytes) and
//     the size is compared with it (no allocation), so an
//     attacker dataLength such as 2^63 yields a bounded allocation, not OOM
//     (finding C2);
//   - a safeio.VisitSet rejects a self-referential or cyclic FAT chain, and a
//     safeio.LoopGuard sized to ClusterCount caps the walk, so a malformed
//     chain terminates with an error instead of looping forever / OOMing
//     (finding C1);
//   - the walk stops as soon as len(buf) >= size, so only the requested
//     prefix is materialised.
func (fs *exfatFS) readClusterChain(start uint32, size uint64) ([]byte, error) {
	if start == 0 {
		return []byte{}, nil
	}
	clusterSize := int64(fs.info.ClusterSize())
	fatBase := fs.info.FATOffsetBytes(fs.partOffset)
	dataBase := fs.info.ClusterHeapOffsetBytes(fs.partOffset)

	// Bound the caller-/attacker-supplied size against what the heap can
	// actually hold. maxChainBytes is ClusterCount (uint32) × ClusterSize
	// (≤ 32 MiB), so it is always well below 2^63 and fits in int64.
	// A size above that cap (e.g. an attacker dataLength of 2^63) is clamped
	// to it and the walk continues rather than fails, since a short read is
	// the correct outcome for an over-long declared length. The buffer starts
	// empty and grows incrementally as clusters are appended, so no single
	// huge allocation is ever made (finding C2).
	// The clamp is a comparison. It used to be safeio.MakeBytes, which
	// ALLOCATES and zeroes `size` bytes just to learn whether they fit: every
	// path component of every Stat/ReadFile paid for a maxDirBytes buffer it
	// threw away, 80% of a metadata walk (#39).
	capBytes := fs.maxChainBytes()
	if size > capBytes {
		size = capBytes
	}
	buf := make([]byte, 0)

	// VisitSet rejects a chain that revisits any cluster (a cycle). Because
	// the walk appends one cluster (clusterSize bytes) per iteration and size
	// is clamped to ClusterCount*ClusterSize, the loop terminates after at
	// most ClusterCount iterations even on a maximal acyclic chain, so the
	// visited set can hold at most ClusterCount entries — bounded memory, no
	// separate LoopGuard needed here.
	var seen safeio.VisitSet
	cluster := start
	for {
		if cluster < 2 || cluster >= 0xFFFFFFF7 {
			break
		}
		if uint64(len(buf)) >= size {
			break
		}
		if !fs.validCluster(cluster) {
			return nil, fmt.Errorf("exfat: cluster chain from %d: cluster %d is outside the cluster heap (2..%d)", start, cluster, uint64(fs.info.ClusterCount)+1)
		}
		if err := seen.Check(uint64(cluster)); err != nil {
			return nil, fmt.Errorf("exfat: cluster chain from %d: %w", start, err)
		}
		off := dataBase + int64(cluster-2)*clusterSize
		clusterBuf, err := readBacked(fs.f, off, clusterSize)
		if err != nil {
			return nil, fmt.Errorf("exfat: read cluster %d: %w", cluster, err)
		}
		buf = append(buf, clusterBuf...)
		var nextEntry [4]byte
		if _, err := fs.f.ReadAt(nextEntry[:], fatBase+int64(cluster)*4); err != nil {
			return nil, fmt.Errorf("exfat: read FAT entry for cluster %d: %w", cluster, err)
		}
		next := binary.LittleEndian.Uint32(nextEntry[:])
		if next >= 0xFFFFFFF8 {
			break
		}
		cluster = next
	}
	if uint64(len(buf)) > size {
		buf = buf[:size]
	}
	return buf, nil
}

// readEntryData returns the contents of the regular file described by entry,
// addressing its clusters the way the entry itself says they are laid out.
//
// exFAT has TWO ways to own an allocation, and only one of them is a FAT chain.
// A Stream Extension entry may set NoFatChain (GeneralSecondaryFlags bit 1) to
// declare that its clusters are CONSECUTIVE and that the FAT holds nothing for
// them — the entries for those clusters read as zero, exactly like free space.
// Walking the FAT for such a file therefore stops after its FIRST cluster and
// silently returns a truncated file; that is not a hypothetical, it is what the
// canonical formatters do (every file in this package's own newfs_exfat fixture
// has NoFatChain set), and it only stays invisible while such files fit in one
// cluster.
//
// Splitting the decision here — rather than inside readClusterChain — keeps the
// hardened chain walk exactly as it was for everything that really is a chain,
// and gives the contiguous case a walk that needs no FAT reads at all.
func (fs *exfatFS) readEntryData(entry rootDirEntry) ([]byte, error) {
	if entry.flags&exfatFlagNoFatChain == 0 {
		return fs.readClusterChain(entry.cluster, entry.size)
	}
	return fs.readContiguousRun(entry.cluster, entry.size)
}

// readContiguousRun reads up to size bytes from the consecutive cluster run
// starting at start. It is the NoFatChain counterpart of readClusterChain and
// is bounded the same way: contiguousClusters clamps an attacker-controlled
// dataLength to the heap's real capacity AND to the clusters that actually
// exist past start, so a forged entry yields a short read rather than an
// enormous allocation or a read outside the image.
func (fs *exfatFS) readContiguousRun(start uint32, size uint64) ([]byte, error) {
	clusters, covered := fs.contiguousClusters(start, size)
	clusterSize := int64(fs.info.ClusterSize())
	dataBase := fs.info.ClusterHeapOffsetBytes(fs.partOffset)
	buf := make([]byte, 0, covered)
	for _, c := range clusters {
		clusterBuf, err := readBacked(fs.f, dataBase+int64(c-2)*clusterSize, clusterSize)
		if err != nil {
			return nil, fmt.Errorf("exfat: read cluster %d: %w", c, err)
		}
		buf = append(buf, clusterBuf...)
	}
	if int64(len(buf)) > covered {
		buf = buf[:covered]
	}
	return buf, nil
}

// contiguousClusters returns the cluster numbers of a NoFatChain run holding
// up to size bytes from start, plus the number of bytes they address.
//
// There is no chain to walk and therefore no cycle to guard against, but the
// declared length is still attacker-controlled, so it is clamped twice: to the
// heap's total capacity, and to the clusters that exist between start and the
// last cluster the heap has. Both clamps shorten the file, which is the same
// outcome the chain walk produces for a chain that ends early — a truncated
// image reads short instead of inventing bytes.
func (fs *exfatFS) contiguousClusters(start uint32, size uint64) ([]uint32, int64) {
	lastCluster := uint64(fs.info.ClusterCount) + 1
	if start < 2 || uint64(start) > lastCluster {
		return nil, 0
	}
	clusterSize := uint64(fs.info.ClusterSize())
	if capBytes := fs.maxChainBytes(); size > capBytes {
		size = capBytes
	}
	if avail := (lastCluster - uint64(start) + 1) * clusterSize; size > avail {
		size = avail
	}
	// The declared run is a claim; the image is what can back it. Without this
	// a boot sector declaring 2^32 clusters and a NoFatChain entry declaring
	// them all turned two small structures into make([]uint32, 2^31) -- 8 GiB
	// for the cluster list, and a TiB-sized result buffer behind it.
	dataBase := fs.info.ClusterHeapOffsetBytes(fs.partOffset)
	first := dataBase + int64(start-2)*int64(clusterSize)
	if present := fs.deviceSize() - first; present <= 0 {
		return nil, 0
	} else if uint64(present) < size {
		size = uint64(present)
	}
	n := (size + clusterSize - 1) / clusterSize
	clusters := make([]uint32, n)
	for i := range clusters {
		clusters[i] = start + uint32(i)
	}
	return clusters, int64(size)
}

// writeData allocates FAT clusters, writes data into them, and returns the first cluster.
func (fs *exfatFS) writeData(data []byte) (uint32, error) {
	clusterSize := int64(fs.info.ClusterSize())
	numClusters := (int64(len(data)) + clusterSize - 1) / clusterSize
	allocated := make([]uint32, numClusters)
	for i := range allocated {
		c, err := fs.allocCluster()
		if err != nil {
			for _, ac := range allocated[:i] {
				_ = fs.setFATEntry(ac, 0)
				_ = fs.setBitmapBit(ac, false)
			}
			return 0, err
		}
		if err := fs.setFATEntry(c, 0xFFFFFFFF); err != nil {
			return 0, err
		}
		allocated[i] = c
	}
	for i := 0; i < len(allocated)-1; i++ {
		if err := fs.setFATEntry(allocated[i], allocated[i+1]); err != nil {
			return 0, err
		}
	}
	dataBase := fs.info.ClusterHeapOffsetBytes(fs.partOffset)
	for i, c := range allocated {
		off := dataBase + int64(c-2)*clusterSize
		start := int64(i) * clusterSize
		end := start + clusterSize
		if end > int64(len(data)) {
			clusterBuf := make([]byte, clusterSize)
			copy(clusterBuf, data[start:])
			if _, err := fs.f.WriteAt(clusterBuf, off); err != nil {
				return 0, fmt.Errorf("exfat: write cluster %d: %w", c, err)
			}
		} else {
			if _, err := fs.f.WriteAt(data[start:end], off); err != nil {
				return 0, fmt.Errorf("exfat: write cluster %d: %w", c, err)
			}
		}
	}
	return allocated[0], nil
}

// allocCluster returns one free cluster number (≥ 2), marked as allocated in
// the Allocation Bitmap when the volume has one.
//
// It used to scan the FAT itself, four bytes per candidate cluster, restarting
// from cluster 2 on every call: allocating k clusters cost O(k · clusterCount)
// reads. It now delegates to allocClusterRun, which reads a page of FAT at a
// time — and, decisively, consults the Allocation Bitmap as well. On exFAT the
// bitmap is the authority on what is free; a NoFatChain file's FAT entries are
// ZERO, so a FAT-only scan happily hands out clusters that a canonical
// formatter's files are sitting in. Every file in the newfs_exfat fixture is
// NoFatChain, so that was not a theoretical corruption.
func (fs *exfatFS) allocCluster() (uint32, error) {
	run, err := fs.allocClusterRun(1)
	if err != nil {
		return 0, err
	}
	if err := fs.setBitmapBit(run[0], true); err != nil {
		return 0, err
	}
	return run[0], nil
}

// setBitmapBit toggles the bitmap bit corresponding to cluster c. The
// bitmap stores one bit per cluster starting at cluster 2 (so bit 0 is
// cluster 2, bit 1 is cluster 3, …). Silently noop when no bitmap was
// found at Open time, when c is out of range, or when c falls past the
// recorded bitmap length.
func (fs *exfatFS) setBitmapBit(c uint32, allocated bool) error {
	if fs.bitmapErr != nil {
		return fs.bitmapErr
	}
	if fs.bitmapCluster < 2 || c < 2 {
		return nil
	}
	if !fs.validCluster(c) {
		return fmt.Errorf("exfat: cluster %d is outside the cluster heap (2..%d)", c, uint64(fs.info.ClusterCount)+1)
	}
	bitIndex := uint64(c - 2)
	byteIndex := bitIndex / 8
	if byteIndex >= fs.bitmapLength {
		return nil
	}
	mask := byte(1 << (bitIndex % 8))
	dataBase := fs.info.ClusterHeapOffsetBytes(fs.partOffset)
	off := dataBase + int64(fs.bitmapCluster-2)*int64(fs.info.ClusterSize()) + int64(byteIndex)
	var current [1]byte
	if _, err := fs.f.ReadAt(current[:], off); err != nil {
		return fmt.Errorf("exfat: read allocation bitmap byte %d: %w", byteIndex, err)
	}
	if allocated {
		current[0] |= mask
	} else {
		current[0] &^= mask
	}
	if _, err := fs.f.WriteAt(current[:], off); err != nil {
		return fmt.Errorf("exfat: write allocation bitmap byte %d: %w", byteIndex, err)
	}
	return nil
}

// setFATEntry writes a 32-bit FAT entry for cluster.
func (fs *exfatFS) setFATEntry(cluster uint32, value uint32) error {
	// The FAT holds ClusterCount+2 entries (readInfo checks it fits); a cluster
	// number read from a directory entry or from the FAT itself is untrusted
	// and must not address anything past them.
	if !fs.validCluster(cluster) {
		return fmt.Errorf("exfat: FAT entry for cluster %d is outside the FAT (clusters 2..%d)", cluster, uint64(fs.info.ClusterCount)+1)
	}
	fatBase := fs.info.FATOffsetBytes(fs.partOffset)
	off := fatBase + int64(cluster)*4
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], value)
	if _, err := fs.f.WriteAt(buf[:], off); err != nil {
		return fmt.Errorf("exfat: write FAT entry for cluster %d: %w", cluster, err)
	}
	return nil
}

// freeChain marks every cluster in the FAT chain starting at start as free,
// and (when a bitmap is present) clears their bitmap bits to keep the FAT
// and Allocation Bitmap in sync.
//
// The chain is walked and validated in full BEFORE anything is written: a
// chain that leaves the heap, loops or runs too long is refused with the
// volume untouched, instead of half of it having been freed first.
func (fs *exfatFS) freeChain(start uint32) error {
	return fs.freeEntryData(start, 0, 0)
}

// freeEntryData frees the allocation a directory entry owns, addressing it the
// way the entry says it is laid out (spec 6.3.4.2 NoFatChain): a NoFatChain
// entry owns the consecutive run of ceil(size/ClusterSize) clusters from
// start, its FAT entries are not meaningful, and walking the FAT for it frees
// only the first cluster and leaks the rest. Anything else is a FAT chain.
func (fs *exfatFS) freeEntryData(start uint32, flags uint8, size uint64) error {
	plan, err := fs.planFree(start, flags, size)
	if err != nil {
		return err
	}
	return plan.apply(fs)
}

// freePlan is a validated list of clusters to release. Building it reads the
// volume and writes nothing, so a caller can refuse a hostile entry before it
// has changed anything, and release the old allocation only once the new one
// is safely in place.
type freePlan struct {
	clusters []uint32
	clearFAT bool
}

func (p freePlan) apply(fs *exfatFS) error {
	if len(p.clusters) == 0 {
		return nil
	}
	fs.entries.drop()
	return fs.freeClusters(p.clusters, p.clearFAT)
}

// planFree validates the allocation a directory entry owns (see
// freeEntryData) and returns what freeing it would release.
func (fs *exfatFS) planFree(start uint32, flags uint8, size uint64) (freePlan, error) {
	if start < 2 {
		return freePlan{}, nil
	}
	if fs.bitmapErr != nil {
		return freePlan{}, fs.bitmapErr
	}
	if flags&exfatFlagNoFatChain == 0 {
		chain, err := fs.chainOf(start)
		return freePlan{clusters: chain, clearFAT: true}, err
	}
	if !fs.validCluster(start) {
		return freePlan{}, fmt.Errorf("exfat: free run from cluster %d: outside the cluster heap (2..%d)", start, uint64(fs.info.ClusterCount)+1)
	}
	cs := fs.info.ClusterSize()
	n := size / cs
	if size%cs != 0 {
		n++
	}
	if n == 0 {
		n = 1 // an allocation-possible entry owns at least its first cluster
	}
	if uint64(start)+n-1 > uint64(fs.info.ClusterCount)+1 {
		return freePlan{}, fmt.Errorf("exfat: free run of %d clusters from %d runs past the cluster heap", n, start)
	}
	run := make([]uint32, n)
	for i := range run {
		run[i] = start + uint32(i)
	}
	return freePlan{clusters: run}, nil
}

// chainOf follows the FAT from start and returns every cluster of the chain,
// refusing a cluster outside the heap, a cycle, or a chain longer than the
// heap (finding C1). A chain that ends on a free or reserved entry ends there,
// as it always did.
func (fs *exfatFS) chainOf(start uint32) ([]uint32, error) {
	fatBase := fs.info.FATOffsetBytes(fs.partOffset)
	guard := safeio.NewLoopGuard(int(fs.info.ClusterCount) + 1)
	var seen safeio.VisitSet
	var chain []uint32
	cluster := start
	for cluster >= 2 && cluster < 0xFFFFFFF7 {
		if !fs.validCluster(cluster) {
			return nil, fmt.Errorf("exfat: free chain from %d: cluster %d is outside the cluster heap (2..%d)", start, cluster, uint64(fs.info.ClusterCount)+1)
		}
		if err := guard.Next(); err != nil {
			return nil, fmt.Errorf("exfat: free chain from %d: %w", start, err)
		}
		if err := seen.Check(uint64(cluster)); err != nil {
			return nil, fmt.Errorf("exfat: free chain from %d: %w", start, err)
		}
		chain = append(chain, cluster)
		var next [4]byte
		if _, err := fs.f.ReadAt(next[:], fatBase+int64(cluster)*4); err != nil {
			return nil, fmt.Errorf("exfat: read FAT entry for cluster %d: %w", cluster, err)
		}
		nextCluster := binary.LittleEndian.Uint32(next[:])
		if nextCluster >= 0xFFFFFFF8 {
			break
		}
		cluster = nextCluster
	}
	return chain, nil
}

// freeClusters clears the bitmap bit of every cluster and, when clearFAT is
// set, its FAT entry. A NoFatChain run has no FAT entries to clear.
func (fs *exfatFS) freeClusters(clusters []uint32, clearFAT bool) error {
	for _, c := range clusters {
		if clearFAT {
			if err := fs.setFATEntry(c, 0); err != nil {
				return err
			}
		}
		if err := fs.setBitmapBit(c, false); err != nil {
			return err
		}
	}
	return nil
}

// writeRootDir writes the root directory cluster buffer back to disk.
func (fs *exfatFS) writeRootDir(buf []byte) error {
	return fs.writeDirBuf(fs.info.RootDirectoryCluster, buf)
}

// makeExFATEntrySet creates a checksummed exFAT directory entry set.
//
// The file entry's three mandatory timestamps (CreateTimestamp,
// LastModifiedTimestamp, LastAccessedTimestamp) are populated with the
// current local time encoded in the exFAT timestamp format (see
// exfatNowTimestamp). Apple's fsck_exfat rejects entries whose timestamps
// have an out-of-range Month or Day field — leaving them zero (=> month
// 0, day 0) yields an "Invalid file name in /" report.
func makeExFATEntrySet(name string, attrs uint16, cluster uint32, size uint64) []byte {
	return makeExFATEntrySetHashed(name, attrs, cluster, size, exfatNameHash(name))
}

// makeExFATEntrySetHashed is makeExFATEntrySet with the NameHash given (the
// volume's table decides it, see upcase.go).
func makeExFATEntrySetHashed(name string, attrs uint16, cluster uint32, size uint64, hash uint16) []byte {
	nameWords := utf16.Encode([]rune(name))
	numNameEntries := (len(nameWords) + nameCharsPerEntry - 1) / nameCharsPerEntry
	secondaryCount := uint8(1 + numNameEntries)
	buf := make([]byte, int(1+secondaryCount)*dirEntrySize)
	le := binary.LittleEndian

	buf[0] = exfatEntryFile
	buf[1] = secondaryCount
	le.PutUint16(buf[4:6], attrs)

	ts := exfatNowTimestamp()
	le.PutUint32(buf[8:12], ts)  // CreateTimestamp
	le.PutUint32(buf[12:16], ts) // LastModifiedTimestamp
	le.PutUint32(buf[16:20], ts) // LastAccessedTimestamp

	s := buf[dirEntrySize:]
	s[0] = exfatEntryStream
	// GeneralSecondaryFlags = AllocationPossible (bit 0). We deliberately
	// leave NoFatChain (bit 1) clear: the FAT contains the canonical chain
	// for every file we emit, so external implementations can rely on it.
	s[1] = 1
	s[3] = uint8(len(nameWords))
	le.PutUint16(s[4:6], hash)
	le.PutUint64(s[8:16], size)
	le.PutUint32(s[20:24], cluster)
	le.PutUint64(s[24:32], size)

	for i := 0; i < numNameEntries; i++ {
		n := buf[(2+i)*dirEntrySize:]
		n[0] = exfatEntryName
		start := i * nameCharsPerEntry
		end := start + nameCharsPerEntry
		if end > len(nameWords) {
			end = len(nameWords)
		}
		for j, w := range nameWords[start:end] {
			le.PutUint16(n[2+j*2:], w)
		}
	}

	le.PutUint16(buf[2:4], exfatEntrySetChecksum(buf))
	return buf
}

// exfatNowTimestamp returns the current local time encoded in the exFAT
// 32-bit timestamp format (Microsoft exFAT spec section 7.4.8):
//
//	bits 31..25 = Year   (0 = 1980, 127 = 2107)
//	bits 24..21 = Month  (1..12)
//	bits 20..16 = Day    (1..31)
//	bits 15..11 = Hour   (0..23)
//	bits 10..5  = Minute (0..59)
//	bits  4..0  = DoubleSeconds (0..29 == 0..58s)
//
// We clamp values defensively so the encoded stamp is always valid even
// when the host clock is set before 1980 or after 2107.
func exfatNowTimestamp() uint32 {
	return exfatEncodeTimestamp(timeNow())
}

// timeNow is a package-level seam so tests can pin a deterministic value.
var timeNow = func() time.Time { return time.Now() }

func exfatEncodeTimestamp(t time.Time) uint32 {
	year := t.Year()
	if year < 1980 {
		year = 1980
	} else if year > 2107 {
		year = 2107
	}
	return (uint32(year-1980) << 25) |
		(uint32(t.Month()) << 21) |
		(uint32(t.Day()) << 16) |
		(uint32(t.Hour()) << 11) |
		(uint32(t.Minute()) << 5) |
		(uint32(t.Second()) / 2)
}

// exfatEntrySetChecksum computes the checksum over all entries in an entry set.
func exfatEntrySetChecksum(entries []byte) uint16 {
	var checksum uint16
	n := len(entries) / dirEntrySize
	for i := 0; i < n; i++ {
		for j := 0; j < dirEntrySize; j++ {
			if i == 0 && (j == 2 || j == 3) {
				continue
			}
			checksum = (checksum >> 1) | (checksum << 15)
			checksum += uint16(entries[i*dirEntrySize+j])
		}
	}
	return checksum
}

// exfatFindEntry searches for an in-use file entry with the given name (case-insensitive).
// Returns (offset, secondaryCount) if found, (-1, 0) otherwise.
func exfatFindEntry(buf []byte, name string) (int, int) {
	le := binary.LittleEndian
	for offset := 0; offset+dirEntrySize <= len(buf); {
		typ := buf[offset]
		if typ == exfatEntryEnd {
			break
		}
		if typ&0x80 == 0 {
			offset += dirEntrySize
			continue
		}
		if typ != exfatEntryFile {
			offset += dirEntrySize
			continue
		}
		secondaryCount := int(buf[offset+1])
		if offset+(secondaryCount+1)*dirEntrySize > len(buf) {
			break
		}
		stream := buf[offset+dirEntrySize : offset+2*dirEntrySize]
		nameLen := int(stream[3])
		nameWords := make([]uint16, 0, nameLen)
		for i := 2; i <= secondaryCount; i++ {
			ne := buf[offset+i*dirEntrySize : offset+(i+1)*dirEntrySize]
			if ne[0] != exfatEntryName {
				break
			}
			for j := 2; j < dirEntrySize; j += 2 {
				nameWords = append(nameWords, le.Uint16(ne[j:j+2]))
			}
		}
		if len(nameWords) >= nameLen {
			entryName := string(utf16.Decode(nameWords[:nameLen]))
			if strings.EqualFold(entryName, name) {
				return offset, secondaryCount
			}
		}
		offset += (secondaryCount + 1) * dirEntrySize
	}
	return -1, 0
}

// exfatFindFreeSlot returns the offset of the first position with at least setSize
// consecutive free (0x00) entries. Returns -1 if no slot is available.
func exfatFindFreeSlot(buf []byte, setSize int) int {
	for offset := 0; offset+dirEntrySize <= len(buf); {
		typ := buf[offset]
		if typ == exfatEntryEnd {
			remaining := (len(buf) - offset) / dirEntrySize
			if remaining >= setSize {
				return offset
			}
			return -1
		}
		if typ&0x80 == 0 {
			offset += dirEntrySize
			continue
		}
		if typ == exfatEntryFile {
			secondaryCount := int(buf[offset+1])
			if offset+(secondaryCount+1)*dirEntrySize > len(buf) {
				return -1
			}
			offset += (secondaryCount + 1) * dirEntrySize
		} else {
			offset += dirEntrySize
		}
	}
	return -1
}

// exfatDeleteEntry marks the entry set beginning at offset as deleted.
func exfatDeleteEntry(buf []byte, offset int, secondaryCount int) {
	for i := 0; i <= secondaryCount; i++ {
		off := offset + i*dirEntrySize
		if off+dirEntrySize <= len(buf) {
			buf[off] &^= 0x80
		}
	}
}
