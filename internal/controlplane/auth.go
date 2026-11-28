package controlplane

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"jevrouting/internal/config"
	"jevrouting/internal/store"
)

// MinTokenLen 是 principal token 的最小长度（up.sh 生成 64 个十六进制字符，即 256 位）。
const MinTokenLen = 32

// Tokens 保存每个 principal 的 token 哈希（明文不在内存中保留）。
type Tokens struct {
	ids    []string
	hashes [][32]byte
}

// TokenEnvName 返回 principal 的 token 环境变量名：JEV_TOKEN_<ID 大写，非字母数字替换为 _>。
func TokenEnvName(principalID string) string {
	var b strings.Builder
	b.WriteString("JEV_TOKEN_")
	for _, r := range strings.ToUpper(principalID) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// LoadTokens 从环境读取各 principal 的 token。没有 token 的 principal 无法登录（返回在 missing 中）；
// token 过短或两个 principal 共用同一个 token 时返回错误。
func LoadTokens(principals []config.Principal, getenv func(string) string) (*Tokens, []string, error) {
	t := &Tokens{}
	var missing []string
	seen := map[[32]byte]string{}
	ps := append([]config.Principal(nil), principals...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].ID < ps[j].ID })
	for _, p := range ps {
		name := TokenEnvName(p.ID)
		tok := getenv(name)
		if tok == "" {
			missing = append(missing, p.ID)
			continue
		}
		if len(tok) < MinTokenLen {
			return nil, nil, fmt.Errorf("%s is shorter than %d characters", name, MinTokenLen)
		}
		h := sha256.Sum256([]byte(tok))
		if other, dup := seen[h]; dup {
			return nil, nil, fmt.Errorf("principals %s and %s share the same token", other, p.ID)
		}
		seen[h] = p.ID
		t.ids = append(t.ids, p.ID)
		t.hashes = append(t.hashes, h)
	}
	return t, missing, nil
}

// Count 返回已加载的 token 数（开发者看板的安全态势）。
func (t *Tokens) Count() int {
	if t == nil {
		return 0
	}
	return len(t.ids)
}

// Lookup 以恒定时间比较 token 哈希，返回匹配的 principal id。
func (t *Tokens) Lookup(token string) (string, bool) {
	if t == nil || token == "" {
		return "", false
	}
	h := sha256.Sum256([]byte(token))
	match := -1
	for i := range t.hashes {
		if subtle.ConstantTimeCompare(h[:], t.hashes[i][:]) == 1 {
			match = i
		}
	}
	if match < 0 {
		return "", false
	}
	return t.ids[match], true
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (store.Principal, bool) {
	deny := func() (store.Principal, bool) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="jev"`)
		writeError(w, http.StatusUnauthorized, "unauthorized", "a valid principal bearer token is required")
		return store.Principal{}, false
	}
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return deny()
	}
	id, ok := s.d.Tokens.Lookup(strings.TrimSpace(tok))
	if !ok {
		return deny()
	}
	p, err := s.d.Store.GetPrincipal(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !p.Active) {
		return deny()
	}
	if err != nil {
		s.fail(w, r, err)
		return store.Principal{}, false
	}
	return p, true
}
