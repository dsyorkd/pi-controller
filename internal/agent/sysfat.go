package agent

import (
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"unicode/utf16"
)

// A small read-only reader for the top folder of a FAT16 or FAT32 file system, so the agent can see whether a disk's
// first partition holds the files a Raspberry Pi starts from, without mounting it or changing anything.

// errNotFAT says the partition is readable but is not a FAT16 or FAT32 file system (FAT12 is not read).
var errNotFAT = errors.New("not a FAT16 or FAT32 file system")

const (
	fatMaxChain   = 64    // clusters of the top folder that are followed
	fatMaxEntries = 16384 // directory entries that are read
	fatEndMark    = 0x0FFFFFF8
)

// fatTopNames lists the names in the top folder, long names where there are any.
func fatTopNames(r io.ReaderAt) ([]string, error) {
	bs := make([]byte, 512)
	if _, err := r.ReadAt(bs, 0); err != nil {
		return nil, err
	}
	if bs[510] != 0x55 || bs[511] != 0xAA {
		return nil, errNotFAT
	}
	bps := int64(binary.LittleEndian.Uint16(bs[11:]))
	spc := int64(bs[13])
	reserved := int64(binary.LittleEndian.Uint16(bs[14:]))
	nfats := int64(bs[16])
	rootEnt := int64(binary.LittleEndian.Uint16(bs[17:]))
	total := int64(binary.LittleEndian.Uint16(bs[19:]))
	if total == 0 {
		total = int64(binary.LittleEndian.Uint32(bs[32:]))
	}
	fatSz := int64(binary.LittleEndian.Uint16(bs[22:]))
	if fatSz == 0 {
		fatSz = int64(binary.LittleEndian.Uint32(bs[36:]))
	}
	if bps < 512 || bps > 4096 || bps&(bps-1) != 0 || spc == 0 || spc&(spc-1) != 0 || nfats == 0 || reserved == 0 || fatSz == 0 || total == 0 {
		return nil, errNotFAT
	}
	rootSectors := (rootEnt*32 + bps - 1) / bps
	data := total - (reserved + nfats*fatSz + rootSectors)
	if data <= 0 {
		return nil, errNotFAT
	}
	clusters := data / spc
	var raw []byte
	switch {
	case clusters < 4085:
		return nil, errNotFAT
	case clusters < 65525:
		if rootEnt == 0 || rootEnt > fatMaxEntries {
			return nil, errNotFAT
		}
		raw = make([]byte, rootEnt*32)
		if _, err := r.ReadAt(raw, (reserved+nfats*fatSz)*bps); err != nil {
			return nil, err
		}
	default:
		var err error
		raw, err = fat32Chain(r, bs, bps, spc, reserved, nfats, fatSz, rootSectors)
		if err != nil {
			return nil, err
		}
	}
	return parseFatDir(raw), nil
}

func fat32Chain(r io.ReaderAt, bs []byte, bps, spc, reserved, nfats, fatSz, rootSectors int64) ([]byte, error) {
	cluster := int64(binary.LittleEndian.Uint32(bs[44:]))
	dataStart := (reserved + nfats*fatSz + rootSectors) * bps
	var raw []byte
	for i := 0; i < fatMaxChain; i++ {
		if cluster < 2 || cluster >= fatEndMark {
			break
		}
		buf := make([]byte, spc*bps)
		if _, err := r.ReadAt(buf, dataStart+(cluster-2)*spc*bps); err != nil {
			return nil, err
		}
		raw = append(raw, buf...)
		next := make([]byte, 4)
		if _, err := r.ReadAt(next, reserved*bps+cluster*4); err != nil {
			return nil, err
		}
		cluster = int64(binary.LittleEndian.Uint32(next) & 0x0FFFFFFF)
	}
	return raw, nil
}

// parseFatDir reads 32-byte directory entries. A long name is made of entries marked 0x0F that come before its short
// entry, last part first; it is used only when its checksum matches the short name that follows.
func parseFatDir(raw []byte) []string {
	var names []string
	var parts map[int][]uint16
	var want byte
	for i := 0; i+32 <= len(raw) && i/32 < fatMaxEntries; i += 32 {
		e := raw[i : i+32]
		switch {
		case e[0] == 0x00:
			return names
		case e[0] == 0xE5:
			parts = nil
		case e[11] == 0x0F:
			seq := int(e[0] & 0x1F)
			if e[0]&0x40 != 0 {
				parts = map[int][]uint16{}
			}
			if parts == nil || seq == 0 {
				parts, want = nil, 0
				continue
			}
			want = e[13]
			var u []uint16
			for _, r := range [][2]int{{1, 11}, {14, 26}, {28, 32}} {
				for j := r[0]; j < r[1]; j += 2 {
					u = append(u, binary.LittleEndian.Uint16(e[j:]))
				}
			}
			parts[seq] = u
		case e[11]&0x08 != 0:
			parts = nil // the volume label
		default:
			short := shortName(e)
			if long := longName(parts, want, e); long != "" {
				short = long
			}
			parts = nil
			names = append(names, short)
		}
	}
	return names
}

func shortName(e []byte) string {
	base := strings.TrimRight(string(e[0:8]), " ")
	ext := strings.TrimRight(string(e[8:11]), " ")
	if ext != "" {
		return base + "." + ext
	}
	return base
}

func longName(parts map[int][]uint16, want byte, e []byte) string {
	if len(parts) == 0 {
		return ""
	}
	var sum byte
	for _, c := range e[0:11] {
		sum = (sum>>1 | sum<<7) + c
	}
	if sum != want {
		return ""
	}
	var u []uint16
	for n := 1; n <= len(parts); n++ {
		p, ok := parts[n]
		if !ok {
			return ""
		}
		u = append(u, p...)
	}
	for k, c := range u {
		if c == 0 {
			u = u[:k]
			break
		}
	}
	return string(utf16.Decode(u))
}
