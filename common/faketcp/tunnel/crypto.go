// Package tunnel is the protocol that runs over a taken-over faketcp
// connection: the key exchange carried in the anytls upgrade, encrypted
// records, and the sessions and UDP flows built on them. It does not depend
// on the dataplane, which it reaches through Link.
package tunnel

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
)

// Version is the protocol version carried in the offer and the answer.
const Version = 1

const (
	offerLen  = 1 + 32 + 4
	answerLen = 1 + 32
	keyInfo   = "anytls-faketcp/1"
)

// Offer is what the client sends in the anytls upgrade request.
type Offer struct {
	Public []byte
	// Heartbeat is how often the client sends a ping, which tells the server
	// how long a silent client may still be alive.
	Heartbeat time.Duration
}

func (o Offer) Marshal() []byte {
	b := make([]byte, offerLen)
	b[0] = Version
	copy(b[1:33], o.Public)
	binary.BigEndian.PutUint32(b[33:], uint32(min(o.Heartbeat/time.Millisecond, math.MaxUint32)))
	return b
}

func ParseOffer(b []byte) (Offer, error) {
	if len(b) < offerLen || b[0] != Version {
		return Offer{}, E.New("faketcp: unsupported offer")
	}
	return Offer{
		Public:    append([]byte(nil), b[1:33]...),
		Heartbeat: time.Duration(binary.BigEndian.Uint32(b[33:])) * time.Millisecond,
	}, nil
}

// Answer is what the server sends back when it accepts the upgrade.
type Answer struct {
	Public []byte
}

func (a Answer) Marshal() []byte {
	b := make([]byte, answerLen)
	b[0] = Version
	copy(b[1:], a.Public)
	return b
}

func ParseAnswer(b []byte) (Answer, error) {
	if len(b) < answerLen || b[0] != Version {
		return Answer{}, E.New("faketcp: unsupported answer")
	}
	return Answer{Public: append([]byte(nil), b[1:33]...)}, nil
}

// KeyPair is an ephemeral X25519 key.
type KeyPair struct {
	private *ecdh.PrivateKey
}

func NewKeyPair() (*KeyPair, error) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &KeyPair{private: key}, nil
}

func (k *KeyPair) Public() []byte {
	return k.private.PublicKey().Bytes()
}

// Keys are the record keys of one session, for each direction.
type Keys struct {
	send *sealer
	recv *opener
}

// DeriveKeys derives the session keys from an X25519 exchange made inside
// the authenticated anytls session, so they are as private as that session
// is. The password hash is mixed in as the salt; it does not protect against
// a man in the middle of the TLS layer (a client that skips certificate
// verification), which reads the hash from the anytls authentication.
func DeriveKeys(own *KeyPair, peerPublic []byte, passwordSha256 [32]byte, clientPublic, serverPublic []byte, isClient bool) (*Keys, error) {
	peer, err := ecdh.X25519().NewPublicKey(peerPublic)
	if err != nil {
		return nil, E.Cause(err, "faketcp: peer key")
	}
	shared, err := own.private.ECDH(peer)
	if err != nil {
		return nil, E.Cause(err, "faketcp: key exchange")
	}
	info := make([]byte, 0, len(keyInfo)+64)
	info = append(info, keyInfo...)
	info = append(info, clientPublic...)
	info = append(info, serverPublic...)
	material, err := hkdf.Key(sha256.New, shared, passwordSha256[:], string(info), 128)
	if err != nil {
		return nil, err
	}
	c2s, err := newDirection(material[0:32], material[32:64])
	if err != nil {
		return nil, err
	}
	s2c, err := newDirection(material[64:96], material[96:128])
	if err != nil {
		return nil, err
	}
	if isClient {
		return &Keys{send: &sealer{direction: c2s}, recv: &opener{direction: s2c}}, nil
	}
	return &Keys{send: &sealer{direction: s2c}, recv: &opener{direction: c2s}}, nil
}

// A record is
//
//	[8: counter XOR mask] [AES-256-GCM(plaintext) with its 16-byte tag]
//
// The nonce is the counter, and the mask is AES(hp key, first 16 bytes of
// the ciphertext), as QUIC protects its packet numbers, so the counter does
// not show on the wire.
const (
	counterLen = 8
	tagLen     = 16
	// Overhead is what a record adds to its plaintext.
	Overhead = counterLen + tagLen
)

type direction struct {
	aead cipher.AEAD
	hp   cipher.Block
}

func newDirection(key, hpKey []byte) (direction, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return direction{}, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return direction{}, err
	}
	hp, err := aes.NewCipher(hpKey)
	if err != nil {
		return direction{}, err
	}
	return direction{aead: aead, hp: hp}, nil
}

func (d direction) mask(sample []byte) uint64 {
	var out [16]byte
	d.hp.Encrypt(out[:], sample[:16])
	return binary.BigEndian.Uint64(out[:])
}

type sealer struct {
	direction
	counter uint64
}

// seal encrypts a record in place. record is counterLen bytes of space, the
// plaintext, then tagLen bytes of space. Callers serialise seal.
func (s *sealer) seal(record []byte) {
	n := s.counter
	s.counter++
	var nonce [12]byte
	binary.BigEndian.PutUint64(nonce[4:], n)
	plaintext := record[counterLen : len(record)-tagLen]
	s.aead.Seal(plaintext[:0], nonce[:], plaintext, nil)
	binary.BigEndian.PutUint64(record, n^s.mask(record[counterLen:]))
}

type opener struct {
	direction
	replay replayWindow
}

// open decrypts a record in place and returns its plaintext. It is called
// from the session's receive loop only.
func (o *opener) open(record []byte) ([]byte, error) {
	if len(record) < Overhead {
		return nil, errShortRecord
	}
	n := binary.BigEndian.Uint64(record) ^ o.mask(record[counterLen:])
	if n >= maxCounter {
		// No sender gets near; refusing keeps the window arithmetic far
		// from overflow.
		return nil, errReplay
	}
	if !o.replay.check(n) {
		return nil, errReplay
	}
	var nonce [12]byte
	binary.BigEndian.PutUint64(nonce[4:], n)
	plaintext, err := o.aead.Open(record[counterLen:counterLen], nonce[:], record[counterLen:], nil)
	if err != nil {
		return nil, errAuth
	}
	o.replay.update(n)
	return plaintext, nil
}

// maxCounter bounds the record counters a receiver takes; senders stop at
// MaxRecords.
const maxCounter = 1 << 62

var (
	errShortRecord = E.New("faketcp: short record")
	errReplay      = E.New("faketcp: replayed record")
	errAuth        = E.New("faketcp: record authentication failed")
)

// replayWindow accepts each counter once, within windowSize of the highest
// seen, as WireGuard does.
const windowSize = 4096

type replayWindow struct {
	highest uint64
	seen    bool
	bitmap  [windowSize / 64]uint64
}

func (w *replayWindow) check(n uint64) bool {
	if !w.seen || n > w.highest {
		return true
	}
	if w.highest-n >= windowSize {
		return false
	}
	bit := n % windowSize
	return w.bitmap[bit/64]&(1<<(bit%64)) == 0
}

func (w *replayWindow) update(n uint64) {
	if !w.seen || n > w.highest {
		var start uint64
		if w.seen {
			start = w.highest + 1
		} else {
			start = n
		}
		if n-start >= windowSize {
			w.bitmap = [windowSize / 64]uint64{}
		} else {
			// Counted, not compared, so that it ends at any n.
			for i, count := start, n-start+1; count > 0; i, count = i+1, count-1 {
				bit := i % windowSize
				w.bitmap[bit/64] &^= 1 << (bit % 64)
			}
		}
		w.highest = n
		w.seen = true
	}
	bit := n % windowSize
	w.bitmap[bit/64] |= 1 << (bit % 64)
}
