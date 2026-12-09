package mega

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

const apiEndpoint = "https://g.api.mega.co.nz/cs"

// NodeType represents a MEGA filesystem node type.
type NodeType int

const (
	NodeFile   NodeType = 0
	NodeFolder NodeType = 1
	NodeRoot   NodeType = 2
	NodeInbox  NodeType = 3
	NodeTrash  NodeType = 4
)

// Node represents a decrypted MEGA file or folder.
type Node struct {
	ID        string   `json:"id"`
	ParentID  string   `json:"parentId"`
	Name      string   `json:"name"`
	Type      NodeType `json:"type"`
	Size      int64    `json:"size"`
	Timestamp int64    `json:"timestamp"`

	aesKey []byte
	ctrIV  []byte
}

// Client is a pure-Go authenticated MEGA API client.
type Client struct {
	httpClient *http.Client
	seqNo      atomic.Int64

	mu        sync.RWMutex
	email     string
	sid       string
	masterKey []byte
	nodes     map[string]*Node
	children  map[string][]*Node
	rootID    string
}

func NewClient() *Client {
	c := &Client{
		httpClient: &http.Client{Timeout: 60 * time.Second},
		nodes:      make(map[string]*Node),
		children:   make(map[string][]*Node),
	}
	c.seqNo.Store(time.Now().UnixNano() & 0x3FFFFFFF)
	return c
}

func (c *Client) IsLoggedIn() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sid != ""
}

func (c *Client) Email() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.email
}

func (c *Client) RootID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.rootID
}

func (c *Client) Logout() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.email = ""
	c.sid = ""
	c.masterKey = nil
	c.nodes = make(map[string]*Node)
	c.children = make(map[string][]*Node)
	c.rootID = ""
}

// Login authenticates against MEGA (supports v1 & v2 accounts and optional 2FA TOTP code).
func (c *Client) Login(ctx context.Context, email, password, mfaCode string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || password == "" {
		return errors.New("MEGA email and password are required")
	}

	// Step 1: Pre-login to determine account version (v1 vs v2) and salt
	var preResp []json.RawMessage
	if err := c.apiCall(ctx, []map[string]any{{"a": "us0", "user": email}}, &preResp); err != nil {
		return fmt.Errorf("mega pre-login: %w", err)
	}
	var pre struct {
		V int    `json:"v"`
		S string `json:"s"`
	}
	if err := checkMegaError(preResp[0]); err != nil {
		return err
	}
	if err := json.Unmarshal(preResp[0], &pre); err != nil {
		return fmt.Errorf("parse pre-login: %w", err)
	}

	var aesKey []byte
	var userHash string

	if pre.V == 2 {
		salt, err := megaB64Decode(pre.S)
		if err != nil {
			return fmt.Errorf("decode salt: %w", err)
		}
		derived := pbkdf2.Key([]byte(password), salt, 100000, 32, sha512.New)
		aesKey = derived[:16]
		userHash = megaB64Encode(derived[16:32])
	} else {
		aesKey = prepareKeyV1([]byte(password))
		userHash = stringHashV1(email, aesKey)
	}

	// Step 2: Login request
	loginReq := map[string]any{
		"a":    "us",
		"user": email,
		"uh":   userHash,
	}
	if strings.TrimSpace(mfaCode) != "" {
		loginReq["mfa"] = strings.TrimSpace(mfaCode)
	}

	var loginResp []json.RawMessage
	if err := c.apiCall(ctx, []map[string]any{loginReq}, &loginResp); err != nil {
		return fmt.Errorf("mega login: %w", err)
	}
	if err := checkMegaError(loginResp[0]); err != nil {
		return err
	}

	var session struct {
		CSID  string `json:"csid"`
		PrivK string `json:"privk"`
		K     string `json:"k"`
	}
	if err := json.Unmarshal(loginResp[0], &session); err != nil {
		return fmt.Errorf("parse login response: %w", err)
	}

	encMasterKey, err := megaB64Decode(session.K)
	if err != nil || len(encMasterKey) != 16 {
		return errors.New("invalid encrypted master key from MEGA")
	}
	masterKey, err := aesECBDecrypt(encMasterKey, aesKey)
	if err != nil {
		return err
	}

	// Decrypt RSA private key and CSID to obtain session ID
	encPrivK, err := megaB64Decode(session.PrivK)
	if err != nil {
		return fmt.Errorf("decode privk: %w", err)
	}
	privKBytes, err := aesECBDecrypt(encPrivK, masterKey)
	if err != nil {
		return fmt.Errorf("decrypt privk: %w", err)
	}
	encCSID, err := megaB64Decode(session.CSID)
	if err != nil {
		return fmt.Errorf("decode csid: %w", err)
	}
	sidBytes, err := decryptRSACSID(privKBytes, encCSID)
	if err != nil {
		return fmt.Errorf("decrypt session id: %w", err)
	}
	if len(sidBytes) < 43 {
		return errors.New("decrypted MEGA session ID too short")
	}
	sid := megaB64Encode(sidBytes[:43])

	c.mu.Lock()
	c.email = email
	c.sid = sid
	c.masterKey = masterKey
	c.mu.Unlock()

	return c.RefreshTree(ctx)
}

// RefreshTree fetches and decrypts the user's MEGA filesystem tree.
func (c *Client) RefreshTree(ctx context.Context) error {
	c.mu.RLock()
	masterKey := c.masterKey
	c.mu.RUnlock()
	if len(masterKey) != 16 {
		return errors.New("not logged into MEGA")
	}

	var resp []json.RawMessage
	if err := c.apiCall(ctx, []map[string]any{{"a": "f", "c": 1}}, &resp); err != nil {
		return fmt.Errorf("fetch MEGA tree: %w", err)
	}
	if err := checkMegaError(resp[0]); err != nil {
		return err
	}

	var tree struct {
		F []struct {
			H  string   `json:"h"`
			P  string   `json:"p"`
			T  NodeType `json:"t"`
			S  int64    `json:"s"`
			TS int64    `json:"ts"`
			K  string   `json:"k"`
			A  string   `json:"a"`
		} `json:"f"`
	}
	if err := json.Unmarshal(resp[0], &tree); err != nil {
		return fmt.Errorf("parse MEGA tree: %w", err)
	}

	nodes := make(map[string]*Node, len(tree.F))
	children := make(map[string][]*Node)
	rootID := ""

	for _, raw := range tree.F {
		n := &Node{
			ID:        raw.H,
			ParentID:  raw.P,
			Type:      raw.T,
			Size:      raw.S,
			Timestamp: raw.TS,
		}
		switch raw.T {
		case NodeRoot:
			n.Name = "Cloud Drive"
			rootID = raw.H
		case NodeInbox:
			n.Name = "Inbox"
		case NodeTrash:
			n.Name = "Rubbish Bin"
		default:
			// Decrypt node key (may contain multiple keys separated by '/', format "owner:b64key")
			if raw.K != "" {
				var decKey []byte
				for _, part := range strings.Split(raw.K, "/") {
					idx := strings.IndexByte(part, ':')
					if idx < 0 {
						continue
					}
					encKey, err := megaB64Decode(part[idx+1:])
					if err != nil || (len(encKey) != 16 && len(encKey) != 32) {
						continue
					}
					dk, err := aesECBDecrypt(encKey, masterKey)
					if err == nil {
						decKey = dk
						break
					}
				}
				if len(decKey) == 32 && raw.T == NodeFile {
					key := make([]byte, 16)
					for i := 0; i < 16; i++ {
						key[i] = decKey[i] ^ decKey[i+16]
					}
					iv := make([]byte, 16)
					copy(iv[:8], decKey[16:24])
					n.aesKey = key
					n.ctrIV = iv
				} else if len(decKey) >= 16 {
					n.aesKey = decKey[:16]
				}
			}
			if raw.A != "" && len(n.aesKey) == 16 {
				if name, err := decryptMegaAttrs(raw.A, n.aesKey); err == nil && name != "" {
					n.Name = name
				}
			}
			if n.Name == "" {
				n.Name = raw.H
			}
		}
		nodes[n.ID] = n
	}

	for _, n := range nodes {
		if n.ParentID != "" {
			children[n.ParentID] = append(children[n.ParentID], n)
		}
	}

	c.mu.Lock()
	c.nodes = nodes
	c.children = children
	c.rootID = rootID
	c.mu.Unlock()
	return nil
}

// GetNode returns a node by ID.
func (c *Client) GetNode(id string) (*Node, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	n, ok := c.nodes[id]
	return n, ok
}

// ListChildren returns direct children of a folder node (defaulting to Cloud Drive root if parentID == "").
func (c *Client) ListChildren(parentID string) []*Node {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if parentID == "" {
		parentID = c.rootID
	}
	list := c.children[parentID]
	out := make([]*Node, len(list))
	copy(out, list)
	return out
}

// SummaryStats counts total files and total bytes under a folder node (recursively).
func (c *Client) SummaryStats(folderID string) (fileCount int, folderCount int, totalBytes int64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if folderID == "" {
		folderID = c.rootID
	}
	var walk func(id string)
	walk = func(id string) {
		for _, ch := range c.children[id] {
			switch ch.Type {
			case NodeFolder:
				folderCount++
				walk(ch.ID)
			case NodeFile:
				fileCount++
				totalBytes += ch.Size
			}
		}
	}
	walk(folderID)
	return
}

// OpenFileStream opens a live decrypted plaintext stream for a MEGA file node.
func (c *Client) OpenFileStream(ctx context.Context, node *Node) (io.ReadCloser, error) {
	if node == nil || node.Type != NodeFile {
		return nil, errors.New("not a MEGA file node")
	}
	if len(node.aesKey) != 16 || len(node.ctrIV) != 16 {
		return nil, fmt.Errorf("missing decryption key for MEGA file %s", node.Name)
	}

	var resp []json.RawMessage
	if err := c.apiCall(ctx, []map[string]any{{"a": "g", "g": 1, "n": node.ID}}, &resp); err != nil {
		return nil, fmt.Errorf("request MEGA download URL: %w", err)
	}
	if err := checkMegaError(resp[0]); err != nil {
		return nil, err
	}
	var dl struct {
		G string `json:"g"`
		S int64  `json:"s"`
	}
	if err := json.Unmarshal(resp[0], &dl); err != nil {
		return nil, fmt.Errorf("parse download URL: %w", err)
	}
	if dl.G == "" {
		return nil, errors.New("MEGA returned empty download URL (possible transfer quota reached)")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.G, nil)
	if err != nil {
		return nil, err
	}
	// Use a dedicated client without a short timeout for large file streaming
	streamClient := &http.Client{}
	httpResp, err := streamClient.Do(req)
	if err != nil {
		return nil, err
	}
	if httpResp.StatusCode != http.StatusOK {
		_ = httpResp.Body.Close()
		return nil, fmt.Errorf("MEGA download HTTP %d", httpResp.StatusCode)
	}

	block, err := aes.NewCipher(node.aesKey)
	if err != nil {
		_ = httpResp.Body.Close()
		return nil, err
	}
	ctr := cipher.NewCTR(block, node.ctrIV)
	return &streamReadCloser{
		r: cipher.StreamReader{S: ctr, R: httpResp.Body},
		c: httpResp.Body,
	}, nil
}

type streamReadCloser struct {
	r io.Reader
	c io.Closer
}

func (s *streamReadCloser) Read(p []byte) (int, error) { return s.r.Read(p) }
func (s *streamReadCloser) Close() error               { return s.c.Close() }

func (c *Client) apiCall(ctx context.Context, payload any, out *[]json.RawMessage) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	seq := c.seqNo.Add(1)
	u := fmt.Sprintf("%s?id=%d", apiEndpoint, seq)
	c.mu.RLock()
	sid := c.sid
	c.mu.RUnlock()
	if sid != "" {
		u += "&sid=" + sid
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("MEGA API HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	// Top-level numeric error (e.g. -3 EAGAIN)
	if len(raw) > 0 && raw[0] != '[' {
		var code int
		if json.Unmarshal(raw, &code) == nil && code < 0 {
			return megaErrCode(code)
		}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode MEGA response: %w", err)
	}
	if len(*out) == 0 {
		return errors.New("empty MEGA API response")
	}
	return nil
}

func checkMegaError(raw json.RawMessage) error {
	var code int
	if err := json.Unmarshal(raw, &code); err == nil && code < 0 {
		return megaErrCode(code)
	}
	return nil
}

func megaErrCode(code int) error {
	switch code {
	case -2:
		return errors.New("MEGA error: invalid arguments")
	case -3:
		return errors.New("MEGA error: temporary congestion (try again)")
	case -4:
		return errors.New("MEGA error: rate limit exceeded")
	case -9:
		return errors.New("MEGA error: invalid email or password")
	case -15:
		return errors.New("MEGA error: session expired, please log in again")
	case -16:
		return errors.New("MEGA error: account blocked")
	case -17:
		return errors.New("MEGA error: transfer quota exceeded")
	case -26:
		return errors.New("MEGA error: 2FA code required (enter your authenticator code)")
	default:
		return fmt.Errorf("MEGA API error code %d", code)
	}
}

func megaB64Decode(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func megaB64Encode(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

func aesECBDecrypt(data, key []byte) ([]byte, error) {
	if len(data)%aes.BlockSize != 0 {
		return nil, errors.New("aes ecb: data not multiple of block size")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	for i := 0; i < len(data); i += aes.BlockSize {
		block.Decrypt(out[i:i+aes.BlockSize], data[i:i+aes.BlockSize])
	}
	return out, nil
}

func decryptMegaAttrs(encB64 string, key []byte) (string, error) {
	raw, err := megaB64Decode(encB64)
	if err != nil || len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return "", errors.New("invalid attrs")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	out := make([]byte, len(raw))
	iv := make([]byte, aes.BlockSize)
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, raw)
	out = bytes.TrimRight(out, "\x00")
	if !bytes.HasPrefix(out, []byte("MEGA")) {
		return "", errors.New("bad MEGA attr prefix")
	}
	var attrs struct {
		N string `json:"n"`
	}
	if err := json.Unmarshal(out[4:], &attrs); err != nil {
		return "", err
	}
	return attrs.N, nil
}

// decryptRSACSID parses MEGA's 4 MPI integers (p, q, d, u) from privK and decrypts csid.
func decryptRSACSID(privK, encCSID []byte) ([]byte, error) {
	var nums [4]*big.Int
	pos := 0
	for i := 0; i < 4; i++ {
		if pos+2 > len(privK) {
			return nil, errors.New("truncated RSA private key")
		}
		bits := int(binary.BigEndian.Uint16(privK[pos : pos+2]))
		byteLen := (bits + 7) / 8
		pos += 2
		if pos+byteLen > len(privK) {
			return nil, errors.New("truncated RSA MPI")
		}
		nums[i] = new(big.Int).SetBytes(privK[pos : pos+byteLen])
		pos += byteLen
	}
	if len(encCSID) < 2 {
		return nil, errors.New("truncated csid")
	}
	csidBits := int(binary.BigEndian.Uint16(encCSID[:2]))
	csidLen := (csidBits + 7) / 8
	if 2+csidLen > len(encCSID) {
		return nil, errors.New("invalid csid MPI length")
	}
	m := new(big.Int).SetBytes(encCSID[2 : 2+csidLen])

	// n = p * q, plain = m^d mod n
	n := new(big.Int).Mul(nums[0], nums[1])
	plain := new(big.Int).Exp(m, nums[2], n)
	return plain.Bytes(), nil
}

// Legacy MEGA v1 key derivation helpers
func prepareKeyV1(pw []byte) []byte {
	pkey := []byte{0x93, 0xC4, 0x67, 0xE3, 0x7D, 0xB0, 0xC7, 0xA4, 0xD1, 0xBE, 0x3F, 0x81, 0x01, 0x52, 0xCB, 0x56}
	padded := make([]byte, ((len(pw)+15)/16)*16)
	copy(padded, pw)
	for r := 0; r < 65536; r++ {
		for j := 0; j < len(padded); j += 16 {
			blk, _ := aes.NewCipher(padded[j : j+16])
			blk.Encrypt(pkey, pkey)
		}
	}
	return pkey
}

func stringHashV1(s string, aesKey []byte) string {
	s32 := make([]byte, ((len(s)+3)/4)*4)
	copy(s32, []byte(s))
	h := make([]byte, 16)
	for i := 0; i < len(s32); i++ {
		h[i%16] ^= s32[i]
	}
	blk, _ := aes.NewCipher(aesKey)
	for r := 0; r < 16384; r++ {
		blk.Encrypt(h, h)
	}
	out := make([]byte, 8)
	copy(out[0:4], h[0:4])
	copy(out[4:8], h[8:12])
	return megaB64Encode(out)
}
