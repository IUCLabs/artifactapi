package testsupport

import (
	"bytes"
	"encoding/binary"
)

// RPMTag is a raw header entry: tag id, rpm type, value count and encoded bytes.
type RPMTag struct {
	ID, Type, Count uint32
	Data            []byte
}

// MinimalRPM builds a valid-enough RPM package in pure Go (no committed binary
// fixture, no external rpmbuild). It carries just the header tags the provider
// reads: name/version/release/arch plus a single self Provides entry, which is
// enough for cavaliergopher/rpm to parse and for repodata generation.
func MinimalRPM(name, version, release, arch string) []byte {
	return BuildRPM(name, append(NEVRATags(name, version, release, arch),
		RPMTag{1047, 8, 1, cstr(name)},         // RPMTAG_PROVIDENAME (STRING_ARRAY)
		RPMTag{1112, 4, 1, []byte{0, 0, 0, 0}}, // RPMTAG_PROVIDEFLAGS (INT32)
		RPMTag{1113, 8, 1, cstr(version)},      // RPMTAG_PROVIDEVERSION (STRING_ARRAY)
	))
}

// NEVRATags returns the name/version/release/arch header entries.
func NEVRATags(name, version, release, arch string) []RPMTag {
	return []RPMTag{
		{1000, 6, 1, cstr(name)},    // RPMTAG_NAME (STRING)
		{1001, 6, 1, cstr(version)}, // RPMTAG_VERSION
		{1002, 6, 1, cstr(release)}, // RPMTAG_RELEASE
		{1022, 6, 1, cstr(arch)},    // RPMTAG_ARCH
	}
}

// BuildRPM assembles a lead, an empty signature header and a header holding tags.
func BuildRPM(name string, tags []RPMTag) []byte {
	buildHeader := func(entries []RPMTag) []byte {
		var index, store bytes.Buffer
		for _, e := range entries {
			off := uint32(store.Len())
			for _, v := range []uint32{e.ID, e.Type, off, e.Count} {
				_ = binary.Write(&index, binary.BigEndian, v)
			}
			store.Write(e.Data)
		}
		var b bytes.Buffer
		b.Write([]byte{0x8e, 0xad, 0xe8, 0x01, 0, 0, 0, 0}) // header magic + reserved
		_ = binary.Write(&b, binary.BigEndian, uint32(len(entries)))
		_ = binary.Write(&b, binary.BigEndian, uint32(store.Len()))
		b.Write(index.Bytes())
		b.Write(store.Bytes())
		return b.Bytes()
	}

	lead := make([]byte, 96)
	copy(lead[0:4], []byte{0xed, 0xab, 0xee, 0xdb}) // lead magic
	lead[4] = 3                                     // major version
	binary.BigEndian.PutUint16(lead[8:10], 1)       // archnum
	copy(lead[10:76], name)                         // name (66 bytes, null-padded)
	binary.BigEndian.PutUint16(lead[76:78], 1)      // osnum
	binary.BigEndian.PutUint16(lead[78:80], 5)      // signature type

	var out bytes.Buffer
	out.Write(lead)
	out.Write(buildHeader(nil)) // empty signature header (16 bytes, 8-aligned)
	out.Write(buildHeader(tags))
	return out.Bytes()
}

// StringArrayTag encodes a STRING_ARRAY entry.
func StringArrayTag(id uint32, vals ...string) RPMTag {
	var b []byte
	for _, v := range vals {
		b = append(b, cstr(v)...)
	}
	return RPMTag{id, 8, uint32(len(vals)), b}
}

// IntTag encodes an INT16 (size 2), INT32 (4) or INT64 (8) array entry.
func IntTag(id uint32, size int, vals ...int64) RPMTag {
	typ := map[int]uint32{2: 3, 4: 4, 8: 5}[size]
	b := make([]byte, size*len(vals))
	for i, v := range vals {
		switch size {
		case 2:
			binary.BigEndian.PutUint16(b[i*2:], uint16(v))
		case 4:
			binary.BigEndian.PutUint32(b[i*4:], uint32(v))
		case 8:
			binary.BigEndian.PutUint64(b[i*8:], uint64(v))
		}
	}
	return RPMTag{id, typ, uint32(len(vals)), b}
}

func cstr(s string) []byte { return append([]byte(s), 0) }
