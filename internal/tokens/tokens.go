// Package tokens generates and checks the format of stewrd access tokens:
//
//	stewrd_<kind>_<30 random base62 characters><6-character base62 CRC32 checksum>
//
// kind is p (personal), t (team) or o (org). The fixed prefix lets secret scanners (GitHub,
// GitLab) recognise leaked tokens, and the checksum lets them (and stewrd) reject typos and
// made-up strings without a database lookup. Only a token's SHA-256 hash is ever stored.
package tokens

import (
	"crypto/rand"
	"errors"
	"hash/crc32"
	"math/big"
	"strings"
)

type Kind string

const (
	Personal Kind = "personal"
	Team     Kind = "team"
	Org      Kind = "org"
)

var kindLetter = map[Kind]byte{Personal: 'p', Team: 't', Org: 'o'}

// Pattern is a regular expression matching stewrd tokens, for secret-scanning custom patterns.
const Pattern = `stewrd_[pto]_[0-9A-Za-z]{36}`

const (
	alphabet  = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	randomLen = 30 // ~178 bits
	checkLen  = 6
)

// Generate returns a new random token of kind k.
func Generate(k Kind) string {
	var b strings.Builder
	b.WriteString("stewrd_")
	b.WriteByte(kindLetter[k])
	b.WriteByte('_')
	body := make([]byte, randomLen)
	max := big.NewInt(int64(len(alphabet)))
	for i := range body {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err) // crypto/rand doesn't fail on supported platforms
		}
		body[i] = alphabet[n.Int64()]
	}
	b.Write(body)
	b.WriteString(checksum(body))
	return b.String()
}

func checksum(body []byte) string {
	n := crc32.ChecksumIEEE(body)
	out := make([]byte, checkLen)
	for i := checkLen - 1; i >= 0; i-- {
		out[i] = alphabet[n%uint32(len(alphabet))]
		n /= uint32(len(alphabet))
	}
	return string(out)
}

// ErrNotAToken means the string isn't a well-formed stewrd token (or failed its checksum).
var ErrNotAToken = errors.New("not a stewrd token")

// Parse checks a token's format and checksum, and returns its kind. It says nothing about
// whether the token exists or is still valid.
func Parse(s string) (Kind, error) {
	rest, ok := strings.CutPrefix(s, "stewrd_")
	if !ok || len(rest) != 2+randomLen+checkLen || rest[1] != '_' {
		return "", ErrNotAToken
	}
	var kind Kind
	for k, l := range kindLetter {
		if rest[0] == l {
			kind = k
		}
	}
	if kind == "" {
		return "", ErrNotAToken
	}
	body, sum := rest[2:2+randomLen], rest[2+randomLen:]
	for i := 0; i < len(rest[2:]); i++ {
		if !strings.ContainsRune(alphabet, rune(rest[2+i])) {
			return "", ErrNotAToken
		}
	}
	if checksum([]byte(body)) != sum {
		return "", ErrNotAToken
	}
	return kind, nil
}
