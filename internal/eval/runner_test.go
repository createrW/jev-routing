package eval

import (
	"context"
	"os"
	"testing"
	"time"

	"jevrouting/internal/apptest"
	"jevrouting/internal/testutil"
)

func TestRunFourStrategiesOnInProcessStack(t *testing.T) {
	if testutil.RaceEnabled {
		t.Skip("embedded Bifrost has known upstream data races; integration tests run in the non-race pass")
	}
	env := apptest.Start(t, apptest.Options{DevMode: true})
	f, err := os.Open(repoFile(t, "eval", "dataset.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	all, err := LoadDataset(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"chit-01": true, "qa-02": true, "tools-01": true, "fb-01": true, "rsn-01": true, "jf-01": true}
	var items []Item
	for _, it := range all {
		if want[it.ID] {
			items = append(items, it)
		}
	}
	res, err := Run(context.Background(), Config{BaseURL: env.BaseURL, MockURL: env.MockURL,
		ApplicantToken: env.Tokens["alice"], ApproverToken: env.Tokens["bob"]}, items)
	if err != nil {
		t.Fatal(err)
	}
	violations, inconsistencies := Validate(res)
	if len(violations) != 0 || len(inconsistencies) != 0 {
		t.Fatalf("violations %+v\ninconsistencies %+v", violations, inconsistencies)
	}
	rep := Build(res, violations, inconsistencies, time.Now())
	if len(rep.Strategies) != 4 {
		t.Fatalf("strategies: %+v", rep.Strategies)
	}
	obs := map[string]Observation{}
	for _, o := range res.Observations {
		obs[o.Strategy+"/"+o.ItemID] = o
	}
	if o := obs["fixed_cheap/tools-01"]; o.Status != 400 || o.ErrorCode != "no_capable_model" || len(o.Mock) != 0 {
		t.Fatalf("fixed_cheap must reject a tool request it cannot serve without upgrading: %+v", o)
	}
	for _, id := range []string{"chit-01", "qa-02", "tools-01", "rsn-01"} {
		if o := obs["fixed_strong/"+id]; o.Trace == nil || o.Trace.ServedModel != "mockllm/strong-pro" {
			t.Fatalf("fixed_strong/%s: %+v", id, o.Trace)
		}
	}
	if o := obs["static/tools-01"]; o.Status != 200 || o.Trace.ServedModel != "mockllm/std-plus" || o.Trace.RouteReason == "" {
		t.Fatalf("static must route tool requests to a tool-capable std model: %+v", o.Trace)
	}
	if o := obs["jev/fb-01"]; o.Status != 200 || len(o.Mock) != 2 || o.Mock[0].Model != "std-plus" || o.Mock[1].Model != "cheap-mini" {
		t.Fatalf("jev/fb-01 must fall back from std-plus (503 before content) to cheap-mini: %+v", o)
	}
	if o := obs["jev/jf-01"]; o.Trace == nil || o.Trace.RouteSource != "static_fallback" {
		t.Fatalf("Jev timeout must fall back to static rules: %+v", o.Trace)
	}
	if o := obs["jev/rsn-01"]; o.Trace == nil || o.Trace.DesiredTier != "strong" || o.Trace.ServedModel != "mockllm/strong-pro" {
		t.Fatalf("jev/rsn-01: %+v", o.Trace)
	}
	if rep, err := env.App.Ledger.Verify(context.Background()); err != nil || !rep.OK() {
		t.Fatalf("ledger drift after eval: %v %v", err, rep.Drifts)
	}
	if md := rep.Markdown(); len(md) == 0 {
		t.Fatal("empty report")
	}
}
