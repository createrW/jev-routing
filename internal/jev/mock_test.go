package jev

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestMockRulesAreDeterministic(t *testing.T) {
	m := NewMock(4000)
	cases := map[string]string{
		"hello":                          "chitchat",
		"你好":                             "chitchat",
		"What is the capital of France?": "simple_qa",
		"Please summarize the following paragraph.": "rewrite_summarize",
		"Extract all email addresses from this.":    "extraction",
		"Why does this func panic? ```go x()```":    "coding",
		"请证明这个不等式并逐步推导":                             "complex_reasoning",
	}
	for text, want := range cases {
		for i := 0; i < 2; i++ {
			res, err := m.Classify(context.Background(), Input{LastUserMessage: text})
			if err != nil {
				t.Fatalf("%q: %v", text, err)
			}
			if res.TaskType.Choice != want || res.TaskType.Probability() != 0.9 || res.Mode != "mock" || res.ContentSent {
				t.Errorf("%q => %+v, want %s with p=0.9 and no content sent", text, res.TaskType, want)
			}
		}
	}
	res, _ := m.Classify(context.Background(), Input{LastUserMessage: "Prove step by step that the algorithm terminates."})
	if res.Complexity.Score < 3 {
		t.Errorf("complex reasoning should score >= 3, got %v", res.Complexity.Score)
	}
}

func TestMockFaultModes(t *testing.T) {
	m := NewMock(4000)
	in := func(fault string) Input { return Input{LastUserMessage: "What is two plus two?", MockFault: fault} }

	start := time.Now()
	if _, err := m.Classify(context.Background(), in("latency=150ms")); err != nil || time.Since(start) < 150*time.Millisecond {
		t.Errorf("latency fault: err=%v elapsed=%v", err, time.Since(start))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := m.Classify(ctx, in("timeout")); KindOf(err) != KindTimeout {
		t.Errorf("timeout fault: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	if _, err := m.Classify(ctx2, in("latency=1s")); KindOf(err) != KindTimeout {
		t.Errorf("latency beyond the deadline: %v", err)
	}
	for fault, kind := range map[string]ErrorKind{
		"status=429":   KindRateLimited,
		"status=529":   KindOverloaded,
		"status=400":   KindContextExceeded,
		"status=500":   KindServer,
		"malformed":    KindInvalidResponse,
		"out_of_range": KindInvalidResponse,
		"explode":      KindBadRequest,
	} {
		if _, err := m.Classify(context.Background(), in(fault)); KindOf(err) != kind {
			t.Errorf("fault %s: kind %q (%v), want %q", fault, KindOf(err), err, kind)
		}
	}
	res, err := m.Classify(context.Background(), in("low_probability"))
	if err != nil || res.TaskType.Probability() >= 0.6 {
		t.Errorf("low_probability: %+v %v", res, err)
	}
	res, err = m.Classify(context.Background(), in("low_confidence"))
	if err != nil || res.TaskType.Confidence > 0.1 || res.TaskType.Probability() < 0.6 {
		t.Errorf("low_confidence must keep a high probability: %+v %v", res, err)
	}
}

func TestMockAppliesTheSameEgressPrefilter(t *testing.T) {
	m := NewMock(4000)
	if _, err := m.Classify(context.Background(), Input{LastUserMessage: "-----BEGIN RSA PRIVATE KEY----- abc"}); KindOf(err) != KindNotSendable {
		t.Errorf("sensitive content: %v", err)
	}
	if _, err := m.Classify(context.Background(), Input{LastUserMessage: strings.Repeat("x", 4000*maxSendableFactor+1)}); KindOf(err) != KindNotSendable {
		t.Errorf("oversized content: %v", err)
	}
}
