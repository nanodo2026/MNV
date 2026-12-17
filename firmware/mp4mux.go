package main

// Minimal single-track H.264 MP4 writer.
//
// Scope: short local clips only. One video track, avc1 + avcC, moov written
// after mdat (the file is complete when it is handed over, so faststart is
// not needed). No audio, no fragmentation, no edit lists.
//
// Samples must already be in AVCC form: every NAL prefixed by its 4-byte
// big-endian length.

import (
	"encoding/binary"
	"errors"
	"os"
)

// ---------- box building ----------

type mbox struct {
	typ  string
	body []byte
	kids []*mbox
}

func nb(typ string) *mbox {
	return &mbox{typ: typ}
}

func (b *mbox) u8(v uint8) *mbox {
	b.body = append(b.body, v)
	return b
}

func (b *mbox) u16(v uint16) *mbox {
	b.body = binary.BigEndian.AppendUint16(b.body, v)
	return b
}

func (b *mbox) u24(v uint32) *mbox {
	b.body = append(b.body, byte(v>>16), byte(v>>8), byte(v))
	return b
}

func (b *mbox) u32(v uint32) *mbox {
	b.body = binary.BigEndian.AppendUint32(b.body, v)
	return b
}

func (b *mbox) u64(v uint64) *mbox {
	b.body = binary.BigEndian.AppendUint64(b.body, v)
	return b
}

func (b *mbox) zeros(n int) *mbox {
	for i := 0; i < n; i++ {
		b.body = append(b.body, 0)
	}
	return b
}

func (b *mbox) str(s string) *mbox {
	b.body = append(b.body, s...)
	return b
}

func (b *mbox) raw(p []byte) *mbox {
	b.body = append(b.body, p...)
	return b
}

func (b *mbox) add(k *mbox) *mbox {
	b.kids = append(b.kids, k)
	return b
}

// full writes the version/flags header of a full box.
func (b *mbox) full(version uint8, flags uint32) *mbox {
	return b.u8(version).u24(flags)
}

func (b *mbox) encode() []byte {
	kids := make([][]byte, len(b.kids))
	total := 8 + len(b.body)
	for i, k := range b.kids {
		kids[i] = k.encode()
		total += len(kids[i])
	}
	out := make([]byte, 0, total)
	out = binary.BigEndian.AppendUint32(out, uint32(total))
	out = append(out, b.typ...)
	out = append(out, b.body...)
	for _, k := range kids {
		out = append(out, k...)
	}
	return out
}

// ---------- track writer ----------

type mp4Sample struct {
	size uint32
	key  bool
	dur  uint32
	off  uint32
}

type mp4TrackWriter struct {
	f         *os.File
	width     int
	height    int
	sps       []byte
	pps       []byte
	timescale uint32

	samples   []mp4Sample
	mdatPos   int64
	dataStart int64
	cur       int64
	lastDTS   uint64
}

// newMP4TrackWriter writes ftyp and the mdat header, and leaves the file
// positioned at the first sample byte.
func newMP4TrackWriter(f *os.File, width, height int, sps, pps []byte, timescale uint32) (*mp4TrackWriter, error) {
	if f == nil {
		return nil, errors.New("no file")
	}
	if len(sps) < 4 || len(pps) < 1 {
		return nil, errors.New("missing SPS/PPS")
	}
	if timescale == 0 {
		timescale = 1000
	}
	w := &mp4TrackWriter{f: f, width: width, height: height, sps: sps, pps: pps, timescale: timescale}

	ftyp := nb("ftyp").str("isom").u32(0x200).str("isom").str("iso2").str("avc1").str("mp41").encode()
	if _, err := f.Write(ftyp); err != nil {
		return nil, err
	}
	w.mdatPos = int64(len(ftyp))
	// mdat size placeholder, patched in close.
	head := make([]byte, 8)
	binary.BigEndian.PutUint32(head[0:4], 0)
	copy(head[4:8], "mdat")
	if _, err := f.Write(head); err != nil {
		return nil, err
	}
	w.dataStart = w.mdatPos + 8
	w.cur = w.dataStart
	return w, nil
}

// writeSample appends one AVCC sample. dts is in RTP units (90 kHz).
func (w *mp4TrackWriter) writeSample(avcc []byte, dts uint64, key bool) error {
	if len(avcc) == 0 {
		return nil
	}
	dur := uint32(0)
	if len(w.samples) == 0 {
		dur = 0
	} else if dts > w.lastDTS {
		dur = uint32((dts - w.lastDTS) * uint64(w.timescale) / 90000)
	}
	if dur == 0 && len(w.samples) > 0 {
		dur = 1
	}
	w.lastDTS = dts
	if n, err := w.f.Write(avcc); err != nil {
		return err
	} else {
		w.cur += int64(n)
	}
	w.samples = append(w.samples, mp4Sample{
		size: uint32(len(avcc)),
		key:  key,
		dur:  dur,
		off:  uint32(w.cur - int64(len(avcc)) - w.dataStart),
	})
	return nil
}

func (w *mp4TrackWriter) totalDuration() uint32 {
	var d uint32
	for _, s := range w.samples {
		d += s.dur
	}
	// Give the last frame one nominal duration when the stream had no gap after it.
	if len(w.samples) > 1 {
		first := w.samples[1].dur
		if first > 0 {
			d += first
		}
	} else if len(w.samples) == 1 {
		d = 40
	}
	return d
}

func (w *mp4TrackWriter) close() error {
	if len(w.samples) == 0 {
		return errors.New("no samples written")
	}
	mdatSize := uint32(w.cur - w.mdatPos)
	sizeBuf := make([]byte, 4)
	binary.BigEndian.PutUint32(sizeBuf, mdatSize)
	if _, err := w.f.WriteAt(sizeBuf, w.mdatPos); err != nil {
		return err
	}
	moov := w.buildMoov()
	if _, err := w.f.Write(moov); err != nil {
		return err
	}
	return w.f.Sync()
}

func (w *mp4TrackWriter) buildMoov() []byte {
	dur := w.totalDuration()

	mvhd := nb("mvhd").full(0, 0).
		u32(0).u32(0). // creation / modification
		u32(1000).u32(dur).
		u32(0x00010000). // rate 1.0
		u16(0x0100).     // volume 1.0
		zeros(10).
		u32(0x00010000).u32(0).u32(0). // matrix
		u32(0).u32(0).u32(0).
		u32(0x00010000).u32(0).u32(0).
		u32(0).u32(0).u32(0).u32(0x40000000). // matrix row 3
		zeros(24).                            // pre_defined
		u32(2)                                // next track id

	tkhd := nb("tkhd").full(0, 3).
		u32(0).u32(0).
		u32(1).u32(0).u32(dur).
		zeros(8).      // reserved
		u16(0).u16(0). // layer, alternate group
		u16(0).u16(0). // volume, reserved
		u32(0x00010000).u32(0).u32(0).
		u32(0).u32(0x00010000).u32(0).
		u32(0).u32(0).u32(0x40000000).
		u32(uint32(w.width) << 16).u32(uint32(w.height) << 16)

	mdhd := nb("mdhd").full(0, 0).
		u32(0).u32(0).
		u32(w.timescale).u32(dur).
		u16(0x55c4).u16(0) // language "und"

	hdlr := nb("hdlr").full(0, 0).
		u32(0).str("vide").
		zeros(12).
		str("VideoHandler").u8(0)

	vmhd := nb("vmhd").full(0, 1).u16(0).u16(0).u16(0).u16(0)
	dref := nb("dref").full(0, 0).u32(1).add(nb("url ").full(0, 1))
	dinf := nb("dinf").add(dref)

	stsd := nb("stsd").full(0, 0).u32(1).add(w.avc1())

	// stts: merge runs of equal duration.
	stts := nb("stts").full(0, 0)
	var entries [][2]uint32
	for _, s := range w.samples {
		d := s.dur
		if d == 0 {
			d = 1
		}
		if n := len(entries); n > 0 && entries[n-1][1] == d {
			entries[n-1][0]++
		} else {
			entries = append(entries, [2]uint32{1, d})
		}
	}
	stts.u32(uint32(len(entries)))
	for _, e := range entries {
		stts.u32(e[0]).u32(e[1])
	}

	// stss: sync samples only, skipped when every sample is a keyframe.
	keyCount := 0
	for _, s := range w.samples {
		if s.key {
			keyCount++
		}
	}
	var stss *mbox
	if keyCount != len(w.samples) {
		stss = nb("stss").full(0, 0).u32(uint32(keyCount))
		for i, s := range w.samples {
			if s.key {
				stss.u32(uint32(i + 1))
			}
		}
	}

	stsc := nb("stsc").full(0, 0).u32(1).
		u32(1).u32(uint32(len(w.samples))).u32(1)

	stsz := nb("stsz").full(0, 0).u32(0).u32(uint32(len(w.samples)))
	for _, s := range w.samples {
		stsz.u32(s.size)
	}

	stco := nb("stco").full(0, 0).u32(1).u32(uint32(w.dataStart))

	stbl := nb("stbl").add(stsd).add(stts)
	if stss != nil {
		stbl.add(stss)
	}
	stbl.add(stsc).add(stsz).add(stco)

	minf := nb("minf").add(vmhd).add(dinf).add(stbl)
	mdia := nb("mdia").add(mdhd).add(hdlr).add(minf)
	trak := nb("trak").add(tkhd).add(mdia)
	return nb("moov").add(mvhd).add(trak).encode()
}

func (w *mp4TrackWriter) avc1() *mbox {
	avcC := nb("avcC").
		u8(1).
		u8(w.sps[1]).u8(w.sps[2]).u8(w.sps[3]).
		u8(0xff). // 4-byte NAL lengths
		u8(0xe1).
		u16(uint16(len(w.sps))).raw(w.sps).
		u8(1).
		u16(uint16(len(w.pps))).raw(w.pps)

	name := make([]byte, 32) // compressorname: 1 length byte + 31 chars, all zero

	b := nb("avc1").
		zeros(6).u16(1). // reserved, data_reference_index
		zeros(16).       // pre_defined / reserved
		u16(uint16(w.width)).u16(uint16(w.height)).
		u32(0x00480000).u32(0x00480000). // 72 dpi
		u32(0).
		u16(1). // frame_count
		raw(name).
		u16(0x0018). // depth
		u16(0xffff). // pre_defined = -1
		add(avcC)
	return b
}
