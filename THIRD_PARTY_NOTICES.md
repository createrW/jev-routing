# 第三方声明

本项目自己的代码与文档以 MIT 许可证发布，见 [LICENSE](LICENSE)。

这个文件列出**直接存放在本仓库里**的第三方文件，以及它们的版权声明与许可证文本。通过 `go.mod` 引入、不存放在仓库里的依赖（包括 Bifrost）不在这里：它们各自适用自己的许可证，情况见[与上游的边界](docs/contribution-boundary.md)第 5 节。

## spec-first

- 位置：`.claude/` 目录下的工作流文件，由 spec-first 1.16.0 生成。
- 来源：<https://github.com/leo-kuang-ai/spec-first>
- 许可证：MIT。下面是 spec-first 1.16.0 发布包里 `LICENSE` 文件的原文。

```text
MIT License

Copyright (c) 2026 sunrain520

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

spec-first 的文件里还夹带了两份第三方材料，许可证文本随文件保留在各自的目录里：

- `.claude/spec-first/workflows/spec-optimize/references/ce-license.txt`：MIT，Copyright (c) 2025 Every。
- `.claude/spec-first/workflows/spec-runtime-setup/scripts/vendor/js-yaml-LICENSE`：MIT，Copyright (C) 2011-2015 by Vitaly Puzrin。

## 评测数据集与基准方法参考（未直接内嵌上游原始文件）

本仓库在设计与实现离线评测体系（`eval/datasets/`、`internal/eval/ifeval.go`、`internal/bench/`、`docs/research/2026-12-01-jev-and-routing-eval-research.md`）时参考了以下开源项目的方法与约束规范；相关数据集文件均为本仓库重新编写与独立标注（见各文件 `source` 字段），未直接搬运或内嵌上游原始数据文件：

- **Google IFEval（`google-research/instruction_following_eval`）**
  - 来源：<https://github.com/google-research/instruction-following-eval>
  - 许可证：Apache License 2.0
  - 参考内容：`eval/datasets/ifeval_subset_v1.jsonl`（`source: "ifeval_inspired_curated"`）及 `internal/eval/ifeval.go` 参考其可验证指令约束分类体系（长度、关键词、禁用词、JSON 格式、列表条数、大小写、无逗号、书名号标题、附言 P.S.）独立实现。
- **RouterBench（`withmartian/routerbench`）**
  - 来源：<https://github.com/withmartian/routerbench>
  - 许可证：数据集部分为 Apache License 2.0，代码部分为 MIT License
  - 参考内容：`internal/bench/` 参考其多基线成本-质量对比指标体系，未内嵌其数据集或代码。
- **RouteLLM（`lm-sys/RouteLLM`）**
  - 来源：<https://github.com/lm-sys/RouteLLM>
  - 许可证：Apache License 2.0
  - 参考内容：调研报告参考其强弱模型路由阈值与成本-正确率权衡方法，未内嵌其代码或权重。
