package main

// Muse device-link Noise transport (Release Two).
//
// Noise_XX_25519_AESGCM_SHA256 initiator + transport framing, mirroring the
// official SDK's noise/noise_xx.py and noise/transport.py. The device is the
// initiator; static keys are ephemeral per session on both sides (auth rests
// on the WebSocket bearer at upgrade), so no persistent Noise keypair exists.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"sync"
)

const (
	museNoiseProtocolName = "Noise_XX_25519_AESGCM_SHA256"
	museDHKeyLen          = 32
	museAEADTagLen        = 16
	museMinMsg2Len        = museDHKeyLen + (museDHKeyLen + museAEADTagLen) + museAEADTagLen
	museMinMsg3Len        = museDHKeyLen + museAEADTagLen + museAEADTagLen
	museMaxSafeNonce      = (1 << 53) - 1
)

var errMuseNoise = errors.New("muse noise: protocol error")

// X25519 low-order points rejected by the SDK (noise_xx.py).
var museLowOrderPoints = [][]byte{
	make([]byte, 32),
	append([]byte{1}, make([]byte, 31)...),
	{0xe0, 0xeb, 0x7a, 0x7c, 0x3b, 0x41, 0xb8, 0xae, 0x16, 0x56, 0xe3, 0xfa, 0xf1, 0x9f, 0xc4, 0x6a, 0xda, 0x09, 0x8d, 0xeb, 0x9c, 0x32, 0xb1, 0xfd, 0x86, 0x62, 0x05, 0x16, 0x5f, 0x49, 0xb8, 0x00},
	{0x5f, 0x9c, 0x95, 0xbc, 0xa3, 0x50, 0x8c, 0x24, 0xb1, 0xd0, 0xb1, 0x55, 0x9c, 0x83, 0xef, 0x5b, 0x04, 0x44, 0x5c, 0xc4, 0x58, 0x1c, 0x8e, 0x86, 0xd8, 0x22, 0x4e, 0xdd, 0xd0, 0x9f, 0x11, 0x57},
	{0xec, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
	{0xed, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
	{0xee, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
}

func museHMACSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

// Noise HKDF (2 outputs): temp=HMAC(ck,ikm); out1=HMAC(temp,0x01);
// out2=HMAC(temp,out1||0x02).
func museNoiseHKDF2(ck, ikm []byte) ([]byte, []byte) {
	temp := museHMACSHA256(ck, ikm)
	out1 := museHMACSHA256(temp, []byte{0x01})
	out2 := museHMACSHA256(temp, append(append([]byte{}, out1...), 0x02))
	return out1, out2
}

func museNonceIV(nonce uint64) []byte {
	iv := make([]byte, 12)
	binary.BigEndian.PutUint64(iv[4:], nonce)
	return iv
}

// museCipherState mirrors noise_xx.CipherState: AES-256-GCM, nonce counter
// from 0, poisoned forever after any failure.
type museCipherState struct {
	mu       sync.Mutex
	aead     cipher.AEAD
	keyed    bool
	nonce    uint64
	poisoned bool
}

func (c *museCipherState) initializeKey(key []byte) error {
	if c.poisoned {
		return errMuseNoise
	}
	if len(key) != 32 {
		return errMuseNoise
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	c.aead = aead
	c.keyed = true
	c.nonce = 0
	return nil
}

func (c *museCipherState) hasKey() bool { return c.keyed }

func (c *museCipherState) nextNonce() (uint64, error) {
	if c.nonce >= museMaxSafeNonce {
		c.poisoned = true
		return 0, errMuseNoise
	}
	n := c.nonce
	c.nonce++
	return n, nil
}

func (c *museCipherState) encryptWithAD(ad, plaintext []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.poisoned {
		return nil, errMuseNoise
	}
	if !c.keyed {
		return append([]byte{}, plaintext...), nil
	}
	n, err := c.nextNonce()
	if err != nil {
		return nil, err
	}
	out := c.aead.Seal(nil, museNonceIV(n), plaintext, ad)
	return out, nil
}

func (c *museCipherState) decryptWithAD(ad, ciphertext []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.poisoned {
		return nil, errMuseNoise
	}
	if !c.keyed {
		return append([]byte{}, ciphertext...), nil
	}
	n, err := c.nextNonce()
	if err != nil {
		return nil, err
	}
	out, err := c.aead.Open(nil, museNonceIV(n), ciphertext, ad)
	if err != nil {
		c.poisoned = true
		return nil, errMuseNoise
	}
	return out, nil
}

type museKeyPair struct {
	priv *ecdh.PrivateKey
	pub  []byte
}

func museGenerateKeyPair() (*museKeyPair, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &museKeyPair{priv: priv, pub: priv.PublicKey().Bytes()}, nil
}

func museDH(priv *ecdh.PrivateKey, pub []byte) ([]byte, error) {
	if len(pub) != museDHKeyLen {
		return nil, errMuseNoise
	}
	for _, low := range museLowOrderPoints {
		if subtle.ConstantTimeCompare(pub, low) == 1 {
			return nil, errMuseNoise
		}
	}
	remote, err := ecdh.X25519().NewPublicKey(pub)
	if err != nil {
		return nil, errMuseNoise
	}
	shared, err := priv.ECDH(remote)
	if err != nil {
		return nil, errMuseNoise
	}
	if subtle.ConstantTimeCompare(shared, make([]byte, 32)) == 1 {
		return nil, errMuseNoise
	}
	return shared, nil
}

// museSymmetricState mirrors noise_xx._SymmetricState.
type museSymmetricState struct {
	ck     []byte
	h      []byte
	cipher *museCipherState
}

func (s *museSymmetricState) initialize() {
	padded := make([]byte, 32)
	copy(padded, museNoiseProtocolName)
	s.h = padded
	s.ck = append([]byte{}, padded...)
	s.cipher = &museCipherState{}
	s.mixHash(nil)
}

func (s *museSymmetricState) mixHash(data []byte) {
	h := sha256.New()
	h.Write(s.h)
	h.Write(data)
	s.h = h.Sum(nil)
}

func (s *museSymmetricState) mixKey(ikm []byte) error {
	ck, k := museNoiseHKDF2(s.ck, ikm)
	s.ck = ck
	s.cipher = &museCipherState{}
	return s.cipher.initializeKey(k)
}

func (s *museSymmetricState) encryptAndHash(plaintext []byte) ([]byte, error) {
	ct, err := s.cipher.encryptWithAD(s.h, plaintext)
	if err != nil {
		return nil, err
	}
	s.mixHash(ct)
	return ct, nil
}

func (s *museSymmetricState) decryptAndHash(ciphertext []byte) ([]byte, error) {
	pt, err := s.cipher.decryptWithAD(s.h, ciphertext)
	if err != nil {
		return nil, err
	}
	s.mixHash(ciphertext)
	return pt, nil
}

func (s *museSymmetricState) split() (*museCipherState, *museCipherState, error) {
	k1, k2 := museNoiseHKDF2(s.ck, nil)
	s.ck = make([]byte, 32)
	s.h = make([]byte, 32)
	c1 := &museCipherState{}
	if err := c1.initializeKey(k1); err != nil {
		return nil, nil, err
	}
	c2 := &museCipherState{}
	if err := c2.initializeKey(k2); err != nil {
		return nil, nil, err
	}
	return c1, c2, nil
}

// museNoiseInitiator mirrors noise_xx.NoiseXXInitiator.
type museNoiseInitiator struct {
	ss    *museSymmetricState
	e     *museKeyPair
	s     *museKeyPair
	re    []byte
	rs    []byte
	phase int
}

const (
	musePhaseCreated = iota
	musePhaseInitialized
	musePhaseMsg1Sent
	musePhaseMsg2Read
	musePhaseMsg3Sent
	musePhaseSplit
	musePhaseDead
)

func newMuseNoiseInitiator() *museNoiseInitiator {
	return &museNoiseInitiator{ss: &museSymmetricState{}, phase: musePhaseCreated}
}

func (n *museNoiseInitiator) requirePhase(want int) error {
	if n.phase == musePhaseDead || n.phase != want {
		return errMuseNoise
	}
	return nil
}

func (n *museNoiseInitiator) initialize() error {
	if err := n.requirePhase(musePhaseCreated); err != nil {
		return err
	}
	n.ss.initialize()
	n.phase = musePhaseInitialized
	return nil
}

func (n *museNoiseInitiator) writeMessage1() ([]byte, error) {
	if err := n.requirePhase(musePhaseInitialized); err != nil {
		return nil, err
	}
	e, err := museGenerateKeyPair()
	if err != nil {
		n.phase = musePhaseDead
		return nil, err
	}
	n.e = e
	n.ss.mixHash(e.pub)
	if _, err := n.ss.encryptAndHash(nil); err != nil {
		n.phase = musePhaseDead
		return nil, err
	}
	n.phase = musePhaseMsg1Sent
	return append([]byte{}, e.pub...), nil
}

func (n *museNoiseInitiator) readMessage2(msg []byte) ([]byte, error) {
	if err := n.requirePhase(musePhaseMsg1Sent); err != nil {
		return nil, err
	}
	if len(msg) < museMinMsg2Len {
		n.phase = musePhaseDead
		return nil, errMuseNoise
	}
	fail := func(err error) ([]byte, error) {
		n.phase = musePhaseDead
		return nil, err
	}
	off := 0
	n.re = append([]byte{}, msg[off:off+museDHKeyLen]...)
	n.ss.mixHash(n.re)
	off += museDHKeyLen
	if n.e == nil {
		return fail(errMuseNoise)
	}
	ee, err := museDH(n.e.priv, n.re)
	if err != nil {
		return fail(err)
	}
	if err := n.ss.mixKey(ee); err != nil {
		return fail(err)
	}
	rs, err := n.ss.decryptAndHash(msg[off : off+museDHKeyLen+museAEADTagLen])
	if err != nil {
		return fail(err)
	}
	n.rs = rs
	off += museDHKeyLen + museAEADTagLen
	es, err := museDH(n.e.priv, n.rs)
	if err != nil {
		return fail(err)
	}
	if err := n.ss.mixKey(es); err != nil {
		return fail(err)
	}
	payload, err := n.ss.decryptAndHash(msg[off:])
	if err != nil {
		return fail(err)
	}
	n.phase = musePhaseMsg2Read
	return payload, nil
}

func (n *museNoiseInitiator) writeMessage3() ([]byte, error) {
	if err := n.requirePhase(musePhaseMsg2Read); err != nil {
		return nil, err
	}
	fail := func(err error) ([]byte, error) {
		n.phase = musePhaseDead
		return nil, err
	}
	s, err := museGenerateKeyPair()
	if err != nil {
		return fail(err)
	}
	n.s = s
	encS, err := n.ss.encryptAndHash(s.pub)
	if err != nil {
		return fail(err)
	}
	if n.re == nil {
		return fail(errMuseNoise)
	}
	se, err := museDH(s.priv, n.re)
	if err != nil {
		return fail(err)
	}
	if err := n.ss.mixKey(se); err != nil {
		return fail(err)
	}
	encPayload, err := n.ss.encryptAndHash(nil)
	if err != nil {
		return fail(err)
	}
	n.phase = musePhaseMsg3Sent
	return append(append([]byte{}, encS...), encPayload...), nil
}

func (n *museNoiseInitiator) split() (*museCipherState, *museCipherState, error) {
	if err := n.requirePhase(musePhaseMsg3Sent); err != nil {
		return nil, nil, err
	}
	n.phase = musePhaseSplit
	c1, c2, err := n.ss.split()
	n.e, n.s, n.re, n.rs = nil, nil, nil, nil
	return c1, c2, err
}

// museTransport mirrors noise/transport.NoiseTransport: encrypts
// ServiceRequest frames (device -> VM) and decrypts ServiceResponse frames.
type museTransport struct {
	send         *museCipherState
	recv         *museCipherState
	decoder      *museFrameDecoder
	nextStreamID int64
	dead         bool
}

func newMuseTransport(send, recv *museCipherState) *museTransport {
	return &museTransport{send: send, recv: recv, decoder: newMuseFrameDecoder(), nextStreamID: 1}
}

func museRandomInt64() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 1
	}
	return int64(binary.BigEndian.Uint64(b[:]))
}

func (t *museTransport) encryptRequest(frame *museServiceFrame) ([][]byte, error) {
	if t.dead {
		return nil, errMuseNoise
	}
	frameBytes, err := museEncodeServiceFrame(frame)
	if err != nil {
		t.dead = true
		return nil, err
	}
	reqBytes, err := museEncodeServiceRequest(0, frameBytes)
	if err != nil {
		t.dead = true
		return nil, err
	}
	protoFrames, err := museEncodeTransportFrames(reqBytes, museRandomInt64())
	if err != nil {
		t.dead = true
		return nil, err
	}
	out := make([][]byte, 0, len(protoFrames))
	for _, pf := range protoFrames {
		ct, err := t.send.encryptWithAD(nil, pf)
		if err != nil {
			t.dead = true
			return nil, err
		}
		out = append(out, ct)
	}
	return out, nil
}

// sendAppRequest encrypts one ApplicationRequest frame on a fresh stream
// (mirrors NoiseTransport._send_application_request).
func (t *museTransport) sendAppRequest(verb, path string, body []byte, headers []museHeader, endBody bool) (int64, [][]byte, error) {
	if t.dead {
		return 0, nil, errMuseNoise
	}
	streamID := t.nextStreamID
	t.nextStreamID++
	frames, err := t.encryptRequest(&museServiceFrame{
		StreamID: streamID,
		Kind:     museFrameRequest,
		Request:  &museAppRequest{Verb: verb, Path: path, Headers: headers, Body: body, EndBody: endBody},
	})
	if err != nil {
		return 0, nil, err
	}
	return streamID, frames, nil
}

// startStreamRequest opens a streaming request (end_body=false) and returns
// its stream id plus the encrypted frames to write, in order.
func (t *museTransport) startStreamRequest(verb, path string, headers []museHeader) (int64, [][]byte, error) {
	return t.sendAppRequest(verb, path, nil, headers, false)
}

// encryptHTTPRequest sends a complete request with an inline body
// (end_body=true; mirrors NoiseTransport.encrypt_http_request). Used for
// device-originated requests such as POST /chat/stream.
func (t *museTransport) encryptHTTPRequest(verb, path string, body []byte, headers []museHeader) (int64, [][]byte, error) {
	return t.sendAppRequest(verb, path, body, headers, true)
}

func (t *museTransport) encryptBodyChunk(streamID int64, data []byte, endBody bool) ([][]byte, error) {
	return t.encryptRequest(&museServiceFrame{
		StreamID: streamID,
		Kind:     museFrameBodyChunk,
		Chunk:    &museBodyChunk{Data: data, EndBody: endBody},
	})
}

func (t *museTransport) encryptReset(streamID int64, code int32, reason string) ([][]byte, error) {
	return t.encryptRequest(&museServiceFrame{
		StreamID: streamID,
		Kind:     museFrameReset,
		Reset:    &museReset{Code: code, Reason: reason},
	})
}

// decryptFrame decrypts one WebSocket binary message. It returns (nil, nil)
// while a multi-chunk message is still incomplete.
func (t *museTransport) decryptFrame(ciphertext []byte) (*museServiceFrame, error) {
	if t.dead {
		return nil, errMuseNoise
	}
	plain, err := t.recv.decryptWithAD(nil, ciphertext)
	if err != nil {
		t.dead = true
		return nil, err
	}
	reassembled, err := t.decoder.decode(plain)
	if err != nil {
		t.dead = true
		return nil, err
	}
	if reassembled == nil {
		return nil, nil
	}
	payload, err := museDecodeServiceResponse(reassembled)
	if err != nil {
		t.dead = true
		return nil, err
	}
	if len(payload) == 0 {
		t.dead = true
		return nil, errors.New("muse noise: empty ServiceResponse payload")
	}
	frame, err := museDecodeServiceFrame(payload)
	if err != nil {
		t.dead = true
		return nil, err
	}
	switch frame.Kind {
	case museFrameResponse, museFrameBodyChunk, museFrameReset:
		return frame, nil
	case museFrameRequest:
		t.dead = true
		return nil, errors.New("muse noise: unexpected request frame from server")
	default:
		return nil, nil
	}
}
