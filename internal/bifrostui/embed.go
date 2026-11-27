// Package bifrostui 嵌入固定 commit 构建的 Bifrost 控制台产物（KTD15）。
//
// 目录结构与上游 transports/bifrost-http 的 `//go:embed all:ui` 一致：文件位于 FS 的 ui/ 前缀下。
package bifrostui

import (
	"embed"
	"io/fs"
)

//go:embed all:ui
var FS embed.FS

// Built 报告 UI 产物是否已构建（只有占位文件时返回 false）。
func Built() bool {
	_, err := fs.Stat(FS, "ui/index.html")
	return err == nil
}
