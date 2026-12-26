package gobd

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This file writes ZIPs byte by byte, to give Verify what archive/zip's
// writer does not: a changed container, and the zip64 layout of Go up to
// 1.26, which wrote the exports of earlier releases.

// sparse is a file in memory that keeps only blocks that are not all zero,
// so that a ZIP above 4 GiB costs nothing.
type sparse struct {
	blocks map[int64][]byte
	size   int64
}

const sparseBlock = 1 << 16

var zeroBlock [sparseBlock]byte

func (s *sparse) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i, o := s.size/sparseBlock, s.size%sparseBlock
		k := min(int64(len(p)), sparseBlock-o)
		if !bytes.Equal(p[:k], zeroBlock[:k]) {
			if s.blocks == nil {
				s.blocks = map[int64][]byte{}
			}
			if s.blocks[i] == nil {
				s.blocks[i] = make([]byte, sparseBlock)
			}
			copy(s.blocks[i][o:], p[:k])
		}
		s.size += k
		p = p[k:]
	}
	return n, nil
}

func (s *sparse) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		if off >= s.size {
			return n, io.EOF
		}
		i, o := off/sparseBlock, off%sparseBlock
		k := int(min(int64(len(p)-n), sparseBlock-o, s.size-off))
		if b := s.blocks[i]; b != nil {
			copy(p[n:n+k], b[o:])
		} else {
			clear(p[n : n+k])
		}
		n += k
		off += int64(k)
	}
	return n, nil
}

func (s *sparse) equal(o *sparse) bool {
	return s.size == o.size && maps.EqualFunc(s.blocks, o.blocks, bytes.Equal)
}

// layoutEntry is an entry as compose writes it.
type layoutEntry struct {
	name           string
	flags, method  uint16
	time           uint32 // MS-DOS time and date
	crc            uint32
	comp, uncomp   uint64
	raw            []byte // the data; zeros follow up to comp
	local, central []byte // extra fields, without zip64
	comment        string
	creator        uint16
	attrs          uint32
	mark           [3]bool // put these in a zip64 field although they fit: uncomp, comp, offset
}

// layout is how compose writes the rest.
type layout struct {
	go126     bool         // the zip64 layout of Go up to 1.26
	zip64     bool         // zip64 end records although nothing needs them
	afterLast []byte       // after the last central record, counted in the directory's size
	gap       []byte       // between the zip64 end record and its locator
	comment   string       // of the archive
	end       func([]byte) // changes the end record
	trailing  []byte       // after the end record
}

// le puts integers in little-endian order and strings and bytes as they are
// one after the other.
func le(vals ...any) []byte {
	var b []byte
	for _, v := range vals {
		if s, ok := v.(string); ok {
			v = []byte(s)
		}
		var err error
		if b, err = binary.Append(b, binary.LittleEndian, v); err != nil {
			panic(err)
		}
	}
	return b
}

// composeLocals writes the local entries to w and returns their central
// directory records and whether one has a zip64 field.
func composeLocals(w *sparse, es []layoutEntry, go126 bool) (dir []byte, zip64 bool) {
	const max32 = math.MaxUint32
	var d bytes.Buffer
	for _, e := range es {
		offset := uint64(w.size)
		_, _ = w.Write(le(uint32(0x04034b50), uint16(20), e.flags, e.method, e.time, uint32(0), uint32(0), uint32(0),
			uint16(len(e.name)), uint16(len(e.local)), e.name, e.local, e.raw))
		w.size += int64(e.comp) - int64(len(e.raw)) // zeros
		if e.comp > max32 || e.uncomp > max32 {
			_, _ = w.Write(le(uint32(0x08074b50), e.crc, e.comp, e.uncomp))
		} else {
			_, _ = w.Write(le(uint32(0x08074b50), e.crc, uint32(e.comp), uint32(e.uncomp)))
		}

		mark := [3]bool{e.uncomp >= max32 || e.mark[0], e.comp >= max32 || e.mark[1], offset >= max32 || e.mark[2]}
		version, extra := uint16(20), e.central
		if mark != [3]bool{} {
			zip64 = true
			if !go126 || max(e.comp, e.uncomp) > max32 {
				version = 45
			}
			var z []byte
			for i, v := range []uint64{e.uncomp, e.comp, offset} {
				if mark[i] || go126 {
					z = append(z, le(v)...)
				}
			}
			extra = append(bytes.Clone(extra), le(uint16(1), uint16(len(z)), z)...)
			if go126 {
				mark[0], mark[1] = true, true
			}
		}
		field := func(marked bool, v uint64) uint32 {
			if marked {
				return max32
			}
			return uint32(v)
		}
		d.Write(le(uint32(0x02014b50), e.creator, version, e.flags, e.method, e.time, e.crc, field(mark[1], e.comp), field(mark[0], e.uncomp),
			uint16(len(e.name)), uint16(len(extra)), uint16(len(e.comment)), uint16(0), uint16(0), e.attrs, field(mark[2], offset), e.name, extra, e.comment))
	}
	return d.Bytes(), zip64
}

func endRecord(n, size, offset uint64, comment string) []byte {
	return le(uint32(0x06054b50), uint32(0), uint16(n), uint16(n), uint32(size), uint32(offset), uint16(len(comment)), comment)
}

// zip64EndRecords are the zip64 end record, which is to be at, and its
// locator.
func zip64EndRecords(n, size, offset, at uint64, gap []byte) []byte {
	return le(uint32(0x06064b50), uint64(44), uint16(45), uint16(45), uint64(0), n, n, size, offset,
		gap, uint32(0x07064b50), uint32(0), at, uint32(1))
}

// compose writes a ZIP of es. Without anything in lay it is what the
// writer of Go 1.27 and later writes, with go126 that of Go up to 1.26.
func compose(es []layoutEntry, lay layout) *sparse {
	const max16, max32 = math.MaxUint16, math.MaxUint32
	w := &sparse{}
	dir, entry64 := composeLocals(w, es, lay.go126)
	offset := uint64(w.size)
	_, _ = w.Write(dir)
	_, _ = w.Write(lay.afterLast)
	end := uint64(w.size)
	n, size := uint64(len(es)), end-offset
	reached := n >= max16 || size >= max32 || offset >= max32
	if reached || lay.zip64 || (entry64 && !lay.go126) {
		_, _ = w.Write(zip64EndRecords(n, size, offset, end, lay.gap))
	}
	if reached && lay.go126 {
		n, size, offset = max16, max32, max32
	}
	rec := endRecord(min(n, max16), min(size, max32), min(offset, max32), lay.comment)
	if lay.end != nil {
		lay.end(rec)
	}
	_, _ = w.Write(rec)
	_, _ = w.Write(lay.trailing)
	return w
}

func (s *sparse) bytes() []byte {
	b := make([]byte, s.size)
	_, _ = s.ReadAt(b, 0)
	return b
}

// layoutEntries reads the entries of a ZIP for compose.
func layoutEntries(t testing.TB, data []byte) []layoutEntry {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var out []layoutEntry
	for _, f := range zr.File {
		r, err := f.OpenRaw()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, layoutEntry{
			name: f.Name, flags: f.Flags, method: f.Method, time: uint32(f.ModifiedDate)<<16 | uint32(f.ModifiedTime), //nolint:staticcheck // the raw fields
			crc: f.CRC32, comp: f.CompressedSize64, uncomp: f.UncompressedSize64, raw: raw,
			local: bytes.Clone(f.Extra), central: bytes.Clone(f.Extra), creator: f.CreatorVersion, attrs: f.ExternalAttrs,
		})
	}
	return out
}

// deflated is an entry with ZipSink's fields.
func deflated(name, content string) layoutEntry {
	var b bytes.Buffer
	w, _ := flate.NewWriter(&b, flate.BestSpeed)
	_, _ = io.WriteString(w, content)
	_ = w.Close()
	stamp := le(uint16(0x5455), uint16(5), uint8(1), uint32(1.7e9))
	return layoutEntry{name: name, flags: 0x8, method: zip.Deflate, time: 0x576e_b1ea, crc: crc32.ChecksumIEEE([]byte(content)),
		comp: uint64(b.Len()), uncomp: uint64(len(content)), raw: b.Bytes(), local: stamp, central: stamp, creator: 3<<8 | 20, attrs: 0o100600 << 16}
}

// cleanLayout is the fixture as a ZIP and its entries for compose.
func cleanLayout(t testing.TB) (*fixture, []byte, []layoutEntry) {
	t.Helper()
	f := newFixture(t)
	p := filepath.Join(t.TempDir(), "export.zip")
	f.write(t, p)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return f, b, layoutEntries(t, b)
}

// Details of the findings.
const (
	noEnd        = "no end of central directory in the last 22 bytes"
	badEnd       = "the end records of the central directory contradict each other"
	fewRecords   = "the central directory has fewer records than the end record says"
	afterRecords = "data between the last record of the central directory and the end records"
	extraField   = "an extra field that an export does not have"
	recordField  = "a comment, a disk number, internal attributes or an unknown version"
	localOther   = "the local header has another extra field, time or version than the central directory"
	attributes   = "entry has flags or attributes an export does not have"
)

type zipCase struct {
	data   []byte
	detail string
}

// zipLayoutCases are signed exports whose container was changed: each value
// has the detail verify must give.
func zipLayoutCases(t testing.TB) map[string]zipCase {
	t.Helper()
	_, clean, _ := cleanLayout(t)
	out := map[string]zipCase{}
	add := func(name, detail string, edit func(es []layoutEntry), lay layout) {
		es := layoutEntries(t, clean)
		if edit != nil {
			edit(es)
		}
		out[name] = zipCase{compose(es, lay).bytes(), detail}
	}
	entry := func(es []layoutEntry, name string) *layoutEntry {
		for i := range es {
			if es[i].name == name {
				return &es[i]
			}
		}
		t.Fatalf("no entry %s", name)
		return nil
	}

	// The Info-ZIP Unicode path field gives an entry another name.
	unicodePath := func(name, to string) []byte {
		d := le(uint8(1), crc32.ChecksumIEEE([]byte(name)), to)
		return le(uint16(0x7075), uint16(len(d)), d)
	}
	for _, where := range []string{"central", "local", "both"} {
		detail := extraField
		if where == "local" {
			detail = localOther
		}
		rename := func(es []layoutEntry, name, to string) {
			e := entry(es, name)
			if where != "local" {
				e.central = append(e.central, unicodePath(name, to)...)
			}
			if where != "central" {
				e.local = append(e.local, unicodePath(name, to)...)
			}
		}
		add("Unicode path, new name, "+where, detail, func(es []layoutEntry) { rename(es, MissingFile, "b.txt") }, layout{})
		add("Unicode path, outside, "+where, detail, func(es []layoutEntry) { rename(es, MissingFile, "../b.txt") }, layout{})
		add("Unicode path, tables swapped, "+where, detail, func(es []layoutEntry) {
			rename(es, MessagesFile, "hidden.csv")
			rename(es, LocationsFile, MessagesFile)
		}, layout{})
	}
	add("unknown local extra field", localOther, func(es []layoutEntry) {
		es[0].local = append(es[0].local, le(uint16(0x4141), uint16(6), "HIDDEN")...)
	}, layout{})
	add("large local extra field", localOther, func(es []layoutEntry) {
		es[0].local = append(es[0].local, le(uint16(0x4141), uint16(35000), make([]byte, 35000))...)
	}, layout{})
	add("symbolic link in a local extra field", localOther, func(es []layoutEntry) {
		e := entry(es, ReadmeFile)
		e.local = append(e.local, le(uint16(0x6c78), uint16(9), uint8(7), uint16(3<<8|20), uint16(0), uint32(0o120777<<16))...)
	}, layout{})
	add("another local time stamp", localOther, func(es []layoutEntry) { es[0].local[5] ^= 1 }, layout{})
	add("unknown central extra field", extraField, func(es []layoutEntry) {
		es[0].central = append(es[0].central, le(uint16(0x4141), uint16(6), "HIDDEN")...)
	}, layout{})
	add("time stamp with an access time", extraField, func(es []layoutEntry) {
		stamp := le(uint16(0x5455), uint16(9), uint8(3), uint32(1.7e9), uint32(1.7e9))
		es[0].local, es[0].central = stamp, stamp
	}, layout{})
	add("access time instead of the modification time", extraField, func(es []layoutEntry) {
		stamp := le(uint16(0x5455), uint16(5), uint8(2), uint32(1.7e9))
		es[0].local, es[0].central = stamp, stamp
	}, layout{})
	add("zip64 field nothing asks for", extraField, func(es []layoutEntry) {
		es[0].central = append(es[0].central, le(uint16(1), uint16(8), es[0].uncomp)...)
	}, layout{})
	add("entry comment", recordField, func(es []layoutEntry) { es[0].comment = "HIDDEN" }, layout{})

	// zip64 marks only where a value does not fit, in both layouts.
	for i, what := range []string{"size", "compressed size", "offset"} {
		add("zip64 "+what+" that fits", extraField, func(es []layoutEntry) { es[1].mark[i] = true }, layout{})
	}
	add("zip64 sizes that fit, Go 1.26", extraField, func(es []layoutEntry) { es[1].mark[0] = true }, layout{go126: true})
	add("zip64 end records nothing needs", badEnd, nil, layout{zip64: true})
	add("zip64 end records nothing needs, all fields marked", badEnd, nil, layout{zip64: true, end: func(b []byte) {
		copy(b[8:], bytes.Repeat([]byte{0xff}, 12))
	}})
	add("end record asks for zip64, no zip64 end records", badEnd, nil, layout{end: func(b []byte) {
		binary.LittleEndian.PutUint32(b[16:], math.MaxUint32)
	}})
	add("data between the zip64 end records", badEnd, nil, layout{zip64: true, gap: []byte("HIDDEN")})

	add("data after the last record", afterRecords, nil, layout{afterLast: []byte("HIDDEN")})
	add("archive comment", noEnd, nil, layout{comment: "HIDDEN"})
	add("archive comment announced but missing", noEnd, nil, layout{end: func(b []byte) { b[20] = 6 }})
	add("trailing bytes", noEnd, nil, layout{trailing: []byte("HIDDEN")})
	count := func(both bool, d int) func(b []byte) {
		return func(b []byte) {
			n := uint16(int(binary.LittleEndian.Uint16(b[10:])) + d)
			binary.LittleEndian.PutUint16(b[8:], n)
			if both {
				binary.LittleEndian.PutUint16(b[10:], n)
			}
		}
	}
	add("two different counts", badEnd, nil, layout{end: count(false, -1)})
	add("disk number", badEnd, nil, layout{end: func(b []byte) { b[4] = 1 }})
	add("one record too few in the end record", afterRecords, nil, layout{end: count(true, -1)})
	add("one record too many in the end record", fewRecords, nil, layout{end: count(true, 1)})

	// A second, complete archive between the directory and the end records.
	// Verify reads the first one; the way to the second is a zip64 locator
	// the end record does not ask for, or an end record of its own.
	second := func(es []layoutEntry, end func(n, size, offset, at uint64) []byte) []byte {
		w := &sparse{}
		dir, _ := composeLocals(w, es, false)
		_, _ = w.Write(dir)
		base := w.size
		evil := []layoutEntry{deflated(StatementFile, "another statement\n"), deflated(MessagesFile, "another table\n")}
		dir, _ = composeLocals(w, evil, false)
		offset := w.size
		_, _ = w.Write(dir)
		_, _ = w.Write(end(uint64(len(evil)), uint64(len(dir)), uint64(offset), uint64(w.size)))
		return w.bytes()[base:]
	}
	hide := func(name, detail string, end func(n, size, offset, at uint64) []byte, lay layout) {
		lay.afterLast = second(layoutEntries(t, clean), end)
		add(name, detail, nil, lay)
	}
	hide("second archive behind a zip64 locator", badEnd, func(n, size, offset, at uint64) []byte {
		return zip64EndRecords(n, size, offset, at, nil)
	}, layout{})
	plain := func(n, size, offset, _ uint64) []byte {
		return endRecord(n, size, offset, strings.Repeat("\x00", 22))[:22]
	}
	hide("second archive behind an earlier end record, two counts", badEnd, plain, layout{end: count(false, -1)})
	hide("second archive behind an earlier end record, trailing bytes", noEnd, plain, layout{trailing: []byte("xx")})
	hide("second archive behind an earlier end record", afterRecords, plain, layout{})

	// Attributes that make an unpacker write something other than a plain
	// file. Verify names the entry.
	for name, a := range map[string]struct {
		creator uint16
		attrs   uint32
	}{
		"execute bit":                   {3<<8 | 20, 0o100755 << 16},
		"setuid, setgid and sticky bit": {3<<8 | 20, 0o107644 << 16},
		"group write bit":               {3<<8 | 20, 0o100620 << 16},
		"write bit for others":          {3<<8 | 20, 0o100602 << 16},
		"MS-DOS bit":                    {3<<8 | 20, 0o100600<<16 | 0x04},
		"MS-DOS read-only, writable":    {3<<8 | 20, 0o100600<<16 | 0x01},
		"symbolic link, BeOS":           {16<<8 | 20, 0o120777 << 16},
		"symbolic link, Atari":          {5<<8 | 20, 0o120777 << 16},
		"FIFO, BeOS":                    {16<<8 | 20, 0o010777 << 16},
		"directory, BeOS":               {16<<8 | 20, 0o040777 << 16},
		"another version":               {3<<8 | 63, 0o100600 << 16},
		"none, BeOS":                    {16<<8 | 20, 0},
	} {
		add("attributes: "+name, attributes, func(es []layoutEntry) {
			e := entry(es, ReadmeFile)
			e.creator, e.attrs = a.creator, a.attrs
		}, layout{})
	}
	add("attributes: another flag", attributes, func(es []layoutEntry) { entry(es, ReadmeFile).flags |= 0x2 }, layout{})
	return out
}

// Every change of the container is refused: the whole ZIP, or, for an
// entry's own attributes, that entry.
func TestVerifyZIPLayout(t *testing.T) {
	f, clean, es := cleanLayout(t)
	// compose changes nothing by itself, so each case is caused by its edit.
	if !bytes.Equal(compose(es, layout{}).bytes(), clean) {
		t.Fatal("compose does not reproduce a clean export")
	}
	for name, c := range zipLayoutCases(t) {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "x.zip")
			if err := os.WriteFile(p, c.data, 0o600); err != nil {
				t.Fatal(err)
			}
			fs, _ := verify(t, p, VerifyOptions{Trusted: f.trusted()})
			where, n := "not a readable export ZIP: ", 1
			if c.detail == attributes {
				where, n = ReadmeFile+" ", 2 // and missing-file
			}
			if len(fs) != n || !hasFinding(fs, KindName, where) || !hasFinding(fs, KindName, c.detail) {
				t.Fatalf("want a name finding %q:\n%s", c.detail, strings.Join(kinds(fs), "\n"))
			}
		})
	}
}

// Attributes that ZipSink does not write but an exporter of the same format
// could have, without a risk to an unpacker, are accepted.
func TestVerifyZIPAcceptedAttributes(t *testing.T) {
	f, clean, _ := cleanLayout(t)
	for name, edit := range map[string]func(e *layoutEntry){
		"no time stamp field":   func(e *layoutEntry) { e.local, e.central = nil, nil },
		"mode 0644":             func(e *layoutEntry) { e.attrs = 0o100644 << 16 },
		"mode 0400, as SetMode": func(e *layoutEntry) { e.attrs = 0o100400<<16 | 0x01 },
		"no attributes":         func(e *layoutEntry) { e.creator, e.attrs = 20, 0 },
		"names marked as UTF-8": func(e *layoutEntry) { e.flags |= 0x800 },
		"the MS-DOS time is 0":  func(e *layoutEntry) { e.time = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			es := layoutEntries(t, clean)
			for i := range es {
				edit(&es[i])
			}
			p := filepath.Join(t.TempDir(), "x.zip")
			if err := os.WriteFile(p, compose(es, layout{}).bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			if fs, _ := verify(t, p, VerifyOptions{Trusted: f.trusted()}); len(fs) != 0 {
				t.Fatalf("findings:\n%s", strings.Join(kinds(fs), "\n"))
			}
		})
	}
}

// containerCheck is what Verify asks of the container before it reads an
// entry: the prescan, archive/zip's reader, and each entry's own records.
func containerCheck(r io.ReaderAt, size int64) (int, error) {
	if err := prescanZIP(r, size); err != nil {
		return 0, err
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return 0, err
	}
	for _, zf := range zr.File {
		if e := zipEntry(zf); e.kind != entryFile || e.problem != "" {
			return 0, fmt.Errorf("entry %s: kind %d, %s", zf.Name, e.kind, e.problem)
		}
	}
	return len(zr.File), nil
}

// The form of the end record of Go up to 1.26 belongs to values that do not
// fit. With a large entry in a small ZIP, only Go 1.27 and later writes zip64 end
// records, and marks nothing in the end record.
func TestPrescanMixedZIPLayouts(t *testing.T) {
	w := compose(smallZIPLargeEntry(), layout{end: func(b []byte) {
		copy(b[8:], bytes.Repeat([]byte{0xff}, 12))
	}})
	if err := prescanZIP(w, w.size); err == nil || !strings.Contains(err.Error(), badEnd) {
		t.Fatalf("prescan: %v", err)
	}
}

// flipped is a file with one byte changed.
type flipped struct {
	io.ReaderAt
	at   int64
	mask byte
}

func (f flipped) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.ReaderAt.ReadAt(p, off)
	if i := f.at - off; i >= 0 && i < int64(n) {
		p[i] ^= f.mask
	}
	return n, err
}

// No byte outside the compressed data is free: each change of one is
// refused by the container checks, but for a version needed to unpack of at
// most 4.5 and the harmless mode bits. (Verify itself covers the compressed data with the
// CRC-32 and SHA256SUMS.) Also for a ZIP with zip64 records, in both
// layouts.
func TestVerifyZIPEveryByte(t *testing.T) {
	_, _, clean := cleanLayout(t)
	for name, c := range map[string]struct {
		es  []layoutEntry
		lay layout
	}{
		"export":         {clean, layout{}},
		"zip64":          {zip64Entries(2, above4GiB, above4GiB), layout{}},
		"zip64, Go 1.26": {zip64Entries(2, above4GiB, above4GiB), layout{go126: true}},
		"large entry":    {smallZIPLargeEntry(), layout{}},
		"large, Go 1.26": {smallZIPLargeEntry(), layout{go126: true}},
	} {
		t.Run(name, func(t *testing.T) {
			w := compose(c.es, c.lay)
			if n, err := containerCheck(w, w.size); err != nil || n != len(c.es) {
				t.Fatalf("unchanged: %d entries, %v", n, err)
			}
			tried := 0
			// try changes size bytes from at; free says which changes are accepted.
			try := func(what string, at, size int64, free func(i int64, now byte) bool) {
				for i := range size {
					for _, mask := range []byte{0x01, 0x02, 0x10, 0x3a, 0x80, 0xff} { // 0x3a: version 20 to 46
						tried++
						var b [1]byte
						r := flipped{w, at + i, mask}
						if _, err := r.ReadAt(b[:], at+i); err != nil {
							t.Fatal(err)
						}
						if _, err := containerCheck(r, w.size); err == nil && !free(i, b[0]) {
							t.Errorf("%s: byte %d changed by %#02x is accepted", what, i, mask)
						}
					}
				}
			}
			never := func(int64, byte) bool { return false }
			// version is for the version needed, two bytes from at: at most 45.
			version := func(i, at int64, now byte) bool { return i == at && now <= 45 }
			var pos int64
			for _, e := range c.es {
				head := 30 + int64(len(e.name)+len(e.local))
				try("local header of "+e.name, pos, head, func(i int64, now byte) bool { return version(i, 4, now) })
				pos += head + int64(e.comp)
				descriptor := int64(16)
				if max(e.comp, e.uncomp) > math.MaxUint32 {
					descriptor = 24
				}
				try("data descriptor of "+e.name, pos, descriptor, never)
				pos += descriptor
			}
			for _, e := range c.es {
				var hdr [46]byte
				if _, err := w.ReadAt(hdr[:], pos); err != nil || string(hdr[:4]) != "PK\x01\x02" {
					t.Fatalf("no central directory record for %s", e.name)
				}
				size := 46 + int64(binary.LittleEndian.Uint16(hdr[28:])) + int64(binary.LittleEndian.Uint16(hdr[30:]))
				try("central record of "+e.name, pos, size, func(i int64, now byte) bool {
					switch i {
					case 6, 7:
						return version(i, 6, now)
					case 40: // the lower half of the mode
						return now&^0o244 == 0
					case 41: // its upper half: a regular file, 0400 or not
						return now&^0o1 == 0o200
					}
					return false
				})
				pos += size
			}
			try("end records", pos, w.size-pos, never)
			t.Logf("%d changes", tried)
		})
	}
}

// above4GiB is a size that does not fit in 32 bits.
const above4GiB = 1<<32 + 1

// zip64Entries are n small entries. first and last, when not 0, are the
// sizes of an entry before and after them, whose data is zeros.
func zip64Entries(n int, first, last uint64) []layoutEntry {
	big := func(name string, size uint64) layoutEntry {
		e := deflated(name, "")
		e.comp, e.uncomp, e.raw = size, size, nil
		return e
	}
	var es []layoutEntry
	if first > 0 {
		es = append(es, big(MissingFile, first))
	}
	small := deflated("", "x")
	for i := range n {
		small.name = fmt.Sprintf("mail/2024/01/%064x.eml", i)
		es = append(es, small)
	}
	if last > 0 {
		es = append(es, big(MessagesFile, last))
	}
	return es
}

// smallZIPLargeEntry has an entry above 4 GiB whose data is small, as
// Deflate leaves it, so that the ZIP is far below 4 GiB.
func smallZIPLargeEntry() []layoutEntry {
	es := zip64Entries(3, 0, above4GiB)
	es[3].comp = 5 << 20
	return es
}

// writerZIP writes es with the zip.Writer of a ZipSink, so with its real
// headers, descriptors and end records. CreateRaw takes the sizes from the
// header, and zeros stand in for the data of a large entry.
func writerZIP(t testing.TB, es []layoutEntry) *sparse {
	t.Helper()
	w := &sparse{}
	s := NewZipSink(w, time.Unix(1.7e9, 0))
	zeros := make([]byte, 1<<20)
	for _, e := range es {
		ew, err := s.zw.CreateRaw(&zip.FileHeader{
			Name: e.name, Method: e.method, Flags: e.flags, CRC32: e.crc, CompressedSize64: e.comp, UncompressedSize64: e.uncomp,
			ModifiedDate: uint16(e.time >> 16), ModifiedTime: uint16(e.time), //nolint:staticcheck // the raw fields
			Extra: bytes.Clone(e.central), CreatorVersion: e.creator, ReaderVersion: 20, ExternalAttrs: e.attrs,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ew.Write(e.raw); err != nil {
			t.Fatal(err)
		}
		for left := e.comp - uint64(len(e.raw)); left > 0; {
			k := min(left, uint64(len(zeros)))
			if _, err := ew.Write(zeros[:k]); err != nil {
				t.Fatal(err)
			}
			left -= k
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return w
}

// The ZIPs of the writer itself are accepted at every limit of zip64: in the
// layout of the Go version that builds this, and in that of Go up to 1.26,
// which wrote exports of earlier releases. These ZIPs run the checks of the
// container (containerCheck), not all of Verify: their entries are no export
// and the data of the large ones is no Deflate stream.
// TestVerifyZIPManyFiles runs Verify on an export with zip64 records.
func TestZIPWriterLayouts(t *testing.T) {
	t.Parallel()
	const fits, largest = math.MaxUint32 - 1, math.MaxUint32
	for _, c := range []struct {
		name        string
		n           int
		first, last uint64
		es          []layoutEntry // instead of zip64Entries
		not126      bool
	}{
		{name: "no entries"},
		{name: "small", n: 3},
		{name: "65,534 entries", n: 65_534},
		{name: "65,535 entries", n: 65_535},
		{name: "70,000 entries", n: 70_000},
		{name: "entry of the largest size below zip64", n: 3, last: fits},
		// Go up to 1.26 wrote a longer data descriptor for exactly this
		// size, which has never been accepted.
		{name: "entry of 0xffffffff bytes", n: 3, last: largest, not126: true},
		{name: "entry above 4 GiB in a small ZIP", es: smallZIPLargeEntry()},
		{name: "entry above 4 GiB, all offsets below", n: 3, last: above4GiB},
		{name: "entry above 4 GiB, offsets above", n: 3, first: above4GiB},
		{name: "two entries above 4 GiB", n: 3, first: above4GiB, last: above4GiB},
		{name: "above 4 GiB, 70,000 entries", n: 70_000, first: above4GiB},
	} {
		t.Run(c.name, func(t *testing.T) {
			es := c.es
			if es == nil {
				es = zip64Entries(c.n, c.first, c.last)
			}
			check := func(layout string, w *sparse) {
				if n, err := containerCheck(w, w.size); err != nil || n != len(es) {
					t.Errorf("%s: %d entries of %d, %v", layout, n, len(es), err)
				}
			}
			w := writerZIP(t, es)
			check("this Go's writer", w)
			if !w.equal(compose(es, layout{})) {
				t.Error("compose does not write what this Go's writer does")
			}
			if !c.not126 {
				check("Go 1.26 layout", compose(es, layout{go126: true}))
			}
		})
	}
}

// A signed export with more files than a ZIP without zip64 can have
// verifies in full, as this Go's writer wrote it and in the layout of Go up
// to 1.26.
func TestVerifyZIPManyFiles(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	at := time.Date(2025, 3, 2, 8, 0, 0, 0, time.UTC)
	for i := range 65_535 {
		body := fmt.Appendf(nil, "Subject: %d\r\n\r\n", i)
		m := Message{SHA256: shaOf(body), Size: int64(len(body)), SortAt: at, Subject: fmt.Sprint(i), ArchivedAt: at, ArchiveSeq: int64(7 + i)}
		f.msgs = append(f.msgs, fixMsg{m: m, body: body})
		f.locs = append(f.locs, Location{SHA256: m.SHA256, Owner: "anna", Account: "work", AccountKind: "imap", Folder: "INBOX",
			UIDValidity: 1, UID: int64(100 + i), FirstSeen: at, LastSeen: at})
	}
	// One compressor for all entries, with the same output: a new one for
	// each takes most of the time under -race.
	fw, _ := flate.NewWriter(nil, flate.BestSpeed)
	f.zipSink = func(s *ZipSink) {
		s.zw.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) {
			fw.Reset(w)
			return fw, nil
		})
	}
	p := filepath.Join(t.TempDir(), "export.zip")
	f.write(t, p)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(t.TempDir(), "go126.zip")
	oldZIP := compose(layoutEntries(t, b), layout{go126: true}).bytes()
	if err := os.WriteFile(old, oldZIP, 0o600); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(b, oldZIP) {
		t.Fatal("both layouts are the same: the export has no zip64 records")
	}
	for _, p := range []string{p, old} {
		fs, res := verify(t, p, VerifyOptions{Trusted: f.trusted()})
		if len(fs) != 0 || res.Messages != int64(len(f.msgs)) {
			t.Fatalf("%s: %d messages, %d findings:\n%s", filepath.Base(p), res.Messages, len(fs), strings.Join(kinds(fs[:min(len(fs), 5)]), "\n"))
		}
	}
}
