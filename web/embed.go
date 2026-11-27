// Package web 嵌入 Jev 控制台的静态文件（KTD14：零构建，原生 ES modules，无 npm 依赖）。
package web

import "embed"

// Console 是控制台文件（不含测试）。
//
//go:embed console/index.html console/*.js console/*.css console/views/*.js
var Console embed.FS
