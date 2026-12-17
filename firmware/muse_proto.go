package main

// Muse device-link protobuf codec (Release Two).
//
// Hand-rolled varint / length-delimited codec mirroring the official SDK's
// noise/_proto.py and noise/envelope.py + noise/framing.py message shapes:
// NoiseTransportFrame, ServiceRequest/ServiceResponse, ServiceFrame with
// ApplicationRequest/ApplicationResponse/BodyChunk/Reset payloads.
// No external protobuf dependency.

import (
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

const (
	wireVarint    = 0
	wireFixed64   = 1
	wireDelimited = 2
	wireFixed32   = 5

	maxFieldNumber       = (1 << 29) - 1
	firstReservedField   = 19000
	lastReservedField    = 19999
	museMaxChunkPayload  = 65489
	museMaxTotalChunks   = 256
	museMaxAssemblyBytes = 1024 * 1024 // 1 MiB reassembly cap (board memory budget)
	museMaxPendingFrames = 4
	museAssemblyTTL      = 60 * time.Second
)

var errMuseProto = errors.New("muse proto: malformed message")

func museValidFieldNumber(n uint64) bool {
	return n != 0 && n <= maxFieldNumber && !(n >= firstReservedField && n <= lastReservedField)
}

func museAppendVarint(out []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			out = append(out, b|0x80)
		} else {
			return append(out, b)
		}
	}
}

func museAppendKey(out []byte, field uint64, wire uint64) ([]byte, error) {
	if !museValidFieldNumber(field) {
		return nil, errMuseProto
	}
	if wire != wireVarint && wire != wireFixed64 && wire != wireDelimited && wire != wireFixed32 {
		return nil, errMuseProto
	}
	return museAppendVarint(out, field<<3|wire), nil
}

func museVarintField(out []byte, field uint64, v uint64) ([]byte, error) {
	out, err := museAppendKey(out, field, wireVarint)
	if err != nil {
		return nil, err
	}
	return museAppendVarint(out, v), nil
}

func museInt64Field(out []byte, field uint64, v int64) ([]byte, error) {
	return museVarintField(out, field, uint64(v))
}

func museInt32Field(out []byte, field uint64, v int32) ([]byte, error) {
	return museVarintField(out, field, uint64(int64(v)))
}

func museUint32Field(out []byte, field uint64, v uint32) ([]byte, error) {
	return museVarintField(out, field, uint64(v))
}

func museBoolField(out []byte, field uint64, v bool) ([]byte, error) {
	if v {
		return museVarintField(out, field, 1)
	}
	return museVarintField(out, field, 0)
}

func museDelimitedField(out []byte, field uint64, payload []byte) ([]byte, error) {
	out, err := museAppendKey(out, field, wireDelimited)
	if err != nil {
		return nil, err
	}
	out = museAppendVarint(out, uint64(len(payload)))
	return append(out, payload...), nil
}

func museStringField(out []byte, field uint64, s string) ([]byte, error) {
	return museDelimitedField(out, field, []byte(s))
}

func museBytesField(out []byte, field uint64, b []byte) ([]byte, error) {
	return museDelimitedField(out, field, b)
}

func museReadVarint(data []byte, off int) (uint64, int, error) {
	var v uint64
	var shift uint
	for i := 0; i < 10; i++ {
		if off >= len(data) {
			return 0, off, errMuseProto
		}
		b := data[off]
		off++
		if i == 9 && b&0xfe != 0 {
			return 0, off, errMuseProto
		}
		v |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return v, off, nil
		}
		shift += 7
	}
	return 0, off, errMuseProto
}

func museReadKey(data []byte, off int) (uint64, uint64, int, error) {
	key, off, err := museReadVarint(data, off)
	if err != nil {
		return 0, 0, off, err
	}
	field := key >> 3
	wire := key & 0x07
	if !museValidFieldNumber(field) {
		return 0, 0, off, errMuseProto
	}
	if wire != wireVarint && wire != wireFixed64 && wire != wireDelimited && wire != wireFixed32 {
		return 0, 0, off, errMuseProto
	}
	return field, wire, off, nil
}

func museReadDelimited(data []byte, off int) ([]byte, int, error) {
	length, off, err := museReadVarint(data, off)
	if err != nil {
		return nil, off, err
	}
	end := off + int(length)
	if length > uint64(len(data)) || end < off || end > len(data) {
		return nil, off, errMuseProto
	}
	return data[off:end], end, nil
}

func museSkipField(data []byte, off int, wire uint64) (int, error) {
	switch wire {
	case wireVarint:
		_, off, err := museReadVarint(data, off)
		return off, err
	case wireFixed64:
		if off+8 > len(data) {
			return off, errMuseProto
		}
		return off + 8, nil
	case wireDelimited:
		_, off, err := museReadDelimited(data, off)
		return off, err
	case wireFixed32:
		if off+4 > len(data) {
			return off, errMuseProto
		}
		return off + 4, nil
	}
	return off, errMuseProto
}

func museDecodeInt32(v uint64) (int32, error) {
	s := int64(v)
	if s < -(1<<31) || s > (1<<31)-1 {
		return 0, errMuseProto
	}
	return int32(s), nil
}

func museDecodeUint32(v uint64) (uint32, error) {
	if v > 0xffffffff {
		return 0, errMuseProto
	}
	return uint32(v), nil
}

func museDecodeString(b []byte) (string, error) {
	if !utf8.Valid(b) {
		return "", errMuseProto
	}
	return string(b), nil
}

// ---- Envelope types (envelope.py) ----

type museHeader struct {
	Key   string
	Value string
}

type museAppRequest struct {
	Verb    string
	Path    string
	Headers []museHeader
	Body    []byte
	EndBody bool
}

type museAppResponse struct {
	Status  int32
	Headers []museHeader
	Body    []byte
	EndBody bool
}

type museBodyChunk struct {
	Data    []byte
	EndBody bool
}

type museReset struct {
	Code   int32
	Reason string
}

const (
	museFrameNone = iota
	museFrameRequest
	museFrameResponse
	museFrameBodyChunk
	museFrameReset
)

type museServiceFrame struct {
	StreamID int64
	Kind     int
	Request  *museAppRequest
	Response *museAppResponse
	Chunk    *museBodyChunk
	Reset    *museReset
}

func museEncodeHeader(h museHeader) ([]byte, error) {
	var out []byte
	var err error
	if h.Key != "" {
		out, err = museStringField(out, 1, h.Key)
		if err != nil {
			return nil, err
		}
	}
	if h.Value != "" {
		out, err = museStringField(out, 2, h.Value)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func museDecodeHeader(data []byte) (museHeader, error) {
	var h museHeader
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return h, err
		}
		off = next
		switch field {
		case 1, 2:
			if wire != wireDelimited {
				return h, errMuseProto
			}
			raw, next, err := museReadDelimited(data, off)
			if err != nil {
				return h, err
			}
			off = next
			s, err := museDecodeString(raw)
			if err != nil {
				return h, err
			}
			if field == 1 {
				h.Key = s
			} else {
				h.Value = s
			}
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return h, err
			}
		}
	}
	return h, nil
}

func museEncodeHeaders(out []byte, field uint64, headers []museHeader) ([]byte, error) {
	for _, h := range headers {
		enc, err := museEncodeHeader(h)
		if err != nil {
			return nil, err
		}
		out, err = museDelimitedField(out, field, enc)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func museEncodeAppRequest(r *museAppRequest) ([]byte, error) {
	var out []byte
	var err error
	if r.Verb != "" {
		out, err = museStringField(out, 1, r.Verb)
		if err != nil {
			return nil, err
		}
	}
	if r.Path != "" {
		out, err = museStringField(out, 2, r.Path)
		if err != nil {
			return nil, err
		}
	}
	out, err = museEncodeHeaders(out, 3, r.Headers)
	if err != nil {
		return nil, err
	}
	if len(r.Body) > 0 {
		out, err = museBytesField(out, 4, r.Body)
		if err != nil {
			return nil, err
		}
	}
	if r.EndBody {
		out, err = museBoolField(out, 5, true)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func museDecodeAppRequest(data []byte) (*museAppRequest, error) {
	r := &museAppRequest{}
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return nil, err
		}
		off = next
		switch field {
		case 1, 2:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			raw, next, err := museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			s, err := museDecodeString(raw)
			if err != nil {
				return nil, err
			}
			if field == 1 {
				r.Verb = s
			} else {
				r.Path = s
			}
		case 3:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			raw, next, err := museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			h, err := museDecodeHeader(raw)
			if err != nil {
				return nil, err
			}
			r.Headers = append(r.Headers, h)
		case 4:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			r.Body, off, err = museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
		case 5:
			if wire != wireVarint {
				return nil, errMuseProto
			}
			v, next, err := museReadVarint(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			r.EndBody = v != 0
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return nil, err
			}
		}
	}
	return r, nil
}

func museEncodeAppResponse(r *museAppResponse) ([]byte, error) {
	var out []byte
	var err error
	if r.Status != 0 {
		out, err = museInt32Field(out, 1, r.Status)
		if err != nil {
			return nil, err
		}
	}
	out, err = museEncodeHeaders(out, 2, r.Headers)
	if err != nil {
		return nil, err
	}
	if len(r.Body) > 0 {
		out, err = museBytesField(out, 3, r.Body)
		if err != nil {
			return nil, err
		}
	}
	if r.EndBody {
		out, err = museBoolField(out, 4, true)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func museDecodeAppResponse(data []byte) (*museAppResponse, error) {
	r := &museAppResponse{}
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return nil, err
		}
		off = next
		switch field {
		case 1:
			if wire != wireVarint {
				return nil, errMuseProto
			}
			v, next, err := museReadVarint(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			r.Status, err = museDecodeInt32(v)
			if err != nil {
				return nil, err
			}
		case 2:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			raw, next, err := museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			h, err := museDecodeHeader(raw)
			if err != nil {
				return nil, err
			}
			r.Headers = append(r.Headers, h)
		case 3:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			r.Body, off, err = museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
		case 4:
			if wire != wireVarint {
				return nil, errMuseProto
			}
			v, next, err := museReadVarint(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			r.EndBody = v != 0
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return nil, err
			}
		}
	}
	return r, nil
}

func museEncodeBodyChunk(c *museBodyChunk) ([]byte, error) {
	var out []byte
	var err error
	if len(c.Data) > 0 {
		out, err = museBytesField(out, 1, c.Data)
		if err != nil {
			return nil, err
		}
	}
	if c.EndBody {
		out, err = museBoolField(out, 2, true)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func museDecodeBodyChunk(data []byte) (*museBodyChunk, error) {
	c := &museBodyChunk{}
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return nil, err
		}
		off = next
		switch field {
		case 1:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			c.Data, off, err = museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
		case 2:
			if wire != wireVarint {
				return nil, errMuseProto
			}
			v, next, err := museReadVarint(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			c.EndBody = v != 0
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return nil, err
			}
		}
	}
	return c, nil
}

func museEncodeReset(r *museReset) ([]byte, error) {
	if r.Code < 0 || r.Code > 6 {
		return nil, errMuseProto
	}
	var out []byte
	var err error
	if r.Code != 0 {
		out, err = museInt32Field(out, 1, r.Code)
		if err != nil {
			return nil, err
		}
	}
	if r.Reason != "" {
		out, err = museStringField(out, 2, r.Reason)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func museDecodeReset(data []byte) (*museReset, error) {
	r := &museReset{}
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return nil, err
		}
		off = next
		switch field {
		case 1:
			if wire != wireVarint {
				return nil, errMuseProto
			}
			v, next, err := museReadVarint(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			r.Code, err = museDecodeInt32(v)
			if err != nil || r.Code < 0 || r.Code > 6 {
				return nil, errMuseProto
			}
		case 2:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			raw, next, err := museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			r.Reason, err = museDecodeString(raw)
			if err != nil {
				return nil, err
			}
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return nil, err
			}
		}
	}
	return r, nil
}

func museEncodeServiceFrame(f *museServiceFrame) ([]byte, error) {
	var out []byte
	var err error
	if f.StreamID != 0 {
		out, err = museInt64Field(out, 1, f.StreamID)
		if err != nil {
			return nil, err
		}
	}
	switch f.Kind {
	case museFrameNone:
		if f.Request != nil || f.Response != nil || f.Chunk != nil || f.Reset != nil {
			return nil, errMuseProto
		}
		return out, nil
	case museFrameRequest:
		if f.Request == nil {
			return nil, errMuseProto
		}
		enc, err := museEncodeAppRequest(f.Request)
		if err != nil {
			return nil, err
		}
		return museDelimitedField(out, 2, enc)
	case museFrameResponse:
		if f.Response == nil {
			return nil, errMuseProto
		}
		enc, err := museEncodeAppResponse(f.Response)
		if err != nil {
			return nil, err
		}
		return museDelimitedField(out, 3, enc)
	case museFrameBodyChunk:
		if f.Chunk == nil {
			return nil, errMuseProto
		}
		enc, err := museEncodeBodyChunk(f.Chunk)
		if err != nil {
			return nil, err
		}
		return museDelimitedField(out, 4, enc)
	case museFrameReset:
		if f.Reset == nil {
			return nil, errMuseProto
		}
		enc, err := museEncodeReset(f.Reset)
		if err != nil {
			return nil, err
		}
		return museDelimitedField(out, 5, enc)
	}
	return nil, errMuseProto
}

func museDecodeServiceFrame(data []byte) (*museServiceFrame, error) {
	f := &museServiceFrame{}
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return nil, err
		}
		off = next
		switch field {
		case 1:
			if wire != wireVarint {
				return nil, errMuseProto
			}
			v, next, err := museReadVarint(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			f.StreamID = int64(v)
		case 2, 3, 4, 5:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			raw, next, err := museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			switch field {
			case 2:
				f.Kind = museFrameRequest
				f.Request, err = museDecodeAppRequest(raw)
			case 3:
				f.Kind = museFrameResponse
				f.Response, err = museDecodeAppResponse(raw)
			case 4:
				f.Kind = museFrameBodyChunk
				f.Chunk, err = museDecodeBodyChunk(raw)
			case 5:
				f.Kind = museFrameReset
				f.Reset, err = museDecodeReset(raw)
			}
			if err != nil {
				return nil, err
			}
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return nil, err
			}
		}
	}
	return f, nil
}

// ServiceRequest: device -> VM. service 0 (daemon) is omitted on the wire.
func museEncodeServiceRequest(service uint64, payload []byte) ([]byte, error) {
	if service > 3 {
		return nil, errMuseProto
	}
	var out []byte
	var err error
	if service != 0 {
		out, err = museVarintField(out, 1, service)
		if err != nil {
			return nil, err
		}
	}
	if len(payload) > 0 {
		out, err = museBytesField(out, 2, payload)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func museDecodeServiceRequest(data []byte) (uint64, []byte, error) {
	var service uint64
	var payload []byte
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return 0, nil, err
		}
		off = next
		switch field {
		case 1:
			if wire != wireVarint {
				return 0, nil, errMuseProto
			}
			service, off, err = museReadVarint(data, off)
			if err != nil || service > 3 {
				return 0, nil, errMuseProto
			}
		case 2:
			if wire != wireDelimited {
				return 0, nil, errMuseProto
			}
			payload, off, err = museReadDelimited(data, off)
			if err != nil {
				return 0, nil, err
			}
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return 0, nil, err
			}
		}
	}
	return service, payload, nil
}

// ServiceResponse: VM -> device. Empty payload is a protocol error upstream.
func museEncodeServiceResponse(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	return museBytesField(nil, 1, payload)
}

func museDecodeServiceResponse(data []byte) ([]byte, error) {
	var payload []byte
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return nil, err
		}
		off = next
		switch field {
		case 1:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			payload, off, err = museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return nil, err
			}
		}
	}
	return payload, nil
}

// ---- NoiseTransportFrame chunking (framing.py) ----

type museTransportFrame struct {
	ChunkID     int64
	ChunkIndex  uint32
	TotalChunks uint32
	Payload     []byte
}

func museEncodeTransportFrame(f *museTransportFrame) ([]byte, error) {
	var out []byte
	var err error
	if f.ChunkID != 0 {
		out, err = museInt64Field(out, 1, f.ChunkID)
		if err != nil {
			return nil, err
		}
	}
	if f.ChunkIndex != 0 {
		out, err = museUint32Field(out, 2, f.ChunkIndex)
		if err != nil {
			return nil, err
		}
	}
	if f.TotalChunks != 0 {
		out, err = museUint32Field(out, 3, f.TotalChunks)
		if err != nil {
			return nil, err
		}
	}
	if len(f.Payload) > 0 {
		out, err = museBytesField(out, 4, f.Payload)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func museDecodeTransportFrame(data []byte) (*museTransportFrame, error) {
	f := &museTransportFrame{TotalChunks: 1}
	off := 0
	for off < len(data) {
		field, wire, next, err := museReadKey(data, off)
		if err != nil {
			return nil, err
		}
		off = next
		switch field {
		case 1:
			if wire != wireVarint {
				return nil, errMuseProto
			}
			v, next, err := museReadVarint(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			f.ChunkID = int64(v)
		case 2, 3:
			if wire != wireVarint {
				return nil, errMuseProto
			}
			v, next, err := museReadVarint(data, off)
			if err != nil {
				return nil, err
			}
			off = next
			u, err := museDecodeUint32(v)
			if err != nil {
				return nil, err
			}
			if field == 2 {
				f.ChunkIndex = u
			} else {
				f.TotalChunks = u
			}
		case 4:
			if wire != wireDelimited {
				return nil, errMuseProto
			}
			f.Payload, off, err = museReadDelimited(data, off)
			if err != nil {
				return nil, err
			}
		default:
			off, err = museSkipField(data, off, wire)
			if err != nil {
				return nil, err
			}
		}
	}
	return f, nil
}

// museEncodeTransportFrames splits one logical payload into NoiseTransportFrame
// protobuf messages, mirroring framing.encode_noise_frames.
func museEncodeTransportFrames(data []byte, chunkID int64) ([][]byte, error) {
	total := (len(data) + museMaxChunkPayload - 1) / museMaxChunkPayload
	if total < 1 {
		total = 1
	}
	if total > museMaxTotalChunks {
		return nil, fmt.Errorf("muse proto: payload too large for noise framing (%d bytes)", len(data))
	}
	frames := make([][]byte, 0, total)
	for i := 0; i < total; i++ {
		var chunk []byte
		if len(data) > 0 {
			start := i * museMaxChunkPayload
			end := start + museMaxChunkPayload
			if end > len(data) {
				end = len(data)
			}
			chunk = data[start:end]
		}
		enc, err := museEncodeTransportFrame(&museTransportFrame{
			ChunkID:     chunkID,
			ChunkIndex:  uint32(i),
			TotalChunks: uint32(total),
			Payload:     chunk,
		})
		if err != nil {
			return nil, err
		}
		frames = append(frames, enc)
	}
	return frames, nil
}

type museAssembly struct {
	chunks    map[uint32][]byte
	total     uint32
	totalByte int
	createdAt time.Time
}

// museFrameDecoder reassembles chunked transport frames. Any protocol
// violation poisons it; the session must be discarded and reconnected.
type museFrameDecoder struct {
	pending  map[int64]*museAssembly
	poisoned bool
}

func newMuseFrameDecoder() *museFrameDecoder {
	return &museFrameDecoder{pending: make(map[int64]*museAssembly)}
}

func (d *museFrameDecoder) decode(frameBytes []byte) ([]byte, error) {
	if d.poisoned {
		return nil, errors.New("muse proto: frame decoder poisoned")
	}
	out, err := d.decodeInner(frameBytes)
	if err != nil {
		d.poisoned = true
		return nil, err
	}
	return out, nil
}

func (d *museFrameDecoder) decodeInner(frameBytes []byte) ([]byte, error) {
	frame, err := museDecodeTransportFrame(frameBytes)
	if err != nil {
		return nil, err
	}
	if frame.TotalChunks < 1 || frame.TotalChunks > museMaxTotalChunks {
		return nil, fmt.Errorf("muse proto: invalid totalChunks %d", frame.TotalChunks)
	}
	if frame.ChunkIndex >= frame.TotalChunks {
		return nil, fmt.Errorf("muse proto: chunkIndex %d out of range", frame.ChunkIndex)
	}
	if len(frame.Payload) > museMaxChunkPayload {
		return nil, errors.New("muse proto: chunk payload too large")
	}
	d.evictExpired()
	assembly := d.pending[frame.ChunkID]
	if assembly == nil {
		if len(d.pending) >= museMaxPendingFrames {
			return nil, errors.New("muse proto: too many pending assemblies")
		}
		assembly = &museAssembly{
			chunks:    make(map[uint32][]byte),
			total:     frame.TotalChunks,
			createdAt: time.Now(),
		}
		d.pending[frame.ChunkID] = assembly
	}
	if assembly.total != frame.TotalChunks {
		delete(d.pending, frame.ChunkID)
		return nil, errors.New("muse proto: inconsistent totalChunks")
	}
	if _, dup := assembly.chunks[frame.ChunkIndex]; dup {
		delete(d.pending, frame.ChunkID)
		return nil, errors.New("muse proto: duplicate chunkIndex")
	}
	assembly.totalByte += len(frame.Payload)
	if assembly.totalByte > museMaxAssemblyBytes {
		delete(d.pending, frame.ChunkID)
		return nil, errors.New("muse proto: assembly exceeded 1 MiB cap")
	}
	assembly.chunks[frame.ChunkIndex] = frame.Payload
	if uint32(len(assembly.chunks)) < assembly.total {
		return nil, nil
	}
	delete(d.pending, frame.ChunkID)
	if assembly.total == 1 {
		return assembly.chunks[0], nil
	}
	out := make([]byte, 0, assembly.totalByte)
	for i := uint32(0); i < assembly.total; i++ {
		out = append(out, assembly.chunks[i]...)
	}
	return out, nil
}

func (d *museFrameDecoder) evictExpired() {
	now := time.Now()
	for id, a := range d.pending {
		if now.Sub(a.createdAt) > museAssemblyTTL {
			delete(d.pending, id)
		}
	}
}
