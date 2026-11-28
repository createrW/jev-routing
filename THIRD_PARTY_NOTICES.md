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
