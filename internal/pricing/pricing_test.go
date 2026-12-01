package pricing

import (
	"encoding/json"
	"strings"
	"testing"

	"jevrouting/internal/mockllm"
)

func TestPicoRounding(t *testing.T) {
	cases := []struct {
		pico        Pico
		ceil, round int64
	}{
		{0, 0, 0},
		{1, 1, 0},
		{499_999, 1, 0},
		{500_000, 1, 1},
		{1_000_000, 1, 1},
		{1_000_001, 2, 1},
		{2_499_999, 3, 2},
		{2_500_000, 3, 3},
		{-1, 0, 0},
		{-2_500_000, -2, -3},
	}
	for _, c := range cases {
		if got := c.pico.CeilMicros(); got != c.ceil {
			t.Errorf("Pico(%d).CeilMicros() = %d, want %d", c.pico, got, c.ceil)
		}
		if got := c.pico.RoundMicros(); got != c.round {
			t.Errorf("Pico(%d).RoundMicros() = %d, want %d", c.pico, got, c.round)
		}
	}
}

func TestWorstCaseMatchesHandComputationAndRoundsUp(t *testing.T) {
	p := Price{InputMicroUSDPerMTok: 150_000, OutputMicroUSDPerMTok: 600_000}
	// 1000×0.15 + 500×0.60 = 450 micro-USD，整数
	if got := WorstCaseMicros(p, 1000, 500); got != 450 {
		t.Errorf("WorstCaseMicros = %d, want 450", got)
	}
	// 7×150000 = 1.05e6 pico → 1.05 micro → 向上取整为 2
	if got := WorstCaseMicros(p, 7, 0); got != 2 {
		t.Errorf("WorstCaseMicros(7 tokens) = %d, want 2", got)
	}
	// $0.042/Mtok 这类小单价不能被截断为 0
	jev := Price{InputMicroUSDPerMTok: 42_000}
	if got := WorstCaseMicros(jev, 100, 0); got != 5 {
		t.Errorf("WorstCaseMicros($0.042/Mtok, 100 tokens) = %d, want 5", got)
	}
	if got := WorstCaseMicros(jev, 1, 0); got != 1 {
		t.Errorf("WorstCaseMicros($0.042/Mtok, 1 token) = %d, want 1", got)
	}
}

func TestActualCostRoundsOnlyOnce(t *testing.T) {
	p := Price{InputMicroUSDPerMTok: 150_000, OutputMicroUSDPerMTok: 600_000}
	// 1234×0.15 + 567×0.60 = 185.1 + 340.2 = 525.3 → 525
	if got := ActualMicros(p, 1234, 567); got != 525 {
		t.Errorf("ActualMicros = %d, want 525", got)
	}
	// 输入 0.5 + 输出 0.5 = 1.0：只取整一次得 1；分别取整会得到 2
	q := Price{InputMicroUSDPerMTok: 100_000, OutputMicroUSDPerMTok: 500_000}
	if got := ActualMicros(q, 5, 1); got != 1 {
		t.Errorf("ActualMicros(0.5+0.5) = %d, want 1 (single rounding)", got)
	}
}

func TestReserveMicrosCoversFallbackInputsAndTails(t *testing.T) {
	strong := AttemptBound{Price: Price{InputMicroUSDPerMTok: 5_000_000, OutputMicroUSDPerMTok: 20_000_000}, MaxOutputTokens: 1000}
	std := AttemptBound{Price: Price{InputMicroUSDPerMTok: 1_000_000, OutputMicroUSDPerMTok: 4_000_000}, MaxOutputTokens: 1000}
	cheap := AttemptBound{Price: Price{InputMicroUSDPerMTok: 100_000, OutputMicroUSDPerMTok: 400_000}, MaxOutputTokens: 1000}

	// 单个 attempt：W = 最坏成本
	if got, want := ReserveMicros(2000, []AttemptBound{cheap}, 512), WorstCaseMicros(cheap.Price, 2000, 1000); got != want {
		t.Errorf("single attempt W = %d, want %d", got, want)
	}
	// 三个 attempt：strong 最坏 3e10 + std/cheap 输入 2.2e9 + strong/std 尾部 512×(2e7+4e6)=1.2288e10
	if got := ReserveMicros(2000, []AttemptBound{strong, std, cheap}, 512); got != 44_488 {
		t.Errorf("chain W = %d, want 44488", got)
	}
	// 尾部额度不超过该 attempt 的输出上限：
	// 最坏 10×1e6 + 100×4e6 = 4.1e8 pico；第二个 attempt 输入 1e7；尾部 min(512,100)×4e6 = 4e8 → 8.2e8 pico
	small := AttemptBound{Price: Price{InputMicroUSDPerMTok: 1_000_000, OutputMicroUSDPerMTok: 4_000_000}, MaxOutputTokens: 100}
	if got := ReserveMicros(10, []AttemptBound{small, small}, 512); got != 820 {
		t.Errorf("tail capped by max output: W = %d, want 820", got)
	}
	if got := ReserveMicros(10, nil, 512); got != 0 {
		t.Errorf("empty chain W = %d, want 0", got)
	}
}

func TestEstimatePromptTokensFormula(t *testing.T) {
	s := PromptShape{TextBytes: 9, Messages: 2, ToolsJSONBytes: 5, Images: 1}
	// ceil(9/2)=5 + 2×4 + ceil(5/2)=3 + 2000
	if got := EstimatePromptTokens(s); got != 2016 {
		t.Errorf("EstimatePromptTokens = %d, want 2016", got)
	}
	if got := EstimatePromptTokens(PromptShape{}); got != 0 {
		t.Errorf("empty shape = %d, want 0", got)
	}
}

// shapeOf 独立地从 OpenAI 请求统计估算特征（与 mockllm 的计数实现分开编写）。
func shapeOf(t *testing.T, req *mockllm.ChatRequest) PromptShape {
	t.Helper()
	var s PromptShape
	s.Messages = int64(len(req.Messages))
	for _, m := range req.Messages {
		for _, tc := range m.ToolCalls {
			s.TextBytes += int64(len(tc.Function.Name) + len(tc.Function.Arguments))
		}
		raw := strings.TrimSpace(string(m.Content))
		if raw == "" || raw == "null" {
			continue
		}
		var str string
		if json.Unmarshal(m.Content, &str) == nil {
			s.TextBytes += int64(len(str))
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			t.Fatalf("unexpected content shape: %s", raw)
		}
		for _, p := range parts {
			var typ, text string
			_ = json.Unmarshal(p["type"], &typ)
			switch typ {
			case "text":
				_ = json.Unmarshal(p["text"], &text)
				s.TextBytes += int64(len(text))
			case "image_url":
				s.Images++
			default:
				b, _ := json.Marshal(p)
				s.TextBytes += int64(len(b))
			}
		}
	}
	if tools := strings.TrimSpace(string(req.Tools)); tools != "" && tools != "null" {
		s.ToolsJSONBytes = int64(len(tools))
	}
	return s
}

func TestEstimateIsAtLeastMockActualAcrossSamples(t *testing.T) {
	samples := map[string]string{
		"english": `{"model":"m","messages":[{"role":"system","content":"You are a helpful assistant."},
			{"role":"user","content":"Summarize the following paragraph about distributed systems in two sentences."}]}`,
		"chinese": `{"model":"m","messages":[{"role":"user","content":"请把下面这段关于分布式事务的说明压缩成两句话，并保留关键术语。"}]}`,
		"code":    `{"model":"m","messages":[{"role":"user","content":"func main() {\n\tfor i := 0; i < 10; i++ {\n\t\tfmt.Println(i)\n\t}\n}\n// why does this print 0..9?"}]}`,
		"tools": `{"model":"m","messages":[{"role":"user","content":"weather in Paris?"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},
			{"role":"tool","tool_call_id":"c1","content":"{\"temp_c\":21}"}],
			"tools":[{"type":"function","function":{"name":"get_weather","description":"Get weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`,
		"image": `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"What is in this picture?"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"image_url","image_url":{"url":"https://example.com/b.png"}}]}]}`,
	}
	for name, body := range samples {
		var req mockllm.ChatRequest
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		actual := int64(mockllm.PromptTokens(&req))
		est := EstimatePromptTokens(shapeOf(t, &req))
		if est < actual {
			t.Errorf("%s: estimate %d < mock actual %d", name, est, actual)
		}
		if actual == 0 {
			t.Errorf("%s: sample produced zero tokens", name)
		}
	}
}

func TestAllocateRoundedRoundsTheTotalOnce(t *testing.T) {
	cases := []struct {
		parts []Pico
		total int64
		alloc []int64
	}{
		{[]Pico{500_000, 500_000}, 1, []int64{1, 0}},     // 0.5 + 0.5：合计 1，而不是逐个取整的 2
		{[]Pico{400_000, 400_000}, 1, []int64{1, 0}},     // 0.4 + 0.4 = 0.8 → 1，而不是 0
		{[]Pico{2_300_000, 1_800_000}, 4, []int64{2, 2}}, // 4.1 → 4：余数大的先分
		{[]Pico{30_000_000}, 30, []int64{30}},
		{nil, 0, []int64{}},
	}
	for _, c := range cases {
		total, alloc := AllocateRounded(c.parts)
		if total != c.total || len(alloc) != len(c.alloc) {
			t.Errorf("AllocateRounded(%v) = %d %v, want %d %v", c.parts, total, alloc, c.total, c.alloc)
			continue
		}
		var sum int64
		for i := range alloc {
			sum += alloc[i]
			if alloc[i] != c.alloc[i] {
				t.Errorf("AllocateRounded(%v) alloc = %v, want %v", c.parts, alloc, c.alloc)
				break
			}
		}
		if sum != total {
			t.Errorf("parts %v sum to %d, total %d", alloc, sum, total)
		}
	}
}
