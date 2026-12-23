package adapter

import (
	"archive/zip"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/bodgit/sevenzip"
	"github.com/nwaples/rardecode/v2"
)

var errArchive = errors.New("invalid or unsupported archive")

const missing7zCRC = "7z media requires a nonzero CRC32 checksum"

// The decoder only receives read-only descriptors. Never open a path from
// the archive or materialize its permissions, links, or directory structure.
func DecodeArchive(format, count string) error {
	n, err := strconv.Atoi(count)
	if err != nil || n < 1 || n > maxVolumes {
		return errArchive
	}
	var vols volumes
	var total int64
	for i := range n {
		f := os.NewFile(uintptr(3+i), "volume")
		if f == nil {
			return errArchive
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return errArchive
		}
		total += info.Size()
		vols = append(vols, io.NewSectionReader(f, 0, info.Size()))
	}
	d := decoder{out: os.Stdout}
	switch format {
	case ".zip":
		z, err := zip.NewReader(vols, total)
		if err != nil {
			return err
		}
		for _, f := range z.File {
			if f.Flags&1 != 0 {
				return errArchive
			}
			if err = d.entry(f.Name, f.Mode(), int64(f.UncompressedSize64), f.Open, &f.CRC32); err != nil {
				return err
			}
		}
	case ".7z":
		z, err := sevenzip.NewReader(vols, total)
		if err != nil {
			return err
		}
		for _, f := range z.File {
			// The reader reports both absent and literal zero checksums as zero.
			if !d.found && f.CRC32 == 0 && f.Mode().IsRegular() && (videoFile(f.Name) || audioFile(f.Name)) {
				fmt.Fprintln(d.out, missing7zCRC)
				return errArchive
			}
			if err = d.entry(f.Name, f.Mode(), int64(f.UncompressedSize), f.Open, &f.CRC32); err != nil {
				return err
			}
		}
	case ".rar":
		// RAR uses native volumes. Expose a private virtual filesystem with
		// predictable names, including the legacy .r00 naming scheme.
		r, err := rardecode.OpenReader("set.part01.rar", rardecode.FileSystem(vols), rardecode.MaxDictionarySize(128<<20))
		if err != nil {
			return err
		}
		defer r.Close()
		for {
			f, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil || f.Encrypted || f.HeaderEncrypted || f.LinkType != 0 || f.UnKnownSize {
				return errArchive
			}
			if err = d.entry(f.Name, f.Mode(), f.UnPackedSize, func() (io.ReadCloser, error) { return io.NopCloser(r), nil }, nil); err != nil {
				return err
			}
		}
		if len(r.Volumes()) != n {
			return errArchive
		}
	default:
		if n < 2 || (!videoFile(format) && !audioFile(format)) || total > maxExtractedBytes {
			return errArchive
		}
		if _, err = fmt.Fprintln(d.out, total, format); err != nil {
			return err
		}
		written, err := io.Copy(os.Stdout, io.NewSectionReader(vols, 0, total))
		if err != nil || written != total {
			return errArchive
		}
		return nil
	}
	if !d.found {
		return errArchive
	}
	return nil
}

type volumes []*io.SectionReader

func (v volumes) ReadAt(buf []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errArchive
	}
	read := 0
	for _, f := range v {
		if off >= f.Size() {
			off -= f.Size()
			continue
		}
		n, err := f.ReadAt(buf[read:], off)
		read += n
		if read == len(buf) {
			return read, nil
		}
		if err != io.EOF || off+int64(n) != f.Size() {
			return read, io.ErrUnexpectedEOF
		}
		off = 0
	}
	return read, io.EOF
}

type volumeFile struct{ *io.SectionReader }

func (volumeFile) Close() error               { return nil }
func (volumeFile) Stat() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

func (v volumes) Open(name string) (fs.File, error) {
	for i, f := range v {
		if name == fmt.Sprintf("set.part%02d.rar", i+1) || i > 0 && name == fmt.Sprintf("set.part01.r%02d", i-1) {
			return volumeFile{io.NewSectionReader(f, 0, f.Size())}, nil
		}
	}
	return nil, fs.ErrNotExist
}

const maxExtractedBytes int64 = 64 << 30
const maxMemberName = 1024

func validMemberName(name string) bool {
	return len(name) <= maxMemberName && fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:\x00\r\n")
}

type decoder struct {
	out     io.Writer
	found   bool
	entries int
	total   int64
}

func (d *decoder) entry(name string, mode fs.FileMode, size int64, open func() (io.ReadCloser, error), crc *uint32) error {
	d.entries++
	if mode.IsDir() {
		name = strings.TrimSuffix(name, "/")
	}
	if d.entries > 256 || !validMemberName(name) || size < 0 || size > maxExtractedBytes-d.total {
		return errArchive
	}
	d.total += size
	if mode.IsDir() {
		return nil
	}
	if !mode.IsRegular() {
		return errArchive
	}
	if !videoFile(name) && !audioFile(name) {
		return nil
	}
	if d.found || size == 0 {
		return errArchive
	}
	d.found = true
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if _, err = fmt.Fprintln(d.out, size, name); err != nil {
		return err
	}
	h := crc32.NewIEEE()
	n, err := io.Copy(io.MultiWriter(d.out, h), io.LimitReader(r, size+1))
	if err != nil || n != size || crc != nil && h.Sum32() != *crc {
		return errArchive
	}
	return nil
}
