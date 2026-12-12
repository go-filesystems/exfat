<p align="center"><img src="https://raw.githubusercontent.com/go-filesystems/brand/main/social/go-filesystems-exfat.png" alt="go-filesystems/exfat" width="720"></p>

# exfat

[![Go Reference](https://pkg.go.dev/badge/github.com/go-filesystems/exfat.svg)](https://pkg.go.dev/github.com/go-filesystems/exfat)
[![License: BSD-3-Clause](https://img.shields.io/badge/License-BSD%203--Clause-blue.svg)](https://opensource.org/licenses/BSD-3-Clause)
[![CI](https://github.com/go-filesystems/exfat/actions/workflows/ci.yml/badge.svg)](https://github.com/go-filesystems/exfat/actions/workflows/ci.yml)

Pure-Go read/write access to exFAT filesystem images — no root privileges, no external tools, no CGO.

Supports bare filesystem images and MBR/GPT partitioned disks, full directory traversal, file mutation and filesystem creation.

## Support summary

| Feature | Status | Notes |
|---|---:|---|
| Open / Close | ✅ | Supports bare images and partitioned disks |
| Format | ✅ | Creates exFAT images |
| FormatImage | ✅ | Formats any `io.ReaderAt` + `io.WriterAt` in process, no file on disk |
| ReadFile | ✅ | Full file reads supported |
| Read at an offset | ✅ | `OpenFile(path)` → `io.ReaderAt` + `Size()` (`filesystem.Opener` / `filesystem.File`) |
| Write at an offset | ✅ | `OpenFile(path)` → `io.WriterAt` + `Truncate` + `Sync` (`filesystem.WritableFile`). Writes only the bytes given; a length change materialises a `NoFatChain` run into a real FAT chain first |
| WriteFile | ✅ | Full file writes supported |
| MkDir / Delete / Rename | ✅ | Directory operations supported |
| ReadLink / Symlinks | ⚠️ No | exFAT does not support POSIX symlinks |
| Volume label | ✅ | `Label` / `SetLabel` (`filesystem.Labeller`) |
| Truncate | ✅ | `Truncate(path, newSize)` (`filesystem.Truncater`) |
| Grow / Shrink / Resize | ✅ | Format provisions FAT headroom so `Grow` doesn't immediately need relocation |
| Partitioned images | ✅ | MBR/GPT supported |

## Untrusted input

An image is attacker-controlled data. Every allocation a value in the image can
size is bounded before it happens, and a hostile image gets an error, not an
out-of-memory kill:

- a cluster buffer is allocated only after the cluster's last byte has been
  read: a 512-byte file whose boot sector declares 32 MiB clusters no longer
  costs 64 MiB to `Open`;
- a `NoFatChain` (contiguous) run is bounded by the bytes the image really
  holds, not by `ClusterCount` and the entry's `DataLength`, so two small
  claims cannot size a multi-gigabyte cluster list;
- a directory is at most 256 MiB (8388608 entries of 32 bytes, Linux
  `MAX_EXFAT_DENTRIES`), not 256 clusters of up to 32 MiB;
- an allocation bitmap larger than the image is refused;
- every FAT entry and bitmap bit written is first checked to lie inside the FAT
  or bitmap the boot sector describes, and the boot sector is cross-checked
  (FAT, cluster heap and root cluster must fit in the volume), so writes stay
  inside the FAT, bitmap and heap the boot sector describes. The boot
  sector's `VolumeLength` is not yet checked against the partition or image
  size, so on a partitioned disk an image that overstates it can still reach
  the next partition ([#62](https://github.com/go-filesystems/exfat/issues/62));
- a cluster number outside the heap is refused when a chain, a directory or a
  free list is walked, and a hostile free list is refused before any bit is
  cleared (the volume is left untouched).

`WriteFile` and `Rename` plan and validate everything before the first write,
and a refusal leaves the volume byte-identical (`Rename` also keeps the
`NoFatChain` flag, refuses a directory move into itself or its own subtree, and
refuses to replace a directory by a file, a file by a directory, or a
directory by a directory). `Truncate` validates
before it frees but still frees before it writes the new data, so a failing
disk can lose the tail; see
[#52](https://github.com/go-filesystems/exfat/issues/52).

When the reader cannot say how long it is, the length is found by probing
single bytes (about `2*log2(size)` reads).

`FuzzOpenAndWalk` drives the read surface; the regression tests are in
`bombs_test.go`.

## Judged by

The Linux kernel (6.17) and exfatprogs 1.2.2, run as root in a Tart VM by
[kerneljudge](https://github.com/go-filesystems/kerneljudge) (`kerneljudge run
--driver <clone>`; the test is `kerneljudge_test.go`, behind
`FS_KERNEL_JUDGE=1`). Each image is held to a fixed corpus (nested directories,
UTF-8 names, a sparse and a 32 MiB file, times) by `fsck.exfat -n`, a read-only
kernel mount and this reader, for images written by this driver and, in reverse,
by `mkfs.exfat` plus a kernel read-write mount: both directions are clean, with
no known defect. It found, and this release fixed,
[#34](https://github.com/go-filesystems/exfat/issues/34) (`Format` over 128 MiB:
the cluster now grows with the volume so the one-cluster bitmap fits),
[#35](https://github.com/go-filesystems/exfat/issues/35) (directories written with
length 0: the kernel saw them empty) and
[#36](https://github.com/go-filesystems/exfat/issues/36) (the name hash now follows
the volume's own Up-case Table, as the kernel and fsck.exfat compute it). Against
the kernel on one image (4000 small files, a 256 MiB file; medians of 7 rounds):
metadata walk 9882 files/s against 13197 for the kernel (it was 564 files/s, 25x
slower, before [#39](https://github.com/go-filesystems/exfat/issues/39): every
path component allocated and zeroed a directory-ceiling buffer only to bound-check
it); the sequential read figure is not a storage comparison (host-cached VM
disk), see the kerneljudge README.

## Limitations

- exFAT does not support POSIX symlinks or POSIX permissions/ACLs.
- Metadata is limited compared to POSIX filesystems (no ownership, no Unix permissions).
- Boot-region, entry-set and Up-case checksums are not verified on read.
- Only the first FAT is maintained: `VolumeDirty` is not set while writing and a
  TexFAT volume (two FATs, `ActiveFat`) gets its second FAT left stale.
- No journaling; this implementation is intended for tooling and tests, not production workloads.

## Module

```text
github.com/go-filesystems/exfat
```

## Supported operations

| Operation    | Status         |
|--------------|----------------|
| Open / Close | ✅ implemented |
| Format       | ✅ implemented |
| FormatImage  | ✅ implemented (format any `io.ReaderAt` + `io.WriterAt`, no file) |
| Stat         | ✅ implemented |
| ListDir      | ✅ implemented |
| ReadFile     | ✅ implemented |
| OpenFile     | ✅ implemented (`filesystem.Opener`) |
| WriteAt      | ✅ implemented (`filesystem.WritableFile`, on the `File`) |
| WriteFile    | ✅ implemented |
| MkDir        | ✅ implemented |
| DeleteFile   | ✅ implemented |
| DeleteDir    | ✅ implemented (recursive; the tree is checked first without recursion, and a directory cycle, a directory reachable twice or nesting deeper than `safeio.MaxTreeDepth` is refused with `safeio.ErrCycle` / `ErrTooDeep` before anything is freed) |
| Rename       | ✅ implemented |
| ReadLink     | ⚠️ stub — exFAT has no symlinks |

## API

`Open` and `Format` return the plain `filesystem.Filesystem` interface (there
is no richer exported `FS` type) — exFAT-specific extras (`Info`,
`PartitionOffset`, volume label, truncate, resize) are reached by
type-asserting to the optional interfaces from
`github.com/go-filesystems/interface`, or to the package's own `Info` getter.

### Format / Open

```go
type FormatConfig struct {
    Label              string
    VolumeSerialNumber uint32 // 0 = randomly generated
}

func Format(path string, sizeBytes int64, cfg FormatConfig) (filesystem.Filesystem, error)
func FormatImage(rw ReaderWriterAt, sizeBytes int64, cfg FormatConfig) (filesystem.Filesystem, error)
func Open(imagePath string, partIndex int) (filesystem.Filesystem, error)
```

`FormatImage` lays the same filesystem onto anything that is an `io.ReaderAt`
plus an `io.WriterAt` of at least `sizeBytes` — an encrypted volume, a buffer in
memory, a partition inside a larger image — and writes no file on disk. It
clears every region an exFAT reader interprets (boot regions, FAT, bitmap,
up-case table, root directory), so a reused buffer leaks nothing, and the result
is byte-identical to the file `Format` writes for the same size and config.
`Format` is a thin wrapper over the same code. The returned filesystem reads and
writes through `rw` and does not close it.

### Read / Write

The returned value's `Stat` / `ListDir` / `ReadFile` / `WriteFile` / `MkDir` /
`DeleteFile` / `DeleteDir` / `Rename` are exactly the
[`filesystem.Filesystem`](https://github.com/go-filesystems/interface)
contract — see that package's README for the full signatures.

### exFAT-specific extras (type-assert)

```go
// Read part of a file without materialising all of it: OpenFile resolves the
// FAT chain once (cluster numbers, not data) and then serves byte ranges, so a
// 4 KiB read out of a 4 GiB file costs 4 KiB. Required by anything that mounts
// or exports the volume.
if o, ok := fs.(filesystem.Opener); ok {
    f, err := o.OpenFile("/big.bin")
    if err != nil {
        return err
    }
    defer f.Close()
    buf := make([]byte, 4096)
    n, err := f.ReadAt(buf, 1<<30) // io.ReaderAt semantics, exactly
    _, _ = n, err
    _ = f.Size()                   // from metadata; reads nothing

    // ...and write part of one, in place. Without this a positional write can
    // only be ReadFile + splice + WriteFile: the whole file read, reallocated
    // and written back on every request, so writing a file in blocks is
    // quadratic. Measured over a real Linux kernel NFS mount, 8 MiB in 64 KiB
    // blocks took 31 s (269 kB/s) that way, against 1.5 s with this.
    if w, ok := f.(filesystem.WritableFile); ok {
        _, err = w.WriteAt(buf, 1<<30) // io.WriterAt semantics, exactly
        _ = w.Truncate(1 << 20)        // grow zero-fills; shrink frees clusters
        _ = w.Sync()                   // fsync(2) on a file-backed image, also through OpenReader(*os.File);
                                       // errors.Is(err, ErrSyncUnsupported) when the backing has no Sync (in-memory image)
    }
}
// Recorded timestamps (filesystem.TimesReader, interface v0.6.0): Btime and
// Mtime at 10 ms, Atime at 2 s, each read with its own UTC-offset byte (a
// clear OffsetValid bit reads as time.Local, as the exFAT spec says). Ctime is
// not recorded by exFAT and stays the zero Timestamp, as does any field that
// does not decode to a real date.
if tr, ok := fs.(filesystem.TimesReader); ok {
    ft, _ := tr.Times("/big.bin")
    _ = ft.Mtime.Or(time.Now())
}
// Set the access and modification times (a zero time leaves a field alone).
// Written as local wall clock with OffsetValid and the local UtcOffset (UTC
// when that offset is not a 15-minute step); mtime to 10 ms, atime to 2 s,
// both rounded down; the create time is untouched; the entry-set checksum is
// recomputed. A year outside 1980-2107 is a *TimeRangeError
// (errors.Is(err, ErrTimeOutOfRange)) and nothing is written. The driver is a
// filesystem.MetadataSetter; Chmod and Chown return ErrNotSupported (wraps
// errors.ErrUnsupported): exFAT has no mode bits or owners.
if c, ok := fs.(filesystem.MetadataSetter); ok {
    _ = c.Chtimes("/big.bin", time.Now(), time.Now())
}
if l, ok := fs.(filesystem.Labeller); ok {
    _ = l.SetLabel("MYVOL")
}
if t, ok := fs.(filesystem.Truncater); ok {
    _ = t.Truncate("/big.bin", 4096)
}
if r, ok := fs.(interface{ Resize(int64) error }); ok {
    _ = r.Resize(newSizeBytes) // also exposes Grow(int64) error / Shrink(int64) error
}
if i, ok := fs.(interface{ Info() Info }); ok {
    fmt.Println(i.Info().ClusterSize())
}
```

## Implements

This package implements the `filesystem.Filesystem` interface defined in
`github.com/go-filesystems/interface`. Callers can treat the value returned
by `Open`/`Format` as a `filesystem.Filesystem` to write generic tooling that
works across the other filesystem modules in this repository.

Example:

```go
import (
    filesystem "github.com/go-filesystems/interface"
    fsex "github.com/go-filesystems/exfat"
)

f, _ := fsex.Open("exfat.img", -1)
defer f.Close()
var fs filesystem.Filesystem = f
_, _ = fs.ReadFile("/hello.txt")
```
