package jpegx

import (
	"errors"
	"fmt"
	"image"
)

// LumaDC decodes only the DC coefficient of every luma block of a baseline
// JPEG. The DC coefficient is the average brightness of an 8x8 block, so the
// result is a 1/8-scale grayscale image (160x90 for a 1280x720 frame).
//
// This skips dequantization of AC coefficients, the inverse DCT, chroma and
// colour conversion, which are most of the cost of a full decode. Huffman
// data still has to be read to find block boundaries.
//
// Only 8-bit baseline/extended sequential Huffman JPEGs with a single scan
// are supported (this covers MJPEG cameras). Anything else returns an
// error, and the caller should fall back to image/jpeg.
func LumaDC(data []byte) (*image.Gray, error) {
	var d dcDecoder
	return d.decode(data)
}

// ErrUnsupported means the JPEG variant (progressive, 12-bit, multi-scan...)
// is valid but not handled by LumaDC; the caller should use image/jpeg.
var ErrUnsupported = errors.New("jpeg: unsupported for DC decoding")

type huffTable struct {
	lut     [1 << lutBits]uint16 // value<<8 | code length, 0 = not in LUT
	maxCode [17]int32
	valPtr  [17]int32
	minCode [17]int32
	vals    []byte
	ok      bool
}

const lutBits = 9

func (t *huffTable) build(counts [16]byte, vals []byte) error {
	total := 0
	for _, c := range counts {
		total += int(c)
	}
	if total == 0 || total > 256 || total > len(vals) {
		return errors.New("jpeg: bad Huffman table")
	}
	*t = huffTable{vals: append([]byte(nil), vals[:total]...), ok: true}
	code, k := int32(0), int32(0)
	for l := 1; l <= 16; l++ {
		n := int32(counts[l-1])
		if code+n > 1<<l {
			return errors.New("jpeg: bad Huffman code lengths")
		}
		t.valPtr[l] = k
		t.minCode[l] = code
		for i := int32(0); i < n; i++ {
			if l <= lutBits {
				shift := uint(lutBits - l)
				base := code << shift
				entry := uint16(t.vals[k])<<8 | uint16(l)
				for x := int32(0); x < 1<<shift; x++ {
					t.lut[base|x] = entry
				}
			}
			code++
			k++
		}
		if n == 0 {
			t.maxCode[l] = -1
		} else {
			t.maxCode[l] = code - 1
		}
		code <<= 1
	}
	return nil
}

type component struct {
	id, h, v, tq int
	td, ta       int // DC and AC table selectors from SOS
	pred         int32
}

type dcDecoder struct {
	data   []byte
	pos    int
	acc    uint64
	nbits  uint
	marker bool // reached a marker; further reads return zero bits

	width, height int
	comps         []component
	qt            [4]int32 // DC quantization value per table
	qtSet         [4]bool
	dc, ac        [4]huffTable
	restart       int
}

func be16(b []byte) int { return int(b[0])<<8 | int(b[1]) }

func (d *dcDecoder) decode(data []byte) (*image.Gray, error) {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return nil, errors.New("jpeg: missing SOI")
	}
	i := 2
	for {
		for i < len(data) && data[i] == 0xFF && i+1 < len(data) && data[i+1] == 0xFF {
			i++ // fill bytes
		}
		if i+4 > len(data) || data[i] != 0xFF {
			return nil, errors.New("jpeg: bad marker")
		}
		m := data[i+1]
		if m == 0xD8 || (m >= 0xD0 && m <= 0xD7) || m == 0x01 {
			i += 2
			continue
		}
		if m == 0xD9 {
			return nil, errors.New("jpeg: no scan")
		}
		n := be16(data[i+2:])
		if n < 2 || i+2+n > len(data) {
			return nil, errors.New("jpeg: truncated segment")
		}
		seg := data[i+4 : i+2+n]
		var err error
		switch {
		case m == 0xC0 || m == 0xC1:
			err = d.parseSOF(seg)
		case m >= 0xC2 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC:
			return nil, fmt.Errorf("%w: SOF%d", ErrUnsupported, m-0xC0)
		case m == 0xC4:
			err = d.parseDHT(seg)
		case m == 0xDB:
			err = d.parseDQT(seg)
		case m == 0xDD:
			if len(seg) < 2 {
				return nil, errors.New("jpeg: bad DRI")
			}
			d.restart = be16(seg)
		case m == 0xDA:
			if err := d.parseSOS(seg); err != nil {
				return nil, err
			}
			d.data = data
			d.pos = i + 2 + n
			return d.scan()
		}
		if err != nil {
			return nil, err
		}
		i += 2 + n
	}
}

func (d *dcDecoder) parseSOF(b []byte) error {
	if len(b) < 6 || b[0] != 8 {
		return fmt.Errorf("%w: precision", ErrUnsupported)
	}
	d.height, d.width = be16(b[1:]), be16(b[3:])
	nf := int(b[5])
	// 8192x8192 is far above any camera resolution and caps memory use on
	// corrupted headers.
	if d.width == 0 || d.height == 0 || d.width > 8192 || d.height > 8192 ||
		(nf != 1 && nf != 3) || len(b) < 6+3*nf {
		return fmt.Errorf("%w: frame header", ErrUnsupported)
	}
	d.comps = make([]component, nf)
	for k := range d.comps {
		c := b[6+3*k:]
		d.comps[k] = component{id: int(c[0]), h: int(c[1] >> 4), v: int(c[1] & 15), tq: int(c[2] & 3)}
		if d.comps[k].h < 1 || d.comps[k].h > 4 || d.comps[k].v < 1 || d.comps[k].v > 4 {
			return errors.New("jpeg: bad sampling factors")
		}
	}
	return nil
}

func (d *dcDecoder) parseDHT(b []byte) error {
	for len(b) > 0 {
		if len(b) < 17 {
			return errors.New("jpeg: bad DHT")
		}
		class, id := b[0]>>4, int(b[0]&15)
		if class > 1 || id > 3 {
			return errors.New("jpeg: bad DHT id")
		}
		var counts [16]byte
		copy(counts[:], b[1:17])
		total := 0
		for _, c := range counts {
			total += int(c)
		}
		if len(b) < 17+total {
			return errors.New("jpeg: truncated DHT")
		}
		t := &d.dc[id]
		if class == 1 {
			t = &d.ac[id]
		}
		if err := t.build(counts, b[17:17+total]); err != nil {
			return err
		}
		b = b[17+total:]
	}
	return nil
}

func (d *dcDecoder) parseDQT(b []byte) error {
	for len(b) > 0 {
		pq, id := b[0]>>4, int(b[0]&15)
		size := 65
		if pq == 1 {
			size = 129
		}
		if id > 3 || pq > 1 || len(b) < size {
			return errors.New("jpeg: bad DQT")
		}
		if pq == 0 {
			d.qt[id] = int32(b[1])
		} else {
			d.qt[id] = int32(be16(b[1:]))
		}
		d.qtSet[id] = true
		b = b[size:]
	}
	return nil
}

func (d *dcDecoder) parseSOS(b []byte) error {
	if d.comps == nil {
		return errors.New("jpeg: SOS before SOF")
	}
	if len(b) < 1 {
		return errors.New("jpeg: bad SOS")
	}
	ns := int(b[0])
	if ns != len(d.comps) || len(b) < 1+2*ns+3 {
		return fmt.Errorf("%w: multi-scan", ErrUnsupported)
	}
	for k := 0; k < ns; k++ {
		id, tables := int(b[1+2*k]), b[2+2*k]
		found := false
		for j := range d.comps {
			if d.comps[j].id == id {
				d.comps[j].td, d.comps[j].ta = int(tables>>4), int(tables&15)
				found = true
			}
		}
		if !found || int(tables>>4) > 3 || int(tables&15) > 3 {
			return errors.New("jpeg: bad SOS component")
		}
	}
	// Cameras that omit DHT expect the standard tables.
	if !d.dc[0].ok {
		_ = d.dc[0].build(dcLumBits, dcVals)
	}
	if !d.ac[0].ok {
		_ = d.ac[0].build(acLumBits, acLumVals)
	}
	if !d.dc[1].ok {
		_ = d.dc[1].build(dcChrBits, dcVals)
	}
	if !d.ac[1].ok {
		_ = d.ac[1].build(acChrBits, acChrVals)
	}
	for _, c := range d.comps {
		if !d.dc[c.td].ok || !d.ac[c.ta].ok {
			return errors.New("jpeg: missing Huffman table")
		}
	}
	if !d.qtSet[d.comps[0].tq] {
		return errors.New("jpeg: missing quantization table")
	}
	return nil
}

// fill tops up the bit accumulator to at least 57 bits. At a marker it
// stops consuming input and supplies zero bits instead.
func (d *dcDecoder) fill() {
	for d.nbits <= 56 {
		var b byte
		if !d.marker && d.pos < len(d.data) {
			b = d.data[d.pos]
			if b == 0xFF {
				if d.pos+1 < len(d.data) && d.data[d.pos+1] == 0x00 {
					d.pos += 2
				} else {
					d.marker = true
					b = 0
				}
			} else {
				d.pos++
			}
		}
		d.acc = d.acc<<8 | uint64(b)
		d.nbits += 8
	}
}

func (d *dcDecoder) bits(n uint) int32 {
	if d.nbits < n {
		d.fill()
	}
	d.nbits -= n
	return int32((d.acc >> d.nbits) & (1<<n - 1))
}

func (d *dcDecoder) huff(t *huffTable) (byte, error) {
	if d.nbits < 16 {
		d.fill()
	}
	if e := t.lut[(d.acc>>(d.nbits-lutBits))&(1<<lutBits-1)]; e != 0 {
		d.nbits -= uint(e & 0xFF)
		return byte(e >> 8), nil
	}
	code := int32(0)
	for l := 1; l <= 16; l++ {
		d.nbits--
		code = code<<1 | int32((d.acc>>d.nbits)&1)
		if code <= t.maxCode[l] {
			return t.vals[t.valPtr[l]+code-t.minCode[l]], nil
		}
	}
	return 0, errors.New("jpeg: bad Huffman code")
}

func extend(v int32, s uint) int32 {
	if v < 1<<(s-1) {
		return v - (1 << s) + 1
	}
	return v
}

// block reads one block and returns its DC difference.
func (d *dcDecoder) block(dc, ac *huffTable) (int32, error) {
	s, err := d.huff(dc)
	if err != nil {
		return 0, err
	}
	var diff int32
	if s > 0 {
		if s > 11 {
			return 0, errors.New("jpeg: bad DC magnitude")
		}
		diff = extend(d.bits(uint(s)), uint(s))
	}
	for k := 1; k < 64; {
		rs, err := d.huff(ac)
		if err != nil {
			return 0, err
		}
		r, sz := int(rs>>4), uint(rs&15)
		if sz == 0 {
			if r != 15 {
				break // end of block
			}
			k += 16
			continue
		}
		k += r + 1
		if d.nbits < sz {
			d.fill()
		}
		d.nbits -= sz
	}
	return diff, nil
}

// resync handles a restart marker: drop buffered bits, skip the RSTn marker
// and reset the DC predictors.
func (d *dcDecoder) resync() error {
	d.acc, d.nbits, d.marker = 0, 0, false
	for d.pos+1 < len(d.data) {
		if d.data[d.pos] == 0xFF {
			m := d.data[d.pos+1]
			if m >= 0xD0 && m <= 0xD7 {
				d.pos += 2
				for k := range d.comps {
					d.comps[k].pred = 0
				}
				return nil
			}
			if m != 0x00 && m != 0xFF {
				return errors.New("jpeg: missing restart marker")
			}
		}
		d.pos++
	}
	return errors.New("jpeg: missing restart marker")
}

func (d *dcDecoder) scan() (*image.Gray, error) {
	hmax, vmax := 1, 1
	for _, c := range d.comps {
		hmax, vmax = max(hmax, c.h), max(vmax, c.v)
	}
	y := &d.comps[0]
	if len(d.comps) == 1 {
		// A single-component scan is non-interleaved: one block per MCU.
		y.h, y.v, hmax, vmax = 1, 1, 1, 1
	}
	// Luma blocks that cover the visible image.
	bw := ((d.width*y.h+hmax-1)/hmax + 7) / 8
	bh := ((d.height*y.v+vmax-1)/vmax + 7) / 8
	mcusX := (d.width + 8*hmax - 1) / (8 * hmax)
	mcusY := (d.height + 8*vmax - 1) / (8 * vmax)
	if len(d.comps) == 1 {
		mcusX, mcusY = bw, bh
	}
	img := image.NewGray(image.Rect(0, 0, bw, bh))
	q := d.qt[y.tq]
	total := mcusX * mcusY
	for mcu := 0; mcu < total; mcu++ {
		if d.restart > 0 && mcu > 0 && mcu%d.restart == 0 {
			if err := d.resync(); err != nil {
				return nil, err
			}
		}
		mx, my := mcu%mcusX, mcu/mcusX
		for ci := range d.comps {
			c := &d.comps[ci]
			dcT, acT := &d.dc[c.td], &d.ac[c.ta]
			for v := 0; v < c.v; v++ {
				for h := 0; h < c.h; h++ {
					diff, err := d.block(dcT, acT)
					if err != nil {
						return nil, err
					}
					c.pred += diff
					if ci != 0 {
						continue
					}
					bx, by := mx*c.h+h, my*c.v+v
					if bx >= bw || by >= bh {
						continue
					}
					// DC = 8 * (mean - 128) after dequantization.
					val := (c.pred*q+4)>>3 + 128
					if val < 0 {
						val = 0
					} else if val > 255 {
						val = 255
					}
					img.Pix[by*img.Stride+bx] = uint8(val)
				}
			}
		}
	}
	return img, nil
}
