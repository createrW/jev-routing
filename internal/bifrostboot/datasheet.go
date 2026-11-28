// Package bifrostboot 生成嵌入式 Bifrost 的配置与 datasheet，并负责启动、挂载与安全自检。
package bifrostboot

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"jevrouting/internal/models"
)

// 生成文件名。
const (
	PricingFileName = "jev-pricing.json"
	ParamsFileName  = "jev-model-parameters.json"
)

// datasheetEntry 是 Bifrost pricing datasheet 的一行（字段名与上游
// framework/modelcatalog/datasheet/types.go 的 Entry 一致）。
// Bifrost 以 小写(模型名|provider|mode) 查价：模型名取键中第一个 "/" 之后的部分。
type datasheetEntry struct {
	Provider           string  `json:"provider"`
	Mode               string  `json:"mode"`
	InputCostPerToken  float64 `json:"input_cost_per_token"`
	OutputCostPerToken float64 `json:"output_cost_per_token"`
	MaxInputTokens     int     `json:"max_input_tokens"`
	MaxOutputTokens    int     `json:"max_output_tokens"`
}

// microPerMTokToUSDPerToken 把 micro-USD/Mtok 换算为 USD/token：1 USD = 1e6 micro-USD，1 Mtok = 1e6 token。
const microPerMTokToUSDPerToken = 1e12

// GenerateDatasheet 由注册表确定性地生成 pricing datasheet 与 model-parameters 文件内容。
//
// model-parameters 生成为空对象：mock 模型不需要能力元数据，避免改变 Bifrost 对请求参数的处理；
// 它仍必须是本地文件，否则 Bifrost 首启会访问外网。
func GenerateDatasheet(reg *models.Registry) (pricingJSON, paramsJSON []byte, err error) {
	entries := map[string]datasheetEntry{}
	for _, m := range reg.Models() {
		entries[m.ID] = datasheetEntry{
			Provider:           m.Provider,
			Mode:               "chat",
			InputCostPerToken:  float64(m.Price.InputMicroUSDPerMTok) / microPerMTokToUSDPerToken,
			OutputCostPerToken: float64(m.Price.OutputMicroUSDPerMTok) / microPerMTokToUSDPerToken,
			MaxInputTokens:     m.ContextWindow,
			MaxOutputTokens:    m.MaxOutputTokens,
		}
	}
	// encoding/json 对 map 键排序，输出与注册表的书写顺序无关。
	pricingJSON, err = json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return nil, nil, fmt.Errorf("marshal pricing datasheet: %w", err)
	}
	return append(pricingJSON, '\n'), []byte("{}\n"), nil
}

// DatasheetFiles 是写入磁盘的 datasheet 文件及其 file:// URL。
type DatasheetFiles struct {
	PricingPath string
	ParamsPath  string
	PricingURL  string
	ParamsURL   string
}

// WriteDatasheet 把 datasheet 写入 dir（每次启动重新生成，KTD23）。
func WriteDatasheet(dir string, reg *models.Registry) (DatasheetFiles, error) {
	pricingJSON, paramsJSON, err := GenerateDatasheet(reg)
	if err != nil {
		return DatasheetFiles{}, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return DatasheetFiles{}, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return DatasheetFiles{}, fmt.Errorf("create datasheet dir: %w", err)
	}
	f := DatasheetFiles{
		PricingPath: filepath.Join(abs, PricingFileName),
		ParamsPath:  filepath.Join(abs, ParamsFileName),
	}
	if err := writeFileAtomic(f.PricingPath, pricingJSON); err != nil {
		return DatasheetFiles{}, err
	}
	if err := writeFileAtomic(f.ParamsPath, paramsJSON); err != nil {
		return DatasheetFiles{}, err
	}
	f.PricingURL = fileURL(f.PricingPath)
	f.ParamsURL = fileURL(f.ParamsPath)
	return f, nil
}

// fileURL 把绝对路径转成 file:// URL 并转义路径：Bifrost 用 url.Parse 取 Path，
// 路径里的 ?、#、% 与空格不转义会被截断或解码错（KTD15）。
func fileURL(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}

// writeFileAtomic 先写临时文件再改名，避免 Bifrost 读到半个文件。
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
