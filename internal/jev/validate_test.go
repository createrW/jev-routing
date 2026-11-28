package jev

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// Jev 的响应会写进请求追踪：越界的数值与超长字段不能进库（计划 003 的 KTD15）。
func TestParseResponseRejectsOutOfRangeValuesAndTruncatesNames(t *testing.T) {
	ok, err := os.ReadFile(filepath.Join("testdata", "response_ok.json"))
	if err != nil {
		t.Fatal(err)
	}
	good := string(ok)
	if _, err := ParseResponse(ok); err != nil {
		t.Fatalf("the reference response must parse: %v", err)
	}
	invalid := map[string]string{
		"probability above 1":  strings.Replace(good, `"coding":0.72`, `"coding":1.7`, 1),
		"negative probability": strings.Replace(good, `"0":0.01`, `"0":-0.01`, 1),
		"confidence above 1":   strings.Replace(good, `"confidence":0.31`, `"confidence":3.1`, 1),
		"negative usage":       strings.Replace(good, `"input_tokens":412`, `"input_tokens":-1`, 1),
		"huge usage":           strings.Replace(good, `"output_tokens":55`, `"output_tokens":99999999999`, 1),
		"overlong label":       strings.Replace(good, `"chitchat":0.02`, `"`+strings.Repeat("x", 100)+`":0.02`, 1),
		"too many probabilities": strings.Replace(good, `"chitchat":0.02`, strings.TrimSuffix(strings.Repeat(`"k":0,`, 1), ",")+
			func() string {
				var b strings.Builder
				for i := 0; i < 20; i++ {
					b.WriteString(`,"p` + string(rune('a'+i)) + `":0`)
				}
				return b.String()
			}()+`,"chitchat":0.02`, 1),
	}
	for name, body := range invalid {
		if _, err := ParseResponse([]byte(body)); KindOf(err) != KindInvalidResponse {
			t.Errorf("%s: err = %v, want an invalid response", name, err)
		}
	}
	long := strings.Replace(good, `"model":"jev-1.14.0"`, `"model":"`+strings.Repeat("模", 300)+`"`, 1)
	long = strings.Replace(long, `"Trivial"`, `"`+strings.Repeat("说明", 300)+`"`, 1)
	res, err := ParseResponse([]byte(long))
	if err != nil {
		t.Fatalf("an overlong model name is truncated, not rejected: %v", err)
	}
	if n := utf8.RuneCountInString(res.Model); n != maxModelRunes {
		t.Errorf("model name has %d runes, want %d", n, maxModelRunes)
	}
	if n := utf8.RuneCountInString(res.Complexity.Legend["0"]); n != maxLegendRunes {
		t.Errorf("legend entry has %d runes, want %d", n, maxLegendRunes)
	}
}
