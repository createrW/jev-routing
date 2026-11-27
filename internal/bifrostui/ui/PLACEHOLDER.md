# Bifrost UI 产物占位

本目录在构建时由 `scripts/dev/build-bifrost-ui.sh` 填充（固定 commit 的上游 UI 构建产物），已被 gitignore。
保留本文件是为了让 `go:embed all:ui` 在未构建 UI 时也能编译；此时 jevgw 启动会打印警告，Bifrost 控制台不可用。
