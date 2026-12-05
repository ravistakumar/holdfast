// Package ulid generates prefixed, lexicographically sortable identifiers.
//
// An ID looks like "mem_01jf8k2n3p4q5r6s7t8v9w0xyz": a short type prefix, an
// underscore, and a 26-character ULID (48 bits of millisecond time followed by
// 80 bits of entropy, Crockford base32, lowercase). IDs created later sort
// later, which keeps logs and listings readable, and the prefix tells a human
// or an agent what kind of record an ID refers to.
package ulid

import (
	"crypto/rand"
	"sync"
	"time"
)

// alphabet is Crockford's base32 in lowercase: no i, l, o or u.
const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"

var (
	mu          sync.Mutex
	lastMillis  uint64
	lastEntropy [10]byte
)

// New returns prefix + "_" + a ULID for time t. It is safe for concurrent use.
// IDs generated within the same millisecond are strictly increasing.
func New(prefix string, t time.Time) string {
	ms := uint64(t.UnixMilli())
	var entropy [10]byte

	mu.Lock()
	if ms == lastMillis {
		// Same millisecond as the previous ID: add one to its entropy so the
		// new ID still sorts after it.
		entropy = lastEntropy
		for i := len(entropy) - 1; i >= 0; i-- {
			entropy[i]++
			if entropy[i] != 0 {
				break
			}
		}
	} else if _, err := rand.Read(entropy[:]); err != nil {
		mu.Unlock()
		panic("ulid: reading random bytes: " + err.Error())
	}
	lastMillis, lastEntropy = ms, entropy
	mu.Unlock()

	var b [26]byte
	// 48-bit timestamp, 10 characters.
	b[0] = alphabet[(ms>>45)&0x1f]
	b[1] = alphabet[(ms>>40)&0x1f]
	b[2] = alphabet[(ms>>35)&0x1f]
	b[3] = alphabet[(ms>>30)&0x1f]
	b[4] = alphabet[(ms>>25)&0x1f]
	b[5] = alphabet[(ms>>20)&0x1f]
	b[6] = alphabet[(ms>>15)&0x1f]
	b[7] = alphabet[(ms>>10)&0x1f]
	b[8] = alphabet[(ms>>5)&0x1f]
	b[9] = alphabet[ms&0x1f]
	// 80-bit entropy, 16 characters.
	e := entropy
	b[10] = alphabet[(e[0]&0xf8)>>3]
	b[11] = alphabet[((e[0]&0x07)<<2)|((e[1]&0xc0)>>6)]
	b[12] = alphabet[(e[1]&0x3e)>>1]
	b[13] = alphabet[((e[1]&0x01)<<4)|((e[2]&0xf0)>>4)]
	b[14] = alphabet[((e[2]&0x0f)<<1)|((e[3]&0x80)>>7)]
	b[15] = alphabet[(e[3]&0x7c)>>2]
	b[16] = alphabet[((e[3]&0x03)<<3)|((e[4]&0xe0)>>5)]
	b[17] = alphabet[e[4]&0x1f]
	b[18] = alphabet[(e[5]&0xf8)>>3]
	b[19] = alphabet[((e[5]&0x07)<<2)|((e[6]&0xc0)>>6)]
	b[20] = alphabet[(e[6]&0x3e)>>1]
	b[21] = alphabet[((e[6]&0x01)<<4)|((e[7]&0xf0)>>4)]
	b[22] = alphabet[((e[7]&0x0f)<<1)|((e[8]&0x80)>>7)]
	b[23] = alphabet[(e[8]&0x7c)>>2]
	b[24] = alphabet[((e[8]&0x03)<<3)|((e[9]&0xe0)>>5)]
	b[25] = alphabet[e[9]&0x1f]

	return prefix + "_" + string(b[:])
}
