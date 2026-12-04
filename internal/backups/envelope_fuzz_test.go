package backups

import (
	"bytes"
	"encoding/binary"
	"testing"
)

const envelopeFuzzCandidateLimit = 2*ChunkSize + headerSize + 128

const (
	envelopeFuzzCorrectContext uint8 = iota
	envelopeFuzzWrongTenant
	envelopeFuzzWrongKey
)

type envelopeFuzzSeed struct {
	name      string
	envelope  []byte
	context   uint8
	wantValid bool
}

func FuzzDecryptAndVerifyEnvelope(f *testing.F) {
	plaintext := bytes.Repeat([]byte("p"), ChunkSize+1)
	key := bytes.Clone(testWrappingKey)
	wrongKey := bytes.Repeat([]byte{0x6b}, 32)
	valid := encryptEnvelopeFuzzSeed(f, "tenant-a", key, plaintext)

	truncated := bytes.Clone(valid[:len(valid)-1])
	headerMutation := bytes.Clone(valid)
	headerMutation[0] ^= 0x80
	lengthMutation := bytes.Clone(valid)
	lengthMutation[headerSize] ^= 0x80
	firstRecordLength := int(binary.BigEndian.Uint32(valid[headerSize : headerSize+4]))
	chunkTagMutation := bytes.Clone(valid)
	chunkTagMutation[headerSize+4+firstRecordLength-1] ^= 1
	finalTagMutation := bytes.Clone(valid)
	finalTagMutation[len(finalTagMutation)-1] ^= 1
	trailing := append(bytes.Clone(valid), 0)

	seeds := []envelopeFuzzSeed{
		{name: "valid", envelope: valid, context: envelopeFuzzCorrectContext, wantValid: true},
		{name: "truncated", envelope: truncated, context: envelopeFuzzCorrectContext},
		{name: "mutated header", envelope: headerMutation, context: envelopeFuzzCorrectContext},
		{name: "mutated chunk length", envelope: lengthMutation, context: envelopeFuzzCorrectContext},
		{name: "mutated chunk tag", envelope: chunkTagMutation, context: envelopeFuzzCorrectContext},
		{name: "mutated final tag", envelope: finalTagMutation, context: envelopeFuzzCorrectContext},
		{name: "trailing bytes", envelope: trailing, context: envelopeFuzzCorrectContext},
		{name: "wrong tenant", envelope: valid, context: envelopeFuzzWrongTenant},
		{name: "wrong key", envelope: valid, context: envelopeFuzzWrongKey},
	}
	for _, seed := range seeds {
		f.Add(seed.envelope, seed.context)
	}

	options := Options{MaxPlaintextBytes: int64(len(plaintext))}
	f.Fuzz(func(t *testing.T, candidate []byte, rawContext uint8) {
		if len(candidate) > envelopeFuzzCandidateLimit {
			return
		}
		context := rawContext % 3
		tenant := "tenant-a"
		wrappingKey := key
		switch context {
		case envelopeFuzzWrongTenant:
			tenant = "tenant-b"
		case envelopeFuzzWrongKey:
			wrappingKey = wrongKey
		}

		var decrypted bytes.Buffer
		decryptErr := Decrypt(&decrypted, bytes.NewReader(candidate), tenant, wrappingKey, options)
		verifyErr := Verify(bytes.NewReader(candidate), tenant, wrappingKey, options)
		if (decryptErr == nil) != (verifyErr == nil) {
			t.Fatalf("Decrypt/Verify success mismatch: decrypt=%v verify=%v", decryptErr, verifyErr)
		}
		if decryptErr == nil && !bytes.Equal(decrypted.Bytes(), plaintext) {
			t.Fatalf("successful decrypt output differs from the original payload: got %d bytes, want %d", decrypted.Len(), len(plaintext))
		}

		for _, seed := range seeds {
			if rawContext != seed.context || !bytes.Equal(candidate, seed.envelope) {
				continue
			}
			if seed.wantValid && (decryptErr != nil || verifyErr != nil) {
				t.Fatalf("%s seed rejected: decrypt=%v verify=%v", seed.name, decryptErr, verifyErr)
			}
			if !seed.wantValid && (decryptErr == nil || verifyErr == nil) {
				t.Fatalf("%s seed accepted: decrypt=%v verify=%v", seed.name, decryptErr, verifyErr)
			}
			break
		}
	})
}

func encryptEnvelopeFuzzSeed(tb testing.TB, tenant string, key, plaintext []byte) []byte {
	tb.Helper()
	var sealed bytes.Buffer
	if err := Encrypt(&sealed, bytes.NewReader(plaintext), tenant, key, Options{MaxPlaintextBytes: int64(len(plaintext))}); err != nil {
		tb.Fatalf("encrypt envelope fuzz seed: %v", err)
	}
	return bytes.Clone(sealed.Bytes())
}
