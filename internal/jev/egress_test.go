package jev

import (
	"strings"
	"testing"
)

func TestLooksSensitive(t *testing.T) {
	positives := []string{
		"my key is sk-abcdefghijklmnopqrstu",
		"Authorization: Bearer sk-bf-0f1e2d3c-4b5a-6978-8a9b-0c1d2e3f4a5b",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEow",
		"AKIAABCDEFGHIJKLMNOP is my access key",
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"password: hunter2xyz",
		"api_key=zzzz-yyyy-xxxx",
		"token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
		"aB3dE5fG7hI9jK1lM3nO5pQ7rS9tU1vW3xY5zA7bC9dQ",
	}
	for _, s := range positives {
		if !LooksSensitive(s) {
			t.Errorf("should be flagged: %q", s)
		}
	}
	negatives := []string{
		"What is the capital of France?",
		"请帮我总结一下这篇关于分布式事务的文章，重点是两阶段提交。",
		"see https://example.com/docs/very/long/path/with-many-segments-and-words for details",
		"the skeleton key idea in cryptography",
		strings.Repeat("abcdefgh", 10),
	}
	for _, s := range negatives {
		if LooksSensitive(s) {
			t.Errorf("false positive: %q", s)
		}
	}
}

func TestPrepareState(t *testing.T) {
	if _, err := PrepareState(Input{LastUserMessage: "hi", HasAttachments: true}, 10); KindOf(err) != KindNotSendable {
		t.Errorf("attachments: %v", err)
	}
	if _, err := PrepareState(Input{LastUserMessage: "   "}, 10); KindOf(err) != KindNotSendable {
		t.Errorf("empty message: %v", err)
	}
	if _, err := PrepareState(Input{LastUserMessage: strings.Repeat("长", 10*maxSendableFactor+1)}, 10); KindOf(err) != KindNotSendable {
		t.Errorf("oversized message: %v", err)
	}
	got, err := PrepareState(Input{LastUserMessage: "  一二三四五六七八九十十一  "}, 5)
	if err != nil || got != "一二三四五" {
		t.Errorf("rune-safe truncation = %q %v", got, err)
	}
}

func TestRedactReplacesCredentialsAndKeepsTheRest(t *testing.T) {
	in := "我的 key 是 sk-bf-AbCdEf0123456789xyz，密码 password=hunter2hunter2，请求 01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5b 为什么失败"
	out, n := Redact(in)
	if n != 2 || strings.Contains(out, "sk-bf-") || strings.Contains(out, "hunter2") || !strings.Contains(out, RedactedMarker) {
		t.Fatalf("redacted = %q (%d)", out, n)
	}
	if !strings.Contains(out, "01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5b") || !strings.Contains(out, "为什么失败") {
		t.Fatalf("redaction must keep request ids and ordinary text: %q", out)
	}
	long := "token " + strings.Repeat("aB3", 20)
	if out, n := Redact(long); n != 1 || strings.Contains(out, "aB3aB3") {
		t.Fatalf("long random string: %q (%d)", out, n)
	}
	if out, n := Redact("今天额度还剩多少？"); n != 0 || out != "今天额度还剩多少？" {
		t.Fatalf("plain text changed: %q (%d)", out, n)
	}
}
