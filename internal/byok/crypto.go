// Package byok 实现每用户自带密钥（BYOK）的加密存储、凭据校验、连接管理与模型路由推理网关。
package byok

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// EnvMasterKey 是独立主密钥环境变量（32 字节 64 hex 字符）。
const EnvMasterKey = "JEV_BYOK_MASTER_KEY"

// ParseMasterKey 解析 64 位 hex 字符串为 32 字节 AES-256 主密钥。
func ParseMasterKey(hexStr string) ([32]byte, error) {
	var key [32]byte
	if len(hexStr) != 64 {
		return key, fmt.Errorf("byok: %s must be 64 hex characters (32 bytes)", EnvMasterKey)
	}
	raw, err := hex.DecodeString(hexStr)
	if err != nil || len(raw) != 32 {
		return key, fmt.Errorf("byok: %s is not valid hex", EnvMasterKey)
	}
	copy(key[:], raw)
	return key, nil
}

// DeriveMasterKey 使用 HKDF-SHA256 从 JEV_BIFROST_ENCRYPTION_KEY 派生独立的 32 字节 BYOK 子密钥。
func DeriveMasterKey(encryptionKey string) ([32]byte, error) {
	var key [32]byte
	if encryptionKey == "" {
		return key, errors.New("byok: encryption key is empty")
	}
	// RFC 5869 HKDF-Extract + HKDF-Expand (单块 32 字节输出)
	prkMac := hmac.New(sha256.New, []byte("jev-byok-master-key-salt-v1"))
	_, _ = prkMac.Write([]byte(encryptionKey))
	prk := prkMac.Sum(nil)

	expMac := hmac.New(sha256.New, prk)
	_, _ = expMac.Write([]byte("jev-byok-aes-256-gcm-v1"))
	_, _ = expMac.Write([]byte{0x01})
	copy(key[:], expMac.Sum(nil))
	return key, nil
}

// LoadMasterKey 优先读取 JEV_BYOK_MASTER_KEY；若未配置则回退从 JEV_BIFROST_ENCRYPTION_KEY 派生独立子密钥。
func LoadMasterKey(getenv func(string) string) ([32]byte, string, error) {
	if raw := getenv(EnvMasterKey); raw != "" {
		k, err := ParseMasterKey(raw)
		if err != nil {
			return k, "", err
		}
		return k, "v1", nil
	}
	if enc := getenv("JEV_BIFROST_ENCRYPTION_KEY"); enc != "" {
		k, err := DeriveMasterKey(enc)
		if err != nil {
			return k, "", err
		}
		return k, "v1-derived", nil
	}
	return [32]byte{}, "", fmt.Errorf("byok: %s (or JEV_BIFROST_ENCRYPTION_KEY) is required", EnvMasterKey)
}

func aadBytes(principalID, connectionID, kind string) []byte {
	return []byte(principalID + "\x00" + connectionID + "\x00" + kind)
}

// EncryptSecret 使用 AES-256-GCM 加密凭据，绑定随机 12 字节 nonce 与 AAD(principal_id + "\x00" + connection_id + "\x00" + kind)。
func EncryptSecret(masterKey [32]byte, principalID, connectionID, kind, plaintext string) (ciphertext, nonce []byte, err error) {
	if principalID == "" || connectionID == "" || kind == "" {
		return nil, nil, errors.New("byok: aad fields must be non-empty")
	}
	block, err := aes.NewCipher(masterKey[:])
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, err
	}
	aad := aadBytes(principalID, connectionID, kind)
	ciphertext = gcm.Seal(nil, nonce, []byte(plaintext), aad)
	return ciphertext, nonce, nil
}

// DecryptSecret 使用相同的 AAD 解密并验证凭据，防止跨用户或跨连接替换密文。
func DecryptSecret(masterKey [32]byte, principalID, connectionID, kind string, ciphertext, nonce []byte) (string, error) {
	if principalID == "" || connectionID == "" || kind == "" {
		return "", errors.New("byok: aad fields must be non-empty")
	}
	block, err := aes.NewCipher(masterKey[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(nonce) != gcm.NonceSize() {
		return "", errors.New("byok: invalid nonce length")
	}
	aad := aadBytes(principalID, connectionID, kind)
	plain, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return "", fmt.Errorf("byok: decrypt failed: %w", err)
	}
	return string(plain), nil
}

// MaskSecret 对凭据脱敏，仅保留末 4 位（及极少数可识别非秘密前缀且长度足够时保留前缀）。
func MaskSecret(secret string) string {
	if secret == "" {
		return ""
	}
	n := len(secret)
	if n <= 4 {
		return "••••"
	}
	last4 := secret[n-4:]
	if strings.HasPrefix(secret, "sk-ant-") && n >= 15 {
		return "sk-ant-•••" + last4
	}
	if strings.HasPrefix(secret, "sk-") && n >= 11 {
		return "sk-•••" + last4
	}
	return "•••" + last4
}

// ValidateAnthropicSecret 拦截空白与订阅/会话凭据（sessionKey=、sk-ant-sid、sk-ant-oat、含 Bearer 等）。
func ValidateAnthropicSecret(secret string) error {
	if strings.TrimSpace(secret) == "" {
		return &ValidationError{Status: 400, Code: "invalid_secret", Message: "Anthropic API key is required"}
	}
	for _, r := range secret {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return &ValidationError{Status: 400, Code: "invalid_secret", Message: "API key must not contain whitespace or control characters"}
		}
	}
	lower := strings.ToLower(secret)
	for _, forbidden := range []string{"sessionkey=", "sk-ant-sid", "sk-ant-oat", "bearer"} {
		if strings.Contains(lower, forbidden) {
			return &ValidationError{Status: 400, Code: "invalid_secret",
				Message: "subscription cookies, session tokens, or Bearer-prefixed credentials are not allowed; provide an Anthropic API key"}
		}
	}
	return nil
}

// ValidateSelfHostedSecret 校验自部署连接密钥（允许空串代表无鉴权本地服务，拒绝控制字符与 Bearer 前缀）。
func ValidateSelfHostedSecret(secret string) error {
	if secret == "" {
		return nil
	}
	for _, r := range secret {
		if unicode.IsControl(r) || r == '\r' || r == '\n' {
			return &ValidationError{Status: 400, Code: "invalid_secret", Message: "secret contains invalid control characters"}
		}
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(secret)), "bearer ") {
		return &ValidationError{Status: 400, Code: "invalid_secret", Message: "secret must be the raw token without a Bearer prefix"}
	}
	return nil
}
