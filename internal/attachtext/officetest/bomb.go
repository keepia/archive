package officetest

import "strings"

// bitWriter writes a deflate bit stream, least significant bit first.
type bitWriter struct {
	out  []byte
	acc  uint64
	nacc uint
}

func (b *bitWriter) bits(v uint64, n uint) {
	b.acc |= v << b.nacc
	b.nacc += n
	for b.nacc >= 8 {
		b.out = append(b.out, byte(b.acc)) //nolint:gosec // truncates on purpose
		b.acc >>= 8
		b.nacc -= 8
	}
}

// code writes a Huffman code of n bits, most significant bit first.
func (b *bitWriter) code(c uint64, n uint) {
	var r uint64
	for i := range n {
		r |= (c >> i & 1) << (n - 1 - i)
	}
	b.bits(r, n)
}

func (b *bitWriter) align() {
	if b.nacc > 0 {
		b.bits(0, 8-b.nacc)
	}
}

// stored writes data as stored blocks; the last one is final if final is
// set.
func (b *bitWriter) stored(data []byte, final bool) {
	for {
		n := min(len(data), 65535)
		last := n == len(data)
		if last && final {
			b.bits(1, 1)
		} else {
			b.bits(0, 1)
		}
		b.bits(0, 2)
		b.align()
		b.out = append(b.out, byte(n), byte(n>>8), byte(^n), byte(^n>>8)) //nolint:gosec // truncates on purpose
		b.out = append(b.out, data[:n]...)
		data = data[n:]
		if last {
			return
		}
	}
}

// DeflateRun returns raw deflate data that unpacks to head, then n copies
// of the byte c, then tail, in about n/1032 bytes: the shape of a
// decompression bomb. c must be between 11 and 244, n at least 1.
func DeflateRun(head []byte, c byte, n int64, tail []byte) []byte {
	if c < 11 || c > 244 || n < 1 {
		panic("officetest: DeflateRun needs 11 <= c <= 244 and n >= 1")
	}
	b := &bitWriter{}
	b.stored(head, false)
	// Dynamic block, not final: literal c, then copies of 258 bytes at
	// distance 1.
	b.bits(0, 1)
	b.bits(2, 2)
	b.bits(286-257, 5) // HLIT
	b.bits(0, 5)       // HDIST: one distance code
	b.bits(18-4, 4)    // HCLEN
	order := []int{16, 17, 18, 0, 8, 7, 9, 6, 10, 5, 11, 4, 12, 3, 13, 2, 14, 1}
	clen := map[int]uint64{18: 1, 1: 2, 2: 2}
	for _, sym := range order {
		b.bits(clen[sym], 3)
	}
	// Code length codes: 18 = 0, 1 = 10, 2 = 11.
	zeros := func(k int) { // k >= 11
		for k > 0 {
			m := min(k, 138)
			if k-m > 0 && k-m < 11 {
				m = k - 11
			}
			b.code(0, 1)
			b.bits(uint64(m-11), 7) //nolint:gosec // m is 11..138
			k -= m
		}
	}
	two := func() { b.code(3, 2) }
	one := func() { b.code(2, 2) }
	zeros(int(c))
	two() // c
	zeros(255 - int(c))
	two() // end of block (256)
	zeros(285 - 257)
	one() // length 258 (285)
	one() // distance 1
	// Literal/length codes: 285 = 0, c = 10, 256 = 11; distance 1 = 0.
	lit := func() { b.code(2, 2) }
	lit()
	left := n - 1
	copies := left / 258
	for copies >= 16 {
		b.bits(0, 32) // 16 copies: length 258 and distance 1 are both '0'
		copies -= 16
	}
	for ; copies > 0; copies-- {
		b.bits(0, 2)
	}
	for range left % 258 {
		lit()
	}
	b.code(3, 2) // end of block
	b.stored(tail, true)
	b.align()
	return b.out
}

// BombEntry returns a deflated ZIP entry that unpacks to head, n copies of
// c and tail.
func BombEntry(name string, head []byte, c byte, n int64, tail []byte) Entry {
	return Entry{Name: name, Raw: true, Method: 8, Data: DeflateRun(head, c, n, tail), Size: uint64(int64(len(head)+len(tail)) + n)} //nolint:gosec // sizes are positive
}

// Bomb returns a DOCX whose document.xml holds the word first, then n
// copies of c in the same w:t, deflated at about 1,032:1. With c a space
// and an empty word it has no text at all.
func Bomb(word string, c byte, n int64) []byte {
	head, tail := WordSplit(`<w:p><w:r><w:t xml:space="preserve">` + word)
	tail = `</w:t></w:r></w:p>` + tail
	entries := OOXMLEntries(Part{Name: "word/document.xml", ContentType: DocxMain})
	entries[len(entries)-1] = BombEntry("word/document.xml", []byte(head), c, n, []byte(tail))
	return Zip(entries...)
}

// WordSplit returns a document.xml cut after body: the part before the
// cut (with body) and the closing tags after it.
func WordSplit(body string) (string, string) {
	head, tail, _ := strings.Cut(WordDocument(body+"\x00"), "\x00")
	return head, tail
}
