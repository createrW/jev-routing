package bifrostboot

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"jevrouting/internal/models"
)

var update = flag.Bool("update", false, "rewrite golden files under testdata/")

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", rel)
}

func loadRegistry(t *testing.T, env map[string]string) *models.Registry {
	t.Helper()
	reg, err := models.Load(repoFile(t, "config/models.yaml"), func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from golden:\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func TestDatasheetMatchesGoldenAndOmitsDisabledModels(t *testing.T) {
	pricing, params, err := GenerateDatasheet(loadRegistry(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "pricing.golden.json", pricing)
	checkGolden(t, "model-parameters.golden.json", params)
	if strings.Contains(string(pricing), "openai/") {
		t.Error("models disabled by enabled_when must not appear in the datasheet")
	}
}

func TestDatasheetPricesMatchRegistry(t *testing.T) {
	reg := loadRegistry(t, map[string]string{"OPENAI_API_KEY": "sk-test"})
	pricing, _, err := GenerateDatasheet(reg)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]datasheetEntry
	if err := json.Unmarshal(pricing, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(reg.Models()) {
		t.Fatalf("datasheet has %d entries, registry has %d models", len(got), len(reg.Models()))
	}
	for _, m := range reg.Models() {
		e, ok := got[m.ID]
		if !ok {
			t.Errorf("missing %s", m.ID)
			continue
		}
		// 每 token 美元单价 × 1e12 应还原为整数 micro-USD/Mtok。
		if e.Provider != m.Provider || e.Mode != "chat" ||
			int64(e.InputCostPerToken*1e12+0.5) != m.Price.InputMicroUSDPerMTok ||
			int64(e.OutputCostPerToken*1e12+0.5) != m.Price.OutputMicroUSDPerMTok {
			t.Errorf("%s: entry %+v does not match registry price %+v", m.ID, e, m.Price)
		}
	}
}

func TestWriteDatasheetIsDeterministic(t *testing.T) {
	reg := loadRegistry(t, nil)
	dir := t.TempDir()
	first, err := WriteDatasheet(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(first.PricingPath)
	second, err := WriteDatasheet(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(second.PricingPath)
	if !bytes.Equal(a, b) {
		t.Error("datasheet bytes changed between two generations")
	}
	if !strings.HasPrefix(first.PricingURL, "file:///") || !strings.HasPrefix(first.ParamsURL, "file:///") {
		t.Errorf("urls = %s %s, want absolute file:// URLs", first.PricingURL, first.ParamsURL)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("dir contains %d entries, want exactly the two datasheet files (no temp leftovers)", len(entries))
	}
}

// datasheet 的 file:// 地址必须转义：路径里的 ?、#、% 与空格不能让 Bifrost 读错文件（KTD15）。
func TestDatasheetURLsSurviveSpecialCharactersInThePath(t *testing.T) {
	reg := loadRegistry(t, nil)
	dir := filepath.Join(t.TempDir(), "a b?c#d%41e")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files, err := WriteDatasheet(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	for path, raw := range map[string]string{files.PricingPath: files.PricingURL, files.ParamsPath: files.ParamsURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "file" || u.RawQuery != "" || u.Fragment != "" || u.Path != filepath.ToSlash(path) {
			t.Fatalf("url %q parses to %+v (%v), want path %s", raw, u, err, path)
		}
		if _, err := os.Stat(u.Path); err != nil {
			t.Fatalf("the parsed path does not exist: %v", err)
		}
	}
}
