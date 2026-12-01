package byok

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func TestMasterKeyAndEncryptionAAD(t *testing.T) {
	hexKey := strings.Repeat("ab", 32)
	k1, id1, err := LoadMasterKey(func(k string) string {
		if k == EnvMasterKey {
			return hexKey
		}
		return "other-enc-key"
	})
	if err != nil || id1 != "v1" {
		t.Fatalf("LoadMasterKey explicit: %v %q", err, id1)
	}
	if hex.EncodeToString(k1[:]) != hexKey {
		t.Fatalf("unexpected key bytes")
	}

	// 回退从 JEV_BIFROST_ENCRYPTION_KEY 派生独立子密钥
	k2, id2, err := LoadMasterKey(func(k string) string {
		if k == "JEV_BIFROST_ENCRYPTION_KEY" {
			return "bifrost-secret-0123456789abcdef"
		}
		return ""
	})
	if err != nil || id2 != "v1-derived" || k2 == [32]byte{} {
		t.Fatalf("LoadMasterKey derived: %v %q", err, id2)
	}

	// 非法 hex 长度应报错
	if _, _, err := LoadMasterKey(func(k string) string {
		if k == EnvMasterKey {
			return "abcd"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for short master key")
	}

	// 加密与随机 nonce + AAD 绑定
	secret := "sk-ant-api03-supersecret-9876"
	ct1, n1, err := EncryptSecret(k1, "alice", "conn-1", KindAnthropic, secret)
	if err != nil {
		t.Fatal(err)
	}
	ct2, n2, err := EncryptSecret(k1, "alice", "conn-1", KindAnthropic, secret)
	if err != nil {
		t.Fatal(err)
	}
	if len(n1) != 12 || bytes.Equal(n1, n2) || bytes.Equal(ct1, ct2) {
		t.Fatal("expected unique 12-byte random nonce and ciphertext per encryption")
	}
	if bytes.Contains(ct1, []byte(secret)) {
		t.Fatal("ciphertext must not contain plaintext")
	}

	got, err := DecryptSecret(k1, "alice", "conn-1", KindAnthropic, ct1, n1)
	if err != nil || got != secret {
		t.Fatalf("DecryptSecret: %v %q", err, got)
	}
	// 跨用户、跨连接、跨类型篡改 AAD 必须解密失败
	for _, tc := range []struct {
		p, c, k string
	}{
		{"carol", "conn-1", KindAnthropic},
		{"alice", "conn-2", KindAnthropic},
		{"alice", "conn-1", KindSelfHosted},
	} {
		if _, err := DecryptSecret(k1, tc.p, tc.c, tc.k, ct1, n1); err == nil {
			t.Errorf("expected AAD mismatch failure for (%s, %s, %s)", tc.p, tc.c, tc.k)
		}
	}
}

func TestMaskSecretAndAnthropicValidation(t *testing.T) {
	if got := MaskSecret("sk-ant-api03-abcdef1234"); got != "sk-ant-•••1234" {
		t.Fatalf("MaskSecret anthropic = %q", got)
	}
	if got := MaskSecret("sk-proj-xyz9876"); got != "sk-•••9876" {
		t.Fatalf("MaskSecret sk = %q", got)
	}
	if got := MaskSecret("sk-ant-1234"); strings.Contains(got, "sk-ant-") {
		t.Fatalf("MaskSecret short sk-ant leaked whole prefix: %q", got)
	}
	if got := MaskSecret("12345678"); got != "••••" {
		t.Fatalf("MaskSecret 8-char = %q", got)
	}

	badSecrets := []string{
		"",
		"   ",
		"sk-ant-api03-abc def",
		"sk-ant-api03-abc\n",
		"sessionKey=sk-ant-sid01-xxxx",
		"sk-ant-sid01-abcdef",
		"sk-ant-oat01-abcdef",
		"Bearer sk-ant-api03-abcdef",
		"bearer sk-ant-api03-abcdef",
	}
	for _, s := range badSecrets {
		if err := ValidateAnthropicSecret(s); err == nil {
			t.Errorf("expected error for Anthropic secret %q", s)
		}
	}
	if err := ValidateAnthropicSecret("sk-ant-api03-valid-key-0001"); err != nil {
		t.Errorf("unexpected error for valid Anthropic key: %v", err)
	}
}
