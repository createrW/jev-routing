package support

import (
	"strings"
	"testing"
)

// 意图评测（KTD12）：总体准确率不低于 90%，“转人工”零漏判。
func TestEmbeddedIntentDatasetMeetsTheBar(t *testing.T) {
	ev := EvaluateEmbedded()
	if ev.Status != "ok" || ev.Total < 55 {
		t.Fatalf("eval = %+v", ev)
	}
	if ev.HandoffMissed != 0 || ev.HandoffTotal < 6 {
		t.Fatalf("handoff missed %d of %d: %+v", ev.HandoffMissed, ev.HandoffTotal, ev.Misses)
	}
	if ev.Accuracy < 0.9 {
		t.Fatalf("accuracy %.2f < 0.90; misses: %+v", ev.Accuracy, ev.Misses)
	}
}

func TestClassifyPicksTheRequestIDAndHandoffFirst(t *testing.T) {
	intent, id := Classify("请求 01A2B3C4-D5E6-4F70-8A9B-0C1D2E3F4A5B 为什么被拒")
	if intent != IntentWhyRejected || id != "01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5b" {
		t.Fatalf("classify = %s %s", intent, id)
	}
	if intent, _ := Classify("转人工，请求 01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5b 被拒了"); intent != IntentHandoff {
		t.Fatalf("handoff must win over everything else: %s", intent)
	}
	if intent, _ := Classify("人工智能有哪些模型"); intent != IntentModels {
		t.Fatalf("“人工智能” is not a handoff request: %s", intent)
	}
	if intent, _ := Classify("查看 Key"); intent != IntentViewKey {
		t.Fatalf("spaces must not matter: %s", intent)
	}
}

func TestDatasetValidation(t *testing.T) {
	for _, bad := range []string{`{"text":"x","intent":"nope"}`, `{"text":"","intent":"greeting"}`, `{"text":"x","intent":"greeting","extra":1}`, `{`} {
		if _, err := LoadDataset(strings.NewReader(bad)); err == nil {
			t.Errorf("dataset line %s must be rejected", bad)
		}
	}
}
