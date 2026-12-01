package eval

import (
	"os"
	"testing"
)

func TestCheckIFEvalAllConstraintTypes(t *testing.T) {
	cases := []struct {
		name     string
		ins      IFEvalInstruction
		passResp string
		failResp string
	}{
		{
			name:     "number_words_at_least",
			ins:      IFEvalInstruction{ID: "length_constraints:number_words", Kwargs: map[string]any{"relation": "at least", "num_words": 5}},
			passResp: "one two three four five six",
			failResp: "one two three",
		},
		{
			name:     "number_words_less_than",
			ins:      IFEvalInstruction{ID: "length_constraints:number_words", Kwargs: map[string]any{"relation": "less than", "num_words": 4}},
			passResp: "short answer",
			failResp: "this answer has five words",
		},
		{
			name:     "number_chars_bounds",
			ins:      IFEvalInstruction{ID: "length_constraints:number_chars", Kwargs: map[string]any{"min_chars": 5, "max_chars": 12}},
			passResp: "hello world",
			failResp: "hi",
		},
		{
			name:     "keywords_existence",
			ins:      IFEvalInstruction{ID: "keywords:existence", Kwargs: map[string]any{"keywords": []string{"gateway", "budget"}}},
			passResp: "The Gateway enforces Budget limits.",
			failResp: "The gateway enforces limits.",
		},
		{
			name:     "keywords_frequency",
			ins:      IFEvalInstruction{ID: "keywords:frequency", Kwargs: map[string]any{"keyword": "retry", "relation": "at least", "frequency": 2}},
			passResp: "Retry once then retry again.",
			failResp: "Retry once only.",
		},
		{
			name:     "forbidden_words",
			ins:      IFEvalInstruction{ID: "keywords:forbidden_words", Kwargs: map[string]any{"forbidden_words": []string{"magic", "guess"}}},
			passResp: "Deterministic evaluation.",
			failResp: "This works like magic.",
		},
		{
			name:     "json_format",
			ins:      IFEvalInstruction{ID: "detectable_format:json_format"},
			passResp: `{"status":"ok"}`,
			failResp: "```json\n{\"status\":\"ok\"}\n```",
		},
		{
			name:     "number_bullet_lists",
			ins:      IFEvalInstruction{ID: "detectable_format:number_bullet_lists", Kwargs: map[string]any{"num_bullets": 3}},
			passResp: "* one\n- two\n* three",
			failResp: "* one\n* two",
		},
		{
			name:     "english_uppercase",
			ins:      IFEvalInstruction{ID: "change_case:english_uppercase"},
			passResp: "ALL CAPS ALERT!",
			failResp: "All Caps Alert!",
		},
		{
			name:     "english_lowercase",
			ins:      IFEvalInstruction{ID: "change_case:english_lowercase"},
			passResp: "all lowercase note",
			failResp: "All lowercase note",
		},
		{
			name:     "no_comma",
			ins:      IFEvalInstruction{ID: "punctuation:no_comma"},
			passResp: "Clean text without pauses.",
			failResp: "Hello, world.",
		},
		{
			name:     "title_book_marks",
			ins:      IFEvalInstruction{ID: "detectable_format:title"},
			passResp: "《路由报告》\n正文内容。",
			failResp: "路由报告\n正文内容。",
		},
		{
			name:     "postscript",
			ins:      IFEvalInstruction{ID: "detectable_content:postscript", Kwargs: map[string]any{"postscript_marker": "P.S."}},
			passResp: "Done.\nP.S. Check logs.",
			failResp: "Done.\nP.S.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			it := IFEvalItem{ID: tc.name, Instructions: []IFEvalInstruction{tc.ins}}
			if r := CheckIFEval(it, tc.passResp); !r.StrictPassed {
				t.Errorf("expected pass for %q, got %+v", tc.passResp, r)
			}
			if r := CheckIFEval(it, tc.failResp); r.StrictPassed {
				t.Errorf("expected fail for %q, got %+v", tc.failResp, r)
			}
		})
	}
}

func TestLoadBusinessV1AndIFEvalSubsetV1(t *testing.T) {
	bf, err := os.Open(repoFile(t, "eval", "datasets", "business_v1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer bf.Close()
	biz, err := LoadBusinessDataset(bf)
	if err != nil {
		t.Fatalf("LoadBusinessDataset: %v", err)
	}
	if len(biz) != 150 {
		t.Fatalf("business_v1 count = %d, want 150", len(biz))
	}
	splits := map[string]int{}
	classes := map[string]int{}
	ambig, tools, jsons := 0, 0, 0
	for _, it := range biz {
		if it.Source != "ai_assisted_curated" {
			t.Fatalf("%s: source=%q, want ai_assisted_curated", it.ID, it.Source)
		}
		splits[it.Split]++
		classes[it.TaskType]++
		if len(it.AcceptableLabels) > 0 {
			ambig++
		}
		if it.NeedsTools {
			tools++
		}
		if it.NeedsJSON {
			jsons++
		}
	}
	if splits["dev"] != 50 || splits["test"] != 100 {
		t.Fatalf("splits = %v, want dev=50 test=100", splits)
	}
	if len(classes) != 6 {
		t.Fatalf("classes = %v, want 6", classes)
	}
	if ambig == 0 || tools == 0 || jsons == 0 {
		t.Fatalf("coverage ambig=%d tools=%d jsons=%d", ambig, tools, jsons)
	}

	iff, err := os.Open(repoFile(t, "eval", "datasets", "ifeval_subset_v1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer iff.Close()
	ife, err := LoadIFEvalDataset(iff)
	if err != nil {
		t.Fatalf("LoadIFEvalDataset: %v", err)
	}
	if len(ife) != 60 {
		t.Fatalf("ifeval_subset_v1 count = %d, want 60", len(ife))
	}
	for _, it := range ife {
		if it.Source != "ifeval_inspired_curated" {
			t.Fatalf("%s: source=%q, want ifeval_inspired_curated", it.ID, it.Source)
		}
	}
}

func TestVerifyBusinessAnswer(t *testing.T) {
	item := BusinessItem{
		ID:                "t1",
		NeedsJSON:         true,
		ExpectedJSONKeys:  []string{"email", "date"},
		ForbiddenKeywords: []string{"error"},
	}
	if r := VerifyBusinessAnswer(item, `{"email":"a@b.com","date":"2026-12-01"}`); !r.Passed || !r.JSONPassed {
		t.Fatalf("expected pass, got %+v", r)
	}
	if r := VerifyBusinessAnswer(item, `{"email":"a@b.com"}`); r.Passed || r.JSONPassed {
		t.Fatalf("expected missing key fail, got %+v", r)
	}
	if r := VerifyBusinessAnswer(item, `not json`); r.Passed || r.JSONPassed {
		t.Fatalf("expected invalid json fail, got %+v", r)
	}

	exactItem := BusinessItem{ID: "t2", ExpectedExact: "404", ExpectedKeywords: []string{"404"}}
	if r := VerifyBusinessAnswer(exactItem, "  404 "); !r.Passed || !r.EMPassed {
		t.Fatalf("expected exact pass, got %+v", r)
	}
	if r := VerifyBusinessAnswer(exactItem, "500"); r.Passed || r.EMPassed {
		t.Fatalf("expected exact fail, got %+v", r)
	}
}
