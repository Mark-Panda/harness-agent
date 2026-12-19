package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// 备份加密格式：文件头 + 分块 AES-256-GCM。
// 约束：密钥只从文件读取，禁止出现在命令行、日志或 Manifest 中。
const (
	// magicLegacy 是早期 v1 备份加密格式标识（无末块认证标志，仅保留只读兼容）。
	magicLegacy = "HBK1"
	// magic 是当前 v2 备份加密格式标识，AAD 包含末块标志位以防止块边界静默截断。
	magic = "HBK2"
	// DefaultChunkSize 是单块明文大小，限制内存占用并支持大备份流式加解密。
	DefaultChunkSize = 1 << 20
	// nonceSize 是 AES-GCM 标准 nonce 长度。
	nonceSize = 12
)

// ErrInvalidBackupFormat 表示输入不是本系统生成的加密备份。
var ErrInvalidBackupFormat = errors.New("invalid backup encryption format")

// LoadKeyFile 从文件加载备份密钥。
// 支持 base64（标准或 URL 编码）或 hex 编码的 32 字节密钥，文件首尾空白会被忽略。
func LoadKeyFile(path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("backup key file is required")
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- 密钥文件路径由运维命令显式指定
	if err != nil {
		return nil, fmt.Errorf("read backup key: %w", err)
	}
	encoded := strings.TrimSpace(string(raw))
	if decoded, decodeErr := base64.StdEncoding.DecodeString(encoded); decodeErr == nil && len(decoded) == 32 {
		return decoded, nil
	}
	if decoded, decodeErr := base64.RawURLEncoding.DecodeString(encoded); decodeErr == nil && len(decoded) == 32 {
		return decoded, nil
	}
	if decoded, decodeErr := hex.DecodeString(encoded); decodeErr == nil && len(decoded) == 32 {
		return decoded, nil
	}
	return nil, errors.New("backup key must be 32 bytes encoded as base64 or hex")
}

// Encrypt 用 AES-256-GCM 流式加密。
// 关键步骤：每块使用随机 nonce，并把块序号作为 AAD，防止块被重排或替换。
func Encrypt(dst io.Writer, src io.Reader, key []byte, chunkSize int) error {
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	if chunkSize <= 0 || chunkSize > 16*DefaultChunkSize {
		chunkSize = DefaultChunkSize
	}
	header := make([]byte, 0, 8)
	header = append(header, magic...)
	header = binary.BigEndian.AppendUint32(header, uint32(chunkSize)) // #nosec G115 -- chunkSize 已限制在 16 MiB 以内
	if _, err := dst.Write(header); err != nil {
		return fmt.Errorf("write backup header: %w", err)
	}
	buffer := make([]byte, chunkSize)
	writeChunk := func(index uint32, plain []byte, final bool) error {
		nonce := make([]byte, nonceSize)
		if _, err := rand.Read(nonce); err != nil {
			return fmt.Errorf("generate backup nonce: %w", err)
		}
		sealed := aead.Seal(nil, nonce, plain, chunkAADv2(index, chunkSize, final)) // #nosec G407 -- nonce 由 crypto/rand 随机生成
		record := make([]byte, 0, 5+nonceSize+len(sealed))
		record = binary.BigEndian.AppendUint32(record, uint32(len(plain))) // #nosec G115 -- len(plain) 不超过已校验的 chunkSize
		if final {
			record = append(record, 1)
		} else {
			record = append(record, 0)
		}
		record = append(record, nonce...)
		record = append(record, sealed...)
		if _, err := dst.Write(record); err != nil {
			return fmt.Errorf("write backup chunk: %w", err)
		}
		return nil
	}
	// 使用 1 字节预读判断当前块是否为最后一块，使最后一块与块总数受 AEAD 认证保护，防止块边界截断。
	var pending []byte
	index := uint32(0)
	for {
		n, readErr := io.ReadFull(src, buffer)
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return fmt.Errorf("read backup source: %w", readErr)
		}
		if n > 0 {
			if len(pending) > 0 {
				if err := writeChunk(index, pending, false); err != nil {
					return err
				}
				index++
			}
			pending = append(pending[:0], buffer[:n]...)
		}
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			// 空输入同样写出一个长度为 0 的受认证末块，防止零字节截断伪造空备份。
			return writeChunk(index, pending, true)
		}
	}
}

// Decrypt 校验并解密备份流。
// 关键步骤：任何格式错误、密钥错误、块边界截断或篡改都返回错误，禁止输出部分明文后静默成功。
func Decrypt(dst io.Writer, src io.Reader, key []byte) error {
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	header := make([]byte, 8)
	if _, err := io.ReadFull(src, header); err != nil {
		return fmt.Errorf("%w: read header: %v", ErrInvalidBackupFormat, err)
	}
	versionMagic := string(header[:4])
	if versionMagic != magic && versionMagic != magicLegacy {
		return fmt.Errorf("%w: unknown magic", ErrInvalidBackupFormat)
	}
	v2 := versionMagic == magic
	chunkSize := binary.BigEndian.Uint32(header[4:])
	if chunkSize == 0 || chunkSize > 16*DefaultChunkSize {
		return fmt.Errorf("%w: invalid chunk size %d", ErrInvalidBackupFormat, chunkSize)
	}
	for index := uint32(0); ; index++ {
		lengthBytes := make([]byte, 4)
		_, err := io.ReadFull(src, lengthBytes)
		if err == io.EOF {
			if v2 {
				return fmt.Errorf("%w: truncated backup stream before final chunk", ErrInvalidBackupFormat)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: read chunk length: %v", ErrInvalidBackupFormat, err)
		}
		plainLen := binary.BigEndian.Uint32(lengthBytes)
		if plainLen > chunkSize {
			return fmt.Errorf("%w: chunk %d exceeds size", ErrInvalidBackupFormat, index)
		}
		isFinal := false
		if v2 {
			flagByte := make([]byte, 1)
			if _, err := io.ReadFull(src, flagByte); err != nil {
				return fmt.Errorf("%w: read chunk flag: %v", ErrInvalidBackupFormat, err)
			}
			if flagByte[0] != 0 && flagByte[0] != 1 {
				return fmt.Errorf("%w: invalid chunk flag %d", ErrInvalidBackupFormat, flagByte[0])
			}
			isFinal = flagByte[0] == 1
		}
		nonce := make([]byte, nonceSize)
		if _, err := io.ReadFull(src, nonce); err != nil {
			return fmt.Errorf("%w: read nonce: %v", ErrInvalidBackupFormat, err)
		}
		sealed := make([]byte, int(plainLen)+aead.Overhead())
		if _, err := io.ReadFull(src, sealed); err != nil {
			return fmt.Errorf("%w: read chunk payload: %v", ErrInvalidBackupFormat, err)
		}
		var aad []byte
		if v2 {
			aad = chunkAADv2(index, int(chunkSize), isFinal)
		} else {
			aad = chunkAAD(index, int(chunkSize))
		}
		plain, err := aead.Open(nil, nonce, sealed, aad)
		if err != nil {
			return fmt.Errorf("%w: decrypt chunk %d: %v", ErrInvalidBackupFormat, index, err)
		}
		if len(plain) > 0 {
			if _, err := dst.Write(plain); err != nil {
				return fmt.Errorf("write decrypted chunk: %w", err)
			}
		}
		if v2 && isFinal {
			trailing := make([]byte, 1)
			if n, err := src.Read(trailing); n > 0 || (err != nil && err != io.EOF) {
				return fmt.Errorf("%w: trailing bytes after final chunk", ErrInvalidBackupFormat)
			}
			return nil
		}
	}
}

// newAEAD 由 32 字节密钥构造 AES-256-GCM。
func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("AES-256 requires a 32-byte key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create backup cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

// chunkAAD 把块序号与块大小绑定到认证数据，阻止块重排攻击（HBK1 兼容）。
func chunkAAD(index uint32, chunkSize int) []byte {
	aad := make([]byte, 0, 8)
	aad = binary.BigEndian.AppendUint32(aad, index)
	aad = binary.BigEndian.AppendUint32(aad, uint32(chunkSize)) // #nosec G115 -- chunkSize 已由调用方限制
	return aad
}

// chunkAADv2 在块序号与块大小基础上附加末块标志位，阻止块边界截断攻击。
func chunkAADv2(index uint32, chunkSize int, final bool) []byte {
	aad := make([]byte, 0, 9)
	aad = binary.BigEndian.AppendUint32(aad, index)
	aad = binary.BigEndian.AppendUint32(aad, uint32(chunkSize)) // #nosec G115 -- chunkSize 已由调用方限制
	if final {
		aad = append(aad, 1)
	} else {
		aad = append(aad, 0)
	}
	return aad
}
