package backup

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func testBackupKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

// TestDecryptRejectsChunkBoundaryTruncation 验证 v2 加密备份在精确块边界被截断时会被 Decrypt 拒绝。
func TestDecryptRejectsChunkBoundaryTruncation(t *testing.T) {
	key := testBackupKey(t)
	plain := bytes.Repeat([]byte("harness-backup-block-"), 200)
	const chunkSize = 64

	var cipherBuf bytes.Buffer
	if err := Encrypt(&cipherBuf, bytes.NewReader(plain), key, chunkSize); err != nil {
		t.Fatalf("Encrypt() = %v", err)
	}
	full := cipherBuf.Bytes()

	// 正常解密必须完整还原。
	var out bytes.Buffer
	if err := Decrypt(&out, bytes.NewReader(full), key); err != nil {
		t.Fatalf("Decrypt(full) = %v", err)
	}
	if !bytes.Equal(out.Bytes(), plain) {
		t.Fatalf("decrypted mismatch")
	}

	// 精确在第一块结束位置截断（保留文件头 + 第 0 块）：v2 必须拒绝，不得静默返回部分明文。
	firstChunkEnd := 8 + 4 + 1 + nonceSize + chunkSize + 16
	if firstChunkEnd >= len(full) {
		t.Fatalf("expected multi-chunk ciphertext")
	}
	var truncatedOut bytes.Buffer
	if err := Decrypt(&truncatedOut, bytes.NewReader(full[:firstChunkEnd]), key); !errors.Is(err, ErrInvalidBackupFormat) {
		t.Fatalf("Decrypt(truncated at chunk boundary) = %v, want ErrInvalidBackupFormat", err)
	}

	// 末块之后附加垃圾字节也必须被拒绝。
	var trailingOut bytes.Buffer
	if err := Decrypt(&trailingOut, bytes.NewReader(append(append([]byte(nil), full...), 0x00)), key); !errors.Is(err, ErrInvalidBackupFormat) {
		t.Fatalf("Decrypt(trailing bytes) = %v, want ErrInvalidBackupFormat", err)
	}
}

// TestEncryptDecryptEmptyAndLegacyHBK1 验证空输入加密解密与旧版 HBK1 兼容读取。
func TestEncryptDecryptEmptyAndLegacyHBK1(t *testing.T) {
	key := testBackupKey(t)

	// 空输入 round-trip。
	var enc bytes.Buffer
	if err := Encrypt(&enc, bytes.NewReader(nil), key, 1024); err != nil {
		t.Fatalf("Encrypt(empty) = %v", err)
	}
	var dec bytes.Buffer
	if err := Decrypt(&dec, bytes.NewReader(enc.Bytes()), key); err != nil {
		t.Fatalf("Decrypt(empty) = %v", err)
	}
	if dec.Len() != 0 {
		t.Fatalf("expected empty plaintext, got %d bytes", dec.Len())
	}

	// 构造旧版 HBK1 密文并确认仍可解密兼容。
	aead, err := newAEAD(key)
	if err != nil {
		t.Fatal(err)
	}
	legacyPlain := []byte("legacy-hbk1-payload")
	var legacy bytes.Buffer
	legacy.WriteString(magicLegacy)
	_ = binary.Write(&legacy, binary.BigEndian, uint32(1024))
	_ = binary.Write(&legacy, binary.BigEndian, uint32(len(legacyPlain)))
	nonce := make([]byte, nonceSize)
	sealed := aead.Seal(nil, nonce, legacyPlain, chunkAAD(0, 1024))
	legacy.Write(nonce)
	legacy.Write(sealed)

	var legacyOut bytes.Buffer
	if err := Decrypt(&legacyOut, bytes.NewReader(legacy.Bytes()), key); err != nil {
		t.Fatalf("Decrypt(HBK1) = %v", err)
	}
	if !bytes.Equal(legacyOut.Bytes(), legacyPlain) {
		t.Fatalf("legacy plaintext mismatch: %q", legacyOut.String())
	}
}

// TestLoadKeyFileFormats 覆盖 base64 / raw-url / hex 与异常格式校验。
func TestLoadKeyFileFormats(t *testing.T) {
	key := testBackupKey(t)
	dir := t.TempDir()

	for name, content := range map[string]string{
		"std.key": base64.StdEncoding.EncodeToString(key),
		"url.key": base64.RawURLEncoding.EncodeToString(key),
		"hex.key": hex.EncodeToString(key),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(" "+content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadKeyFile(path)
		if err != nil || !bytes.Equal(loaded, key) {
			t.Fatalf("LoadKeyFile(%s) = %v", name, err)
		}
	}

	badPath := filepath.Join(dir, "bad.key")
	_ = os.WriteFile(badPath, []byte("not-a-valid-key"), 0o600)
	if _, err := LoadKeyFile(badPath); err == nil {
		t.Fatalf("expected invalid key file error")
	}
	if _, err := LoadKeyFile(""); err == nil {
		t.Fatalf("expected empty path error")
	}
}
