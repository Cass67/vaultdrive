package crypt

import (
	"bytes"
	"crypto/rand"
	"io"
	"testing"
)

func TestEncryptDecryptFullStream(t *testing.T) {
	c, err := NewCipher("correct-horse-battery-staple", "my-optional-salt", NameModeStandard)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	sizes := []int{0, 1, 15, 16, 1024, BlockDataSize - 1, BlockDataSize, BlockDataSize + 1, BlockDataSize*3 + 777}
	for _, sz := range sizes {
		plain := make([]byte, sz)
		if _, err := io.ReadFull(rand.Reader, plain); err != nil {
			t.Fatalf("rand: %v", err)
		}

		encReader, err := c.EncryptReader(bytes.NewReader(plain))
		if err != nil {
			t.Fatalf("EncryptReader(%d): %v", sz, err)
		}
		ciphertext, err := io.ReadAll(encReader)
		if err != nil {
			t.Fatalf("ReadAll enc(%d): %v", sz, err)
		}

		if int64(len(ciphertext)) != EncryptedSize(int64(sz)) {
			t.Fatalf("size %d: got enc len %d, want %d", sz, len(ciphertext), EncryptedSize(int64(sz)))
		}
		gotPlainSize, err := DecryptedSize(int64(len(ciphertext)))
		if err != nil || gotPlainSize != int64(sz) {
			t.Fatalf("DecryptedSize(%d): got (%d, %v)", sz, gotPlainSize, err)
		}

		decReader := c.DecryptReader(bytes.NewReader(ciphertext))
		gotPlain, err := io.ReadAll(decReader)
		if err != nil {
			t.Fatalf("DecryptReader(%d): %v", sz, err)
		}
		if !bytes.Equal(plain, gotPlain) {
			t.Fatalf("roundtrip mismatch for size %d", sz)
		}
	}
}

func TestRangeSeekingAcrossChunkBoundaries(t *testing.T) {
	c, err := NewCipher("super-secret-pass", "", NameModeStandard)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	// 250 KiB spans 4 blocks (64 KiB each)
	plain := make([]byte, 250*1024+123)
	if _, err := io.ReadFull(rand.Reader, plain); err != nil {
		t.Fatalf("rand: %v", err)
	}

	encReader, err := c.EncryptReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatalf("EncryptReader: %v", err)
	}
	ciphertext, err := io.ReadAll(encReader)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	nonce, err := ParseHeader(ciphertext[:FileHeaderSize])
	if err != nil {
		t.Fatalf("ParseHeader: %v", err)
	}

	cases := [][2]int64{
		{0, 0},
		{0, 100},
		{BlockDataSize - 10, BlockDataSize + 10}, // spans block 0 -> 1
		{BlockDataSize*2 + 5, BlockDataSize*3 + 500},    // spans block 2 -> 3
		{int64(len(plain)) - 50, int64(len(plain)) - 1}, // tail of file
		{0, int64(len(plain)) - 1},                      // full file
	}

	for _, tc := range cases {
		start, end := tc[0], tc[1]
		plan, err := PlanRange(start, end, int64(len(ciphertext)))
		if err != nil {
			t.Fatalf("PlanRange(%d,%d): %v", start, end, err)
		}
		slice := ciphertext[plan.EncStart : plan.EncEnd+1]
		got, err := io.ReadAll(c.DecryptRangeReader(nonce, plan, bytes.NewReader(slice)))
		if err != nil {
			t.Fatalf("DecryptRangeReader(%d,%d): %v", start, end, err)
		}
		want := plain[start : end+1]
		if !bytes.Equal(got, want) {
			t.Fatalf("range [%d,%d]: got %d bytes, want %d bytes, content mismatch", start, end, len(got), len(want))
		}
	}
}

func TestFilenameEncryptionRoundTrip(t *testing.T) {
	c, err := NewCipher("passphrase", "salt123", NameModeStandard)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	names := []string{
		"a",
		"vacation_2026.mp4",
		"My Secret Folder (2026)",
		"日本語ファイル.pdf",
		"1234567890123456", // exact 16-byte AES block boundary
	}
	for _, name := range names {
		enc := c.EncryptSegment(name)
		if enc == name {
			t.Fatalf("expected %q to be encrypted", name)
		}
		dec, err := c.DecryptSegment(enc)
		if err != nil {
			t.Fatalf("DecryptSegment(%q): %v", name, err)
		}
		if dec != name {
			t.Fatalf("got %q, want %q", dec, name)
		}
	}
}

func TestWrongKeyFails(t *testing.T) {
	c1, _ := NewCipher("key-one", "", NameModeStandard)
	c2, _ := NewCipher("key-two", "", NameModeStandard)

	encReader, _ := c1.EncryptReader(bytes.NewReader([]byte("secret payload")))
	ct, _ := io.ReadAll(encReader)

	_, err := io.ReadAll(c2.DecryptReader(bytes.NewReader(ct)))
	if err == nil {
		t.Fatal("expected decryption with wrong key to fail")
	}
}
