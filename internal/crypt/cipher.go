package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/scrypt"
)

const (
	FileMagicSize   = 8
	FileNonceSize   = 24
	FileHeaderSize  = FileMagicSize + FileNonceSize   // 32 bytes
	BlockHeaderSize = secretbox.Overhead              // 16 bytes
	BlockDataSize   = 64 * 1024                       // 65536 bytes
	BlockSize       = BlockHeaderSize + BlockDataSize // 65552 bytes
)

var (
	fileMagic   = [FileMagicSize]byte{'R', 'C', 'L', 'O', 'N', 'E', 0x00, 0x00}
	defaultSalt = []byte{0xA8, 0x0D, 0xF4, 0x3A, 0x8F, 0xBD, 0x03, 0x08, 0xA7, 0xCA, 0xB8, 0x3E, 0x58, 0x1F, 0x86, 0xB1}
	// rclone's fixed obscure key for generating rclone.conf snippets
	rcloneObscureKey = []byte{
		0x9c, 0x93, 0x5b, 0x48, 0x73, 0x0a, 0x55, 0x4d,
		0x6b, 0xfd, 0x7c, 0x63, 0xc8, 0x86, 0xa9, 0x2b,
		0xd3, 0x90, 0x19, 0x8e, 0xb8, 0x12, 0x8a, 0xfb,
		0xf4, 0xde, 0x16, 0x2b, 0x8b, 0x95, 0xf6, 0x38,
	}

	ErrBadHeader     = errors.New("invalid rclone crypt header")
	ErrBadBlock      = errors.New("failed to authenticate encrypted block (wrong key or corrupted data)")
	ErrBadFilename   = errors.New("failed to decrypt filename")
	ErrTruncatedFile = errors.New("encrypted file is truncated")
)

var base32Hex = base32.HexEncoding.WithPadding(base32.NoPadding)

// NameEncryptionMode controls whether filenames are encrypted.
type NameEncryptionMode string

const (
	NameModeStandard NameEncryptionMode = "standard"
	NameModeOff      NameEncryptionMode = "off"
)

// Cipher implements rclone crypt compatible file and filename encryption.
type Cipher struct {
	dataKey   [32]byte
	nameKey   [32]byte
	nameTweak [aes.BlockSize]byte
	block     cipher.Block
	nameMode  NameEncryptionMode
}

// NewCipher derives keys using rclone's exact scrypt parameters.
func NewCipher(password, salt string, nameMode NameEncryptionMode) (*Cipher, error) {
	if password == "" {
		return nil, errors.New("password cannot be empty")
	}
	if nameMode == "" {
		nameMode = NameModeStandard
	}
	saltBytes := []byte(salt)
	if len(saltBytes) == 0 {
		saltBytes = defaultSalt
	}

	derived, err := scrypt.Key([]byte(password), saltBytes, 16384, 8, 1, 32+32+aes.BlockSize)
	if err != nil {
		return nil, fmt.Errorf("scrypt key derivation: %w", err)
	}

	c := &Cipher{nameMode: nameMode}
	copy(c.dataKey[:], derived[0:32])
	copy(c.nameKey[:], derived[32:64])
	copy(c.nameTweak[:], derived[64:80])

	blk, err := aes.NewCipher(c.nameKey[:])
	if err != nil {
		return nil, fmt.Errorf("aes cipher init: %w", err)
	}
	c.block = blk
	return c, nil
}

// NameMode returns the configured filename encryption mode.
func (c *Cipher) NameMode() NameEncryptionMode {
	return c.nameMode
}

// EncryptSegment encrypts a single filename or folder name segment (rclone standard mode).
func (c *Cipher) EncryptSegment(plain string) string {
	if c.nameMode == NameModeOff || plain == "" {
		return plain
	}
	raw := []byte(plain)
	// PKCS#7 padding to AES block size (16)
	padLen := aes.BlockSize - (len(raw) % aes.BlockSize)
	padded := make([]byte, len(raw)+padLen)
	copy(padded, raw)
	for i := len(raw); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}
	encrypted := emeTransform(c.block, c.nameTweak[:], padded, emeEncrypt)
	return strings.ToLower(base32Hex.EncodeToString(encrypted))
}

// DecryptSegment decrypts a single filename or folder name segment.
func (c *Cipher) DecryptSegment(encoded string) (string, error) {
	if c.nameMode == NameModeOff || encoded == "" {
		return encoded, nil
	}
	raw, err := base32Hex.DecodeString(strings.ToUpper(encoded))
	if err != nil {
		return "", fmt.Errorf("%w: base32: %v", ErrBadFilename, err)
	}
	if len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return "", fmt.Errorf("%w: invalid block length %d", ErrBadFilename, len(raw))
	}
	padded := emeTransform(c.block, c.nameTweak[:], raw, emeDecrypt)
	padLen := int(padded[len(padded)-1])
	if padLen == 0 || padLen > aes.BlockSize || padLen > len(padded) {
		return "", fmt.Errorf("%w: invalid pkcs7 padding", ErrBadFilename)
	}
	for i := len(padded) - padLen; i < len(padded); i++ {
		if int(padded[i]) != padLen {
			return "", fmt.Errorf("%w: corrupt pkcs7 padding", ErrBadFilename)
		}
	}
	return string(padded[:len(padded)-padLen]), nil
}

// EncryptedSize returns the exact encrypted size for a plaintext file of size plainSize.
func EncryptedSize(plainSize int64) int64 {
	if plainSize <= 0 {
		return FileHeaderSize
	}
	fullBlocks := plainSize / BlockDataSize
	rem := plainSize % BlockDataSize
	enc := int64(FileHeaderSize) + fullBlocks*BlockSize
	if rem > 0 {
		enc += BlockHeaderSize + rem
	}
	return enc
}

// DecryptedSize returns the exact plaintext size for an encrypted file of size encSize.
func DecryptedSize(encSize int64) (int64, error) {
	if encSize < FileHeaderSize {
		return 0, ErrTruncatedFile
	}
	body := encSize - FileHeaderSize
	if body == 0 {
		return 0, nil
	}
	fullBlocks := body / BlockSize
	rem := body % BlockSize
	if rem > 0 && rem <= BlockHeaderSize {
		return 0, ErrTruncatedFile
	}
	plain := fullBlocks * BlockDataSize
	if rem > 0 {
		plain += rem - BlockHeaderSize
	}
	return plain, nil
}

// ParseHeader validates the 32-byte rclone crypt header and returns the initial 24-byte nonce.
func ParseHeader(header []byte) ([FileNonceSize]byte, error) {
	var nonce [FileNonceSize]byte
	if len(header) < FileHeaderSize {
		return nonce, ErrBadHeader
	}
	for i := 0; i < FileMagicSize; i++ {
		if header[i] != fileMagic[i] {
			return nonce, ErrBadHeader
		}
	}
	copy(nonce[:], header[FileMagicSize:FileHeaderSize])
	return nonce, nil
}

// addNonce adds a uint64 block offset to a 24-byte little-endian nonce.
func addNonce(base [FileNonceSize]byte, offset uint64) [FileNonceSize]byte {
	out := base
	carry := offset
	for i := 0; i < FileNonceSize && carry > 0; i++ {
		sum := uint64(out[i]) + (carry & 0xFF)
		out[i] = byte(sum & 0xFF)
		carry = (carry >> 8) + (sum >> 8)
	}
	return out
}

// EncryptReader wraps a plaintext io.Reader and streams rclone-crypt ciphertext.
func (c *Cipher) EncryptReader(r io.Reader) (io.Reader, error) {
	var nonce [FileNonceSize]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	return c.encryptReaderWithNonce(r, nonce), nil
}

func (c *Cipher) encryptReaderWithNonce(r io.Reader, initialNonce [FileNonceSize]byte) io.Reader {
	header := make([]byte, FileHeaderSize)
	copy(header[0:FileMagicSize], fileMagic[:])
	copy(header[FileMagicSize:FileHeaderSize], initialNonce[:])

	return &encryptStream{
		cipher: c,
		src:    r,
		nonce:  initialNonce,
		outBuf: header,
		inBuf:  make([]byte, BlockDataSize),
	}
}

type encryptStream struct {
	cipher   *Cipher
	src      io.Reader
	nonce    [FileNonceSize]byte
	blockIdx uint64
	outBuf   []byte
	inBuf    []byte
	eof      bool
}

func (e *encryptStream) Read(p []byte) (int, error) {
	if len(e.outBuf) > 0 {
		n := copy(p, e.outBuf)
		e.outBuf = e.outBuf[n:]
		return n, nil
	}
	if e.eof {
		return 0, io.EOF
	}

	n, err := io.ReadFull(e.src, e.inBuf)
	if err == io.EOF {
		e.eof = true
		return 0, io.EOF
	}
	if err != nil && err != io.ErrUnexpectedEOF {
		return 0, err
	}
	if err == io.ErrUnexpectedEOF {
		e.eof = true
	}

	blockNonce := addNonce(e.nonce, e.blockIdx)
	e.blockIdx++

	sealed := secretbox.Seal(nil, e.inBuf[:n], &blockNonce, &e.cipher.dataKey)
	copied := copy(p, sealed)
	if copied < len(sealed) {
		e.outBuf = sealed[copied:]
	}
	return copied, nil
}

// DecryptReader wraps a full rclone-crypt stream (starting with the 32-byte header) and streams plaintext.
func (c *Cipher) DecryptReader(r io.Reader) io.Reader {
	return &decryptStream{
		cipher:     c,
		src:        r,
		needHeader: true,
		inBuf:      make([]byte, BlockSize),
		remaining:  -1, // unbounded until EOF
	}
}

// RangePlan describes which encrypted bytes to fetch from storage to satisfy plaintext [start, end].
type RangePlan struct {
	EncStart         int64  // Encrypted byte offset to request from backend (always >= 32)
	EncEnd           int64  // Encrypted byte end offset (inclusive)
	StartBlock       uint64 // 0-based block index of EncStart
	SkipInFirstBlock int64  // Plaintext bytes to discard from the start of StartBlock
	PlainLength      int64  // Total plaintext bytes to emit
}

// PlanRange computes the minimal encrypted byte range needed for plaintext range [start, end] (inclusive).
func PlanRange(plainStart, plainEnd, encFileSize int64) (RangePlan, error) {
	plainSize, err := DecryptedSize(encFileSize)
	if err != nil {
		return RangePlan{}, err
	}
	if plainStart < 0 || plainEnd < plainStart || plainStart >= plainSize {
		return RangePlan{}, fmt.Errorf("invalid range %d-%d for plaintext size %d", plainStart, plainEnd, plainSize)
	}
	if plainEnd >= plainSize {
		plainEnd = plainSize - 1
	}

	startBlock := uint64(plainStart / BlockDataSize)
	endBlock := uint64(plainEnd / BlockDataSize)

	encStart := int64(FileHeaderSize) + int64(startBlock)*BlockSize
	encEnd := int64(FileHeaderSize) + (int64(endBlock)+1)*BlockSize - 1
	if encEnd >= encFileSize {
		encEnd = encFileSize - 1
	}

	return RangePlan{
		EncStart:         encStart,
		EncEnd:           encEnd,
		StartBlock:       startBlock,
		SkipInFirstBlock: plainStart % BlockDataSize,
		PlainLength:      plainEnd - plainStart + 1,
	}, nil
}

// DecryptRangeReader decrypts a stream of encrypted blocks starting at plan.StartBlock,
// skipping plan.SkipInFirstBlock plaintext bytes and emitting exactly plan.PlainLength bytes.
func (c *Cipher) DecryptRangeReader(initialNonce [FileNonceSize]byte, plan RangePlan, encBlocks io.Reader) io.Reader {
	return &decryptStream{
		cipher:     c,
		src:        encBlocks,
		nonce:      initialNonce,
		blockIdx:   plan.StartBlock,
		needHeader: false,
		skip:       plan.SkipInFirstBlock,
		remaining:  plan.PlainLength,
		inBuf:      make([]byte, BlockSize),
	}
}

type decryptStream struct {
	cipher     *Cipher
	src        io.Reader
	nonce      [FileNonceSize]byte
	blockIdx   uint64
	needHeader bool
	skip       int64
	remaining  int64 // -1 means until EOF
	outBuf     []byte
	inBuf      []byte
	eof        bool
}

func (d *decryptStream) Read(p []byte) (int, error) {
	if d.remaining == 0 {
		return 0, io.EOF
	}
	if len(d.outBuf) > 0 {
		return d.drainOut(p), nil
	}
	if d.eof {
		return 0, io.EOF
	}

	if d.needHeader {
		hdr := make([]byte, FileHeaderSize)
		if _, err := io.ReadFull(d.src, hdr); err != nil {
			return 0, fmt.Errorf("%w: %v", ErrBadHeader, err)
		}
		nonce, err := ParseHeader(hdr)
		if err != nil {
			return 0, err
		}
		d.nonce = nonce
		d.needHeader = false
	}

	for {
		n, err := io.ReadFull(d.src, d.inBuf)
		if err == io.EOF {
			d.eof = true
			return 0, io.EOF
		}
		if err != nil && err != io.ErrUnexpectedEOF {
			return 0, err
		}
		if err == io.ErrUnexpectedEOF {
			d.eof = true
		}
		if n <= BlockHeaderSize {
			return 0, ErrTruncatedFile
		}

		blockNonce := addNonce(d.nonce, d.blockIdx)
		d.blockIdx++

		plain, ok := secretbox.Open(nil, d.inBuf[:n], &blockNonce, &d.cipher.dataKey)
		if !ok {
			return 0, ErrBadBlock
		}

		if d.skip > 0 {
			if d.skip >= int64(len(plain)) {
				d.skip -= int64(len(plain))
				if d.eof {
					return 0, io.EOF
				}
				continue
			}
			plain = plain[d.skip:]
			d.skip = 0
		}

		d.outBuf = plain
		return d.drainOut(p), nil
	}
}

func (d *decryptStream) drainOut(p []byte) int {
	buf := d.outBuf
	if d.remaining > 0 && int64(len(buf)) > d.remaining {
		buf = buf[:d.remaining]
	}
	n := copy(p, buf)
	d.outBuf = d.outBuf[n:]
	if d.remaining > 0 {
		d.remaining -= int64(n)
		if d.remaining == 0 {
			d.outBuf = nil
		}
	}
	return n
}

// ObscureRclonePassword encodes a password using rclone's obscure format for rclone.conf export.
func ObscureRclonePassword(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	block, err := aes.NewCipher(rcloneObscureKey)
	if err != nil {
		return "", err
	}
	ciphertext := make([]byte, len(plain))
	cipher.NewCTR(block, iv).XORKeyStream(ciphertext, []byte(plain))
	combined := append(iv, ciphertext...)
	return base64.RawURLEncoding.EncodeToString(combined), nil
}

// ExportRcloneConfig generates a ready-to-use rclone.conf snippet for accessing this vault directly with rclone.
func ExportRcloneConfig(driveFolderName, password, salt string, nameMode NameEncryptionMode) (string, error) {
	obsPass, err := ObscureRclonePassword(password)
	if err != nil {
		return "", err
	}
	obsSalt, err := ObscureRclonePassword(salt)
	if err != nil {
		return "", err
	}
	if nameMode == "" {
		nameMode = NameModeStandard
	}
	var b strings.Builder
	b.WriteString("[gdrive]\n")
	b.WriteString("type = drive\n")
	b.WriteString("scope = drive\n\n")
	b.WriteString("[vaultdrive]\n")
	b.WriteString("type = crypt\n")
	fmt.Fprintf(&b, "remote = gdrive:%s\n", driveFolderName)
	fmt.Fprintf(&b, "filename_encryption = %s\n", nameMode)
	if nameMode == NameModeStandard {
		b.WriteString("directory_name_encryption = true\n")
	} else {
		b.WriteString("directory_name_encryption = false\n")
	}
	fmt.Fprintf(&b, "password = %s\n", obsPass)
	if obsSalt != "" {
		fmt.Fprintf(&b, "password2 = %s\n", obsSalt)
	}
	return b.String(), nil
}
