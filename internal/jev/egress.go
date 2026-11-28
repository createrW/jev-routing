package jev

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// sensitivePatterns 是外发前确定性预过滤的密钥与凭证特征（KTD8）；命中即不发送，走静态规则。
var sensitivePatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}`),                                        // OpenAI 风格 key（含 Bifrost 的 sk-bf-）
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),                           // 私钥
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),                                         // AWS access key id
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`),                               // GitHub token
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`),                               // Slack token
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), // JWT
	regexp.MustCompile(`(?i)\b(password|passwd|secret|api[_-]?key|token)\s*[:=]\s*\S{6,}`),
}

// longRandomRe 匹配长随机串；同时包含大小写字母与数字时视为疑似凭证。
var longRandomRe = regexp.MustCompile(`[A-Za-z0-9+/=_-]{40,}`)

// maxSendableFactor：最后一条 user 消息超过 max_state_chars 的这么多倍时视为超大内容，整体不外发。
const maxSendableFactor = 16

// PrepareState 返回将要外发的 state：只取最后一条 user 消息并按字符（rune）截断到 maxChars。
// 含附件、命中密钥特征或超大时返回 KindNotSendable。
func PrepareState(in Input, maxChars int) (string, error) {
	notSendable := func(why string) (string, error) {
		return "", &Error{Kind: KindNotSendable, Detail: why}
	}
	if in.HasAttachments {
		return notSendable("request carries attachments")
	}
	msg := strings.TrimSpace(in.LastUserMessage)
	if msg == "" {
		return notSendable("no user message")
	}
	if maxChars > 0 && utf8.RuneCountInString(msg) > maxChars*maxSendableFactor {
		return notSendable("user message exceeds the sendable size")
	}
	if LooksSensitive(msg) {
		return notSendable("user message matches a credential pattern")
	}
	if maxChars > 0 && utf8.RuneCountInString(msg) > maxChars {
		msg = string([]rune(msg)[:maxChars])
	}
	return msg, nil
}

// LooksSensitive 报告文本是否命中密钥或凭证特征。
func LooksSensitive(s string) bool {
	for _, re := range sensitivePatterns {
		if re.MatchString(s) {
			return true
		}
	}
	for _, m := range longRandomRe.FindAllString(s, -1) {
		if strings.ContainsAny(m, "0123456789") && strings.ToLower(m) != m && strings.ToUpper(m) != m {
			return true
		}
	}
	return false
}

// RedactedMarker 替换被去除的疑似密钥。
const RedactedMarker = "[已去除疑似密钥]"

// Redact 用与外发预过滤相同的密钥与凭证特征替换文本中的命中部分（问答机器人保存问题前去敏，计划 003 的 KTD12），
// 返回替换后的文本与替换次数。只识别密钥类特征，不识别个人信息。
func Redact(s string) (string, int) {
	n := 0
	for _, re := range sensitivePatterns {
		s = re.ReplaceAllStringFunc(s, func(string) string {
			n++
			return RedactedMarker
		})
	}
	s = longRandomRe.ReplaceAllStringFunc(s, func(m string) string {
		if strings.ContainsAny(m, "0123456789") && strings.ToLower(m) != m && strings.ToUpper(m) != m {
			n++
			return RedactedMarker
		}
		return m
	})
	return s, n
}

// ValidateEgress 校验真实 Jev 的出口地址：非 dev 模式下必须是 https 且主机在白名单内（KTD8）。
func ValidateEgress(baseURL string, allowlist []string, devMode bool) error {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("jev: invalid base URL %q", baseURL)
	}
	if devMode {
		return nil
	}
	if u.Scheme != "https" {
		return fmt.Errorf("jev: base URL must use https outside dev mode")
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range allowlist {
		if strings.ToLower(h) == host {
			return nil
		}
	}
	return fmt.Errorf("jev: host %q is not in jev.host_allowlist", host)
}
